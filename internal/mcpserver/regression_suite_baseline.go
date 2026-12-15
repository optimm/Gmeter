package mcpserver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type SuiteBaselineResult struct {
	Outcome      string                     `json:"outcome" jsonschema:"ready or blocked for a preview, captured or inconclusive for capture"`
	Summary      string                     `json:"summary"`
	Reasons      []string                   `json:"reasons"`
	RequestUnits *int64                     `json:"request_units,omitempty"`
	LoadSeconds  *float64                   `json:"load_seconds,omitempty"`
	Budget       BudgetStatus               `json:"budget" jsonschema:"shared budget at preflight, before suite admission"`
	Checks       []SuiteBaselineCheckResult `json:"checks"`
}

type SuiteBaselineCheckResult struct {
	Name         string                 `json:"name"`
	BaselineName string                 `json:"baseline_name"`
	Outcome      string                 `json:"outcome"`
	Reasons      []string               `json:"reasons,omitempty"`
	RequestUnits *int64                 `json:"request_units,omitempty"`
	LoadSeconds  *float64               `json:"load_seconds,omitempty"`
	TrialCount   int                    `json:"trial_count"`
	Result       *BaselineCaptureResult `json:"result,omitempty"`
}

// PlanSuiteBaselines previews capture without traffic, reservations, or writes.
func PlanSuiteBaselines(ctx context.Context, opts Options, in RegressionSuiteInput) (SuiteBaselineResult, error) {
	_, out, err := newService(opts).planSuiteBaselines(ctx, nil, in)
	return out, err
}

// CaptureSuiteBaselines runs a bounded suite against a known-good deployment.
func CaptureSuiteBaselines(ctx context.Context, opts Options, in RegressionSuiteInput) (SuiteBaselineResult, error) {
	_, out, err := newService(opts).captureSuiteBaselines(ctx, nil, in)
	return out, err
}

func (s *service) planSuiteBaselines(ctx context.Context, _ *mcp.CallToolRequest, in RegressionSuiteInput) (*mcp.CallToolResult, SuiteBaselineResult, error) {
	out, _, _, err := s.prepareSuiteBaselines(ctx, in)
	return nil, out, err
}

