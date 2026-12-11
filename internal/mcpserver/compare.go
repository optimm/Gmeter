package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/optimm/Gmeter/internal/report"
)

// CompareInput is what the compare_runs tool takes.
type CompareInput struct {
	Baseline             string   `json:"baseline" jsonschema:"a run_id or saved baseline name to compare against, such as main"`
	Candidate            string   `json:"candidate" jsonschema:"a run_id or saved baseline name to judge, such as a release candidate"`
	ThresholdPct         float64  `json:"threshold_pct,omitempty" jsonschema:"how much higher the candidate's corrected p99 may be, in percent, before it counts as a regression; default 20"`
	ErrorThresholdPoints *float64 `json:"error_threshold_points,omitempty" jsonschema:"optional maximum error rate increase in percentage points; 0 forbids any increase; omit to report errors without a gate"`
}

// Row is one figure of both runs. The values are formatted for reading.
type Row struct {
	Metric    string `json:"metric"`
	Baseline  string `json:"baseline"`
	Candidate string `json:"candidate"`
	Change    string `json:"change"`
}

// Shift is the share of the candidate's requests slower than the baseline's
// percentile.
type Shift struct {
	Quantile   float64 `json:"quantile"`
	BaselineMs float64 `json:"baseline_ms"`
	Share      float64 `json:"share_slower" jsonschema:"the fraction of the candidate's requests slower than the baseline's value at this quantile; it would be 1 minus the quantile if nothing changed"`
}

// Comparison is what compare_runs returns.
type Comparison struct {
	Summary              string   `json:"summary" jsonschema:"whether the candidate regressed, in a sentence"`
	Outcome              string   `json:"outcome" jsonschema:"passed, regressed or inconclusive; read this before the numeric changes"`
	Pass                 bool     `json:"pass" jsonschema:"true only when outcome is passed"`
	Reasons              []string `json:"reasons" jsonschema:"why the comparison is inconclusive or a regression threshold was exceeded"`
	Baseline             string   `json:"baseline"`
	Candidate            string   `json:"candidate"`
	Regressed            bool     `json:"regressed" jsonschema:"the raw p99 threshold was exceeded; this is not a verdict when outcome is inconclusive"`
	ThresholdPct         float64  `json:"threshold_pct"`
	P99ChangePct         *float64 `json:"p99_change_pct" jsonschema:"the change of corrected p99 in percent; null if the baseline's p99 is zero"`
	ErrorRisePoints      *float64 `json:"error_rise_points" jsonschema:"how much the error rate rose, in percentage points; null if either run sent nothing"`
	ErrorThresholdPoints *float64 `json:"error_threshold_points,omitempty"`
	ErrorsRegressed      *bool    `json:"errors_regressed,omitempty" jsonschema:"raw error threshold check, present only when configured and measured; use outcome for the verdict"`
	Notes                []string `json:"notes" jsonschema:"reasons the two runs may not be like-for-like, or that one may not be trustworthy; read these before trusting the comparison"`
	Throughput           []Row    `json:"throughput"`
	Latency              []Row    `json:"latency"`
	Shifts               []Shift  `json:"shifts"`
}

const compareDescription = `Compare two runs made by this server, by run_id or saved baseline name, and say whether the second regressed.
For a saved baseline with multiple trials, use check_regression.

Read outcome first. The comparison gates on corrected p99 against threshold_pct (default 20%).
Set error_threshold_points to also gate on the error rate increase, in percentage points. Zero allows no increase.
Inconclusive means workload identity was different or missing, a generator was limited, arrivals were dropped, or
there was insufficient evidence to judge the configured thresholds. A late-dispatch warning alone is advisory.
Regressed and errors_regressed are raw threshold checks. Reasons and notes explain the overall outcome.

Run IDs come from load_test, run_plan, start_run, check_slo and check_regression. Wait for a background run to complete. Save a run with save_baseline to keep a named copy across server restarts.`

func finite(v float64) *float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return nil
	}
	return &v
}

func validateCompareThresholds(in CompareInput) error {
	if math.IsNaN(in.ThresholdPct) || math.IsInf(in.ThresholdPct, 0) || in.ThresholdPct < 0 {
		return fmt.Errorf("threshold_pct must be finite and non-negative")
	}
	if limit := in.ErrorThresholdPoints; limit != nil && !(*limit >= 0 && *limit <= 100) {
		return fmt.Errorf("error_threshold_points must be between 0 and 100")
	}
	return nil
}

