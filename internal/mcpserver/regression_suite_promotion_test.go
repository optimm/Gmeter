package mcpserver

import (
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func savePromotedSuiteFixture(t *testing.T, s *service, in RegressionSuiteInput, version string) RegressionSuiteInput {
	t.Helper()
	in.Checks = slices.Clone(in.Checks)
	names := make([]string, len(in.Checks))
	runs := make([][]regressionRun, len(in.Checks))
	for i, item := range in.Checks {
		name := item.Name + "-" + version
		in.Checks[i].Check.Baseline = name
		names[i] = name
		load, err := s.prepareLoad(t.Context(), item.Check.Workload)
		if err != nil {
			t.Fatal(err)
		}
		summary := baselineSummary(50 * time.Millisecond)
		summary.Run.WorkloadFingerprint = load.fingerprint
		runs[i] = []regressionRun{{RunID: "fixture-" + name, Summary: summary}}
	}
	if _, err := s.baselines.saveSuite(t.Context(), names, runs); err != nil {
		t.Fatal(err)
	}
	return in
}

func TestPromotedSuiteResolvesByNameAndKeepsOneSnapshot(t *testing.T) {
	ctx := t.Context()
	opts := Options{BaselineDir: t.TempDir(), Policy: Policy{MaxTotalRequests: 4}}
	s := newService(opts)
	priorCommit, nextCommit := strings.Repeat("a", 40), strings.Repeat("b", 40)
	var once sync.Once
	next := make(chan RegressionSuiteInput, 1)
	var hits atomic.Int32
	url := target(t, func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		once.Do(func() {
			if _, err := PromoteSuiteBaseline(ctx, opts, "staging", nextCommit, <-next); err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusInternalServerError)
			}
		})
		time.Sleep(10 * time.Millisecond)
	})
	in := baselineCaptureSuite(url, "search", "product")
	prior := savePromotedSuiteFixture(t, s, in, "prior")
	next <- savePromotedSuiteFixture(t, s, in, "next")
	promoted, err := PromoteSuiteBaseline(ctx, opts, "staging", priorCommit, prior)
	if err != nil {
		t.Fatal(err)
	}
	for i := range in.Checks {
		in.Checks[i].Check.Baseline = ""
		in.Checks[i].Check.ThresholdPct = 1000
	}
	slices.Reverse(in.Checks)
	in.Environment, in.ExpectedCommit = "staging", strings.ToUpper(priorCommit)

	_, plan, err := s.planRegressionSuite(ctx, nil, in)
	if err != nil || plan.Outcome != "ready" || plan.Reference == nil || plan.Reference.Environment != "staging" ||
		plan.Reference.Commit != priorCommit || !plan.Reference.PromotedAt.Equal(promoted.PromotedAt) ||
		!slices.Equal(plan.Reference.Checks, promoted.Checks) || plan.RequestUnits == nil || *plan.RequestUnits != 2 ||
		plan.LoadSeconds == nil || *plan.LoadSeconds != 0.4 || hits.Load() != 0 {
		t.Fatalf("want a ready pinned plan at the original promotion without traffic, got %+v, %v", plan, err)
	}
	if plan.Checks[0].Name != "product" || plan.Checks[1].Name != "search" {
		t.Fatalf("want plan to keep the requested check order, got %+v", plan.Checks)
	}
	for _, item := range plan.Checks {
		if item.Baseline == nil || item.Baseline.Name != item.Name+"-prior" {
			t.Fatalf("plan resolved %q to the wrong baseline: %+v", item.Name, item)
		}
	}

	_, out, err := s.checkRegressionSuite(ctx, nil, in)
	if err != nil || out.Reference == nil || out.Reference.Commit != priorCommit || hits.Load() != 2 {
		t.Fatalf("want the in-flight run to keep its original promotion, got %+v, %v (requests %d)", out, err, hits.Load())
	}
	for i, item := range out.Checks {
		if item.Baseline == nil || *item.Baseline != *plan.Checks[i].Baseline || item.Result == nil || item.Result.Baseline != *item.Baseline {
			t.Fatalf("run did not keep the exact planned baseline in workload %q: %+v", item.Name, item)
		}
		if in.Checks[i].Check.Baseline != "" || in.Checks[i].Check.Environment != "" {
			t.Fatalf("caller-owned input was changed: %+v", in.Checks[i])
		}
	}

	_, blockedPlan, err := s.planRegressionSuite(ctx, nil, in)
	if err != nil || blockedPlan.Outcome != "blocked" || blockedPlan.Reference == nil || blockedPlan.Reference.Commit != nextCommit ||
		!strings.Contains(strings.Join(blockedPlan.Reasons, " "), "expected") {
		t.Fatalf("want the plan to reject the stale pin and expose the changed promotion, got %+v, %v", blockedPlan, err)
	}
	_, blocked, err := s.checkRegressionSuite(ctx, nil, in)
	if err != nil || blocked.Outcome != "inconclusive" || blocked.Reference == nil || blocked.Reference.Commit != nextCommit ||
		blocked.Budget.RemainingRequestUnits != 2 || blocked.Budget.ActiveRuns != 0 || hits.Load() != 2 {
		t.Fatalf("want the gate to reject the stale pin without budget or traffic, got %+v, %v", blocked, err)
	}

	in.ExpectedCommit = ""
	_, latest, err := s.planRegressionSuite(ctx, nil, in)
	if err != nil || latest.Outcome != "ready" || latest.Reference == nil || latest.Reference.Commit != nextCommit ||
		latest.Checks[0].Baseline == nil || latest.Checks[0].Baseline.Name != "product-next" || hits.Load() != 2 {
		t.Fatalf("want an unpinned preview to use the latest promotion, got %+v, %v", latest, err)
	}
}

