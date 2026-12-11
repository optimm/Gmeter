package mcpserver

import (
	"context"
	"crypto/rand"
	"fmt"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/optimm/Gmeter"
)

const (
	planTTL  = 10 * time.Minute
	maxPlans = 64
)

type preparedLoad struct {
	cfg         gmeter.Config
	cost        loadCost
	fingerprint string
}

type savedPlan struct {
	load    preparedLoad
	expires time.Time
}

type planStore struct {
	mu    sync.Mutex
	items map[string]savedPlan
}

func (p *planStore) save(load preparedLoad) (string, time.Time, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	for id, item := range p.items {
		if !now.Before(item.expires) {
			delete(p.items, id)
		}
	}
	if len(p.items) >= maxPlans {
		return "", time.Time{}, fmt.Errorf("too many saved plans: use an existing plan or wait for it to expire")
	}
	id := "plan-" + rand.Text()
	expires := now.Add(planTTL)
	p.items[id] = savedPlan{load, expires}
	return id, expires, nil
}

func (p *planStore) get(id string) (preparedLoad, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.lookup(id)
}

// lookup is called with mu held.
func (p *planStore) lookup(id string) (preparedLoad, error) {
	item, ok := p.items[id]
	if !ok || !time.Now().Before(item.expires) {
		delete(p.items, id)
		return preparedLoad{}, fmt.Errorf("plan_id is unknown, expired or already used: call plan_test for a new plan")
	}
	return item.load, nil
}

// claim holds the plan lock across admission, so a plan cannot be executed
// twice and a budget refusal leaves the plan available.
func (p *planStore) claim(id string, admit func(preparedLoad) error) (preparedLoad, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	load, err := p.lookup(id)
	if err != nil {
		return preparedLoad{}, err
	}
	if err := admit(load); err != nil {
		return preparedLoad{}, err
	}
	delete(p.items, id)
	return load, nil
}

type PlanResult struct {
	Summary      string       `json:"summary"`
	PlanID       string       `json:"plan_id,omitempty"`
	ExpiresAt    string       `json:"expires_at,omitempty"`
	Ready        bool         `json:"ready" jsonschema:"whether the plan fits the remaining budget and a run slot is currently free"`
	RequestUnits int64        `json:"request_units" jsonschema:"scheduled request units this test would consume"`
	LoadSeconds  float64      `json:"load_seconds" jsonschema:"scheduled load duration, before drain"`
	Workers      int          `json:"workers"`
	Budget       BudgetStatus `json:"budget"`
	Reason       string       `json:"reason,omitempty"`
}

type RunPlanInput struct {
	PlanID string `json:"plan_id" jsonschema:"a plan issued by plan_test on this server"`
}

func (s *service) prepareLoad(ctx context.Context, in LoadTestInput) (preparedLoad, error) {
	load, err := s.compileLoad(ctx, in)
	if err != nil {
		return preparedLoad{}, err
	}
	load.fingerprint, err = s.workloads.fingerprint(load.cfg)
	return load, err
}

func (s *service) compileLoad(ctx context.Context, in LoadTestInput) (preparedLoad, error) {
	cfg, _, err := s.config(ctx, in)
	if err != nil {
		return preparedLoad{}, err
	}
	if err := cfg.Validate(); err != nil {
		return preparedLoad{}, err
	}
	cost, err := costOfLoad(ctx, cfg, s.policy.MaxTotalRequests)
	if err != nil {
		return preparedLoad{}, err
	}
	return preparedLoad{cfg: cfg, cost: cost}, nil
}

func (s *service) planTest(ctx context.Context, _ *mcp.CallToolRequest, in LoadTestInput) (*mcp.CallToolResult, PlanResult, error) {
	load, err := s.prepareLoad(ctx, in)
	if err != nil {
		return nil, PlanResult{}, err
	}
	budget, costErr, slotErr := s.budget.preview(load.cost)
	out := PlanResult{
		Ready: costErr == nil && slotErr == nil, RequestUnits: load.cost.requests,
		LoadSeconds: load.cost.duration.Seconds(), Workers: effectiveWorkers(load.cfg), Budget: budget,
	}
	out.Summary = fmt.Sprintf("This test would use %d request units and %v of scheduled load.", load.cost.requests, load.cost.duration)
	if costErr != nil {
		out.Reason = costErr.Error()
		return nil, out, nil
	}
	if slotErr != nil {
		out.Reason = slotErr.Error()
	}
	id, expires, err := s.plans.save(load)
	if err != nil {
		return nil, PlanResult{}, err
	}
	out.PlanID, out.ExpiresAt = id, expires.UTC().Format(time.RFC3339)
	return nil, out, nil
}

func (s *service) planSlot(ctx context.Context, id string) (func(), error) {
	load, err := s.plans.get(id)
	if err != nil {
		return nil, err
	}
	if err := s.policy.CheckTarget(ctx, load.cfg.URL); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return s.budget.begin()
}

func (s *service) runPlan(ctx context.Context, req *mcp.CallToolRequest, in RunPlanInput) (*mcp.CallToolResult, LoadTestResult, error) {
	release, err := s.planSlot(ctx, in.PlanID)
	if err != nil {
		return nil, LoadTestResult{}, err
	}
	defer release()
	load, err := s.plans.claim(in.PlanID, func(load preparedLoad) error {
		return s.budget.charge(load.cost)
	})
	if err != nil {
		return nil, LoadTestResult{}, err
	}
	id, sum, _, err := s.executeLoad(ctx, req, load)
	if err != nil {
		return nil, LoadTestResult{}, err
	}
	out := resultOf(sum)
	out.RunID = id
	return nil, out, nil
}
