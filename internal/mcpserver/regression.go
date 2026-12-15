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
	Baseline             string        `json:"baseline,omitempty" jsonschema:"saved baseline name; required for capture, or use environment when checking"`
	Environment          string        `json:"environment,omitempty" jsonschema:"use the baseline promoted for this environment instead of a named baseline"`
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
	Reference    *BaselineReference      `json:"baseline_reference,omitempty"`
	RequestUnits int64                   `json:"request_units" jsonschema:"scheduled request units for the full batch"`
	LoadSeconds  float64                 `json:"load_seconds" jsonschema:"scheduled load duration for the full batch before drain"`
	RunID        string                  `json:"run_id,omitempty"`
	Explanation  *ExplainResult          `json:"explanation,omitempty"`
	Triage       *RegressionTriage       `json:"triage,omitempty"`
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
	if in.Environment != "" {
		return nil, BaselineCaptureResult{}, fmt.Errorf("capture requires a baseline name. Use environment when checking a promoted baseline")
	}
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
	batch.load.fingerprint, err = s.workloads.fingerprint(batch.load.cfg)
	if err != nil {
		return nil, BaselineCaptureResult{}, err
	}
	runs, err := s.executeRegressionBatch(ctx, req, batch)
	if len(runs) == 0 && err != nil {
		return nil, BaselineCaptureResult{}, err
	}
	out := baselineCaptureEvidence(in.Baseline, batch, runs)
	if out.Outcome != "accepted" {
		return nil, out, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, BaselineCaptureResult{}, err
	}
	info, err := s.baselines.saveTrials(in.Baseline, runs)
	if err != nil {
		return nil, BaselineCaptureResult{}, err
	}
	out.markSaved(info)
	return nil, out, nil
}

func baselineCaptureEvidence(name string, batch regressionBatch, runs []regressionRun) BaselineCaptureResult {
	out := BaselineCaptureResult{
		BaselineName: name, RequestUnits: batch.cost.requests, LoadSeconds: batch.cost.duration.Seconds(),
		Reasons: []string{},
	}
	if batch.trials == 1 && len(runs) == 1 {
		run := runs[0]
		explanation := run.explanation()
		explanation.diagnose(run.Summary, false)
		out.RunID, out.Explanation = run.RunID, &explanation
		out.Reasons = append(out.Reasons, captureBaselineIssues(run.Summary)...)
		if len(out.Reasons) > 0 {
			out.Outcome, out.Summary = "inconclusive", "The run could not be used as a baseline."
			return out
		}
	} else {
		if batch.trials > 1 {
			out.TrialCount = batch.trials
		}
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
			return out
		}
	}
	out.Outcome, out.Summary = "accepted", "The trial evidence met baseline requirements."
	return out
}

func (out *BaselineCaptureResult) markSaved(info BaselineInfo) {
	out.Outcome, out.Summary, out.Baseline = "captured", fmt.Sprintf("Saved baseline %q.", info.Name), &info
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
	prepared, err := s.prepareRegressionCheck(ctx, in)
	if err != nil {
		return nil, RegressionResult{}, err
	}
	if len(prepared.reasons) > 0 {
		out := prepared.result()
		out.Outcome, out.Summary, out.Reasons = "inconclusive", prepared.summary, prepared.reasons
		return nil, out, nil
	}
	runs, err := s.executeRegressionBatch(ctx, req, prepared.batch)
	if len(runs) == 0 && err != nil {
		return nil, RegressionResult{}, err
	}
	out, err := prepared.compareRuns(runs, in.comparison())
	return nil, out, err
}

func (p preparedRegressionCheck) result() RegressionResult {
	out := RegressionResult{
		Baseline: p.baseline.BaselineInfo, Reference: p.reference,
		RequestUnits: p.batch.cost.requests, LoadSeconds: p.batch.cost.duration.Seconds(),
	}
	if p.batch.trials > 1 {
		out.TrialCount = p.batch.trials
	}
	return out
}

func (p preparedRegressionCheck) compareRuns(runs []regressionRun, compare CompareInput) (RegressionResult, error) {
	base := p.baseline
	out := p.result()
	compare.Baseline = base.Name
	if p.batch.trials > 1 {
		err := out.compareTrials(base.reports(), runs, compare)
		return out, err
	}
	run := runs[0]
	compare.Candidate = run.RunID
	c, err := compareReports(base.Summary, run.Summary, compare)
	if err != nil {
		return RegressionResult{}, err
	}
	explanation := run.explanation()
	explanation.addComparison(c, base.Summary, run.Summary)
	explanation.diagnose(run.Summary, base.Summary.Generator.Limited)
	out.Outcome, out.Summary, out.Reasons = c.Outcome, c.Summary, c.Reasons
	out.RunID, out.Explanation = run.RunID, &explanation
	return out, nil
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
