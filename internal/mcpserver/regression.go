package mcpserver

import (
	"context"
	"fmt"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/optimm/Gmeter/internal/report"
)

type RegressionInput struct {
	Workload             LoadTestInput `json:"workload" jsonschema:"the same workload settings used to capture the baseline"`
	Baseline             string        `json:"baseline" jsonschema:"the durable baseline name saved by MCP or the CLI"`
	MaxRequestUnits      int64         `json:"max_request_units" jsonschema:"maximum scheduled request units for this check"`
	MaxLoadDuration      string        `json:"max_load_duration" jsonschema:"maximum scheduled load time for this check, such as 10s"`
	ThresholdPct         float64       `json:"threshold_pct,omitempty" jsonschema:"allowed corrected p99 increase in percent; default 20"`
	ErrorThresholdPoints *float64      `json:"error_threshold_points,omitempty" jsonschema:"optional allowed error rate rise in percentage points; zero allows no rise"`
}

type RegressionResult struct {
	Outcome      string         `json:"outcome" jsonschema:"passed, regressed or inconclusive; only passed clears the gate"`
	Summary      string         `json:"summary"`
	Reasons      []string       `json:"reasons"`
	Baseline     BaselineInfo   `json:"baseline"`
	RequestUnits int64          `json:"request_units" jsonschema:"scheduled request units for the proposed test"`
	LoadSeconds  float64        `json:"load_seconds" jsonschema:"scheduled load duration before drain"`
	RunID        string         `json:"run_id,omitempty"`
	Explanation  *ExplainResult `json:"explanation,omitempty"`
}

type BaselineCaptureResult struct {
	Outcome      string        `json:"outcome"`
	Summary      string        `json:"summary"`
	Reasons      []string      `json:"reasons"`
	BaselineName string        `json:"baseline_name"`
	Baseline     *BaselineInfo `json:"baseline,omitempty"`
	RequestUnits int64         `json:"request_units"`
	LoadSeconds  float64       `json:"load_seconds"`
	RunID        string        `json:"run_id"`
	Explanation  ExplainResult `json:"explanation"`
}

// RunRegression runs the same bounded check as the MCP tool for a CLI caller.
func RunRegression(ctx context.Context, opts Options, in RegressionInput) (RegressionResult, error) {
	_, out, err := newService(opts).checkRegression(ctx, nil, in)
	return out, err
}

// CaptureRegressionBaseline runs the regression workload against a known-good
// deployment and stores the report if it is suitable as a baseline.
func CaptureRegressionBaseline(ctx context.Context, opts Options, in RegressionInput) (BaselineCaptureResult, error) {
	maxDuration, err := in.validate()
	if err != nil {
		return BaselineCaptureResult{}, err
	}
	s := newService(opts)
	if err := s.baselines.checkNewName(in.Baseline); err != nil {
		return BaselineCaptureResult{}, err
	}
	load, err := s.prepareRegressionLoad(ctx, in, maxDuration)
	if err != nil {
		return BaselineCaptureResult{}, err
	}
	runID, summary, err := s.executeRegressionLoad(ctx, nil, load)
	if err != nil {
		return BaselineCaptureResult{}, err
	}
	explanation := ExplainResult{RunID: runID, State: runCompleted, Evidence: evidenceOf(summary)}
	if summary.Run.Incomplete {
		explanation.State = runCanceled
	}
	explanation.diagnose(summary, false)
	reasons, latencyIssue := comparisonRunIssues("the run", summary)
	if latencyIssue != "" {
		reasons = append(reasons, latencyIssue)
	} else if summary.Scheduled > 0 && summary.Corrected.P99Ms <= 0 {
		reasons = append(reasons, "the run has no positive corrected p99")
	}
	if summary.Journey != nil {
		if summary.Journey.SessionsFailed > 0 {
			reasons = append(reasons, fmt.Sprintf("%d journey sessions failed", summary.Journey.SessionsFailed))
		}
	} else {
		if summary.Failed > 0 {
			reasons = append(reasons, fmt.Sprintf("%d requests failed", summary.Failed))
		}
		if summary.BadStatus > 0 {
			reasons = append(reasons, fmt.Sprintf("%d requests returned unsuccessful statuses", summary.BadStatus))
		}
	}
	out := BaselineCaptureResult{
		BaselineName: in.Baseline, RequestUnits: load.cost.requests, LoadSeconds: load.cost.duration.Seconds(),
		RunID: runID, Explanation: explanation, Reasons: reasons,
	}
	if len(reasons) > 0 {
		out.Outcome, out.Summary = "inconclusive", "The run could not be used as a baseline."
		return out, nil
	}
	if err := ctx.Err(); err != nil {
		return BaselineCaptureResult{}, err
	}
	info, err := s.baselines.save(in.Baseline, runID, summary)
	if err != nil {
		return BaselineCaptureResult{}, err
	}
	out.Outcome, out.Summary, out.Baseline = "captured", fmt.Sprintf("Saved baseline %q.", info.Name), &info
	out.Reasons = []string{}
	return out, nil
}

