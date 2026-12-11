package mcpserver

import (
	"context"
	"errors"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestCheckRegressionReusesBaselineAndEnforcesBudgets(t *testing.T) {
	var hits atomic.Int64
	var failing atomic.Bool
	url := target(t, func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		time.Sleep(10 * time.Millisecond)
		if failing.Load() {
			w.WriteHeader(http.StatusInternalServerError)
		}
	})
	opts := Options{BaselineDir: t.TempDir(), Policy: Policy{
		MaxTotalRequests: 8, MaxTotalDuration: 800 * time.Millisecond,
	}}
	capture := connect(t, opts)
	workload := LoadTestInput{TargetInput: TargetInput{URL: url, Workers: 2}, Rate: 10, Duration: "400ms"}
	var run LoadTestResult
	if err := call(t, capture, "load_test", workload, &run); err != "" {
		t.Fatal(err)
	}
	skipIfLimited(t, run)
	var baseline BaselineInfo
	if err := call(t, capture, "save_baseline", SaveBaselineInput{Name: "release-1", RunID: run.RunID}, &baseline); err != "" {
		t.Fatal(err)
	}
	if err := capture.Close(); err != nil {
		t.Fatal(err)
	}

	cs := connect(t, opts)
	gate := RegressionInput{
		Baseline: baseline.Name, Workload: workload, MaxRequestUnits: 4, MaxLoadDuration: "400ms",
		ThresholdPct: 1000, ErrorThresholdPoints: ptr(0.0),
	}
	check := func(in RegressionInput) (RegressionResult, string) {
		t.Helper()
		var result RegressionResult
		err := call(t, cs, "check_regression", in, &result)
		return result, err
	}

	before := hits.Load()
	changed := gate
	changed.Workload.URL += "/different"
	if got, err := check(changed); err != "" || got.Outcome != "inconclusive" || got.RunID != "" || len(got.Reasons) == 0 {
		t.Fatalf("changed workload: %+v, %s", got, err)
	}
	for _, caps := range []struct {
		units int64
		time  string
	}{{3, "400ms"}, {4, "399ms"}} {
		tooSmall := gate
		tooSmall.MaxRequestUnits, tooSmall.MaxLoadDuration = caps.units, caps.time
		if got, err := check(tooSmall); !strings.Contains(err, "above its limits") || got.RunID != "" {
			t.Fatalf("caps %+v: %+v, %s", caps, got, err)
		}
	}
	if hits.Load() != before {
		t.Fatal("preflight failures sent test traffic")
	}

	for _, want := range []string{"passed", "regressed"} {
		failing.Store(want == "regressed")
		got, err := check(gate)
		if err != "" || got.Explanation == nil || got.Explanation.Evidence == nil || got.Explanation.Comparison == nil {
			t.Fatalf("want %s with evidence, got %+v, %s", want, got, err)
		}
		if got.Explanation.Diagnosis == "generator_limited" {
			t.Skip("the generator could not keep time")
		}
		if got.Outcome != want || got.Explanation.Comparison.Outcome != want ||
			got.RunID == "" || got.Explanation.RunID != got.RunID || got.Baseline.RunID != run.RunID ||
			got.RequestUnits != 4 || got.LoadSeconds != 0.4 || got.Explanation.Evidence.Scheduled != 4 {
			t.Fatalf("want %s with baseline, cost and evidence, got %+v, explanation %+v", want, got, got.Explanation)
		}
		if want == "regressed" && (got.Explanation.Comparison.ErrorRisePoints == nil ||
			*got.Explanation.Comparison.ErrorRisePoints != 100 || got.Explanation.NextAction.Kind != "inspect_error_breakdown") {
			t.Fatalf("want an error regression, got %+v", got.Explanation)
		}
	}
	after := hits.Load()
	if after != before+8 {
		t.Fatalf("got %d candidate requests, want 8", after-before)
	}
	if got, err := check(gate); !strings.Contains(err, "shared load budget exhausted") || got.RunID != "" || hits.Load() != after {
		t.Fatalf("shared budget must refuse before sending traffic, got %+v, %s", got, err)
	}
}

