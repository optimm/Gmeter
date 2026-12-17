package mcpserver

import (
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestMCPSuiteBaselineCaptureDoesNotPublishAfterUnusableWorkload(t *testing.T) {
	var mu sync.Mutex
	var requests []string
	url := target(t, func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		requests = append(requests, req.URL.Path)
		mu.Unlock()
		if req.URL.Path == "/checkout" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		// Give the successful workload a measurable corrected p99 on coarse clocks.
		time.Sleep(10 * time.Millisecond)
	})
	readRequests := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(requests)
	}
	baselineDir := filepath.Join(t.TempDir(), "baselines")
	client := connect(t, Options{
		BaselineDir: baselineDir, Policy: Policy{MaxTotalRequests: 3, MaxTotalDuration: 300 * time.Millisecond},
	})
	suite := RegressionSuiteInput{MaxRequestUnits: 3, MaxLoadDuration: "300ms"}
	for _, name := range []string{"search", "checkout", "profile"} {
		suite.Checks = append(suite.Checks, RegressionSuiteCheck{
			Name: name,
			Check: RegressionInput{
				Baseline: name + "-release-1", MaxRequestUnits: 1, MaxLoadDuration: "100ms",
				Workload: LoadTestInput{TargetInput: TargetInput{URL: url + "/" + name, Workers: 1}, Rate: 10, Duration: "100ms"},
			},
		})
	}
	invoke := func(tool string) SuiteBaselineResult {
		t.Helper()
		var out SuiteBaselineResult
		if err := call(t, client, tool, suite, &out); err != "" {
			t.Fatalf("%s: %s", tool, err)
		}
		return out
	}
	plan := invoke("plan_suite_baselines")
	if plan.Outcome != "ready" || plan.RequestUnits == nil || *plan.RequestUnits != 3 ||
		plan.LoadSeconds == nil || *plan.LoadSeconds != 0.3 || len(readRequests()) != 0 {
		t.Fatalf("want a ready preview with full scheduled cost and no requests, got %+v", plan)
	}
	if _, err := os.Stat(baselineDir); !os.IsNotExist(err) {
		t.Fatalf("preview should leave the baseline directory absent, stat returned %v", err)
	}

	out := invoke("capture_suite_baselines")
	for _, item := range out.Checks {
		if item.Result != nil && item.Result.Explanation != nil && item.Result.Explanation.Diagnosis == "generator_limited" {
			t.Skip("the generator could not keep time")
		}
	}
	if out.Outcome != "inconclusive" || len(out.Checks) != 3 || !slices.Equal(readRequests(), []string{"/search", "/checkout"}) {
		t.Fatalf("want sequential capture stopping at checkout, got %+v, requests %v", out, readRequests())
	}
	search, checkout, profile := out.Checks[0], out.Checks[1], out.Checks[2]
	if search.Outcome != "not_saved" || search.Result == nil || search.Result.Baseline != nil ||
		checkout.Outcome != "inconclusive" || checkout.Result == nil || checkout.Result.Explanation == nil ||
		checkout.Result.Explanation.Evidence == nil || checkout.Result.Explanation.Evidence.BadStatus != 1 ||
		profile.Outcome != "not_run" || profile.Result != nil {
		t.Fatalf("want per-workload outcomes and evidence for the workloads that ran, got %+v", out)
	}
	var saved BaselineList
	if err := call(t, client, "list_baselines", struct{}{}, &saved); err != "" || len(saved.Baselines) != 0 {
		t.Fatalf("failed capture published baselines: %+v, %s", saved, err)
	}
	exhausted := invoke("plan_suite_baselines")
	if exhausted.Outcome != "blocked" || exhausted.Budget.RemainingRequestUnits != 0 || exhausted.Budget.RemainingLoadSeconds != 0 ||
		!strings.Contains(strings.Join(exhausted.Reasons, " "), "-max-total-requests") || len(readRequests()) != 2 {
		t.Fatalf("want the full suite charged up front and no further traffic, got %+v", exhausted)
	}
}