func (s *service) compareRuns(ctx context.Context, req *mcp.CallToolRequest, in CompareInput) (*mcp.CallToolResult, Comparison, error) {
	if err := validateCompareThresholds(in); err != nil {
		return nil, Comparison{}, err
	}
	a, ok, err := s.comparisonRun(in.Baseline)
	if err != nil {
		return nil, Comparison{}, err
	}
	if !ok {
		return nil, Comparison{}, fmt.Errorf("no run or saved baseline %q", in.Baseline)
	}
	b, ok, err := s.comparisonRun(in.Candidate)
	if err != nil {
		return nil, Comparison{}, err
	}
	if !ok {
		return nil, Comparison{}, fmt.Errorf("no run or saved baseline %q", in.Candidate)
	}
	out, err := compareReports(a, b, in)
	return nil, out, err
}

func compareReports(a, b report.Summary, in CompareInput) (Comparison, error) {
	threshold := in.ThresholdPct
	if threshold <= 0 {
		threshold = 20
	}
	c, err := report.Compare(a, b)
	if err != nil {
		return Comparison{}, err
	}

	out := Comparison{
		Baseline: in.Baseline, Candidate: in.Candidate,
		Regressed: c.Regressed(threshold), ThresholdPct: threshold, P99ChangePct: finite(c.P99ChangePct),
		Notes: append([]string{}, c.Notes...), Throughput: rows(c.Rows), Latency: rows(c.Latency), Shifts: []Shift{},
		Reasons:              append([]string{}, c.SetupDifferences()...),
		ErrorThresholdPoints: in.ErrorThresholdPoints,
	}
	switch {
	case a.Run.WorkloadFingerprint == "" || b.Run.WorkloadFingerprint == "":
		out.Reasons = append(out.Reasons, "workload fingerprint missing; record a fresh run or baseline")
	case a.Run.WorkloadFingerprint != b.Run.WorkloadFingerprint:
		out.Reasons = append(out.Reasons, "workload fingerprints differ; request settings, scenario content, or the fingerprint key changed")
	}
	var missingLatency []string
	for _, run := range []struct {
		name string
		sum  report.Summary
	}{{"baseline", a}, {"candidate", b}} {
		issues, latencyIssue := comparisonRunIssues(run.name, run.sum)
		out.Reasons = append(out.Reasons, issues...)
		if latencyIssue != "" {
			missingLatency = append(missingLatency, latencyIssue)
		}
	}
	if a.Corrected.P99Ms <= 0 || out.P99ChangePct == nil {
		missingLatency = append(missingLatency, "the baseline has no positive p99 for a relative comparison")
	}
	out.ErrorRisePoints = comparisonErrors(c, a, b, out.Throughput)
	if limit := out.ErrorThresholdPoints; limit != nil && out.ErrorRisePoints != nil {
		out.ErrorsRegressed = ptr(*out.ErrorRisePoints > *limit)
	}
	for _, sh := range c.Shifts {
		out.Shifts = append(out.Shifts, Shift{Quantile: sh.Quantile, BaselineMs: float64(sh.Value.Microseconds()) / 1000, Share: sh.Share})
	}

	errorRegression := out.ErrorsRegressed != nil && *out.ErrorsRegressed
	latencyRegression := len(missingLatency) == 0 && out.Regressed
	if !errorRegression {
		out.Reasons = append(out.Reasons, missingLatency...)
	}
	if in.ErrorThresholdPoints != nil && out.ErrorRisePoints == nil && !latencyRegression {
		out.Reasons = append(out.Reasons, "one or both runs have no usable error rate")
	}
	var sb strings.Builder
	switch {
	case len(out.Reasons) > 0:
		out.Outcome = "inconclusive"
		fmt.Fprintf(&sb, "Inconclusive: %s.", strings.Join(out.Reasons, "; "))
	case latencyRegression || errorRegression:
		out.Outcome = "regressed"
		if latencyRegression {
			out.Reasons = append(out.Reasons, fmt.Sprintf("corrected p99 rose %.3g%%, past the %.3g%% threshold", *out.P99ChangePct, threshold))
		}
		if errorRegression {
			out.Reasons = append(out.Reasons, fmt.Sprintf("the error rate rose %.3g percentage points, past the %.3g point threshold", *out.ErrorRisePoints, *out.ErrorThresholdPoints))
		}
		fmt.Fprintf(&sb, "Regressed: %s.", strings.Join(out.Reasons, "; "))
	default:
		out.Outcome, out.Pass = "passed", true
		fmt.Fprintf(&sb, "Passed p99 comparison: corrected p99 changed %+.1f%% (%.1fms to %.1fms), within the %.0f%% threshold.", *out.P99ChangePct, a.Corrected.P99Ms, b.Corrected.P99Ms, threshold)
		if out.ErrorThresholdPoints != nil {
			fmt.Fprintf(&sb, " The error rate change was within the %.3g point threshold.", *out.ErrorThresholdPoints)
		}
	}
	if out.ErrorRisePoints != nil && *out.ErrorRisePoints > 0 && !errorRegression && out.ErrorThresholdPoints == nil {
		fmt.Fprintf(&sb, " The error rate rose %.1f points.", *out.ErrorRisePoints)
	}
	if len(out.Notes) > 0 {
		fmt.Fprintf(&sb, " %d note(s) say the comparison may not be fair: read them.", len(out.Notes))
	}
	out.Summary = sb.String()
	return out, nil
}

