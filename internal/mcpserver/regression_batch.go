package mcpserver

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/optimm/Gmeter/internal/report"
)

const maxRegressionTrials = 10

type regressionRun struct {
	RunID   string         `json:"run_id"`
	Summary report.Summary `json:"summary"`
}

type RegressionTrialResult struct {
	RunID       string                      `json:"run_id"`
	State       string                      `json:"state"`
	Outcome     string                      `json:"outcome" jsonschema:"accepted for a usable baseline trial, passed or regressed for a check, or inconclusive"`
	Reasons     []string                    `json:"reasons,omitempty"`
	Evidence    *RunEvidence                `json:"evidence"`
	Comparisons []RegressionTrialComparison `json:"comparisons,omitempty"`
}

type RegressionTrialComparison struct {
	BaselineRunID      string         `json:"baseline_run_id"`
	Outcome            string         `json:"outcome"`
	Reasons            []string       `json:"reasons,omitempty"`
	P99ChangePct       *float64       `json:"p99_change_pct"`
	ErrorRisePoints    *float64       `json:"error_rise_points"`
	P99Regressed       bool           `json:"p99_regressed,omitempty"`
	ErrorsRegressed    bool           `json:"errors_regressed,omitempty"`
	LargestP99Increase *LatencyChange `json:"largest_p99_increase,omitempty"`
}

func (run regressionRun) explanation() ExplainResult {
	state := runCompleted
	if run.Summary.Run.Incomplete {
		state = runCanceled
	}
	return ExplainResult{RunID: run.RunID, State: state, Evidence: evidenceOf(run.Summary)}
}

func (run regressionRun) trialResult() RegressionTrialResult {
	explanation := run.explanation()
	return RegressionTrialResult{RunID: run.RunID, State: explanation.State, Evidence: explanation.Evidence}
}

type regressionBatch struct {
	load   preparedLoad
	cost   loadCost
	trials int
}

func (s *service) prepareRegressionBatch(ctx context.Context, in RegressionInput, maxDuration time.Duration) (regressionBatch, error) {
	load, err := s.compileLoad(ctx, in.Workload)
	if err != nil {
		return regressionBatch{}, err
	}
	trials := max(1, in.Trials)
	if load.cost.requests > math.MaxInt64/int64(trials) || load.cost.duration > time.Duration(math.MaxInt64)/time.Duration(trials) {
		return regressionBatch{}, fmt.Errorf("the scheduled regression batch is too large to estimate")
	}
	cost := loadCost{load.cost.requests * int64(trials), load.cost.duration * time.Duration(trials)}
	batch := regressionBatch{load: load, cost: cost, trials: trials}
	if cost.requests > in.MaxRequestUnits || cost.duration > maxDuration {
		return batch, fmt.Errorf("regression batch needs %d request units and %v of scheduled load across %d trials, above its limits of %d request units and %v",
			cost.requests, cost.duration, trials, in.MaxRequestUnits, maxDuration)
	}
	return batch, nil
}

func (s *service) executeRegressionBatch(ctx context.Context, req *mcp.CallToolRequest, batch regressionBatch) ([]regressionRun, error) {
	if err := s.policy.CheckTarget(ctx, batch.load.cfg.URL); err != nil {
		return nil, err
	}
	release, err := s.admitRegression(ctx, batch.cost)
	if err != nil {
		return nil, err
	}
	defer release()
	stop := reportProgress(ctx, req, "regression trials", batch.cost.duration)
	defer stop()
	return s.runRegressionTrials(ctx, batch)
}

func (s *service) admitRegression(ctx context.Context, cost loadCost) (func(), error) {
	release, err := s.budget.begin()
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		release()
		return nil, err
	}
	if err := s.budget.charge(cost); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

// runRegressionTrials runs an admitted batch whose target has just been checked.
func (s *service) runRegressionTrials(ctx context.Context, batch regressionBatch) ([]regressionRun, error) {
	runs := make([]regressionRun, 0, batch.trials)
	for i := range batch.trials {
		if err := ctx.Err(); err != nil {
			return runs, err
		}
		if i > 0 {
			if err := s.policy.CheckTarget(ctx, batch.load.cfg.URL); err != nil {
				return runs, err
			}
		}
		id, summary, _, err := s.executeLoad(ctx, nil, batch.load)
		if err != nil {
			return runs, err
		}
		runs = append(runs, regressionRun{RunID: id, Summary: summary})
		if summary.Run.Incomplete {
			break
		}
	}
	return runs, nil
}

func (out *RegressionResult) compareTrials(baselines, runs []regressionRun, in CompareInput) error {
	outcomes := make([]string, 0, len(runs))
	for _, run := range runs {
		trial, err := run.compareWithBaselines(baselines, in)
		if err != nil {
			return err
		}
		out.Trials = append(out.Trials, trial)
		outcomes = append(outcomes, trial.Outcome)
	}

	out.Reasons = []string{}
	out.Outcome = "inconclusive"
	out.Summary = "The candidate trials did not establish a consistent verdict."
	switch {
	case len(runs) != out.TrialCount:
		out.Reasons = append(out.Reasons, incompleteTrials(len(runs), out.TrialCount))
	default:
		out.Outcome = agreedOutcome(outcomes)
		switch out.Outcome {
		case "passed":
			out.Summary = "Every candidate trial passed against every baseline trial."
		case "regressed":
			out.Summary = "Every candidate trial regressed against every baseline trial."
			out.Reasons = append(out.Reasons, "all comparisons exceeded a configured threshold")
		default:
			out.Reasons = append(out.Reasons, "trial comparisons disagreed or could not establish a verdict; see each trial's comparisons")
		}
	}
	if out.Outcome != "passed" {
		out.Triage = out.triageTrials(runs)
	}
	return nil
}

func (run regressionRun) compareWithBaselines(baselines []regressionRun, in CompareInput) (RegressionTrialResult, error) {
	trial := run.trialResult()
	outcomes := make([]string, 0, len(baselines))
	in.Candidate = run.RunID
	for _, baseline := range baselines {
		c, err := compareReports(baseline.Summary, run.Summary, in)
		if err != nil {
			return RegressionTrialResult{}, err
		}
		pair := RegressionTrialComparison{
			BaselineRunID: baseline.RunID, Outcome: c.Outcome, Reasons: c.Reasons,
			P99ChangePct: c.P99ChangePct, ErrorRisePoints: c.ErrorRisePoints,
		}
		if c.Outcome == "regressed" {
			pair.ErrorsRegressed = c.ErrorsRegressed != nil && *c.ErrorsRegressed
			pair.P99Regressed = c.Regressed && baseline.Summary.Corrected.Count > 0 && run.Summary.Corrected.Count > 0
			if pair.P99Regressed {
				pair.LargestP99Increase = largestP99Increase(baseline.Summary, run.Summary)
			}
		}
		trial.Comparisons = append(trial.Comparisons, pair)
		outcomes = append(outcomes, c.Outcome)
	}
	trial.Outcome = agreedOutcome(outcomes)
	if trial.Outcome == "inconclusive" {
		trial.Reasons = []string{"comparisons with the baseline trials disagreed or could not establish a verdict"}
	}
	return trial, nil
}

func agreedOutcome(outcomes []string) string {
	if len(outcomes) == 0 {
		return "inconclusive"
	}
	first := outcomes[0]
	for _, outcome := range outcomes[1:] {
		if outcome != first {
			return "inconclusive"
		}
	}
	return first
}

func incompleteTrials(completed, planned int) string {
	return fmt.Sprintf("the batch stopped after %d of %d trials returned reports", completed, planned)
}
