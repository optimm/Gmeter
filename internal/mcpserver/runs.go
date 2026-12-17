package mcpserver

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/optimm/Gmeter"
	"github.com/optimm/Gmeter/internal/report"
)

const (
	runRunning     = "running"
	runCanceling   = "canceling"
	runCompleted   = "completed"
	runCanceled    = "canceled"
	runFailed      = "failed"
	runInterrupted = "interrupted"
)

var runIDPattern = regexp.MustCompile(`^run-[a-f0-9]{32}$`)

type RunInput struct {
	RunID string `json:"run_id" jsonschema:"the run ID returned by Gmeter"`
}

type RunStatus struct {
	RunID            string          `json:"run_id"`
	State            string          `json:"state" jsonschema:"running, canceling, completed, canceled, failed, or interrupted"`
	StartedAt        time.Time       `json:"started_at"`
	FinishedAt       *time.Time      `json:"finished_at,omitempty"`
	ElapsedSeconds   *float64        `json:"elapsed_seconds,omitempty" jsonschema:"time elapsed since start, including setup and drain; omitted if unknown"`
	PlannedSeconds   float64         `json:"planned_load_seconds" jsonschema:"scheduled load duration, before drain"`
	Reason           string          `json:"reason,omitempty"`
	PersistenceError string          `json:"persistence_error,omitempty"`
	Progress         *RunProgress    `json:"progress,omitempty" jsonschema:"latest live snapshot while running or canceling"`
	Result           *LoadTestResult `json:"result,omitempty" jsonschema:"completed or partial report, when available; check state before using it"`
}

type RunProgress struct {
	SampledSeconds float64 `json:"sampled_load_seconds"`
	Dispatched     uint64  `json:"dispatched" jsonschema:"requests handed to workers, or sessions for a journey"`
	Responses      uint64  `json:"responses" jsonschema:"responses received, one per request or journey step"`
	Failed         uint64  `json:"failed" jsonschema:"transport failures, counted per request or journey step"`
}

type runRecord struct {
	ID             string          `json:"run_id"`
	State          string          `json:"state"`
	StartedAt      time.Time       `json:"started_at"`
	FinishedAt     *time.Time      `json:"finished_at,omitempty"`
	PlannedSeconds float64         `json:"planned_load_seconds"`
	Reason         string          `json:"reason,omitempty"`
	Report         *report.Summary `json:"report,omitempty"`
}

type runEntry struct {
	runRecord
	cancel           context.CancelFunc
	cancelState      string
	persistenceError string
	progress         *RunProgress
}

func (e runEntry) status() RunStatus {
	out := RunStatus{
		RunID: e.ID, State: e.State, StartedAt: e.StartedAt, FinishedAt: e.FinishedAt,
		PlannedSeconds: e.PlannedSeconds, Reason: e.Reason, PersistenceError: e.persistenceError,
	}
	switch {
	case e.FinishedAt != nil:
		out.ElapsedSeconds = ptr(e.FinishedAt.Sub(e.StartedAt).Seconds())
	case e.State == runRunning || e.State == runCanceling:
		out.ElapsedSeconds = ptr(time.Since(e.StartedAt).Seconds())
		out.Progress = e.progress
	}
	if e.Report != nil {
		result := resultOf(*e.Report)
		result.RunID = e.ID
		out.Result = &result
	}
	return out
}

type runStore struct {
	dir     string
	mu      sync.Mutex
	runs    map[string]*runEntry
	workers sync.WaitGroup
	stopped bool
}

func newRunStore() *runStore {
	return &runStore{runs: make(map[string]*runEntry)}
}

func newRunID() string {
	var id [16]byte
	rand.Read(id[:])
	return "run-" + hex.EncodeToString(id[:])
}

// add records a completed synchronous call in memory.
func (r *runStore) add(sum report.Summary) string {
	started, err := time.Parse(time.RFC3339, sum.Run.StartedAt)
	if err != nil {
		started = time.Now()
	}
	finished := started.Add(time.Duration(sum.ElapsedSeconds * float64(time.Second)))
	state := runCompleted
	if sum.Run.Incomplete {
		state = runCanceled
	}
	id := newRunID()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.runs[id] = &runEntry{runRecord: runRecord{
		ID: id, State: state, Report: &sum, StartedAt: started, FinishedAt: &finished,
		PlannedSeconds: sum.Run.DurationSeconds,
	}}
	return id
}

