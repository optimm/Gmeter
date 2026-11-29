package mcpserver

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func planRun(t *testing.T, cs *mcp.ClientSession, url, duration string) string {
	t.Helper()
	var plan PlanResult
	if err := call(t, cs, "plan_test", map[string]any{
		"url": url, "duration": duration, "rate": 4, "workers": 1,
	}, &plan); err != "" || !plan.Ready {
		t.Fatalf("plan = %+v, error = %q", plan, err)
	}
	return plan.PlanID
}

func readRunStatus(t *testing.T, cs *mcp.ClientSession, tool, id string) RunStatus {
	t.Helper()
	var status RunStatus
	if err := call(t, cs, tool, map[string]any{"run_id": id}, &status); err != "" {
		t.Fatal(err)
	}
	return status
}

func waitForRun(t *testing.T, cs *mcp.ClientSession, id string, ready func(RunStatus) bool) RunStatus {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		status := readRunStatus(t, cs, "get_run", id)
		if ready(status) {
			return status
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for run: %+v", status)
		}
		time.Sleep(30 * time.Millisecond)
	}
}

func startBackgroundRun(t *testing.T, cs *mcp.ClientSession, planID string) RunStatus {
	t.Helper()
	var out RunStatus
	if err := call(t, cs, "start_run", map[string]any{"plan_id": planID}, &out); err != "" {
		t.Fatal(err)
	}
	if out.RunID == "" || out.State != "running" {
		t.Fatalf("start_run = %+v", out)
	}
	return out
}

func TestBackgroundRunReportsProgressAndPreservesCanceledResult(t *testing.T) {
	hit := make(chan struct{})
	var first sync.Once
	url := target(t, func(_ http.ResponseWriter, req *http.Request) {
		first.Do(func() { close(hit) })
		<-req.Context().Done()
	})
	cs := connect(t, Options{Policy: Policy{MaxTotalRequests: 16}})
	plan := planRun(t, cs, url, "4s")
	other := planRun(t, cs, url, "250ms")
	out := startBackgroundRun(t, cs, plan)
	select {
	case <-hit:
	case <-time.After(3 * time.Second):
		t.Fatal("background run sent no requests")
	}

	active := waitForRun(t, cs, out.RunID, func(s RunStatus) bool { return s.Progress != nil })
	if active.State != "running" || active.Progress.Dispatched == 0 || active.ElapsedSeconds == nil {
		t.Fatalf("active status = %+v", active)
	}
	var waiting RunStatus
	if err := call(t, cs, "start_run", map[string]any{"plan_id": other}, &waiting); !strings.Contains(err, "-max-concurrent-runs") {
		t.Fatalf("second start_run: %q", err)
	}
	requested := readRunStatus(t, cs, "cancel_run", out.RunID)
	if requested.State != "canceling" {
		t.Fatalf("cancel = %+v", requested)
	}
	canceled := waitForRun(t, cs, out.RunID, func(s RunStatus) bool { return s.State == "canceled" })
	if canceled.Result == nil || canceled.Result.Scheduled == 0 || canceled.Result.Dropped == 0 {
		t.Fatalf("canceled status = %+v, want partial result", canceled)
	}
	if again := readRunStatus(t, cs, "cancel_run", out.RunID); again.State != "canceled" {
		t.Fatalf("repeated cancellation = %+v", again)
	}
	var base BaselineInfo
	if err := call(t, cs, "save_baseline", map[string]any{"name": "partial", "run_id": out.RunID}, &base); !strings.Contains(err, "incomplete") {
		t.Fatalf("save canceled run: %q", err)
	}
	if err := call(t, cs, "start_run", map[string]any{"plan_id": other}, &waiting); !strings.Contains(err, "-max-total-requests") {
		t.Fatalf("start after cancellation: %q, want released slot and spent budget", err)
	}
}

func TestBackgroundRunIsRetrievableAfterReconnect(t *testing.T) {
	dir := t.TempDir()
	url := target(t, func(http.ResponseWriter, *http.Request) {})
	first := connect(t, Options{RunDir: dir})
	started := startBackgroundRun(t, first, planRun(t, first, url, "250ms"))
	done := waitForRun(t, first, started.RunID, func(s RunStatus) bool { return s.State == "completed" })
	if done.Result == nil || done.Result.Scheduled != 1 || done.PersistenceError != "" {
		t.Fatalf("completed status = %+v", done)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}

	next := connect(t, Options{RunDir: dir})
	got := readRunStatus(t, next, "get_run", started.RunID)
	if got.State != "completed" || got.Result == nil || got.Result.RunID != started.RunID || got.Result.Scheduled != 1 {
		t.Fatalf("reconnected status = %+v", got)
	}
	resource, err := next.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: runURIPrefix + started.RunID})
	if err != nil || len(resource.Contents) != 1 || !strings.Contains(resource.Contents[0].Text, `"scheduled": 1`) {
		t.Fatalf("reconnected report = %+v, error = %v", resource, err)
	}
}

func TestClosingMCPStopsBackgroundRunAndSavesPartialReport(t *testing.T) {
	dir := t.TempDir()
	hit := make(chan struct{})
	var first sync.Once
	url := target(t, func(_ http.ResponseWriter, req *http.Request) {
		first.Do(func() { close(hit) })
		<-req.Context().Done()
	})

	serverEnd, clientEnd := mcp.NewInMemoryTransports()
	server := New(Options{RunDir: dir})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	stopped := make(chan error, 1)
	go func() { stopped <- server.Run(ctx, serverEnd) }()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	cs, err := client.Connect(ctx, clientEnd, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	started := startBackgroundRun(t, cs, planRun(t, cs, url, "4s"))
	select {
	case <-hit:
	case <-time.After(3 * time.Second):
		t.Fatal("background run sent no requests")
	}
	if err := cs.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatalf("stopping server: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("server did not stop its background load")
	}

	next := connect(t, Options{RunDir: dir})
	got := readRunStatus(t, next, "get_run", started.RunID)
	if got.State != "interrupted" || got.Result == nil || got.Result.Dropped == 0 {
		t.Fatalf("interrupted status = %+v, want durable partial report", got)
	}
}