func TestRegressionTrialsShareBudgetAndKeepMixedVerdicts(t *testing.T) {
	var hits, lastSuccess atomic.Int64
	url := target(t, func(w http.ResponseWriter, _ *http.Request) {
		n := hits.Add(1)
		time.Sleep(10 * time.Millisecond)
		if n > lastSuccess.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	})
	opts := Options{BaselineDir: t.TempDir(), Policy: Policy{
		MaxTotalRequests: 6, MaxTotalDuration: 600 * time.Millisecond,
	}}
	in := RegressionInput{
		Baseline: "release-1", Trials: 3, MaxRequestUnits: 6, MaxLoadDuration: "600ms",
		ThresholdPct: 1000, ErrorThresholdPoints: ptr(0.0),
		Workload: LoadTestInput{TargetInput: TargetInput{URL: url, Workers: 2}, Rate: 10, Duration: "200ms"},
	}
	capture := connect(t, opts)
	lastSuccess.Store(2)
	var rejected BaselineCaptureResult
	if err := call(t, capture, "capture_regression_baseline", in, &rejected); err != "" {
		t.Fatal(err)
	}
	if rejected.Outcome != "inconclusive" || rejected.Baseline != nil || len(rejected.Trials) != 3 || hits.Load() != 6 {
		t.Fatalf("want invalid batch with three reports, got %+v and %d hits", rejected, hits.Load())
	}
	var list BaselineList
	if err := call(t, capture, "list_baselines", struct{}{}, &list); err != "" || len(list.Baselines) != 0 {
		t.Fatalf("invalid capture saved a baseline: %+v, %s", list, err)
	}
	if err := capture.Close(); err != nil {
		t.Fatal(err)
	}

	lastSuccess.Store(math.MaxInt64)
	capture = connect(t, opts)
	var saved BaselineCaptureResult
	if err := call(t, capture, "capture_regression_baseline", in, &saved); err != "" {
		t.Fatal(err)
	}
	for _, trial := range saved.Trials {
		skipIfLimited(t, LoadTestResult{GeneratorLimited: trial.Evidence.TimerLagP99Ms != nil &&
			*trial.Evidence.TimerLagP99Ms > trial.Evidence.TimerLimitMs})
	}
	if saved.Outcome != "captured" || saved.Baseline == nil || saved.Baseline.TrialCount != 3 || len(saved.Trials) != 3 ||
		saved.RequestUnits != 6 || saved.LoadSeconds != 0.6 || hits.Load() != 12 {
		t.Fatalf("want three saved trials, got %+v and %d hits", saved, hits.Load())
	}
	if err := capture.Close(); err != nil {
		t.Fatal(err)
	}

	short := opts
	short.Policy.MaxTotalDuration = 599 * time.Millisecond
	var got RegressionResult
	if err := call(t, connect(t, short), "check_regression", in, &got); !strings.Contains(err, "shared load budget exhausted") || hits.Load() != 12 {
		t.Fatalf("a partial budget sent traffic or was accepted: %s, %d hits", err, hits.Load())
	}

	cs := connect(t, opts)
	var plan RegressionPlanResult
	if err := call(t, cs, "plan_regression", in, &plan); err != "" || !plan.Ready ||
		plan.Baseline == nil || plan.Baseline.TrialCount != 3 || plan.TrialCount != 3 ||
		plan.RequestUnits == nil || *plan.RequestUnits != 6 || plan.LoadSeconds == nil || *plan.LoadSeconds != 0.6 ||
		plan.Budget.RemainingRequestUnits != 6 || plan.Budget.RemainingLoadSeconds != 0.6 ||
		plan.Budget.ActiveRuns != 0 || hits.Load() != 12 {
		t.Fatalf("want readiness and the full batch cost with zero traffic, got %+v, %s", plan, err)
	}
	oneTrial := in
	oneTrial.Trials = 0
	if err := call(t, cs, "check_regression", oneTrial, &got); err != "" || got.Outcome != "inconclusive" ||
		!strings.Contains(got.Summary, "trial count") || hits.Load() != 12 {
		t.Fatalf("trial count mismatch sent traffic or was accepted: %+v, %s", got, err)
	}
	for _, caps := range []struct {
		requests int64
		duration string
	}{{5, "600ms"}, {6, "599ms"}} {
		tooSmall := in
		tooSmall.MaxRequestUnits, tooSmall.MaxLoadDuration = caps.requests, caps.duration
		if err := call(t, cs, "check_regression", tooSmall, &got); !strings.Contains(err, "above its limits") || hits.Load() != 12 {
			t.Fatalf("per-check cap was bypassed: %s, %d hits", err, hits.Load())
		}
	}

	lastSuccess.Store(14)
	got = RegressionResult{}
	if err := call(t, cs, "check_regression", in, &got); err != "" {
		t.Fatal(err)
	}
	if got.Outcome != "inconclusive" || len(got.Trials) != 3 || got.RequestUnits != 6 || got.LoadSeconds != 0.6 || hits.Load() != 18 {
		t.Fatalf("want a mixed batch with three candidate reports, got %+v and %d hits", got, hits.Load())
	}
	for i, want := range []string{"passed", "regressed", "regressed"} {
		trial := got.Trials[i]
		if trial.Evidence.TimerLagP99Ms != nil && *trial.Evidence.TimerLagP99Ms > trial.Evidence.TimerLimitMs {
			t.Skip("the generator could not keep time")
		}
		if trial.Outcome != want || len(trial.Comparisons) != 3 || trial.Evidence.Scheduled != 2 {
			t.Fatalf("trial %d should be %s with evidence against every baseline, got %+v", i+1, want, trial)
		}
		for j, c := range trial.Comparisons {
			if c.BaselineRunID != saved.Trials[j].RunID || c.Outcome != want {
				t.Fatalf("trial %d baseline comparison %d: %+v", i+1, j+1, c)
			}
		}
	}
	if err := call(t, cs, "check_regression", in, &got); !strings.Contains(err, "shared load budget exhausted") || hits.Load() != 18 {
		t.Fatalf("batch failed to charge its full budget: %s, %d hits", err, hits.Load())
	}
	plan = RegressionPlanResult{}
	if err := call(t, cs, "plan_regression", in, &plan); err != "" || plan.Ready ||
		plan.Budget.RemainingRequestUnits != 0 || !strings.Contains(strings.Join(plan.Reasons, " "), "-max-total-requests") || hits.Load() != 18 {
		t.Fatalf("want a blocked preview after spending the budget, got %+v, %s", plan, err)
	}
}

