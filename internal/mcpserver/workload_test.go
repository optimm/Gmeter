package mcpserver

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWorkloadFingerprintSurvivesRestartWithoutStoringRequestSecrets(t *testing.T) {
	dir := t.TempDir()
	url := target(t, func(http.ResponseWriter, *http.Request) {})
	args := map[string]any{
		"url": url + "/secret-path?key=secret-query", "method": "POST",
		"headers": map[string]string{"Authorization": "Bearer secret-header"},
		"body":    "secret-body", "workers": 1, "rate": 15, "duration": "150ms",
	}
	first := connect(t, Options{BaselineDir: dir})
	var run LoadTestResult
	if err := call(t, first, "load_test", args, &run); err != "" {
		t.Fatal(err)
	}
	var baseline BaselineInfo
	if err := call(t, first, "save_baseline", map[string]any{"name": "main", "run_id": run.RunID}, &baseline); err != "" {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, baselineTransactionsDir, baselineTransactionFilename(1)))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "secret-") || !strings.Contains(string(raw), `"workload_fingerprint": "v1:`) {
		t.Fatal("saved report omitted the fingerprint or included raw request details")
	}

	restarted := connect(t, Options{BaselineDir: dir})
	var plan PlanResult
	if err := call(t, restarted, "plan_test", args, &plan); err != "" {
		t.Fatal(err)
	}
	if err := call(t, restarted, "run_plan", map[string]any{"plan_id": plan.PlanID}, &run); err != "" {
		t.Fatal(err)
	}
	var comparison Comparison
	compare := func() {
		t.Helper()
		comparison = Comparison{}
		if err := call(t, restarted, "compare_runs", map[string]any{
			"baseline": "main", "candidate": run.RunID, "error_threshold_points": 0,
		}, &comparison); err != "" {
			t.Fatal(err)
		}
	}
	compare()
	if reason := strings.Join(comparison.Reasons, ";"); strings.Contains(reason, "fingerprint") ||
		comparison.ErrorThresholdPoints == nil || comparison.ErrorsRegressed == nil || *comparison.ErrorsRegressed {
		t.Fatalf("same workload: %+v", comparison)
	}
	args["headers"] = map[string]string{"Authorization": "Bearer other"}
	if err := call(t, restarted, "load_test", args, &run); err != "" {
		t.Fatal(err)
	}
	compare()
	if comparison.Outcome != "inconclusive" || !strings.Contains(strings.Join(comparison.Reasons, ";"), "fingerprints differ") {
		t.Fatalf("changed header: %+v", comparison)
	}
}