func (s *service) checkRegression(ctx context.Context, req *mcp.CallToolRequest, in RegressionInput) (*mcp.CallToolResult, RegressionResult, error) {
	maxDuration, err := in.validate()
	if err != nil {
		return nil, RegressionResult{}, err
	}
	if s.baselines.dir == "" {
		return nil, RegressionResult{}, fmt.Errorf("durable baselines are disabled; start Gmeter with -baseline-dir DIR")
	}
	base, ok, err := s.baselines.get(in.Baseline)
	if err != nil {
		return nil, RegressionResult{}, err
	}
	if !ok {
		return nil, RegressionResult{}, fmt.Errorf("no saved baseline %q", in.Baseline)
	}
	load, err := s.prepareRegressionLoad(ctx, in, maxDuration)
	if err != nil {
		return nil, RegressionResult{}, err
	}
	out := RegressionResult{
		Baseline: base.BaselineInfo, RequestUnits: load.cost.requests, LoadSeconds: load.cost.duration.Seconds(),
	}
	if base.Summary.Run.WorkloadFingerprint != load.fingerprint {
		out.Outcome = "inconclusive"
		out.Summary = "The proposed workload does not match the saved baseline. No test traffic was sent."
		out.Reasons = []string{"workload fingerprint differs or is missing; check the workload settings and baseline directory or capture a fresh baseline"}
		return nil, out, nil
	}
	// A baseline eligible for this gate must be able to pass a comparison with itself.
	compare := in.comparison()
	preflight, err := compareReports(base.Summary, base.Summary, compare)
	if err != nil {
		return nil, RegressionResult{}, err
	}
	if !preflight.Pass {
		out.Outcome, out.Reasons = "inconclusive", preflight.Reasons
		out.Summary = "The saved baseline has insufficient evidence for this gate. No test traffic was sent."
		return nil, out, nil
	}
	runID, summary, err := s.executeRegressionLoad(ctx, req, load)
	if err != nil {
		return nil, RegressionResult{}, err
	}
	compare.Candidate = runID
	c, err := compareReports(base.Summary, summary, compare)
	if err != nil {
		return nil, RegressionResult{}, err
	}
	explanation := ExplainResult{RunID: runID, State: runCompleted, Evidence: evidenceOf(summary)}
	if summary.Run.Incomplete {
		explanation.State = runCanceled
	}
	explanation.addComparison(c, base.Summary, summary)
	explanation.diagnose(summary, base.Summary.Generator.Limited)
	out.Outcome, out.Summary, out.Reasons = c.Outcome, c.Summary, c.Reasons
	out.RunID, out.Explanation = runID, &explanation
	return nil, out, nil
}

func (in RegressionInput) comparison() CompareInput {
	return CompareInput{Baseline: in.Baseline, ThresholdPct: in.ThresholdPct, ErrorThresholdPoints: in.ErrorThresholdPoints}
}

func (in RegressionInput) validate() (time.Duration, error) {
	if err := validateCompareThresholds(in.comparison()); err != nil {
		return 0, err
	}
	if in.MaxRequestUnits <= 0 {
		return 0, fmt.Errorf("max_request_units must be positive")
	}
	maxDuration, err := time.ParseDuration(in.MaxLoadDuration)
	if err != nil || maxDuration <= 0 {
		return 0, fmt.Errorf("max_load_duration must be a positive duration such as 10s")
	}
	return maxDuration, nil
}

func (s *service) prepareRegressionLoad(ctx context.Context, in RegressionInput, maxDuration time.Duration) (preparedLoad, error) {
	load, err := s.prepareLoad(ctx, in.Workload)
	if err != nil {
		return preparedLoad{}, err
	}
	if load.cost.requests > in.MaxRequestUnits || load.cost.duration > maxDuration {
		return preparedLoad{}, fmt.Errorf("regression workload needs %d request units and %v of scheduled load, above its limits of %d request units and %v",
			load.cost.requests, load.cost.duration, in.MaxRequestUnits, maxDuration)
	}
	return load, nil
}

func (s *service) executeRegressionLoad(ctx context.Context, req *mcp.CallToolRequest, load preparedLoad) (string, report.Summary, error) {
	if err := s.policy.CheckTarget(ctx, load.cfg.URL); err != nil {
		return "", report.Summary{}, err
	}
	release, err := s.budget.begin()
	if err != nil {
		return "", report.Summary{}, err
	}
	defer release()
	if err := ctx.Err(); err != nil {
		return "", report.Summary{}, err
	}
	if err := s.budget.charge(load.cost); err != nil {
		return "", report.Summary{}, err
	}
	runID, summary, _, err := s.executeLoad(ctx, req, load)
	return runID, summary, err
}
