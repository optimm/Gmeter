package mcpserver

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const maxSuiteChecks = 10

type RegressionSuiteInput struct {
	Checks          []RegressionSuiteCheck `json:"checks" jsonschema:"one to ten named regression checks, run in order"`
	MaxRequestUnits int64                  `json:"max_request_units" jsonschema:"maximum scheduled request units for the whole suite"`
	MaxLoadDuration string                 `json:"max_load_duration" jsonschema:"maximum scheduled load time for the whole suite, such as 30s"`
	Environment     string                 `json:"environment,omitempty" jsonschema:"use the suite baselines promoted for this environment; omit baseline and environment within each check"`
	ExpectedCommit  string                 `json:"expected_commit,omitempty" jsonschema:"optional full Git commit ID that the suite promotion must match"`
}

type RegressionSuiteCheck struct {
	Name  string          `json:"name" jsonschema:"unique name for this workload, such as checkout"`
	Check RegressionInput `json:"check" jsonschema:"the same configuration used by check_regression"`
}

type RegressionSuiteResult struct {
	Outcome      string                       `json:"outcome" jsonschema:"ready or blocked for a preview, passed, regressed or inconclusive for a run"`
	Summary      string                       `json:"summary"`
	Reasons      []string                     `json:"reasons"`
	RequestUnits *int64                       `json:"request_units,omitempty"`
	LoadSeconds  *float64                     `json:"load_seconds,omitempty"`
	Budget       BudgetStatus                 `json:"budget" jsonschema:"shared budget at preflight, before suite admission"`
	Checks       []RegressionSuiteCheckResult `json:"checks"`
	Reference    *SuiteReference              `json:"suite_reference,omitempty"`
}

type RegressionSuiteCheckResult struct {
	Name         string             `json:"name"`
	Outcome      string             `json:"outcome"`
	Reasons      []string           `json:"reasons,omitempty"`
	Baseline     *BaselineInfo      `json:"baseline,omitempty"`
	Reference    *BaselineReference `json:"baseline_reference,omitempty"`
	RequestUnits *int64             `json:"request_units,omitempty"`
	LoadSeconds  *float64           `json:"load_seconds,omitempty"`
	TrialCount   int                `json:"trial_count"`
	Result       *RegressionResult  `json:"result,omitempty"`
}

// PlanRegressionSuite previews a suite without traffic or reservations.
func PlanRegressionSuite(ctx context.Context, opts Options, in RegressionSuiteInput) (RegressionSuiteResult, error) {
	_, out, err := newService(opts).planRegressionSuite(ctx, nil, in)
	return out, err
}

// RunRegressionSuite runs the same bounded suite as the MCP tool.
func RunRegressionSuite(ctx context.Context, opts Options, in RegressionSuiteInput) (RegressionSuiteResult, error) {
	_, out, err := newService(opts).checkRegressionSuite(ctx, nil, in)
	return out, err
}

func (s *service) planRegressionSuite(ctx context.Context, _ *mcp.CallToolRequest, in RegressionSuiteInput) (*mcp.CallToolResult, RegressionSuiteResult, error) {
	out, _, _, err := s.prepareRegressionSuite(ctx, in)
	return nil, out, err
}

