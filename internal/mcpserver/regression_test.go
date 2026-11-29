package mcpserver

import (
	"net/http"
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
