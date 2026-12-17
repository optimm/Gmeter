package mcpserver

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func baselineCaptureSuite(url string, names ...string) RegressionSuiteInput {
	suite := RegressionSuiteInput{MaxRequestUnits: int64(len(names)), MaxLoadDuration: (time.Duration(len(names)) * 200 * time.Millisecond).String()}
	for _, name := range names {
		suite.Checks = append(suite.Checks, RegressionSuiteCheck{
			Name: name,
			Check: RegressionInput{
				Workload: LoadTestInput{
					TargetInput: TargetInput{URL: url + "/" + name, Workers: 1}, Rate: 5, Duration: "200ms",
				},
				Baseline: name + "-good", MaxRequestUnits: 1, MaxLoadDuration: "200ms",
			},
		})
	}
	return suite
}

func TestSuiteBaselineCapturePublishesUsableNamedBaselines(t *testing.T) {
	var mu sync.Mutex
	var paths []string
	url := target(t, func(_ http.ResponseWriter, req *http.Request) {
		mu.Lock()
		paths = append(paths, req.URL.Path)
		mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	})
	requests := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(paths)
	}
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "baselines")
	opts := Options{BaselineDir: dir, Policy: Policy{MaxTotalRequests: 3, MaxTotalDuration: 600 * time.Millisecond}}
	s := newService(opts)
	suite := baselineCaptureSuite(url, "search", "product")
	suite.Checks[0].Check.Trials = 2
	suite.Checks[0].Check.MaxRequestUnits = 2
	suite.Checks[0].Check.MaxLoadDuration = "400ms"
	suite.MaxRequestUnits = 3
	suite.MaxLoadDuration = "600ms"

	_, plan, err := s.planSuiteBaselines(ctx, nil, suite)
	if err != nil || plan.Outcome != "ready" || plan.RequestUnits == nil || *plan.RequestUnits != 3 ||
		plan.LoadSeconds == nil || *plan.LoadSeconds != 0.6 || plan.Budget.RemainingRequestUnits != 3 {
		t.Fatalf("want a ready suite with the combined cost, got %+v, %v", plan, err)
	}
	if plan.Checks[0].TrialCount != 2 || plan.Checks[0].RequestUnits == nil || *plan.Checks[0].RequestUnits != 2 {
		t.Fatalf("want the repeated workload's cost, got %+v", plan.Checks[0])
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) || len(requests()) != 0 {
		t.Fatalf("preview should leave storage and the target untouched: %v, requests %v", err, requests())
	}

	_, out, err := s.captureSuiteBaselines(ctx, nil, suite)
	if err != nil || out.Outcome != "captured" || !slices.Equal(requests(), []string{"/search", "/search", "/product"}) {
		t.Fatalf("want successful capture in suite order, got %+v, %v, requests %v", out, err, requests())
	}
	for i, item := range out.Checks {
		if item.Outcome != "captured" || item.Result == nil || item.Result.Baseline == nil ||
			item.Result.Baseline.Name != suite.Checks[i].Check.Baseline {
			t.Fatalf("want a named baseline and evidence for workload %d, got %+v", i, item)
		}
	}
	if len(out.Checks[0].Result.Trials) != 2 || out.Checks[0].Result.Trials[0].RunID == "" || out.Checks[1].Result.RunID == "" {
		t.Fatalf("want run IDs for repeated and single-trial workloads, got %+v", out.Checks)
	}
	budget, _, _ := s.budget.preview(loadCost{})
	if budget.RemainingRequestUnits != 0 || budget.RemainingLoadSeconds != 0 || budget.ActiveRuns != 0 {
		t.Fatalf("want the suite charged once and its slot released, got %+v", budget)
	}
	gate, err := PlanRegressionSuite(ctx, opts, suite)
	if err != nil || gate.Outcome != "ready" || len(requests()) != 3 {
		t.Fatalf("a new service should be able to preflight the same suite for gating, got %+v, %v", gate, err)
	}
	plan, err = PlanSuiteBaselines(ctx, opts, suite)
	if err != nil || plan.Outcome != "blocked" || !strings.Contains(strings.Join(plan.Checks[0].Reasons, " "), "already exists") {
		t.Fatalf("a rerun should refuse an existing baseline, got %+v, %v", plan, err)
	}
}

