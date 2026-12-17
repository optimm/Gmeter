package mcpserver

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRegressionSuitePreflightsAndSharesBudgetAcrossWorkloads(t *testing.T) {
	var mu sync.Mutex
	var requests []string
	url := target(t, func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		requests = append(requests, req.URL.Path)
		mu.Unlock()
		time.Sleep(10 * time.Millisecond)
		if req.URL.Path == "/checkout" {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	})
	readRequests := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(requests)
	}
	opts := Options{BaselineDir: t.TempDir(), Policy: Policy{MaxTotalRequests: 4, MaxTotalDuration: 400 * time.Millisecond}}
	s := newService(opts)
	suite := RegressionSuiteInput{MaxRequestUnits: 4, MaxLoadDuration: "400ms"}
	for _, name := range []string{"search", "checkout"} {
		workload := LoadTestInput{TargetInput: TargetInput{URL: url + "/" + name, Workers: 1}, Rate: 10, Duration: "200ms"}
		load, err := s.prepareLoad(context.Background(), workload)
		if err != nil {
			t.Fatal(err)
		}
		sum := baselineSummary(10 * time.Millisecond)
		sum.Run.WorkloadFingerprint = load.fingerprint
		sum.Run.URL, sum.Run.Method, sum.Run.Workers = url, "GET", 1
		sum.Run.DurationSeconds, sum.Run.TimeoutSeconds = 0.2, 10
		sum.Run.Profile, sum.Run.Arrivals, sum.TargetRPS = "200ms@10", "even", 10
		if _, err := s.baselines.save(name, "fixture-"+name, sum); err != nil {
			t.Fatal(err)
		}
		suite.Checks = append(suite.Checks, RegressionSuiteCheck{
			Name: name, Check: RegressionInput{Workload: workload, Baseline: name, MaxRequestUnits: 2, MaxLoadDuration: "200ms",
				ThresholdPct: 1000, ErrorThresholdPoints: ptr(0.0)},
		})
	}
	client := connect(t, opts)
	invoke := func(tool string, in RegressionSuiteInput) RegressionSuiteResult {
		t.Helper()
		var out RegressionSuiteResult
		if err := call(t, client, tool, in, &out); err != "" {
			t.Fatal(err)
		}
		return out
	}
	plan := invoke("plan_regression_suite", suite)
	if plan.Outcome != "ready" || plan.RequestUnits == nil || *plan.RequestUnits != 4 ||
		plan.LoadSeconds == nil || *plan.LoadSeconds != 0.4 || len(readRequests()) != 0 {
		t.Fatalf("want exact suite cost with no traffic, got %+v", plan)
	}

	incorrect := suite
	incorrect.Checks = slices.Clone(suite.Checks)
	incorrect.Checks[1].Check.Workload.URL += "?changed"
	blocked := invoke("check_regression_suite", incorrect)
	if blocked.Outcome != "inconclusive" || len(blocked.Checks) != 2 || blocked.Checks[1].Outcome != "blocked" ||
		len(blocked.Checks[1].Reasons) == 0 || len(readRequests()) != 0 {
		t.Fatalf("second workload mismatch should block all traffic: %+v", blocked)
	}

	tooSmall := suite
	tooSmall.MaxRequestUnits = 3
	blocked = invoke("check_regression_suite", tooSmall)
	if blocked.Outcome != "inconclusive" || !strings.Contains(strings.Join(blocked.Reasons, " "), "suite limits") ||
		len(readRequests()) != 0 {
		t.Fatalf("the whole suite must fit the config cap before starting: %+v", blocked)
	}

	out := invoke("check_regression_suite", suite)
	for _, item := range out.Checks {
		if item.Result != nil && item.Result.Explanation != nil && item.Result.Explanation.Diagnosis == "generator_limited" {
			t.Skip("the generator could not keep time")
		}
	}
	if out.Outcome != "regressed" || len(out.Checks) != 2 || out.Checks[0].Outcome != "passed" || out.Checks[1].Outcome != "regressed" ||
		!slices.Equal(readRequests(), []string{"/search", "/search", "/checkout", "/checkout"}) {
		t.Fatalf("want a sequential suite with one regression, got %+v, requests %v", out, readRequests())
	}
	exhausted := invoke("plan_regression_suite", suite)
	if exhausted.Outcome != "blocked" || exhausted.Budget.RemainingRequestUnits != 0 || exhausted.Budget.RemainingLoadSeconds != 0 ||
		len(readRequests()) != 4 {
		t.Fatalf("suite did not charge the full shared budget: %+v", exhausted)
	}

	smaller := opts
	smaller.Policy.MaxTotalRequests = 3
	smallClient := connect(t, smaller)
	blocked = RegressionSuiteResult{}
	if err := call(t, smallClient, "check_regression_suite", suite, &blocked); err != "" ||
		blocked.Outcome != "inconclusive" || !strings.Contains(strings.Join(blocked.Reasons, " "), "-max-total-requests") ||
		len(readRequests()) != 4 {
		t.Fatalf("a shared budget that fits one workload must still reject the suite: %+v, %s", blocked, err)
	}
}
