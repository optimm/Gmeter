package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/optimm/Gmeter/internal/mcpserver"
)

func TestRegressionCommandUsesAnMCPBaseline(t *testing.T) {
	var hits atomic.Int64
	var failing atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		time.Sleep(10 * time.Millisecond)
		if failing.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer target.Close()

	dir := t.TempDir()
	baselineDir := filepath.Join(dir, "baselines")
	configPath := filepath.Join(dir, "regression.json")
	resultPath := filepath.Join(dir, "result.json")
	cs, _, _ := mcpClient(t, "-baseline-dir", baselineDir)
	ctx := context.Background()
	workload := mcpserver.LoadTestInput{
		TargetInput: mcpserver.TargetInput{URL: target.URL, Workers: 2}, Rate: 10, Duration: "400ms",
	}
	call := func(name string, args any) *mcp.CallToolResult {
		t.Helper()
		out, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil || out.IsError {
			t.Fatalf("%s: %+v, %v", name, out, err)
		}
		return out
	}
	baseline := call("load_test", workload)
	raw, err := json.Marshal(baseline.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var captured mcpserver.LoadTestResult
	if err := json.Unmarshal(raw, &captured); err != nil {
		t.Fatal(err)
	}
	if captured.GeneratorLimited {
		t.Skip("the generator could not keep time")
	}
	call("save_baseline", mcpserver.SaveBaselineInput{Name: "release-1", RunID: captured.RunID})

	noErrorIncrease := 0.0
	in := mcpserver.RegressionInput{
		Baseline: "release-1", Workload: workload, MaxRequestUnits: 4, MaxLoadDuration: "400ms",
		ThresholdPct: 1000, ErrorThresholdPoints: &noErrorIncrease,
	}
	writeConfig := func(in mcpserver.RegressionInput) {
		t.Helper()
		data, err := json.Marshal(in)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(configPath, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	args := []string{"regression", "-config", configPath, "-baseline-dir", baselineDir}
	for _, tc := range []struct {
		outcome string
		code    int
	}{
		{"passed", 0}, {"regressed", 1}, {"inconclusive", 3},
	} {
		failing.Store(tc.outcome == "regressed")
		spec := in
		flags := args
		if tc.outcome == "inconclusive" {
			spec.Workload.URL += "/changed"
		}
		if tc.outcome == "regressed" {
			flags = append(flags, "-json", resultPath)
		}
		writeConfig(spec)
		before := hits.Load()
		var stdout, stderr bytes.Buffer
		code := run(ctx, flags, &stdout, &stderr)
		data := stdout.Bytes()
		if tc.outcome == "regressed" {
			if stdout.Len() != 0 {
				t.Fatalf("-json wrote to stdout: %s", &stdout)
			}
			data, err = os.ReadFile(resultPath)
			if err != nil {
				t.Fatalf("reading verdict: %v (exit %d, stderr %s)", err, code, &stderr)
			}
		}
		var got mcpserver.RegressionResult
		if err := json.Unmarshal(data, &got); err != nil {
			t.Fatalf("reading verdict: %v (exit %d, stderr %s)", err, code, &stderr)
		}
		if got.Explanation != nil && got.Explanation.Diagnosis == "generator_limited" {
			t.Skip("the generator could not keep time")
		}
		if code != tc.code || got.Outcome != tc.outcome || got.Baseline.RunID != captured.RunID {
			t.Fatalf("want %s and exit %d, got exit %d and %+v (stderr %s)", tc.outcome, tc.code, code, got, &stderr)
		}
		if tc.outcome == "inconclusive" {
			if got.RunID != "" || len(got.Reasons) == 0 || hits.Load() != before {
				t.Fatalf("expected a mismatch without traffic, got %+v", got)
			}
		} else if got.RunID == "" || got.Explanation == nil || got.Explanation.Evidence == nil ||
			got.Explanation.Evidence.Scheduled != 4 || hits.Load() != before+4 {
			t.Fatalf("expected four requests and evidence, got %+v", got)
		}
	}
	writeConfig(in)
	before := hits.Load()
	var stdout, stderr bytes.Buffer
	if code := run(ctx, append(args, "-max-rate", "5"), &stdout, &stderr); code != 2 ||
		stdout.Len() != 0 || !strings.Contains(stderr.String(), "-max-rate") || hits.Load() != before {
		t.Fatalf("policy refusal: exit %d, stdout %s, stderr %s", code, &stdout, &stderr)
	}
	stderr.Reset()
	if code := run(ctx, append(args, "-json", configPath), &stdout, &stderr); code != 2 ||
		stdout.Len() != 0 || !strings.Contains(stderr.String(), "-json must differ from -config") || hits.Load() != before {
		t.Fatalf("config overwrite refusal: exit %d, stdout %s, stderr %s", code, &stdout, &stderr)
	}
}

func TestRegressionCommandCapturesBaseline(t *testing.T) {
	var hits atomic.Int64
	var failing atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		time.Sleep(10 * time.Millisecond)
		if failing.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer target.Close()

	dir := t.TempDir()
	baselineDir := filepath.Join(dir, "baselines")
	configPath := filepath.Join(dir, "regression.json")
	in := mcpserver.RegressionInput{
		Baseline: "release-1", MaxRequestUnits: 4, MaxLoadDuration: "400ms", ThresholdPct: 1000,
		Workload: mcpserver.LoadTestInput{
			TargetInput: mcpserver.TargetInput{URL: target.URL, Workers: 2}, Rate: 10, Duration: "400ms",
		},
	}
	writeConfig := func(spec mcpserver.RegressionInput) {
		t.Helper()
		data, err := json.Marshal(spec)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(configPath, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	args := []string{"regression", "-config", configPath, "-baseline-dir", baselineDir}
	captureArgs := append(args, "-capture-baseline")
	ctx := context.Background()
	checkRefusal := func(flags []string, want string) {
		t.Helper()
		before := hits.Load()
		var stdout, stderr bytes.Buffer
		code := run(ctx, flags, &stdout, &stderr)
		if code != 2 || stdout.Len() != 0 || !strings.Contains(stderr.String(), want) || hits.Load() != before {
			t.Fatalf("want refusal without traffic (%q), got exit %d, stdout %s, stderr %s", want, code, &stdout, &stderr)
		}
	}

	tooLarge := in
	tooLarge.MaxRequestUnits = 3
	writeConfig(tooLarge)
	checkRefusal(captureArgs, "above its limits")
	tooLarge = in
	tooLarge.MaxLoadDuration = "399ms"
	writeConfig(tooLarge)
	checkRefusal(captureArgs, "above its limits")
	writeConfig(in)
	checkRefusal(append(captureArgs, "-max-rate", "5"), "-max-rate")

	failing.Store(true)
	var stdout, stderr bytes.Buffer
	code := run(ctx, captureArgs, &stdout, &stderr)
	var rejected mcpserver.BaselineCaptureResult
	if err := json.Unmarshal(stdout.Bytes(), &rejected); err != nil {
		t.Fatalf("reading rejected capture: %v (exit %d, stderr %s)", err, code, &stderr)
	}
	if code != 3 || rejected.Outcome != "inconclusive" || rejected.Baseline != nil ||
		rejected.Explanation.Evidence == nil || rejected.Explanation.Evidence.BadStatus != 4 ||
		len(rejected.Reasons) == 0 || hits.Load() != 4 {
		t.Fatalf("want inconclusive capture with four unsuccessful statuses, got exit %d and %+v", code, rejected)
	}
	checkRefusal(args, "no saved baseline")

	failing.Store(false)
	resultPath := filepath.Join(dir, "capture.json")
	stdout.Reset()
	stderr.Reset()
	code = run(ctx, append(captureArgs, "-json", resultPath), &stdout, &stderr)
	data, err := os.ReadFile(resultPath)
	if err != nil {
		t.Fatalf("reading capture result: %v (exit %d, stderr %s)", err, code, &stderr)
	}
	var captured mcpserver.BaselineCaptureResult
	if err := json.Unmarshal(data, &captured); err != nil {
		t.Fatal(err)
	}
	if captured.Explanation.Diagnosis == "generator_limited" {
		t.Skip("the generator could not keep time")
	}
	if code != 0 || stdout.Len() != 0 || captured.Outcome != "captured" || captured.Baseline == nil ||
		captured.Baseline.Name != in.Baseline || captured.Baseline.RunID != captured.RunID ||
		captured.RequestUnits != 4 || captured.LoadSeconds != 0.4 || hits.Load() != 8 {
		t.Fatalf("want a saved baseline from four requests, got exit %d and %+v (stderr %s)", code, captured, &stderr)
	}

	checkRefusal(captureArgs, "already exists")
	checkRefusal(append(args, "-json", filepath.Join(baselineDir, ".workload-key")), "outside -baseline-dir")

	stderr.Reset()
	code = run(ctx, args, &stdout, &stderr)
	var verdict mcpserver.RegressionResult
	if err := json.Unmarshal(stdout.Bytes(), &verdict); err != nil {
		t.Fatalf("reading verdict: %v (exit %d, stderr %s)", err, code, &stderr)
	}
	if verdict.Explanation != nil && verdict.Explanation.Diagnosis == "generator_limited" {
		t.Skip("the generator could not keep time")
	}
	if code != 0 || verdict.Outcome != "passed" || verdict.Baseline.RunID != captured.RunID || hits.Load() != 12 {
		t.Fatalf("want a passing check against the CLI baseline, got exit %d and %+v (stderr %s)", code, verdict, &stderr)
	}
}

func TestRegressionCommandChecksRepeatedBaseline(t *testing.T) {
	var hits atomic.Int64
	var failAfter atomic.Int64
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := hits.Add(1)
		time.Sleep(10 * time.Millisecond)
		if cutoff := failAfter.Load(); cutoff != 0 && n > cutoff {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer target.Close()

	dir := t.TempDir()
	configPath := filepath.Join(dir, "regression.json")
	config := []byte(`{"baseline":"release-1","trials":2,"max_request_units":4,"max_load_duration":"400ms",
		"threshold_pct":1000,"error_threshold_points":0,"workload":{"url":"` + target.URL + `","rate":10,"duration":"200ms","workers":2}}`)
	if err := os.WriteFile(configPath, config, 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{"regression", "-config", configPath, "-baseline-dir", filepath.Join(dir, "baselines")}
	invoke := func(flags []string, out any) (int, string) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		code := run(context.Background(), flags, &stdout, &stderr)
		if err := json.Unmarshal(stdout.Bytes(), out); err != nil {
			t.Fatalf("reading result: %v (exit %d, stderr %s)", err, code, &stderr)
		}
		return code, stderr.String()
	}
	checkGenerator := func(trials []mcpserver.RegressionTrialResult) {
		t.Helper()
		for _, trial := range trials {
			e := trial.Evidence
			if e == nil {
				t.Fatalf("trial %q is missing evidence", trial.RunID)
			}
			if e.TimerLagP99Ms != nil && *e.TimerLagP99Ms > e.TimerLimitMs {
				t.Skip("the generator could not keep time")
			}
		}
	}
	var capture mcpserver.BaselineCaptureResult
	code, stderr := invoke(append(args, "-capture-baseline"), &capture)
	checkGenerator(capture.Trials)
	if code != 0 || capture.Outcome != "captured" || capture.Baseline == nil ||
		capture.Baseline.TrialCount != 2 || len(capture.Trials) != 2 || hits.Load() != 4 {
		t.Fatalf("want two captured trials, got exit %d and %+v (stderr %s)", code, capture, stderr)
	}
	commit := strings.Repeat("a", 40)
	var ref mcpserver.BaselineReference
	code, stderr = invoke([]string{"baseline", "promote", "-baseline-dir", filepath.Join(dir, "baselines"),
		"-environment", "staging", "-baseline", "release-1", "-commit", commit}, &ref)
	if code != 0 || ref.Baseline != "release-1" || ref.Commit != commit {
		t.Fatalf("want the promoted baseline, got exit %d and %+v (stderr %s)", code, ref, stderr)
	}
	code, stderr = invoke([]string{"baseline", "show", "-baseline-dir", filepath.Join(dir, "baselines"),
		"-environment", "staging"}, &ref)
	if code != 0 || ref.Environment != "staging" || ref.Commit != commit {
		t.Fatalf("want the saved reference, got exit %d and %+v (stderr %s)", code, ref, stderr)
	}
	config = bytes.Replace(config, []byte(`"baseline":"release-1"`), []byte(`"environment":"staging"`), 1)
	if err := os.WriteFile(configPath, config, 0600); err != nil {
		t.Fatal(err)
	}
	var plan mcpserver.RegressionPlanResult
	code, stderr = invoke(append(args, "-preflight"), &plan)
	if code != 0 || !plan.Ready || plan.TrialCount != 2 || plan.RequestUnits == nil || *plan.RequestUnits != 4 ||
		plan.LoadSeconds == nil || *plan.LoadSeconds != 0.4 || hits.Load() != 4 || plan.Reference == nil || *plan.Reference != ref {
		t.Fatalf("want ready preview without traffic, got exit %d and %+v (stderr %s)", code, plan, stderr)
	}
	plan = mcpserver.RegressionPlanResult{}
	code, stderr = invoke(append(args, "-preflight", "-max-total-requests", "3"), &plan)
	if code != 3 || plan.Ready || plan.RequestUnits == nil || *plan.RequestUnits != 4 ||
		plan.Budget.RemainingRequestUnits != 3 || hits.Load() != 4 {
		t.Fatalf("want blocked preview without traffic, got exit %d and %+v (stderr %s)", code, plan, stderr)
	}
	failAfter.Store(6)
	var got mcpserver.RegressionResult
	code, stderr = invoke(args, &got)
	checkGenerator(got.Trials)
	if code != 3 || got.Outcome != "inconclusive" || len(got.Trials) != 2 || hits.Load() != 8 ||
		got.Trials[0].Outcome != "passed" || got.Trials[1].Outcome != "regressed" || got.Reference == nil || *got.Reference != ref {
		t.Fatalf("want inconclusive with two distinct trial verdicts, got exit %d and %+v (stderr %s)", code, got, stderr)
	}
}
