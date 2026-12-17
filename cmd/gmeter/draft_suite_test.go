package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/optimm/Gmeter/internal/mcpserver"
)

func TestDraftSuiteCommandExportsRegressionConfig(t *testing.T) {
	dir := t.TempDir()
	spec := filepath.Join(dir, "openapi.json")
	settings := filepath.Join(dir, "draft.json")
	suitePath := filepath.Join(dir, "suite.json")
	write := func(path, value string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(spec, `{"openapi":"3.0.3","paths":{"/health":{"get":{"operationId":"health"}}}}`)
	write(settings, `{"base_url":"http://127.0.0.1:1","operations":[{"operation_id":"health","environment":"staging"}]}`)
	args := []string{"draft-suite", "-openapi", spec, "-config", settings, "-suite-only"}
	var stdout, stderr bytes.Buffer
	if code := run(t.Context(), args, &stdout, &stderr); code != 0 {
		t.Fatalf("draft exit %d: %s", code, &stderr)
	}
	write(suitePath, stdout.String())
	stdout.Reset()
	if code := run(t.Context(), []string{"regression", "-suite", "-preflight", "-config", suitePath, "-baseline-dir", dir}, &stdout, &stderr); code != 3 {
		t.Fatalf("want a preflight blocked by missing baseline, got %d: %s %s", code, &stdout, &stderr)
	}
	var plan mcpserver.RegressionSuiteResult
	if err := json.Unmarshal(stdout.Bytes(), &plan); err != nil || plan.Outcome != "blocked" || len(plan.Checks) != 1 ||
		plan.Checks[0].Name != "health" || len(plan.Checks[0].Reasons) == 0 {
		t.Fatalf("preflight could not read the generated suite: %s (%v)", &stdout, err)
	}

	write(settings, `{"base_url":"http://127.0.0.1:1","operations":[{"operation_id":"health"}]}`)
	stdout.Reset()
	stderr.Reset()
	var msg mcpserver.OpenAPISuiteDraft
	if code := run(t.Context(), args, &stdout, &stderr); code != 3 || stdout.Len() > 0 ||
		json.Unmarshal(stderr.Bytes(), &msg) != nil || msg.Outcome != "needs_input" || msg.RequestUnits != 10 {
		t.Fatalf("want missing baseline diagnostics without a suite: exit %d, stdout %s, stderr %s", code, &stdout, &stderr)
	}
}
