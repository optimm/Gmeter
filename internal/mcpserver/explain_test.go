package mcpserver

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/optimm/Gmeter/internal/report"
)

func TestExplainRunDistinguishesTimerLagFromLateDispatch(t *testing.T) {
	s := &service{runs: newRunStore()}
	run := baselineSummary(10 * time.Millisecond)
	run.Scheduled = 100
	run.Generator = report.Generator{Late: 20, TimerSamples: 80, TimerLagP99Ms: 0.5}
	run.Phases = []report.PhaseSummary{
		{Phase: "queue", Latency: report.Latency{Count: 100, P99Ms: 60}},
		{Phase: "wait", Latency: report.Latency{Count: 100, P99Ms: 45}},
	}
	_, late, err := s.explainRun(context.Background(), nil, ExplainInput{RunInput: RunInput{RunID: s.runs.add(run)}})
	if err != nil || late.Diagnosis != "late_dispatch" || late.NextAction.Kind != "check_worker_utilization" ||
		late.Evidence == nil || late.Evidence.QueueP99Ms == nil || *late.Evidence.QueueP99Ms != 60 ||
		late.Evidence.ResponseWaitP99Ms == nil || *late.Evidence.ResponseWaitP99Ms != 45 {
		t.Fatalf("late diagnosis = %+v, error = %v", late, err)
	}

	run.Generator.TimerSamples, run.Generator.TimerLagP99Ms = 0, 0
	_, unmeasured, err := s.explainRun(context.Background(), nil, ExplainInput{RunInput: RunInput{RunID: s.runs.add(run)}})
	if err != nil || unmeasured.Diagnosis != "late_dispatch" ||
		unmeasured.Evidence.TimerLagP99Ms != nil || strings.Contains(unmeasured.Summary, "stayed within") {
		t.Fatalf("unsampled timers must not be called on time: %+v, error = %v", unmeasured, err)
	}

	run.Generator.Limited, run.Generator.TimerLagP99Ms = true, 15
	_, limited, err := s.explainRun(context.Background(), nil, ExplainInput{RunInput: RunInput{RunID: s.runs.add(run)}})
	if err != nil || limited.Diagnosis != "generator_limited" || limited.NextAction.Kind != "rerun_at_lower_rate" {
		t.Fatalf("limited diagnosis = %+v, error = %v", limited, err)
	}
}

func TestExplainRunLocalizesOnlyComparableRegressions(t *testing.T) {
	s := &service{runs: newRunStore()}
	a, b := baselineSummary(10*time.Millisecond), baselineSummary(30*time.Millisecond)
	a.Stages = []report.StageSummary{
		{Profile: "1s@10", Corrected: report.Latency{Count: 10, P99Ms: 1}},
		{Profile: "1s@120", Corrected: report.Latency{Count: 120, P99Ms: 10}},
	}
	b.Stages = []report.StageSummary{
		{Profile: "1s@10", Corrected: report.Latency{Count: 10, P99Ms: 90}},
		{Profile: "1s@120", Corrected: report.Latency{Count: 120, P99Ms: 30}},
	}
	baseID := s.runs.add(a)
	explain := func(run report.Summary) ExplainResult {
		t.Helper()
		_, out, err := s.explainRun(context.Background(), nil, ExplainInput{
			RunInput: RunInput{RunID: s.runs.add(run)}, Baseline: baseID,
		})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	out := explain(b)
	change := out.Comparison.LargestP99Increase
	if out.Diagnosis != "regression" || change == nil || change.Scope != "stage" || change.Stage != 2 || change.IncreaseMs != 20 {
		t.Fatalf("regression diagnosis = %+v, breakdown = %+v", out, change)
	}

	b.Run.WorkloadFingerprint = "different"
	out = explain(b)
	if out.Diagnosis != "insufficient_evidence" || out.Comparison.Outcome != "inconclusive" ||
		out.Comparison.LargestP99Increase != nil {
		t.Fatalf("unmatched workload diagnosis = %+v", out)
	}
}

func TestLargestP99IncreaseMatchesJourneyStepsByName(t *testing.T) {
	step := func(name string, p99 float64) report.EndpointSummary {
		return report.EndpointSummary{Endpoint: name, Corrected: report.Latency{Count: 200, P99Ms: p99}}
	}
	a := report.Summary{Journey: &report.JourneyInfo{}, Endpoints: []report.EndpointSummary{step("login", 20), step("checkout", 5)}}
	b := report.Summary{Journey: &report.JourneyInfo{}, Endpoints: []report.EndpointSummary{step("checkout", 25), step("login", 19)}}
	got := largestP99Increase(a, b)
	if got == nil || got.Scope != "journey_step" || got.Label != "checkout" || got.IncreaseMs != 20 {
		t.Fatalf("got %+v, want checkout with a 20ms increase", got)
	}
}