func (s *service) prepareRegressionSuite(ctx context.Context, in RegressionSuiteInput) (RegressionSuiteResult, []preparedRegressionCheck, loadCost, error) {
	maxDuration, err := in.validate()
	if err != nil {
		return RegressionSuiteResult{}, nil, loadCost{}, err
	}
	out := RegressionSuiteResult{
		Outcome: "ready", Summary: "Every workload is ready. No test traffic was sent.",
		Reasons: []string{}, Checks: make([]RegressionSuiteCheckResult, 0, len(in.Checks)),
	}
	reference, baselines, err := s.resolveSuiteBaselines(in)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return RegressionSuiteResult{}, nil, loadCost{}, ctxErr
	}
	out.Reference = reference
	if err != nil {
		out.Outcome, out.Summary = "blocked", "The suite is blocked. No test traffic was sent."
		out.Reasons = append(out.Reasons, err.Error())
		out.Budget, _, _ = s.budget.preview(loadCost{})
		for _, check := range in.Checks {
			out.Checks = append(out.Checks, RegressionSuiteCheckResult{
				Name: check.Name, Outcome: "blocked", TrialCount: max(1, check.Check.Trials),
			})
		}
		return out, nil, loadCost{}, nil
	}
	prepared := make([]preparedRegressionCheck, 0, len(in.Checks))
	var cost regressionSuiteCost
	for _, check := range in.Checks {
		cfg := check.Check
		if reference != nil {
			cfg.Baseline = baselines[check.Name]
		}
		p, err := s.prepareRegressionCheck(ctx, cfg)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return RegressionSuiteResult{}, nil, loadCost{}, ctxErr
		}
		item := RegressionSuiteCheckResult{
			Name: check.Name, Outcome: "ready", Reference: p.reference, TrialCount: max(1, check.Check.Trials),
			Reasons: p.reasons,
		}
		if err != nil {
			item.Reasons = append(item.Reasons, regressionReason(err, check.Check.Workload.URL))
		}
		if p.baseline.Name != "" {
			item.Baseline = &p.baseline.BaselineInfo
		}
		item.RequestUnits, item.LoadSeconds, err = cost.add(p.batch)
		if err != nil {
			return RegressionSuiteResult{}, nil, loadCost{}, err
		}
		if len(item.Reasons) > 0 {
			item.Outcome = "blocked"
			out.Outcome = "blocked"
		}
		out.Checks = append(out.Checks, item)
		prepared = append(prepared, p)
	}

	out.RequestUnits, out.LoadSeconds = cost.estimate()
	budget, reasons := s.previewSuiteBudget(cost.total, in.MaxRequestUnits, maxDuration)
	out.Budget, out.Reasons = budget, append(out.Reasons, reasons...)
	if out.Outcome == "blocked" || len(out.Reasons) > 0 {
		out.Outcome, out.Summary = "blocked", "The suite is blocked. No test traffic was sent."
	}
	return out, prepared, cost.total, nil
}

// Resolve the promotion once so every workload uses the same release snapshot.
func (s *service) resolveSuiteBaselines(in RegressionSuiteInput) (*SuiteReference, map[string]string, error) {
	if in.ExpectedCommit != "" {
		if in.Environment == "" {
			return nil, nil, fmt.Errorf("suite expected_commit requires a suite environment")
		}
		if !fullCommitID(in.ExpectedCommit) {
			return nil, nil, fmt.Errorf("suite expected_commit must be the full 40- or 64-character hexadecimal Git commit ID")
		}
	}
	if in.Environment == "" {
		return nil, nil, nil
	}
	for _, check := range in.Checks {
		if check.Check.Baseline != "" || check.Check.Environment != "" {
			return nil, nil, fmt.Errorf("check %q must omit baseline and environment when a suite environment is set", check.Name)
		}
	}
	ref, err := s.baselines.getSuiteReference(in.Environment)
	if err != nil {
		return nil, nil, err
	}
	if in.ExpectedCommit != "" && !strings.EqualFold(in.ExpectedCommit, ref.Commit) {
		return &ref, nil, fmt.Errorf("suite promotion for environment %q has commit %s, expected %s", in.Environment, ref.Commit, in.ExpectedCommit)
	}
	baselines := make(map[string]string, len(ref.Checks))
	for _, check := range ref.Checks {
		baselines[check.Name] = check.Baseline
	}
	requested := make(map[string]bool, len(in.Checks))
	var unpromoted, missing []string
	for _, check := range in.Checks {
		requested[check.Name] = true
		if _, ok := baselines[check.Name]; !ok {
			unpromoted = append(unpromoted, check.Name)
		}
	}
	for _, check := range ref.Checks {
		if !requested[check.Name] {
			missing = append(missing, check.Name)
		}
	}
	if len(unpromoted) > 0 || len(missing) > 0 {
		return &ref, nil, fmt.Errorf("suite check names do not match the promotion for environment %q (unpromoted checks %q, missing promoted checks %q)", in.Environment, unpromoted, missing)
	}
	return &ref, baselines, nil
}

type regressionSuiteCost struct {
	total      loadCost
	incomplete bool
}

func (c *regressionSuiteCost) add(batch regressionBatch) (*int64, *float64, error) {
	if batch.trials == 0 {
		c.incomplete = true
		return nil, nil, nil
	}
	if batch.cost.requests > math.MaxInt64-c.total.requests || batch.cost.duration > time.Duration(math.MaxInt64)-c.total.duration {
		return nil, nil, fmt.Errorf("the scheduled regression suite is too large to estimate")
	}
	c.total.requests += batch.cost.requests
	c.total.duration += batch.cost.duration
	return ptr(batch.cost.requests), ptr(batch.cost.duration.Seconds()), nil
}

