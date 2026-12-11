package mcpserver

import (
	"context"
	"net/http"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/optimm/Gmeter/internal/hist"
	"github.com/optimm/Gmeter/internal/report"
)

func TestBaselinesSurviveStoreRestart(t *testing.T) {
	dir := t.TempDir()
	first := newBaselineStore(dir)
	summary := report.Summary{Scheduled: 25}
	if _, err := first.save("main", "run-1234", summary); err != nil {
		t.Fatal(err)
	}
	if _, err := first.save("main", "run-5678", summary); err == nil {
		t.Fatal("saving an existing name should fail")
	}

	restarted := newBaselineStore(dir)
	got, ok, err := restarted.get("main")
	if err != nil {
		t.Fatal(err)
	}
	if !ok || got.RunID != "run-1234" || !reflect.DeepEqual(got.Summary, summary) {
		t.Fatalf("got %+v, want saved baseline and report", got)
	}
	items, err := restarted.list()
	if err != nil || len(items) != 1 || items[0].Name != "main" {
		t.Fatalf("list = %+v, err %v", items, err)
	}
}

func TestCompareRunsUsesBaselineAfterRestart(t *testing.T) {
	dir := t.TempDir()
	first := &service{runs: newRunStore(), baselines: newBaselineStore(dir)}
	baselineRunID := first.runs.add(baselineSummary(10 * time.Millisecond))
	if _, _, err := first.saveBaseline(context.Background(), nil, SaveBaselineInput{Name: "main", RunID: baselineRunID}); err != nil {
		t.Fatal(err)
	}

	restarted := &service{runs: newRunStore(), baselines: newBaselineStore(dir)}
	candidateRunID := restarted.runs.add(baselineSummary(30 * time.Millisecond))
	_, got, err := restarted.compareRuns(context.Background(), nil, CompareInput{Baseline: "main", Candidate: candidateRunID})
	if err != nil {
		t.Fatal(err)
	}
	if got.Outcome != "regressed" || !got.Regressed || got.Baseline != "main" || got.Candidate != candidateRunID {
		t.Fatalf("comparison = %+v, want regression against durable baseline main", got)
	}
}

func baselineSummary(latency time.Duration) report.Summary {
	h := hist.New()
	h.Record(latency)
	dump := h.Dump()
	ms := float64(latency) / float64(time.Millisecond)
	return report.Summary{
		Run:        report.RunInfo{WorkloadFingerprint: "fixture-workload"},
		Scheduled:  1,
		Responses:  1,
		Corrected:  report.Latency{Count: 1, MinMs: ms, MeanMs: ms, P50Ms: ms, P90Ms: ms, P99Ms: ms, P999Ms: ms, MaxMs: ms},
		Histograms: report.Histograms{Corrected: dump, Service: dump},
	}
}

func TestBaselineNameCannotEscapeItsDirectory(t *testing.T) {
	store := newBaselineStore(t.TempDir())
	if _, err := store.save("../outside", "run-1234", report.Summary{}); err == nil {
		t.Fatal("invalid baseline name was accepted")
	}
}

func TestPromotedBaselineIsVisibleToAnExistingMCPServer(t *testing.T) {
	var hits atomic.Int32
	url := target(t, func(http.ResponseWriter, *http.Request) { hits.Add(1) })
	ctx := context.Background()
	opts := Options{BaselineDir: t.TempDir()}
	client := connect(t, opts)
	other := newService(opts)
	workload := LoadTestInput{TargetInput: TargetInput{URL: url, Workers: 1}, Rate: 10, Duration: "200ms"}
	load, err := other.prepareLoad(ctx, workload)
	if err != nil {
		t.Fatal(err)
	}
	summary := baselineSummary(10 * time.Millisecond)
	summary.Run.WorkloadFingerprint = load.fingerprint
	if _, err := other.baselines.save("release-1", "run-1", summary); err != nil {
		t.Fatal(err)
	}
	promotion := BaselinePromotionInput{Environment: "staging", Baseline: "release-1", Commit: strings.Repeat("a", 40)}
	if _, err := PromoteBaseline(ctx, opts.BaselineDir, promotion); err != nil {
		t.Fatal(err)
	}

	checkReference := func(want BaselinePromotionInput) {
		t.Helper()
		var ref BaselineReference
		if err := call(t, client, "get_baseline_reference", BaselineReferenceInput{Environment: want.Environment}, &ref); err != "" ||
			ref.Baseline != want.Baseline || ref.Commit != want.Commit || ref.PromotedAt.IsZero() {
			t.Fatalf("want %s at %s, got %+v, %s", want.Baseline, want.Commit, ref, err)
		}
		in := RegressionInput{Environment: want.Environment, Workload: workload, MaxRequestUnits: 2, MaxLoadDuration: "200ms"}
		var plan RegressionPlanResult
		if err := call(t, client, "plan_regression", in, &plan); err != "" || !plan.Ready ||
			plan.BaselineName != want.Baseline || plan.Reference == nil || *plan.Reference != ref || hits.Load() != 0 {
			t.Fatalf("want readiness with the resolved baseline and zero traffic, got %+v, %s", plan, err)
		}
	}
	checkReference(promotion)

	bad := summary
	bad.BadStatus = 1
	if _, err := other.baselines.save("failed", "run-bad", bad); err != nil {
		t.Fatal(err)
	}
	rejected := promotion
	rejected.Baseline = "failed"
	if _, err := PromoteBaseline(ctx, opts.BaselineDir, rejected); err == nil || !strings.Contains(err.Error(), "ineligible") {
		t.Fatalf("want a failed promotion, got %v", err)
	}
	checkReference(promotion)

	if _, err := other.baselines.save("release-2", "run-2", summary); err != nil {
		t.Fatal(err)
	}
	promotion.Baseline, promotion.Commit = "release-2", strings.Repeat("b", 40)
	if _, err := PromoteBaseline(ctx, opts.BaselineDir, promotion); err != nil {
		t.Fatal(err)
	}
	checkReference(promotion)
	if _, ok, err := newBaselineStore(opts.BaselineDir).get("release-1"); err != nil || !ok {
		t.Fatalf("the prior baseline should remain available: %v", err)
	}
}
