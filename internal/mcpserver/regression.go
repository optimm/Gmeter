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
	Trials               int           `json:"trials,omitempty" jsonschema:"number of sequential trials, up to 10; zero defaults to one; match capture and check"`
	MaxRequestUnits      int64         `json:"max_request_units" jsonschema:"maximum scheduled request units for all trials combined"`
	MaxLoadDuration      string        `json:"max_load_duration" jsonschema:"maximum scheduled load time for all trials combined, such as 10s"`
	ThresholdPct         float64       `json:"threshold_pct,omitempty" jsonschema:"allowed corrected p99 increase in percent; default 20"`
	ErrorThresholdPoints *float64      `json:"error_threshold_points,omitempty" jsonschema:"optional allowed error rate rise in percentage points; zero allows no rise"`
}

type RegressionResult struct {
	Outcome      string                  `json:"outcome" jsonschema:"passed, regressed or inconclusive; only passed clears the gate"`
	Summary      string                  `json:"summary"`
	Reasons      []string                `json:"reasons"`
	Baseline     BaselineInfo            `json:"baseline"`
	RequestUnits int64                   `json:"request_units" jsonschema:"scheduled request units for the full batch"`
	LoadSeconds  float64                 `json:"load_seconds" jsonschema:"scheduled load duration for the full batch before drain"`
	RunID        string                  `json:"run_id,omitempty"`
	Explanation  *ExplainResult          `json:"explanation,omitempty"`
	TrialCount   int                     `json:"trial_count,omitempty"`
	Trials       []RegressionTrialResult `json:"trials,omitempty"`
}

type BaselineCaptureResult struct {
	Outcome      string                  `json:"outcome"`
	Summary      string                  `json:"summary"`
	Reasons      []string                `json:"reasons"`
	BaselineName string                  `json:"baseline_name"`
	Baseline     *BaselineInfo           `json:"baseline,omitempty"`
	RequestUnits int64                   `json:"request_units"`
	LoadSeconds  float64                 `json:"load_seconds"`
	RunID        string                  `json:"run_id,omitempty"`
	Explanation  *ExplainResult          `json:"explanation,omitempty"`
	TrialCount   int                     `json:"trial_count,omitempty"`
	Trials       []RegressionTrialResult `json:"trials,omitempty"`
}

// RunRegression runs the same bounded check as the MCP tool for a CLI caller.
func RunRegression(ctx context.Context, opts Options, in RegressionInput) (RegressionResult, error) {
	_, out, err := newService(opts).checkRegression(ctx, nil, in)
	return out, err
}

// CaptureRegressionBaseline runs the regression workload against a known-good
// deployment and stores the report if it is suitable as a baseline.
func CaptureRegressionBaseline(ctx context.Context, opts Options, in RegressionInput) (BaselineCaptureResult, error) {
	_, out, err := newService(opts).captureRegressionBaseline(ctx, nil, in)
	return out, err
}