func TestRegressionPreflightReportsBlockersWithoutWritingAKey(t *testing.T) {
	var hits atomic.Int32
	url := target(t, func(http.ResponseWriter, *http.Request) { hits.Add(1) })
	ctx := context.Background()
	opts := Options{BaselineDir: t.TempDir()}
	in := RegressionInput{
		Baseline: "release-1", MaxRequestUnits: 2, MaxLoadDuration: "200ms",
		Workload: LoadTestInput{TargetInput: TargetInput{URL: url, Workers: 1}, Rate: 10, Duration: "200ms"},
	}
	s := newService(opts)
	if _, err := s.baselines.save(in.Baseline, "fixture-run", baselineSummary(10*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	plan, err := PlanRegression(ctx, opts, in)
	if err != nil || plan.Ready || !strings.Contains(plan.Summary, "key is missing") {
		t.Fatalf("want missing-key blocker, got %+v, %v", plan, err)
	}
	got, err := RunRegression(ctx, opts, in)
	if err != nil || got.Outcome != "inconclusive" || got.Summary != plan.Summary {
		t.Fatalf("want the live check to report the same blocker, got %+v, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(opts.BaselineDir, workloadKeyFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("checking an existing baseline must leave the missing key untouched: %v", err)
	}

	for _, tc := range []struct {
		name   string
		change func(*RegressionInput)
		reason string
	}{
		{"unknown baseline", func(in *RegressionInput) { in.Baseline = "missing" }, "no saved baseline"},
		{"too many trials", func(in *RegressionInput) {
			in.Trials, in.MaxRequestUnits, in.MaxLoadDuration = 2, 4, "400ms"
		}, "baseline trial count is 1"},
		{"policy refusal", func(in *RegressionInput) { in.Workload.URL = "http://192.0.2.1/" }, "not allowed"},
		{"invalid URL", func(in *RegressionInput) {
			in.Workload.URL = strings.Replace(url, "http://", "ftp://", 1) + "?token=fixture-secret"
		}, "url must be http(s)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := in
			tc.change(&input)
			got, err := PlanRegression(ctx, opts, input)
			if err != nil || got.Ready || !strings.Contains(strings.Join(got.Reasons, " "), tc.reason) {
				t.Fatalf("want %q, got %+v, %v", tc.reason, got, err)
			}
			if strings.Contains(strings.Join(got.Reasons, " "), "fixture-secret") {
				t.Fatal("preflight exposed the target's query")
			}
		})
	}
	if hits.Load() != 0 {
		t.Fatalf("preflight sent %d requests", hits.Load())
	}
}

func TestRegressionTrialAgreementNeedsEveryComparison(t *testing.T) {
	baselines := []regressionRun{
		{RunID: "fast", Summary: baselineSummary(10 * time.Millisecond)},
		{RunID: "slow", Summary: baselineSummary(20 * time.Millisecond)},
	}
	for _, test := range []struct {
		name     string
		latency  time.Duration
		expected string
	}{
		{"passed against both", 10 * time.Millisecond, "passed"},
		{"regressed against both", 30 * time.Millisecond, "regressed"},
		{"varies with baseline", 15 * time.Millisecond, "inconclusive"},
	} {
		t.Run(test.name, func(t *testing.T) {
			run := regressionRun{RunID: "run", Summary: baselineSummary(test.latency)}
			out := RegressionResult{TrialCount: 2}
			if err := out.compareTrials(baselines, []regressionRun{run, run}, CompareInput{}); err != nil {
				t.Fatal(err)
			}
			if out.Outcome != test.expected || len(out.Trials) != 2 {
				t.Fatalf("want %s, got %+v", test.expected, out)
			}
		})
	}
	out := RegressionResult{TrialCount: 2}
	if err := out.compareTrials(baselines, baselines[:1], CompareInput{}); err != nil {
		t.Fatal(err)
	}
	if out.Outcome != "inconclusive" || len(out.Trials) != 1 || out.Trials[0].Outcome != "passed" {
		t.Fatalf("an interrupted batch should preserve partial evidence and fail the gate: %+v", out)
	}
}