func (c regressionSuiteCost) estimate() (*int64, *float64) {
	if c.incomplete {
		return nil, nil
	}
	return ptr(c.total.requests), ptr(c.total.duration.Seconds())
}

func (s *service) previewSuiteBudget(cost loadCost, maxRequests int64, maxDuration time.Duration) (BudgetStatus, []string) {
	var reasons []string
	if cost.requests > maxRequests || cost.duration > maxDuration {
		reasons = append(reasons, fmt.Sprintf("estimated workload costs total %d request units and %v of scheduled load, above the suite limits of %d request units and %v",
			cost.requests, cost.duration, maxRequests, maxDuration))
	}
	budget, costErr, slotErr := s.budget.preview(cost)
	if costErr != nil {
		reasons = append(reasons, costErr.Error())
	}
	if slotErr != nil {
		reasons = append(reasons, slotErr.Error())
	}
	return budget, reasons
}

func (s *service) checkRegressionSuite(ctx context.Context, req *mcp.CallToolRequest, in RegressionSuiteInput) (*mcp.CallToolResult, RegressionSuiteResult, error) {
	out, prepared, cost, err := s.prepareRegressionSuite(ctx, in)
	if err != nil {
		return nil, RegressionSuiteResult{}, err
	}
	if out.Outcome == "blocked" {
		out.Outcome = "inconclusive"
		return nil, out, nil
	}
	release, err := s.admitRegression(ctx, cost)
	if err != nil {
		out.Outcome, out.Summary = "inconclusive", "The suite could not start. No test traffic was sent."
		out.Reasons = append(out.Reasons, err.Error())
		return nil, out, nil
	}
	defer release()
	stop := reportProgress(ctx, req, "regression suite", cost.duration)
	defer stop()

	passed, regressed := 0, 0
	for i, check := range in.Checks {
		item := &out.Checks[i]
		if ctxErr := ctx.Err(); ctxErr != nil {
			item.Outcome, item.Reasons = "not_run", []string{ctxErr.Error()}
			continue
		}
		s.runSuiteCheck(ctx, check.Check, prepared[i], item)
		switch item.Outcome {
		case "passed":
			passed++
		case "regressed":
			regressed++
		}
	}
	switch {
	case regressed > 0:
		out.Outcome = "regressed"
		out.Summary = fmt.Sprintf("%d of %d workloads regressed.", regressed, len(in.Checks))
	case passed == len(in.Checks):
		out.Outcome, out.Summary = "passed", "Every workload passed."
	default:
		out.Outcome, out.Summary = "inconclusive", "The suite did not establish a verdict for every workload."
	}
	return nil, out, nil
}

func (s *service) runSuiteCheck(ctx context.Context, in RegressionInput, p preparedRegressionCheck, item *RegressionSuiteCheckResult) {
	target := p.batch.load.cfg.URL
	if err := s.policy.CheckTarget(ctx, target); err != nil {
		item.Outcome, item.Reasons = "inconclusive", []string{regressionReason(err, target)}
		return
	}
	runs, runErr := s.runRegressionTrials(ctx, p.batch)
	if runErr != nil {
		item.Outcome, item.Reasons = "inconclusive", []string{regressionReason(runErr, target)}
		if len(runs) == 0 {
			return
		}
	}
	result, err := p.compareRuns(runs, in.comparison())
	if err != nil {
		item.Outcome, item.Reasons = "inconclusive", []string{regressionReason(err, target)}
		return
	}
	item.Outcome, item.Result = result.Outcome, &result
}

func (in RegressionSuiteInput) validate() (time.Duration, error) {
	if len(in.Checks) == 0 || len(in.Checks) > maxSuiteChecks {
		return 0, fmt.Errorf("a regression suite must have between 1 and %d checks", maxSuiteChecks)
	}
	if in.MaxRequestUnits <= 0 {
		return 0, fmt.Errorf("suite max_request_units must be positive")
	}
	duration, err := time.ParseDuration(in.MaxLoadDuration)
	if err != nil || duration <= 0 {
		return 0, fmt.Errorf("suite max_load_duration must be a positive duration such as 30s")
	}
	seen := make(map[string]bool, len(in.Checks))
	for _, check := range in.Checks {
		name := strings.TrimSpace(check.Name)
		if name == "" || seen[name] {
			return 0, fmt.Errorf("every regression suite check needs a unique non-empty name")
		}
		seen[name] = true
	}
	return duration, nil
}