func comparisonRunIssues(name string, sum report.Summary) (issues []string, latencyIssue string) {
	if sum.Run.Incomplete {
		issues = append(issues, name+" is an incomplete run")
	}
	if sum.Generator.Limited {
		reason := sum.Generator.Reason
		if reason == "" {
			reason = "the generator could not keep time"
		}
		issues = append(issues, name+" is generator-limited: "+reason)
	}
	if sum.Dropped > 0 {
		issues = append(issues, fmt.Sprintf("%s dropped %d planned arrivals", name, sum.Dropped))
	}
	if sum.Scheduled == 0 {
		issues = append(issues, name+" has no scheduled arrivals")
	} else if sum.Corrected.Count == 0 {
		latencyIssue = name + " has no corrected latency samples"
	}
	return issues, latencyIssue
}

func comparisonErrors(c report.Comparison, a, b report.Summary, rows []Row) *float64 {
	if a.Journey == nil && b.Journey == nil {
		if points, ok := c.ErrorRise(); ok {
			return finite(points)
		}
		return nil
	}
	if a.Journey == nil || b.Journey == nil {
		return nil
	}
	rates := func(j *report.JourneyInfo) (string, *float64) {
		if j.SessionsStarted == 0 {
			return "n/a", nil
		}
		pct := 100 * float64(j.SessionsFailed) / float64(j.SessionsStarted)
		return fmt.Sprintf("%.1f%%", pct), &pct
	}
	av, ap := rates(a.Journey)
	bv, bp := rates(b.Journey)
	row := Row{Metric: "session error rate", Baseline: av, Candidate: bv, Change: "n/a"}
	var points *float64
	if ap != nil && bp != nil {
		points = finite(*bp - *ap)
		row.Change = fmt.Sprintf("%+.1f points", *points)
	}
	for i := range rows {
		if rows[i].Metric == "error rate" {
			rows[i] = row
			break
		}
	}
	return points
}

func (s *service) comparisonRun(idOrName string) (report.Summary, bool, error) {
	if sum, ok, err := s.runs.get(idOrName); ok || err != nil {
		return sum, ok, err
	}
	baseline, ok, err := s.baselines.get(idOrName)
	if err != nil || !ok {
		return report.Summary{}, false, err
	}
	if baseline.TrialCount > 1 {
		return report.Summary{}, false, fmt.Errorf("baseline %q contains %d trials; use check_regression to compare against all of them", idOrName, baseline.TrialCount)
	}
	return baseline.Summary, true, nil
}

func rows(in []report.Row) []Row {
	out := make([]Row, len(in))
	for i, r := range in {
		out[i] = Row{Metric: r.Label, Baseline: r.A, Candidate: r.B, Change: r.Change}
	}
	return out
}

// runURIPrefix is where a run's full report is served as a resource.
const runURIPrefix = "gmeter://runs/"

// readRun serves the full JSON report of a run: the file `gmeter diff` takes.
func (s *service) readRun(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
	uri := req.Params.URI
	id, found := strings.CutPrefix(uri, runURIPrefix)
	if !found {
		return nil, mcp.ResourceNotFoundError(uri)
	}
	sum, ok, err := s.runs.get(id)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, mcp.ResourceNotFoundError(uri)
	}
	raw, err := json.MarshalIndent(sum, "", "  ")
	if err != nil {
		return nil, err
	}
	return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: uri, MIMEType: "application/json", Text: string(raw)}}}, nil
}