func TestSuiteBaselineCaptureBlockersSendNoTraffic(t *testing.T) {
	url := target(t, func(http.ResponseWriter, *http.Request) { t.Error("blocked suite sent test traffic") })
	cases := []struct {
		name   string
		reason string
		change func(*RegressionSuiteInput, *Options)
	}{
		{"environment", "explicit baseline", func(in *RegressionSuiteInput, _ *Options) {
			in.Checks[1].Check.Environment = "staging"
		}},
		{"duplicate baseline", "unique within the suite", func(in *RegressionSuiteInput, _ *Options) {
			in.Checks[1].Check.Baseline = in.Checks[0].Check.Baseline
		}},
		{"invalid baseline", "baseline name must start", func(in *RegressionSuiteInput, _ *Options) {
			in.Checks[1].Check.Baseline = "../baseline"
		}},
		{"blocked target", "is not allowed", func(in *RegressionSuiteInput, _ *Options) {
			in.Checks[1].Check.Workload.URL = "http://192.0.2.5"
		}},
		{"workload cap", "above its limits", func(in *RegressionSuiteInput, _ *Options) {
			in.Checks[1].Check.Workload.Rate = 10
		}},
		{"suite cap", "suite limits", func(in *RegressionSuiteInput, _ *Options) {
			in.MaxRequestUnits = 1
		}},
		{"shared request cap", "-max-total-requests", func(_ *RegressionSuiteInput, opts *Options) {
			opts.Policy.MaxTotalRequests = 1
		}},
		{"shared duration cap", "-max-total-duration", func(_ *RegressionSuiteInput, opts *Options) {
			opts.Policy.MaxTotalDuration = 350 * time.Millisecond
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "baselines")
			opts := Options{BaselineDir: dir}
			suite := baselineCaptureSuite(url, "search", "product")
			tc.change(&suite, &opts)
			plan, err := PlanSuiteBaselines(t.Context(), opts, suite)
			reasons := slices.Clone(plan.Reasons)
			for _, check := range plan.Checks {
				reasons = append(reasons, check.Reasons...)
			}
			if err != nil || plan.Outcome != "blocked" || !strings.Contains(strings.Join(reasons, " "), tc.reason) {
				t.Fatalf("want a blocked plan with reason %q, got %+v, %v", tc.reason, plan, err)
			}
			out, err := CaptureSuiteBaselines(t.Context(), opts, suite)
			if err != nil || out.Outcome != "inconclusive" || out.Checks[0].Outcome == "ready" {
				t.Fatalf("want a blocked capture, got %+v, %v", out, err)
			}
			if _, err := os.Stat(dir); !os.IsNotExist(err) {
				t.Fatalf("blocked capture should not create baseline storage: %v", err)
			}
		})
	}
}

func TestSuiteBaselineCaptureRejectsAWorkloadKeyChangeDuringCapture(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, workloadKeyFile)
	if err := os.WriteFile(path, bytes.Repeat([]byte{1}, 32), 0600); err != nil {
		t.Fatal(err)
	}
	url := target(t, func(_ http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/product" {
			if err := os.WriteFile(path, bytes.Repeat([]byte{2}, 32), 0600); err != nil {
				t.Error(err)
			}
		}
		time.Sleep(10 * time.Millisecond)
	})
	opts := Options{BaselineDir: dir}
	suite := baselineCaptureSuite(url, "search", "product")
	out, err := CaptureSuiteBaselines(t.Context(), opts, suite)
	if err != nil || out.Outcome != "inconclusive" || !strings.Contains(strings.Join(out.Reasons, " "), "key changed") ||
		out.Checks[0].Outcome != "not_saved" || out.Checks[1].Outcome != "not_saved" {
		t.Fatalf("want a changed key to block publication, got %+v, %v", out, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != workloadKeyFile {
		t.Fatalf("a changed key should leave no published baselines, got %v, %v", entries, err)
	}
}

func TestSuiteBaselineCaptureRejectsAnUnusableWorkloadKey(t *testing.T) {
	url := target(t, func(http.ResponseWriter, *http.Request) { t.Error("invalid workload key should block test traffic") })
	dir := t.TempDir()
	const key = "invalid key"
	path := filepath.Join(dir, workloadKeyFile)
	if err := os.WriteFile(path, []byte(key), 0600); err != nil {
		t.Fatal(err)
	}
	opts := Options{BaselineDir: dir}
	suite := baselineCaptureSuite(url, "search")
	plan, err := PlanSuiteBaselines(t.Context(), opts, suite)
	if err != nil || plan.Outcome != "blocked" || !strings.Contains(strings.Join(plan.Reasons, " "), workloadKeyFile) {
		t.Fatalf("want preview to flag the invalid key, got %+v, %v", plan, err)
	}
	out, err := CaptureSuiteBaselines(t.Context(), opts, suite)
	if err != nil || out.Outcome != "inconclusive" || out.Checks[0].Outcome != "not_run" {
		t.Fatalf("want the invalid key to block capture, got %+v, %v", out, err)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != key {
		t.Fatalf("blocked capture should leave the workload key intact: %v, %q", err, data)
	}
}

func TestSuiteBaselineCaptureDiscardsEarlierEvidenceWhenCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	url := target(t, func(_ http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/product":
			cancel()
		case "/checkout":
			t.Error("suite should stop before the remaining workload")
		}
		time.Sleep(10 * time.Millisecond)
	})
	s := newService(Options{BaselineDir: t.TempDir(), Policy: Policy{MaxTotalRequests: 3}})
	suite := baselineCaptureSuite(url, "search", "product", "checkout")
	_, out, err := s.captureSuiteBaselines(ctx, nil, suite)
	if err != nil || out.Outcome != "inconclusive" || out.Checks[0].Outcome != "not_saved" ||
		out.Checks[1].Outcome != "inconclusive" || out.Checks[2].Outcome != "not_run" {
		t.Fatalf("want usable, canceled and skipped evidence, got %+v, %v", out, err)
	}
	first, second := out.Checks[0].Result, out.Checks[1].Result
	if first == nil || first.RunID == "" || first.Baseline != nil || out.Checks[2].Result != nil ||
		second == nil || second.Explanation == nil || second.Explanation.State != runCanceled {
		t.Fatalf("want honest partial evidence without saved baseline references, got %+v", out.Checks)
	}
	for _, check := range suite.Checks {
		if _, found, err := s.baselines.get(check.Check.Baseline); found || err != nil {
			t.Fatalf("canceled suite published baseline %q: found=%v, err=%v", check.Check.Baseline, found, err)
		}
	}
	budget, _, _ := s.budget.preview(loadCost{})
	if budget.RemainingRequestUnits != 0 {
		t.Fatalf("capture should charge the admitted suite including its unrun workload: %+v", budget)
	}
}
