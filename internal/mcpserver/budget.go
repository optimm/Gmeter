package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/optimm/Gmeter"
	"github.com/optimm/Gmeter/internal/pacer"
)

type loadCost struct {
	requests int64
	duration time.Duration
}

type BudgetStatus struct {
	RemainingRequestUnits int64   `json:"remaining_request_units"`
	RemainingLoadSeconds  float64 `json:"remaining_load_seconds"`
	ActiveRuns            int     `json:"active_runs"`
	MaxConcurrentRuns     int     `json:"max_concurrent_runs"`
}

var errLoadBudget = errors.New("shared load budget exhausted")

type loadBudget struct {
	mu         sync.Mutex
	left       loadCost
	active     int
	concurrent int
}

func newLoadBudget(p Policy) *loadBudget {
	return &loadBudget{left: loadCost{p.MaxTotalRequests, p.MaxTotalDuration}, concurrent: p.MaxConcurrentRuns}
}

func (b *loadBudget) begin() (func(), error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.checkSlot(); err != nil {
		return nil, err
	}
	b.active++
	return func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.active--
	}, nil
}

// checkSlot and checkCost are called with mu held.
func (b *loadBudget) checkSlot() error {
	if b.active >= b.concurrent {
		return fmt.Errorf("%w: %d runs already active (-max-concurrent-runs)", errLoadBudget, b.active)
	}
	return nil
}

func (b *loadBudget) checkCost(cost loadCost) error {
	switch {
	case cost.requests > b.left.requests:
		return fmt.Errorf("%w: need %d request units, %d remain (-max-total-requests)", errLoadBudget, cost.requests, b.left.requests)
	case cost.duration > b.left.duration:
		return fmt.Errorf("%w: need %v of scheduled load, %v remains (-max-total-duration)", errLoadBudget, cost.duration, b.left.duration)
	}
	return nil
}

func (b *loadBudget) preview(cost loadCost) (BudgetStatus, error, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return BudgetStatus{b.left.requests, b.left.duration.Seconds(), b.active, b.concurrent}, b.checkCost(cost), b.checkSlot()
}

// charge deducts the full schedule before any part of it runs, including
// schedules that are later canceled or partly delivered.
func (b *loadBudget) charge(cost loadCost) error {
	return b.admit(cost, nil)
}

// admit commits a run record before deducting its budget. If the record
// cannot be written, the plan and its budget can still be used.
func (b *loadBudget) admit(cost loadCost, record func() error) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.checkCost(cost); err != nil {
		return err
	}
	if record != nil {
		if err := record(); err != nil {
			return err
		}
	}
	b.left.requests -= cost.requests
	b.left.duration -= cost.duration
	return nil
}

func requestUnits(cfg gmeter.Config) int64 {
	switch {
	case cfg.Journey != nil:
		return int64(len(cfg.Journey.Steps))
	case cfg.GRPC != nil:
		return int64(max(1, cfg.GRPC.SendMessages))
	default:
		return 1
	}
}

func loadStages(cfg gmeter.Config) []pacer.Stage {
	if len(cfg.Stages) == 0 {
		return pacer.ConstantRate(cfg.Rate, cfg.Duration)
	}
	stages := make([]pacer.Stage, len(cfg.Stages))
	for i, st := range cfg.Stages {
		stages[i] = pacer.Stage{Duration: st.Duration, From: st.From, To: st.To}
	}
	return stages
}

func costOfLoad(ctx context.Context, cfg gmeter.Config, maxRequests int64) (loadCost, error) {
	return costOfSchedule(ctx, loadStages(cfg), cfg.Poisson, cfg.Seed, requestUnits(cfg), maxRequests)
}

func costOfSchedule(ctx context.Context, stages []pacer.Stage, poisson bool, seed uint64, units, maxRequests int64) (loadCost, error) {
	if err := ctx.Err(); err != nil {
		return loadCost{}, err
	}
	arrivals := pacer.Even
	if poisson {
		arrivals = pacer.Poisson
	}
	schedule, err := pacer.New(time.Time{}, stages, arrivals, seed)
	if err != nil {
		return loadCost{}, err
	}
	count := math.Ceil(schedule.Expected())
	if count >= math.Ldexp(1, 63) {
		return loadCost{}, fmt.Errorf("schedule is too large to estimate")
	}
	n := int64(count)
	if poisson {
		// A seeded Poisson schedule can exceed its mean, so count the actual
		// arrivals using the runner's pacer. Stop once they cannot fit.
		for n = 0; ; n++ {
			if n%1024 == 0 {
				if err := ctx.Err(); err != nil {
					return loadCost{}, err
				}
			}
			if _, _, ok := schedule.Next(); !ok {
				break
			}
			if n >= maxRequests/units {
				return loadCost{}, fmt.Errorf("%w: the Poisson schedule exceeds %d request units (-max-total-requests)", errLoadBudget, maxRequests)
			}
		}
	}
	if n > math.MaxInt64/units {
		return loadCost{}, fmt.Errorf("schedule is too large to estimate")
	}
	return loadCost{n * units, schedule.Duration()}, nil
}
