package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type RegressionPlanResult struct {
	Ready        bool               `json:"ready" jsonschema:"true if the configured check can start within the current policy and budget"`
	Summary      string             `json:"summary"`
	Reasons      []string           `json:"reasons"`
	BaselineName string             `json:"baseline_name"`
	Baseline     *BaselineInfo      `json:"baseline,omitempty"`
	Environment  string             `json:"environment,omitempty"`
	Reference    *BaselineReference `json:"baseline_reference,omitempty"`
	TrialCount   int                `json:"trial_count"`
	RequestUnits *int64             `json:"request_units,omitempty" jsonschema:"scheduled request units for the entire batch, when estimated"`
	LoadSeconds  *float64           `json:"load_seconds,omitempty" jsonschema:"scheduled load duration for the entire batch before drain, when estimated"`
	Budget       BudgetStatus       `json:"budget"`
}

// PlanRegression checks the same configuration as RunRegression without
// starting load, reserving budget, or writing a baseline.
func PlanRegression(ctx context.Context, opts Options, in RegressionInput) (RegressionPlanResult, error) {
	_, out, err := newService(opts).planRegression(ctx, nil, in)
	return out, err
}

func (s *service) planRegression(ctx context.Context, _ *mcp.CallToolRequest, in RegressionInput) (*mcp.CallToolResult, RegressionPlanResult, error) {
	prepared, err := s.prepareRegressionCheck(ctx, in)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, RegressionPlanResult{}, ctxErr
	}
	budget, costErr, slotErr := s.budget.preview(prepared.batch.cost)
	out := RegressionPlanResult{
		BaselineName: in.Baseline, TrialCount: max(1, in.Trials), Budget: budget, Reasons: []string{},
		Environment: in.Environment, Reference: prepared.reference,
	}
	if prepared.reference != nil {
		out.BaselineName = prepared.reference.Baseline
	}
	if prepared.baseline.Name != "" {
		out.Baseline = &prepared.baseline.BaselineInfo
	}
	if prepared.batch.trials > 0 {
		out.RequestUnits = ptr(prepared.batch.cost.requests)
		out.LoadSeconds = ptr(prepared.batch.cost.duration.Seconds())
	}
	if err != nil {
		out.Reasons = append(out.Reasons, regressionReason(err, in.Workload.URL))
	}
	out.Reasons = append(out.Reasons, prepared.reasons...)
	if costErr != nil {
		out.Reasons = append(out.Reasons, costErr.Error())
	}
	if slotErr != nil {
		out.Reasons = append(out.Reasons, slotErr.Error())
	}
	out.Ready = len(out.Reasons) == 0
	out.Summary = "The regression check is ready. No test traffic was sent."
	if !out.Ready {
		out.Summary = prepared.summary
		if out.Summary == "" {
			out.Summary = "The regression check is blocked. No test traffic was sent."
		}
	}
	return nil, out, nil
}

func regressionReason(err error, target string) string {
	// Workload validators can quote the input URL, which may carry secrets.
	if target == "" {
		return err.Error()
	}
	return strings.ReplaceAll(err.Error(), strconv.Quote(target), "the target URL")
}

type preparedRegressionCheck struct {
	baseline  savedBaseline
	reference *BaselineReference
	batch     regressionBatch
	summary   string
	reasons   []string
}

// prepareRegressionCheck shares setup and baseline validation with execution.
// A compatibility failure carries the same reasons as an inconclusive check.
func (s *service) prepareRegressionCheck(ctx context.Context, in RegressionInput) (preparedRegressionCheck, error) {
	var prepared preparedRegressionCheck
	maxDuration, err := in.validate()
	if err != nil {
		return prepared, err
	}
	if s.baselines.dir == "" {
		return prepared, fmt.Errorf("durable baselines are disabled; start Gmeter with -baseline-dir DIR")
	}
	if (in.Baseline == "") == (in.Environment == "") {
		return prepared, fmt.Errorf("provide exactly one of baseline or environment")
	}
	name := in.Baseline
	if in.Environment != "" {
		ref, err := s.baselines.readReference(in.Environment)
		if err != nil {
			return prepared, err
		}
		prepared.reference, name = &ref, ref.Baseline
	}
	base, ok, err := s.baselines.get(name)
	if err != nil {
		return prepared, err
	}
	if !ok {
		return prepared, fmt.Errorf("no saved baseline %q", name)
	}
	prepared.baseline = base
	prepared.batch, err = s.prepareRegressionBatch(ctx, in, maxDuration)
	if err != nil {
		return prepared, err
	}
	baselineRuns := base.reports()
	if len(baselineRuns) != prepared.batch.trials {
		prepared.summary = "The requested trial count does not match the saved baseline. No test traffic was sent."
		prepared.reasons = []string{fmt.Sprintf("baseline trial count is %d and requested count is %d. Use the same trial count.", len(baselineRuns), prepared.batch.trials)}
		return prepared, nil
	}
	// Checking an existing baseline must never create a replacement key.
	key, err := readWorkloadKey(filepath.Join(s.baselines.dir, workloadKeyFile))
	if errors.Is(err, os.ErrNotExist) {
		prepared.summary = "The saved baseline's workload key is missing. No test traffic was sent."
		prepared.reasons = []string{"restore the baseline directory's .workload-key or capture a fresh baseline"}
		return prepared, nil
	}
	if err != nil {
		return prepared, fmt.Errorf("read baseline workload key: %w", err)
	}
	load := &prepared.batch.load
	load.fingerprint, err = workloadFingerprint(key, load.cfg)
	if err != nil {
		return prepared, err
	}
	compare := in.comparison()
	for _, baseline := range baselineRuns {
		if baseline.Summary.Run.WorkloadFingerprint != load.fingerprint {
			prepared.summary = "The proposed workload does not match the saved baseline. No test traffic was sent."
			prepared.reasons = []string{"workload fingerprint differs or is missing. Check the workload settings and baseline directory or capture a fresh baseline."}
			return prepared, nil
		}
		// Each baseline trial must be able to pass a comparison with itself.
		preflight, err := compareReports(baseline.Summary, baseline.Summary, compare)
		if err != nil {
			return prepared, err
		}
		if !preflight.Pass {
			prepared.summary = "The saved baseline has insufficient evidence for this gate. No test traffic was sent."
			prepared.reasons = preflight.Reasons
			if len(baselineRuns) > 1 {
				prepared.reasons = append([]string{fmt.Sprintf("baseline trial %s has insufficient evidence", baseline.RunID)}, prepared.reasons...)
			}
			return prepared, nil
		}
	}
	return prepared, nil
}
