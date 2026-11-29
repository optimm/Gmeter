package mcpserver

import (
	"context"
	"reflect"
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
