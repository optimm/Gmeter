package mcpserver

import (
	"context"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestSuiteReferenceMCP(t *testing.T) {
	ctx := context.Background()
	var hits atomic.Int64
	url := target(t, func(http.ResponseWriter, *http.Request) { hits.Add(1) })
	opts := Options{BaselineDir: t.TempDir(), Policy: Policy{MaxTotalRequests: 2, MaxTotalDuration: 200 * time.Millisecond}}
	client := connect(t, opts)
	tools, err := client.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	lookup := slices.IndexFunc(tools.Tools, func(tool *mcp.Tool) bool { return tool.Name == "get_suite_reference" })
	if lookup < 0 || tools.Tools[lookup].Annotations == nil || !tools.Tools[lookup].Annotations.ReadOnlyHint {
		t.Fatal("want a read-only get_suite_reference tool")
	}
	for _, tool := range tools.Tools {
		if strings.Contains(tool.Name, "promote") {
			t.Fatalf("promotion is operator-only, found MCP tool %s", tool.Name)
		}
	}
	input := BaselineReferenceInput{Environment: "staging"}
	var reference SuiteReference
	if msg := call(t, client, "get_suite_reference", input, &reference); !strings.Contains(msg, "no suite baseline promoted") {
		t.Fatalf("looking up an unpromoted environment returned %q", msg)
	}

	operator := newService(opts)
	suite := RegressionSuiteInput{MaxRequestUnits: 2, MaxLoadDuration: "200ms"}
	baselines := []string{"search-release-1", "checkout-release-1"}
	trials := make([][]regressionRun, len(baselines))
	for i, name := range []string{"search", "checkout"} {
		const rate = 10
		workload := LoadTestInput{TargetInput: TargetInput{URL: url + "/" + name, Workers: 1}, Rate: rate, Duration: "100ms"}
		load, err := operator.prepareLoad(ctx, workload)
		if err != nil {
			t.Fatal(err)
		}
		sum := baselineSummary(100 * time.Millisecond)
		sum.Run = runInfo(load.cfg, time.Now(), nil)
		sum.Run.WorkloadFingerprint, sum.TargetRPS = load.fingerprint, rate
		trials[i] = []regressionRun{{RunID: "fixture-" + name, Summary: sum}}
		suite.Checks = append(suite.Checks, RegressionSuiteCheck{Name: name, Check: RegressionInput{
			Baseline: baselines[i], MaxRequestUnits: 1, MaxLoadDuration: "100ms", Workload: workload,
		}})
	}
	if _, err := operator.baselines.saveSuite(ctx, baselines, trials); err != nil {
		t.Fatal(err)
	}
	promoted, err := PromoteSuiteBaseline(ctx, opts, input.Environment, strings.Repeat("a", 40), suite)
	if err != nil {
		t.Fatal(err)
	}
	if msg := call(t, client, "get_suite_reference", input, &reference); msg != "" ||
		!reflect.DeepEqual(reference, promoted) || hits.Load() != 0 {
		t.Fatalf("want promotion visible to the existing server without traffic, got %+v, %q with %d requests", reference, msg, hits.Load())
	}

	invoke := func(tool string) RegressionSuiteResult {
		t.Helper()
		var out RegressionSuiteResult
		if msg := call(t, client, tool, suite, &out); msg != "" {
			t.Fatal(msg)
		}
		return out
	}
	suite.Environment = input.Environment
	for i := range suite.Checks {
		suite.Checks[i].Check.Baseline = ""
	}
	slices.Reverse(suite.Checks)
	plan := invoke("plan_regression_suite")
	if plan.Outcome != "ready" || !reflect.DeepEqual(plan.Reference, &reference) || len(plan.Checks) != 2 ||
		plan.Checks[0].Name != "checkout" || plan.Checks[0].Baseline == nil || plan.Checks[0].Baseline.Name != baselines[1] ||
		plan.Checks[1].Name != "search" || plan.Checks[1].Baseline == nil || plan.Checks[1].Baseline.Name != baselines[0] || hits.Load() != 0 {
		t.Fatalf("want readiness and baselines matched by check name without traffic, got %+v with %d requests", plan, hits.Load())
	}
	suite.ExpectedCommit = strings.Repeat("b", 40)
	blocked := invoke("check_regression_suite")
	if blocked.Outcome != "inconclusive" || !strings.Contains(strings.Join(blocked.Reasons, " "), "commit") || hits.Load() != 0 {
		t.Fatalf("want a commit mismatch to block all traffic, got %+v with %d requests", blocked, hits.Load())
	}
	suite.ExpectedCommit = plan.Reference.Commit
	out := invoke("check_regression_suite")
	for _, check := range out.Checks {
		if check.Result != nil && check.Result.Explanation != nil && check.Result.Explanation.Diagnosis == "generator_limited" {
			t.Skip("the generator could not keep time")
		}
	}
	if out.Outcome != "passed" || !reflect.DeepEqual(out.Reference, &reference) || hits.Load() != 2 {
		t.Fatalf("want both promoted baselines used, got %+v with %d requests", out, hits.Load())
	}
}
