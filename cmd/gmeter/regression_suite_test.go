package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/optimm/Gmeter/internal/mcpserver"
)

func TestRegressionCommandCapturesSuiteBaselines(t *testing.T) {
	var hits atomic.Int64
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer target.Close()

	dir := t.TempDir()
	baselineDir := filepath.Join(dir, "baselines")
	configPath := filepath.Join(dir, "suite.json")
	resultPath := filepath.Join(dir, "capture.json")
	suite := mcpserver.RegressionSuiteInput{MaxRequestUnits: 2, MaxLoadDuration: "200ms"}
	for _, name := range []string{"search", "checkout"} {
		suite.Checks = append(suite.Checks, mcpserver.RegressionSuiteCheck{
			Name: name,
			Check: mcpserver.RegressionInput{
				Baseline: name + "-release-1", MaxRequestUnits: 1, MaxLoadDuration: "100ms",
				Workload: mcpserver.LoadTestInput{
					TargetInput: mcpserver.TargetInput{URL: target.URL + "/" + name, Workers: 1}, Rate: 10, Duration: "100ms",
				},
			},
		})
	}
	data, err := json.Marshal(suite)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, data, 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{"regression", "-config", configPath, "-baseline-dir", baselineDir}
	suiteArgs := slices.Concat(args, []string{"-suite"})
	captureArgs := slices.Concat(suiteArgs, []string{"-capture-baseline"})
	previewArgs := slices.Concat(captureArgs, []string{"-preflight"})
	invoke := func(flags []string, out any, path string) int {
		t.Helper()
		var stdout, stderr bytes.Buffer
		code := run(context.Background(), flags, &stdout, &stderr)
		data := stdout.Bytes()
		if path != "" {
			if stdout.Len() != 0 {
				t.Fatalf("-json wrote to stdout: %s", &stdout)
			}
			var err error
			data, err = os.ReadFile(path)
			if err != nil {
				t.Fatalf("reading result: %v (exit %d, stderr %s)", err, code, &stderr)
			}
		}
		if err := json.Unmarshal(data, out); err != nil {
			t.Fatalf("decoding result: %v (exit %d, stderr %s)", err, code, &stderr)
		}
		return code
	}

	var preview mcpserver.SuiteBaselineResult
	if code := invoke(previewArgs, &preview, ""); code != 0 || preview.Outcome != "ready" ||
		preview.RequestUnits == nil || *preview.RequestUnits != 2 || preview.LoadSeconds == nil || *preview.LoadSeconds != 0.2 || hits.Load() != 0 {
		t.Fatalf("want a traffic-free capture preview, got exit %d and %+v", code, preview)
	}
	var blocked mcpserver.SuiteBaselineResult
	if code := invoke(append(previewArgs, "-max-total-requests", "1"), &blocked, ""); code != 3 ||
		blocked.Outcome != "blocked" || len(blocked.Reasons) == 0 || hits.Load() != 0 {
		t.Fatalf("want a blocked preview without traffic, got exit %d and %+v", code, blocked)
	}
	assertRefused := func(flags []string, message string) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		if code := run(context.Background(), flags, &stdout, &stderr); code != 2 || stdout.Len() != 0 ||
			!strings.Contains(stderr.String(), message) || hits.Load() != 0 {
			t.Fatalf("want refusal without traffic (%q), got exit %d, stdout %s, stderr %s", message, code, &stdout, &stderr)
		}
	}
	assertRefused(append(args, "-capture-baseline", "-preflight"), "use either -capture-baseline or -preflight")
	privateResults := filepath.Join(baselineDir, "subdir", "nested")
	if err := os.MkdirAll(privateResults, 0700); err != nil {
		t.Fatal(err)
	}
	assertRefused(append(captureArgs, "-json", filepath.Join(privateResults, "out.json")), "-json must be outside -baseline-dir")
	alias := filepath.Join(dir, "aliased-results")
	if err := os.Symlink(privateResults, alias); err == nil {
		assertRefused(append(captureArgs, "-json", filepath.Join(alias, "out.json")), "-json must be outside -baseline-dir")
	} else if runtime.GOOS != "windows" {
		t.Fatal(err)
	} else {
		t.Logf("directory symlinks unavailable: %v", err)
	}

	var captured mcpserver.SuiteBaselineResult
	code := invoke(append(captureArgs, "-json", resultPath), &captured, resultPath)
	for _, check := range captured.Checks {
		if check.Result != nil && check.Result.Explanation != nil && check.Result.Explanation.Diagnosis == "generator_limited" {
			t.Skip("the generator could not keep time")
		}
	}
	if code != 0 || captured.Outcome != "captured" || len(captured.Checks) != 2 || hits.Load() != 2 {
		t.Fatalf("want both baselines captured, got exit %d and %+v", code, captured)
	}
	for i, item := range captured.Checks {
		if item.Outcome != "captured" || item.Result == nil || item.Result.Baseline == nil || item.Result.Baseline.Name != suite.Checks[i].Check.Baseline {
			t.Fatalf("want a published baseline for %q, got %+v", suite.Checks[i].Name, item)
		}
	}
	var check mcpserver.RegressionSuiteResult
	if code := invoke(append(suiteArgs, "-preflight"), &check, ""); code != 0 || check.Outcome != "ready" || hits.Load() != 2 {
		t.Fatalf("want both captured baselines available for suite checks, got exit %d and %+v", code, check)
	}
	var duplicate mcpserver.SuiteBaselineResult
	if code := invoke(captureArgs, &duplicate, ""); code != 3 || duplicate.Outcome != "inconclusive" || hits.Load() != 2 {
		t.Fatalf("want capture with existing baselines blocked before traffic, got exit %d and %+v", code, duplicate)
	}
}