func (s *service) captureRegressionBaseline(ctx context.Context, req *mcp.CallToolRequest, in RegressionInput) (*mcp.CallToolResult, BaselineCaptureResult, error) {
	maxDuration, err := in.validate()
	if err != nil {
		return nil, BaselineCaptureResult{}, err
	}
	if err := s.baselines.checkNewName(in.Baseline); err != nil {
		return nil, BaselineCaptureResult{}, err
	}
	batch, err := s.prepareRegressionBatch(ctx, in, maxDuration)
	if err != nil {
		return nil, BaselineCaptureResult{}, err
	}
	runs, err := s.executeRegressionBatch(ctx, req, batch)
	if len(runs) == 0 && err != nil {
		return nil, BaselineCaptureResult{}, err
	}
	out := BaselineCaptureResult{
		BaselineName: in.Baseline, RequestUnits: batch.cost.requests, LoadSeconds: batch.cost.duration.Seconds(),
		Reasons: []string{},
	}
	if batch.trials == 1 {
		run := runs[0]
		explanation := run.explanation()
		explanation.diagnose(run.Summary, false)
		out.RunID, out.Explanation = run.RunID, &explanation
		out.Reasons = append(out.Reasons, captureBaselineIssues(run.Summary)...)
		if len(out.Reasons) > 0 {
			out.Outcome, out.Summary = "inconclusive", "The run could not be used as a baseline."
			return nil, out, nil
		}
	} else {
		out.TrialCount = batch.trials
		for _, run := range runs {
			trial := run.trialResult()
			trial.Outcome, trial.Reasons = "accepted", captureBaselineIssues(run.Summary)
			if len(trial.Reasons) > 0 {
				trial.Outcome = "inconclusive"
				out.Reasons = append(out.Reasons, fmt.Sprintf("baseline trial %d could not be used", len(out.Trials)+1))
			}
			out.Trials = append(out.Trials, trial)
		}
		if len(runs) != batch.trials {
			out.Reasons = append(out.Reasons, incompleteTrials(len(runs), batch.trials))
		}
		if len(out.Reasons) > 0 {
			out.Outcome, out.Summary = "inconclusive", "The batch could not be used as a baseline."
			return nil, out, nil
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, BaselineCaptureResult{}, err
	}
	info, err := s.baselines.saveTrials(in.Baseline, runs)
	if err != nil {
		return nil, BaselineCaptureResult{}, err
	}
	out.Outcome, out.Summary, out.Baseline = "captured", fmt.Sprintf("Saved baseline %q.", info.Name), &info
	return nil, out, nil
}

func captureBaselineIssues(summary report.Summary) []string {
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
	return reasons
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
	batch, err := s.prepareRegressionBatch(ctx, in, maxDuration)
	if err != nil {
		return nil, RegressionResult{}, err
	}
	out := RegressionResult{
		Baseline: base.BaselineInfo, RequestUnits: batch.cost.requests, LoadSeconds: batch.cost.duration.Seconds(),
	}
	if batch.trials > 1 {
		out.TrialCount = batch.trials
	}
	baselineRuns := base.reports()
	if len(baselineRuns) != batch.trials {
		out.Outcome = "inconclusive"
		out.Summary = "The requested trial count does not match the saved baseline. No test traffic was sent."
		out.Reasons = []string{fmt.Sprintf("the baseline contains %d trials and the check requested %d; use the same trial count", len(baselineRuns), batch.trials)}
		return nil, out, nil
	}
	compare := in.comparison()
	for _, baseline := range baselineRuns {
		if baseline.Summary.Run.WorkloadFingerprint != batch.load.fingerprint {
			out.Outcome = "inconclusive"
			out.Summary = "The proposed workload does not match the saved baseline. No test traffic was sent."
			out.Reasons = []string{"workload fingerprint differs or is missing; check the workload settings and baseline directory or capture a fresh baseline"}
			return nil, out, nil
		}
		// Each baseline trial must be able to pass a comparison with itself.
		preflight, err := compareReports(baseline.Summary, baseline.Summary, compare)
		if err != nil {
			return nil, RegressionResult{}, err
		}
		if !preflight.Pass {
			out.Outcome, out.Reasons = "inconclusive", preflight.Reasons
			out.Summary = "The saved baseline has insufficient evidence for this gate. No test traffic was sent."
			if batch.trials > 1 {
				out.Reasons = append([]string{fmt.Sprintf("baseline trial %s has insufficient evidence", baseline.RunID)}, out.Reasons...)
			}
			return nil, out, nil
		}
	}
	runs, err := s.executeRegressionBatch(ctx, req, batch)
	if len(runs) == 0 && err != nil {
		return nil, RegressionResult{}, err
	}
	if batch.trials > 1 {
		err := out.compareTrials(baselineRuns, runs, compare)
		return nil, out, err
	}
	run := runs[0]
	compare.Candidate = run.RunID
	c, err := compareReports(base.Summary, run.Summary, compare)
	if err != nil {
		return nil, RegressionResult{}, err
	}
	explanation := run.explanation()
	explanation.addComparison(c, base.Summary, run.Summary)
	explanation.diagnose(run.Summary, base.Summary.Generator.Limited)
	out.Outcome, out.Summary, out.Reasons = c.Outcome, c.Summary, c.Reasons
	out.RunID, out.Explanation = run.RunID, &explanation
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
	if in.Trials < 0 || in.Trials > maxRegressionTrials {
		return 0, fmt.Errorf("trials must be between 0 and %d (zero defaults to one trial)", maxRegressionTrials)
	}
	maxDuration, err := time.ParseDuration(in.MaxLoadDuration)
	if err != nil || maxDuration <= 0 {
		return 0, fmt.Errorf("max_load_duration must be a positive duration such as 10s")
	}
	return maxDuration, nil
}
