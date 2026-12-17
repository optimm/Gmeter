package mcpserver

import (
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestPlanSendsNoTrafficAndSharesBudgetWithSLO(t *testing.T) {
	var hits atomic.Int32
	url := target(t, func(http.ResponseWriter, *http.Request) { hits.Add(1) })
	cs := connect(t, Options{Policy: Policy{MaxTotalRequests: 3, MaxTotalDuration: time.Second}})
	args := map[string]any{"url": url, "rate": 10, "duration": "200ms", "workers": 1}

	var plan PlanResult
	if err := call(t, cs, "plan_test", args, &plan); err != "" {
		t.Fatal(err)
	}
	if hits.Load() != 0 || !plan.Ready || plan.PlanID == "" || plan.RequestUnits != 2 ||
		plan.LoadSeconds != 0.2 || plan.Budget.RemainingRequestUnits != 3 {
		t.Fatalf("plan = %+v, target hits = %d", plan, hits.Load())
	}
	var slo SLOResult
	if err := call(t, cs, "check_slo", map[string]any{
		"url": url, "rate": 10, "duration": "100ms", "workers": 1, "slo": "p99=1s",
	}, &slo); err != "" {
		t.Fatal(err)
	}
	runArgs := map[string]any{"plan_id": plan.PlanID}
	var run LoadTestResult
	if err := call(t, cs, "run_plan", runArgs, &run); err != "" {
		t.Fatal(err)
	}
	if run.RunID == "" || run.Scheduled != 2 || hits.Load() != 3 {
		t.Fatalf("run = %+v, target hits = %d", run, hits.Load())
	}
	if err := call(t, cs, "run_plan", runArgs, &run); !strings.Contains(err, "already used") {
		t.Fatalf("replay of plan: %q", err)
	}
	if err := call(t, cs, "load_test", args, &run); !strings.Contains(err, "-max-total-requests") {
		t.Fatalf("direct run after spending budget: %q", err)
	}
	var after PlanResult
	if err := call(t, cs, "plan_test", args, &after); err != "" {
		t.Fatal(err)
	}
	if after.Ready || after.PlanID != "" || after.Budget.RemainingRequestUnits != 0 ||
		after.Budget.RemainingLoadSeconds != 0.7 || hits.Load() != 3 {
		t.Fatalf("after = %+v, target hits = %d", after, hits.Load())
	}
}

func TestCapacityBudgetIncludesWarmupAndStopsBeforeNextTrial(t *testing.T) {
	var hits atomic.Int32
	url := target(t, func(http.ResponseWriter, *http.Request) { hits.Add(1) })
	cs := connect(t, Options{Policy: Policy{MaxTotalRequests: 3, MaxTotalDuration: 300 * time.Millisecond}})
	args := map[string]any{
		"url": url, "slo": "p99=1s", "start": 10, "max": 20,
		"warmup": "100ms", "trial": "100ms", "confirm": 0, "workers": 1,
	}
	var result CapacityResult
	if err := call(t, cs, "find_capacity", args, &result); err != "" {
		t.Fatal(err)
	}
	if !result.Incomplete || len(result.Trials) != 1 || hits.Load() != 2 {
		t.Fatalf("result = %+v, target hits = %d", result, hits.Load())
	}
	trial := result.Trials[0]
	if trial.RPS != 10 {
		t.Fatalf("first trial = %+v, want 10 requests/s", trial)
	}
	var wantLimit string
	switch trial.Verdict {
	case "pass":
		// The next trial at 20 requests/s needs four request units.
		wantLimit = "-max-total-requests"
	case "limited":
		// The next trial at 5 requests/s needs one request unit and 200ms.
		wantLimit = "-max-total-duration"
	default:
		t.Fatalf("first trial = %+v, want pass or limited", trial)
	}
	if !strings.Contains(result.StopReason, wantLimit) {
		t.Fatalf("stop reason after a %s trial = %q, want %s", trial.Verdict, result.StopReason, wantLimit)
	}

	followup := map[string]any{
		"url": url, "rate": 1, "duration": "200ms", "workers": 1,
	}
	var after PlanResult
	if err := call(t, cs, "plan_test", followup, &after); err != "" {
		t.Fatal(err)
	}
	if after.Budget.RemainingRequestUnits != 1 || after.Budget.RemainingLoadSeconds != 0.1 || hits.Load() != 2 {
		t.Fatalf("remaining budget = %+v, target hits = %d, want one request unit, 0.1s, and two hits", after.Budget, hits.Load())
	}

	var run LoadTestResult
	if err := call(t, cs, "load_test", followup, &run); !strings.Contains(err, "-max-total-duration") || hits.Load() != 2 {
		t.Fatalf("run after spending time budget: %q, target hits = %d", err, hits.Load())
	}
}

func TestSharedBudgetAdmitsOnlyOneConcurrentChargeAndReleasesSlots(t *testing.T) {
	budget := newLoadBudget(Policy{MaxTotalRequests: 1, MaxTotalDuration: time.Second, MaxConcurrentRuns: 1})
	release, err := budget.begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := budget.begin(); err == nil {
		t.Fatal("accepted a second active run")
	}
	release()
	release, err = budget.begin()
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	var accepted atomic.Int32
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if budget.charge(loadCost{requests: 1, duration: time.Second}) == nil {
				accepted.Add(1)
			}
		})
	}
	wg.Wait()
	if accepted.Load() != 1 {
		t.Fatalf("accepted %d charges, want 1", accepted.Load())
	}
}

func TestPlanMatchesSeededPoissonSchedule(t *testing.T) {
	var hits atomic.Int32
	url := target(t, func(http.ResponseWriter, *http.Request) { hits.Add(1) })
	cs := connect(t, Options{Policy: Policy{MaxTotalRequests: 100}})
	var plan PlanResult
	if err := call(t, cs, "plan_test", map[string]any{
		"url": url, "workers": 1, "poisson": true, "seed": 7,
		"stages": []map[string]any{
			{"duration": "100ms", "from": 15, "to": 30},
			{"duration": "100ms", "from": 30, "to": 15},
		},
	}, &plan); err != "" {
		t.Fatal(err)
	}
	if !plan.Ready || plan.RequestUnits == 0 || hits.Load() != 0 {
		t.Fatalf("plan = %+v, target hits = %d", plan, hits.Load())
	}
	var run LoadTestResult
	if err := call(t, cs, "run_plan", map[string]any{"plan_id": plan.PlanID}, &run); err != "" {
		t.Fatal(err)
	}
	if int64(run.Scheduled+run.Dropped) != plan.RequestUnits || int64(hits.Load()) != plan.RequestUnits {
		t.Fatalf("plan = %+v, run = %+v, target hits = %d", plan, run, hits.Load())
	}
}