func (s *service) prepareSuiteBaselines(ctx context.Context, in RegressionSuiteInput) (SuiteBaselineResult, []regressionBatch, loadCost, error) {
	maxDuration, err := in.validate()
	if err != nil {
		return SuiteBaselineResult{}, nil, loadCost{}, err
	}
	out := SuiteBaselineResult{
		Outcome: "ready", Summary: "Every workload is ready for baseline capture. No test traffic was sent.",
		Reasons: []string{}, Checks: make([]SuiteBaselineCheckResult, 0, len(in.Checks)),
	}
	if in.Environment != "" || in.ExpectedCommit != "" {
		out.Outcome, out.Summary = "blocked", "The suite baseline capture is blocked. No test traffic was sent."
		out.Reasons = append(out.Reasons, "suite baseline capture requires omitting suite environment and expected_commit")
		out.Budget, _, _ = s.budget.preview(loadCost{})
		for _, check := range in.Checks {
			out.Checks = append(out.Checks, SuiteBaselineCheckResult{
				Name: check.Name, BaselineName: check.Check.Baseline, Outcome: "blocked", TrialCount: max(1, check.Check.Trials),
			})
		}
		return out, nil, loadCost{}, nil
	}
	nameCounts := make(map[string]int, len(in.Checks))
	for _, check := range in.Checks {
		nameCounts[check.Check.Baseline]++
	}
	prepared := make([]regressionBatch, 0, len(in.Checks))
	var cost regressionSuiteCost
	for _, check := range in.Checks {
		cfg := check.Check
		item := SuiteBaselineCheckResult{
			Name: check.Name, BaselineName: cfg.Baseline, Outcome: "ready", TrialCount: max(1, cfg.Trials),
		}
		switch {
		case cfg.Environment != "" || cfg.Baseline == "":
			item.Reasons = append(item.Reasons, "suite capture requires an explicit baseline name without an environment")
		case nameCounts[cfg.Baseline] > 1:
			item.Reasons = append(item.Reasons, fmt.Sprintf("baseline %q must be unique within the suite", cfg.Baseline))
		default:
			if err := s.baselines.checkNewName(cfg.Baseline); err != nil {
				item.Reasons = append(item.Reasons, err.Error())
			}
		}
		var batch regressionBatch
		duration, err := cfg.validate()
		if err == nil {
			batch, err = s.prepareRegressionBatch(ctx, cfg, duration)
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return SuiteBaselineResult{}, nil, loadCost{}, ctxErr
		}
		if err != nil {
			item.Reasons = append(item.Reasons, regressionReason(err, cfg.Workload.URL))
		}
		item.RequestUnits, item.LoadSeconds, err = cost.add(batch)
		if err != nil {
			return SuiteBaselineResult{}, nil, loadCost{}, err
		}
		if len(item.Reasons) > 0 {
			item.Outcome = "blocked"
			out.Outcome = "blocked"
		}
		out.Checks = append(out.Checks, item)
		prepared = append(prepared, batch)
	}
	if s.baselines.dir != "" {
		if _, err := readWorkloadKey(filepath.Join(s.baselines.dir, workloadKeyFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
			out.Reasons = append(out.Reasons, fmt.Sprintf("read baseline workload key: %v", err))
		}
	}
	out.RequestUnits, out.LoadSeconds = cost.estimate()
	budget, reasons := s.previewSuiteBudget(cost.total, in.MaxRequestUnits, maxDuration)
	out.Budget, out.Reasons = budget, append(out.Reasons, reasons...)
	if out.Outcome == "blocked" || len(out.Reasons) > 0 {
		out.Outcome, out.Summary = "blocked", "The suite baseline capture is blocked. No test traffic was sent."
	}
	return out, prepared, cost.total, nil
}

func (s *service) captureSuiteBaselines(ctx context.Context, req *mcp.CallToolRequest, in RegressionSuiteInput) (*mcp.CallToolResult, SuiteBaselineResult, error) {
	out, prepared, cost, err := s.prepareSuiteBaselines(ctx, in)
	if err != nil {
		return nil, SuiteBaselineResult{}, err
	}
	if out.Outcome == "blocked" {
		out.stopCapture(out.Summary)
		return nil, out, nil
	}
	release, err := s.admitRegression(ctx, cost)
	if err != nil {
		out.Reasons = append(out.Reasons, err.Error())
		out.stopCapture("The suite baseline capture could not start. No test traffic was sent.")
		return nil, out, nil
	}
	defer release()
	stop := reportProgress(ctx, req, "suite baseline capture", cost.duration)
	defer stop()

	names := make([]string, len(prepared))
	allRuns := make([][]regressionRun, len(prepared))
	var key []byte
	for i, batch := range prepared {
		if err := ctx.Err(); err != nil {
			out.Reasons = append(out.Reasons, err.Error())
			out.stopCapture("Suite baseline capture was interrupted.")
			return nil, out, nil
		}
		item := &out.Checks[i]
		names[i] = item.BaselineName
		runErr := s.policy.CheckTarget(ctx, batch.load.cfg.URL)
		if runErr == nil && key == nil {
			key, runErr = s.suiteCaptureKey(ctx)
		}
		var runs []regressionRun
		if runErr == nil {
			runs, runErr = s.runSuiteBaselineTrials(ctx, batch, key)
		}
		result := baselineCaptureEvidence(item.BaselineName, batch, runs)
		if runErr != nil {
			result.Outcome = "inconclusive"
			result.Summary = "The baseline trial batch stopped before completion."
			result.Reasons = append(result.Reasons, regressionReason(runErr, batch.load.cfg.URL))
		}
		item.Result, item.Outcome, item.Reasons = &result, result.Outcome, result.Reasons
		if result.Outcome != "accepted" {
			out.stopCapture(fmt.Sprintf("Workload %q did not produce a usable baseline. No suite baselines were saved.", item.Name))
			return nil, out, nil
		}
		allRuns[i] = runs
	}
	if err := ctx.Err(); err != nil {
		out.Reasons = append(out.Reasons, err.Error())
		out.stopCapture("Suite baseline capture was interrupted before publication.")
		return nil, out, nil
	}
	if err := s.checkSuiteCaptureKey(key); err != nil {
		out.Reasons = append(out.Reasons, err.Error())
		out.stopCapture("The suite baselines could not be published.")
		return nil, out, nil
	}
	infos, err := s.baselines.saveSuite(ctx, names, allRuns)
	if err != nil {
		out.Reasons = append(out.Reasons, err.Error())
		out.stopCapture("The suite baselines could not be published.")
		return nil, out, nil
	}
	for i, info := range infos {
		item := &out.Checks[i]
		item.Outcome = "captured"
		item.Result.markSaved(info)
	}
	out.Outcome, out.Summary = "captured", fmt.Sprintf("Saved baselines for all %d workloads.", len(out.Checks))
	return nil, out, nil
}

func (s *service) suiteCaptureKey(ctx context.Context) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key, err := readOrCreateWorkloadKey(s.baselines.dir)
	if err != nil {
		return nil, fmt.Errorf("initialize workload fingerprint key: %w", err)
	}
	return key, nil
}

func (s *service) checkSuiteCaptureKey(key []byte) error {
	current, err := readWorkloadKey(filepath.Join(s.baselines.dir, workloadKeyFile))
	if err != nil {
		return fmt.Errorf("read baseline workload key before publication: %w", err)
	}
	if !bytes.Equal(key, current) {
		return fmt.Errorf("baseline workload key changed during suite capture")
	}
	return nil
}

func (s *service) runSuiteBaselineTrials(ctx context.Context, batch regressionBatch, key []byte) ([]regressionRun, error) {
	fingerprint, err := workloadFingerprint(key, batch.load.cfg)
	if err != nil {
		return nil, err
	}
	batch.load.fingerprint = fingerprint
	return s.runRegressionTrials(ctx, batch)
}

func (out *SuiteBaselineResult) stopCapture(summary string) {
	out.Outcome, out.Summary = "inconclusive", summary
	for i := range out.Checks {
		item := &out.Checks[i]
		switch item.Outcome {
		case "ready":
			item.Outcome = "not_run"
		case "accepted":
			item.Outcome = "not_saved"
			item.Reasons = append(item.Reasons, "suite capture requires usable evidence from every workload and successful publication")
			item.Result.Outcome = item.Outcome
			item.Result.Summary = "The trial evidence met baseline requirements. Suite capture stopped before publication."
			item.Result.Reasons = item.Reasons
		}
	}
}