// start reserves a run ID before its workload can execute. The caller must
// finish the entry once, even if the context was canceled before it ran.
func (r *runStore) start(duration time.Duration) (runEntry, context.Context, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopped {
		return runEntry{}, nil, fmt.Errorf("the load test server is shutting down")
	}
	entry := runEntry{runRecord: runRecord{
		ID: newRunID(), State: runRunning, StartedAt: time.Now(), PlannedSeconds: duration.Seconds(),
	}}
	if err := r.write(entry.runRecord, ".active"); err != nil {
		return runEntry{}, nil, fmt.Errorf("record background run: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	entry.cancel = cancel
	r.runs[entry.ID] = &entry
	r.workers.Add(1)
	return entry, ctx, nil
}

func (r *runStore) finish(id string, sum report.Summary, runErr error) {
	defer r.workers.Done()
	r.mu.Lock()
	defer r.mu.Unlock()
	entry := r.runs[id]
	entry.cancel()
	entry.cancel = nil
	entry.progress = nil
	now := time.Now()
	entry.FinishedAt = &now
	if runErr == nil {
		entry.Report = &sum
	}
	switch {
	case entry.cancelState != "":
		entry.State = entry.cancelState
		if entry.Report != nil {
			entry.Report.Run.Incomplete = true
		}
		if entry.State == runCanceled {
			entry.Reason = "The run was canceled."
		} else {
			entry.Reason = "The server stopped while the run was active."
		}
	case runErr != nil:
		entry.State = runFailed
		// Transport errors can contain URLs or payload data. Keep the durable
		// record limited to safe status information.
		entry.Reason = "Gmeter could not run the test. Check the target and planned settings."
	default:
		entry.State = runCompleted
	}
	if err := r.write(entry.runRecord, ".report"); err != nil {
		entry.persistenceError = "Gmeter could not save the final record. It is available in this server's memory."
	} else if r.dir != "" {
		_ = os.Remove(r.path(id, ".active"))
	}
}

func (r *runStore) sample(id string, p gmeter.Progress) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.runs[id].progress = &RunProgress{
		SampledSeconds: p.Elapsed.Seconds(), Dispatched: p.Dispatched, Responses: p.Responses, Failed: p.Failed,
	}
}

func (r *runStore) stop() {
	r.mu.Lock()
	r.stopped = true
	for _, entry := range r.runs {
		entry.requestCancel(runInterrupted)
	}
	r.mu.Unlock()
	r.workers.Wait()
}

// requestCancel is called under the store lock. The first cancellation
// determines the terminal state, including when shutdown follows cancel_run.
func (e *runEntry) requestCancel(state string) {
	if e.State == runRunning {
		e.State, e.cancelState = runCanceling, state
		e.cancel()
	}
}

func (r *runStore) lookup(id string, cancel bool) (runEntry, bool, error) {
	r.mu.Lock()
	if entry, ok := r.runs[id]; ok {
		if cancel {
			entry.requestCancel(runCanceled)
		}
		out := *entry
		r.mu.Unlock()
		return out, true, nil
	}
	r.mu.Unlock()

	if r.dir == "" || !runIDPattern.MatchString(id) {
		return runEntry{}, false, nil
	}
	record, err := r.read(id, ".report")
	if errors.Is(err, os.ErrNotExist) {
		record, err = r.read(id, ".active")
		if errors.Is(err, os.ErrNotExist) {
			// A previous process may have published the report between reads.
			record, err = r.read(id, ".report")
		} else if err == nil {
			record.State = runInterrupted
			record.Reason = "The run has no final record and is not active on this server."
		}
	}
	if errors.Is(err, os.ErrNotExist) {
		return runEntry{}, false, nil
	}
	if err != nil {
		return runEntry{}, false, fmt.Errorf("read run %s: %w", id, err)
	}
	return runEntry{runRecord: record}, true, nil
}

func (r *runStore) get(id string) (report.Summary, bool, error) {
	entry, ok, err := r.lookup(id, false)
	if !ok || err != nil || entry.Report == nil {
		return report.Summary{}, false, err
	}
	return *entry.Report, true, nil
}

func (r *runStore) path(id, suffix string) string { return filepath.Join(r.dir, id+suffix) }

func (r *runStore) write(record runRecord, suffix string) error {
	if r.dir == "" {
		return nil
	}
	raw, err := json.Marshal(record)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(r.dir, 0700); err != nil {
		return err
	}
	return publishPrivateFile(r.dir, r.path(record.ID, suffix), raw)
}

func (r *runStore) read(id, suffix string) (runRecord, error) {
	raw, err := os.ReadFile(r.path(id, suffix))
	if err != nil {
		return runRecord{}, err
	}
	var record runRecord
	if err := json.Unmarshal(raw, &record); err != nil {
		return runRecord{}, err
	}
	if record.ID != id {
		return runRecord{}, fmt.Errorf("stored run ID does not match its file name")
	}
	return record, nil
}

func (s *service) addRunTools(srv *mcp.Server) {
	mcp.AddTool(srv, &mcp.Tool{
		Name: "start_run", Title: "Start a planned load test in the background",
		Description: "Start a plan from plan_test and return its run ID immediately. Call get_run for progress or cancel_run to stop. Uses the same target policy and shared budget as run_plan.",
		Annotations: &mcp.ToolAnnotations{OpenWorldHint: ptr(true), DestructiveHint: ptr(false)},
	}, s.startRun)
	mcp.AddTool(srv, &mcp.Tool{
		Name: "get_run", Title: "Get load test status and results",
		Description: "Check a run's state and elapsed time. When the run ends, returns the completed or partial result if available. Use state to decide whether the result is complete.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, s.getRun)
	mcp.AddTool(srv, &mcp.Tool{
		Name: "cancel_run", Title: "Stop an active load test",
		Description: "Request cancellation by run ID. A canceling run still holds its slot. Use get_run to fetch the partial report after it stops.",
		Annotations: &mcp.ToolAnnotations{IdempotentHint: true, DestructiveHint: ptr(false)},
	}, s.cancelRun)
}

func (s *service) startRun(ctx context.Context, _ *mcp.CallToolRequest, in RunPlanInput) (*mcp.CallToolResult, RunStatus, error) {
	release, err := s.planSlot(ctx, in.PlanID)
	if err != nil {
		return nil, RunStatus{}, err
	}
	var entry runEntry
	var runCtx context.Context
	load, err := s.plans.claim(in.PlanID, func(load preparedLoad) error {
		return s.budget.admit(load.cost, func() error {
			if err := ctx.Err(); err != nil {
				return err
			}
			var err error
			entry, runCtx, err = s.runs.start(load.cost.duration)
			return err
		})
	})
	if err != nil {
		release()
		return nil, RunStatus{}, err
	}
	go func() {
		load.cfg.OnProgress = func(p gmeter.Progress) { s.runs.sample(entry.ID, p) }
		sum, _, err := runPrepared(runCtx, load)
		release()
		s.runs.finish(entry.ID, sum, err)
	}()
	return nil, entry.status(), nil
}

func (s *service) getRun(_ context.Context, _ *mcp.CallToolRequest, in RunInput) (*mcp.CallToolResult, RunStatus, error) {
	return s.runStatus(in.RunID, false)
}

func (s *service) cancelRun(_ context.Context, _ *mcp.CallToolRequest, in RunInput) (*mcp.CallToolResult, RunStatus, error) {
	return s.runStatus(in.RunID, true)
}

func (s *service) runStatus(id string, cancel bool) (*mcp.CallToolResult, RunStatus, error) {
	entry, ok, err := s.runs.lookup(id, cancel)
	if err != nil {
		return nil, RunStatus{}, err
	}
	if !ok {
		return nil, RunStatus{}, fmt.Errorf("no run %q", id)
	}
	return nil, entry.status(), nil
}