func TestPromotedSuiteBlocksUnresolvableSelection(t *testing.T) {
	var hits atomic.Int32
	url := target(t, func(http.ResponseWriter, *http.Request) { hits.Add(1) })
	s := newService(Options{BaselineDir: t.TempDir(), Policy: Policy{MaxTotalRequests: 2}})
	in := baselineCaptureSuite(url, "search", "product")
	saved := savePromotedSuiteFixture(t, s, in, "prior")
	commit := strings.Repeat("a", 40)
	if _, err := PromoteSuiteBaseline(t.Context(), Options{BaselineDir: s.baselines.dir}, "staging", commit, saved); err != nil {
		t.Fatal(err)
	}
	in.Environment = "staging"
	for i := range in.Checks {
		in.Checks[i].Check.Baseline = ""
	}
	tests := []struct {
		name   string
		reason string
		change func(*RegressionSuiteInput)
	}{
		{"missing promotion", "unpromoted", func(in *RegressionSuiteInput) { in.Environment = "unpromoted" }},
		{"ambiguous baseline", "must omit baseline and environment", func(in *RegressionSuiteInput) { in.Checks[1].Check.Baseline = "product-prior" }},
		{"ambiguous environment", "must omit baseline and environment", func(in *RegressionSuiteInput) { in.Checks[1].Check.Environment = "staging" }},
		{"pin without environment", "requires a suite environment", func(in *RegressionSuiteInput) { in.Environment, in.ExpectedCommit = "", commit }},
		{"abbreviated commit pin", "full 40- or 64-character", func(in *RegressionSuiteInput) { in.ExpectedCommit = commit[:7] }},
		{"missing check", `missing promoted checks ["product"]`, func(in *RegressionSuiteInput) { in.Checks = in.Checks[:1] }},
		{"extra check", `unpromoted checks ["search-again"]`, func(in *RegressionSuiteInput) {
			check := in.Checks[0]
			check.Name = "search-again"
			in.Checks = append(in.Checks, check)
		}},
		{"different check name", `unpromoted checks ["Search"]`, func(in *RegressionSuiteInput) { in.Checks[0].Name = "Search" }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			input := in
			input.Checks = slices.Clone(in.Checks)
			tc.change(&input)
			_, plan, err := s.planRegressionSuite(t.Context(), nil, input)
			if err != nil || plan.Outcome != "blocked" || plan.RequestUnits != nil || plan.LoadSeconds != nil ||
				!strings.Contains(strings.Join(plan.Reasons, " "), tc.reason) {
				t.Fatalf("want a blocked plan with reason %q, got %+v, %v", tc.reason, plan, err)
			}
			_, out, err := s.checkRegressionSuite(t.Context(), nil, input)
			budget, _, _ := s.budget.preview(loadCost{})
			if err != nil || out.Outcome != "inconclusive" || len(out.Checks) != len(input.Checks) ||
				budget.ActiveRuns != 0 || budget.RemainingRequestUnits != 2 || hits.Load() != 0 {
				t.Fatalf("want an inconclusive gate without traffic or reservation, got %+v, %v (budget %+v, requests %d)", out, err, budget, hits.Load())
			}
		})
	}
}

func TestPromotedSuiteFieldsBlockCapture(t *testing.T) {
	var hits atomic.Int32
	url := target(t, func(http.ResponseWriter, *http.Request) { hits.Add(1) })
	dir := filepath.Join(t.TempDir(), "baselines")
	opts := Options{BaselineDir: dir}
	for _, field := range []string{"environment", "expected_commit"} {
		t.Run(field, func(t *testing.T) {
			in := baselineCaptureSuite(url, "search")
			if field == "environment" {
				in.Environment = "staging"
			} else {
				in.ExpectedCommit = strings.Repeat("a", 40)
			}
			plan, err := PlanSuiteBaselines(t.Context(), opts, in)
			if err != nil || plan.Outcome != "blocked" || !strings.Contains(strings.Join(plan.Reasons, " "), field) {
				t.Fatalf("want capture preview to reject %s, got %+v, %v", field, plan, err)
			}
			out, err := CaptureSuiteBaselines(t.Context(), opts, in)
			if err != nil || out.Outcome != "inconclusive" || hits.Load() != 0 {
				t.Fatalf("want capture to reject %s without traffic, got %+v, %v", field, out, err)
			}
			if _, err := os.Stat(dir); !os.IsNotExist(err) {
				t.Fatalf("blocked capture should leave no baseline storage, got %v", err)
			}
		})
	}
}
