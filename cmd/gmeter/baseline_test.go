package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/optimm/Gmeter/internal/mcpserver"
)

func TestSuiteReferenceCLI(t *testing.T) {
	var hits atomic.Int64
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer target.Close()
	dir := t.TempDir()
	baselineDir := filepath.Join(dir, "baselines")
	config := filepath.Join(dir, "suite.json")
	const name, baseline = "search", "search-release-1"
	suite := mcpserver.RegressionSuiteInput{
		MaxRequestUnits: 1, MaxLoadDuration: "100ms",
		Checks: []mcpserver.RegressionSuiteCheck{{Name: name, Check: mcpserver.RegressionInput{
			Baseline: baseline, MaxRequestUnits: 1, MaxLoadDuration: "100ms",
			Workload: mcpserver.LoadTestInput{
				TargetInput: mcpserver.TargetInput{URL: target.URL, Workers: 1}, Rate: 10, Duration: "100ms",
			},
		}}},
	}
	writeConfig := func() {
		t.Helper()
		raw, err := json.Marshal(suite)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(config, raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeConfig()
	invoke := func(args []string, out any) int {
		t.Helper()
		var stdout, stderr bytes.Buffer
		code := run(context.Background(), args, &stdout, &stderr)
		if err := json.Unmarshal(stdout.Bytes(), out); err != nil {
			t.Fatalf("%v: exit %d, stdout %q, stderr %q: %v", args, code, &stdout, &stderr, err)
		}
		return code
	}
	var capture mcpserver.SuiteBaselineResult
	code := invoke([]string{"regression", "-suite", "-capture-baseline", "-config", config, "-baseline-dir", baselineDir}, &capture)
	if code == 3 && len(capture.Checks) == 1 {
		result := capture.Checks[0].Result
		if result != nil && result.Explanation != nil && result.Explanation.Diagnosis == "generator_limited" {
			t.Skip("the generator could not keep time")
		}
	}
	if code != 0 || capture.Outcome != "captured" || hits.Load() != 1 {
		t.Fatalf("want one captured baseline, got exit %d and %+v with %d requests", code, capture, hits.Load())
	}

	assertRefused := func(args []string, reason string) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		if code := run(context.Background(), args, &stdout, &stderr); code != 2 || stdout.Len() != 0 ||
			!strings.Contains(stderr.String(), reason) || hits.Load() != 1 {
			t.Fatalf("%v: want refusal %q without traffic, got exit %d, stdout %q, stderr %q and %d total requests", args, reason, code, &stdout, &stderr, hits.Load())
		}
	}
	show := []string{"baseline", "show", "-environment", "staging", "-baseline-dir", baselineDir}
	suiteShow := slices.Concat(show, []string{"-suite"})
	assertRefused(suiteShow, "no suite baseline promoted")
	commit := strings.Repeat("a", 40)
	promote := []string{"baseline", "promote", "-environment", "staging", "-commit", commit, "-baseline-dir", baselineDir}
	suitePromote := slices.Concat(promote, []string{"-suite", "-config", config})
	assertRefused(append(suitePromote, "-baseline", baseline), "-baseline cannot be used with -suite")
	assertRefused(append(promote, "-baseline", baseline, "-config", config), "-config requires -suite")
	assertRefused(append(suiteShow, "-config", config), "flag provided but not defined")
	assertRefused(append(suitePromote, "-max-total-duration", "50ms"), "-max-total-duration")
	for _, test := range []struct{ body, reason string }{
		{`{"unknown": true}`, `unknown field "unknown"`},
		{`{} {}`, "expected exactly one JSON value"},
	} {
		if err := os.WriteFile(config, []byte(test.body), 0600); err != nil {
			t.Fatal(err)
		}
		assertRefused(suitePromote, test.reason)
	}
	writeConfig()

	var promoted, shown mcpserver.SuiteReference
	code = invoke(append(suitePromote, "-scenario-dir", dir, "-max-total-requests", "1"), &promoted)
	if code != 0 || promoted.Environment != "staging" || promoted.Commit != commit || promoted.PromotedAt.IsZero() ||
		!slices.Equal(promoted.Checks, []mcpserver.SuiteReferenceCheck{{Name: name, Baseline: baseline}}) || hits.Load() != 1 {
		t.Fatalf("want suite promoted without test traffic, got exit %d, %+v and %d total requests", code, promoted, hits.Load())
	}
	assertRefused(show, "no baseline promoted")
	var single mcpserver.BaselineReference
	if code := invoke(append(promote, "-baseline", baseline), &single); code != 0 || single.Baseline != baseline {
		t.Fatalf("single-baseline promotion returned exit %d and %+v", code, single)
	}
	if code := invoke(suiteShow, &shown); code != 0 || !reflect.DeepEqual(shown, promoted) || hits.Load() != 1 {
		t.Fatalf("want independently stored suite reference without traffic, got exit %d, %+v and %d total requests", code, shown, hits.Load())
	}

	suite.Environment, suite.ExpectedCommit, suite.Checks[0].Check.Baseline = "staging", shown.Commit, ""
	writeConfig()
	var preview mcpserver.RegressionSuiteResult
	code = invoke([]string{"regression", "-suite", "-preflight", "-config", config, "-baseline-dir", baselineDir}, &preview)
	if code != 0 || preview.Outcome != "ready" || !reflect.DeepEqual(preview.Reference, &shown) || hits.Load() != 1 {
		t.Fatalf("want ready suite with promoted baselines without traffic, got exit %d, %+v and %d total requests", code, preview, hits.Load())
	}
}
