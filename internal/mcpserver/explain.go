package mcpserver

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/optimm/Gmeter/internal/report"
	"github.com/optimm/Gmeter/internal/runner"
)

type ExplainInput struct {
	RunInput
	Baseline             string   `json:"baseline,omitempty" jsonschema:"optional run ID or saved baseline name for a regression comparison"`
	ThresholdPct         float64  `json:"threshold_pct,omitempty" jsonschema:"allowed corrected p99 increase in percent when comparing; default 20"`
	ErrorThresholdPoints *float64 `json:"error_threshold_points,omitempty" jsonschema:"optional allowed error rate rise in percentage points when comparing; zero allows no rise"`
}

type ExplainResult struct {
	RunID      string                 `json:"run_id"`
	State      string                 `json:"state"`
	Diagnosis  string                 `json:"diagnosis" jsonschema:"generator_limited, late_dispatch, regression, insufficient_evidence, or no_issue_detected"`
	Summary    string                 `json:"summary"`
	Evidence   *RunEvidence           `json:"evidence,omitempty"`
	Comparison *ExplanationComparison `json:"comparison,omitempty"`
	NextAction SuggestedAction        `json:"next_action"`
}

type SuggestedAction struct {
	Kind   string `json:"kind"`
	Detail string `json:"detail"`
}

type RunEvidence struct {
	ArrivalUnit       string   `json:"arrival_unit" jsonschema:"requests or journey sessions"`
	Scheduled         uint64   `json:"scheduled"`
	Dropped           uint64   `json:"dropped"`
	Failed            uint64   `json:"failed"`
	BadStatus         uint64   `json:"bad_status"`
	FailedSessions    *uint64  `json:"failed_sessions,omitempty"`
	TimerSamples      uint64   `json:"timer_samples" jsonschema:"scheduler wakes timed; zero may mean that the sample count was not recorded"`
	TimerLagP99Ms     *float64 `json:"timer_lag_p99_ms,omitempty"`
	TimerLimitMs      float64  `json:"timer_limit_ms"`
	LateDispatches    uint64   `json:"late_dispatches"`
	LateDispatchPct   *float64 `json:"late_dispatch_pct,omitempty" jsonschema:"share of scheduled arrivals the scheduler reached late, in percent"`
	QueueSamples      uint64   `json:"queue_samples,omitempty"`
	QueueP99Ms        *float64 `json:"queue_p99_ms,omitempty" jsonschema:"p99 delay from intended send to send for requests that recorded a queue phase"`
	ResponseWaitP99Ms *float64 `json:"response_wait_p99_ms,omitempty" jsonschema:"p99 time from request written to first response byte, when available"`
	CorrectedSamples  uint64   `json:"corrected_samples"`
	CorrectedP99Ms    *float64 `json:"corrected_p99_ms,omitempty"`
	ServiceP99Ms      *float64 `json:"service_p99_ms,omitempty" jsonschema:"p99 from send to completion, including transport and response time"`
}

type ExplanationComparison struct {
	Baseline             string         `json:"baseline"`
	Outcome              string         `json:"outcome"`
	Reasons              []string       `json:"reasons"`
	P99ChangePct         *float64       `json:"p99_change_pct,omitempty"`
	ThresholdPct         float64        `json:"threshold_pct"`
	ErrorRisePoints      *float64       `json:"error_rise_points,omitempty"`
	ErrorThresholdPoints *float64       `json:"error_threshold_points,omitempty"`
	LargestP99Increase   *LatencyChange `json:"largest_p99_increase,omitempty"`
}

type LatencyChange struct {
	Scope            string  `json:"scope" jsonschema:"stage or journey_step"`
	Label            string  `json:"label"`
	Stage            int     `json:"stage,omitempty" jsonschema:"one-based position of the stage in the load profile"`
	BaselineP99Ms    float64 `json:"baseline_p99_ms"`
	CandidateP99Ms   float64 `json:"candidate_p99_ms"`
	IncreaseMs       float64 `json:"increase_ms"`
	BaselineSamples  uint64  `json:"baseline_samples"`
	CandidateSamples uint64  `json:"candidate_samples"`
}

func (s *service) explainRun(_ context.Context, _ *mcp.CallToolRequest, in ExplainInput) (*mcp.CallToolResult, ExplainResult, error) {
	compare := CompareInput{Baseline: in.Baseline, Candidate: in.RunID, ThresholdPct: in.ThresholdPct, ErrorThresholdPoints: in.ErrorThresholdPoints}
	if err := validateCompareThresholds(compare); err != nil {
		return nil, ExplainResult{}, err
	}
	if in.Baseline == "" && (in.ThresholdPct != 0 || in.ErrorThresholdPoints != nil) {
		return nil, ExplainResult{}, fmt.Errorf("comparison thresholds require baseline")
	}

	entry, ok, err := s.runs.lookup(in.RunID, false)
	if err != nil {
		return nil, ExplainResult{}, err
	}
	if !ok {
		return nil, ExplainResult{}, fmt.Errorf("no run %q", in.RunID)
	}
	out := ExplainResult{RunID: entry.ID, State: entry.State}
	if entry.Report == nil {
		if entry.State == runRunning || entry.State == runCanceling {
			out.find("insufficient_evidence", "The run is still in progress.", "wait_for_completion", "Check get_run after the test stops.")
		} else {
			out.find("insufficient_evidence", "The run ended without a report.", "check_run_status", "Read the reason from get_run before planning a replacement test.")
		}
		return nil, out, nil
	}

	var baselineLimited bool
	run := *entry.Report
	out.Evidence = evidenceOf(run)
	if in.Baseline != "" {
		sum, ok, err := s.comparisonRun(in.Baseline)
		if err != nil {
			return nil, ExplainResult{}, err
		}
		if !ok {
			return nil, ExplainResult{}, fmt.Errorf("no report for run or saved baseline %q", in.Baseline)
		}
		baselineLimited = sum.Generator.Limited
		c, err := compareReports(sum, run, compare)
		if err != nil {
			return nil, ExplainResult{}, err
		}
		out.addComparison(c, sum, run)
	}
	out.diagnose(run, baselineLimited)
	return nil, out, nil
}

func (out *ExplainResult) addComparison(c Comparison, baseline, candidate report.Summary) {
	out.Comparison = &ExplanationComparison{
		Baseline: c.Baseline, Outcome: c.Outcome, Reasons: c.Reasons,
		P99ChangePct: c.P99ChangePct, ThresholdPct: c.ThresholdPct,
		ErrorRisePoints: c.ErrorRisePoints, ErrorThresholdPoints: c.ErrorThresholdPoints,
	}
	if c.Outcome == "regressed" && c.Regressed && baseline.Corrected.Count > 0 && candidate.Corrected.Count > 0 {
		out.Comparison.LargestP99Increase = largestP99Increase(baseline, candidate)
	}
}

func (out *ExplainResult) find(diagnosis, summary, action, detail string) {
	out.Diagnosis, out.Summary = diagnosis, summary
	out.NextAction = SuggestedAction{Kind: action, Detail: detail}
}

func evidenceOf(run report.Summary) *RunEvidence {
	e := &RunEvidence{
		ArrivalUnit: "requests", Scheduled: run.Scheduled, Dropped: run.Dropped, Failed: run.Failed, BadStatus: run.BadStatus,
		TimerSamples: run.Generator.TimerSamples, TimerLimitMs: float64(report.TimerLagWarn) / float64(time.Millisecond),
		LateDispatches: run.Generator.Late, CorrectedSamples: run.Corrected.Count,
	}
	if run.Journey != nil {
		e.ArrivalUnit = "sessions"
		e.FailedSessions = &run.Journey.SessionsFailed
	}
	if e.TimerSamples > 0 || run.Generator.TimerLagP99Ms > 0 {
		e.TimerLagP99Ms = finite(run.Generator.TimerLagP99Ms)
	}
	if run.Scheduled > 0 {
		e.LateDispatchPct = finite(100 * float64(run.Generator.Late) / float64(run.Scheduled))
	}
	if run.Corrected.Count > 0 {
		e.CorrectedP99Ms = finite(run.Corrected.P99Ms)
	}
	if run.Service.Count > 0 {
		e.ServiceP99Ms = finite(run.Service.P99Ms)
	}
	for _, phase := range run.Phases {
		if phase.Count == 0 {
			continue
		}
		switch phase.Phase {
		case "queue":
			e.QueueSamples, e.QueueP99Ms = phase.Count, finite(phase.P99Ms)
		case "wait":
			e.ResponseWaitP99Ms = finite(phase.P99Ms)
		}
	}
	return e
}

func (out *ExplainResult) diagnose(run report.Summary, baselineLimited bool) {
	e := out.Evidence
	late := e.LateDispatchPct != nil && *e.LateDispatchPct > 100*runner.LateWarnFraction ||
		e.QueueP99Ms != nil && *e.QueueP99Ms > float64(runner.LateDispatchTolerance)/float64(time.Millisecond)
	switch {
	case run.Run.Incomplete:
		out.find("insufficient_evidence", "The report is partial.", "complete_a_run", "Complete a new run with the planned workload before making a decision.")
	case run.Generator.Limited:
		out.find("generator_limited", "Gmeter's measured timer lag crossed its warning threshold.", "rerun_at_lower_rate", "Try a lower rate or a quieter generator. For a baseline comparison, repeat both runs at matching settings.")
	case out.Comparison != nil && out.Comparison.Outcome == "regressed":
		c := out.Comparison
		summary := "The candidate exceeded a regression threshold: " + strings.Join(c.Reasons, "; ") + "."
		switch {
		case c.LargestP99Increase != nil:
			change := c.LargestP99Increase
			location := fmt.Sprintf("journey step %q", change.Label)
			if change.Scope == "stage" {
				location = fmt.Sprintf("stage %d (%s)", change.Stage, change.Label)
			}
			out.find("regression", summary, "inspect_regression_location", "Inspect timing and server metrics for "+location+" first.")
		case c.ErrorThresholdPoints != nil && c.ErrorRisePoints != nil && *c.ErrorRisePoints > *c.ErrorThresholdPoints:
			out.find("regression", summary, "inspect_error_breakdown", "Compare failed requests, bad statuses, or failed sessions with the baseline.")
		default:
			out.find("regression", summary, "inspect_latency_breakdown", "Compare response timing and server metrics with the baseline.")
		}
	case out.Comparison != nil && out.Comparison.Outcome == "inconclusive":
		if baselineLimited {
			out.find("insufficient_evidence", "The baseline was generator-limited.", "recapture_baseline", "Repeat the baseline when the generator can keep up, using the same workload as the candidate.")
		} else {
			out.find("insufficient_evidence", "The comparison is inconclusive.", "resolve_comparison_reasons", "Resolve the comparison reasons before deciding whether the candidate regressed.")
		}
	case run.Dropped > 0:
		out.find("insufficient_evidence", "Gmeter did not send all scheduled arrivals.", "investigate_dropped_arrivals", "Check worker availability and response timing before trying the workload again.")
	case late:
		summary := "The report shows late dispatch or queueing. Busy workers or generator saturation could contribute."
		if e.TimerLagP99Ms != nil && *e.TimerLagP99Ms <= e.TimerLimitMs {
			summary = "The report shows late dispatch or queueing while sampled timer lag p99 stayed within its warning threshold. Slow replies can keep workers busy."
		}
		out.find("late_dispatch", summary, "check_worker_utilization", "Check whether workers were waiting on slow replies or hitting a client or connection limit. Use response timing as a clue.")
	case run.Scheduled == 0 || e.CorrectedSamples == 0:
		out.find("insufficient_evidence", "The run has no usable latency samples.", "inspect_request_outcomes", "Check the recorded errors and whether the schedule produced arrivals.")
	case run.Failed > 0 || run.BadStatus > 0 || run.Journey != nil && run.Journey.SessionsFailed > 0:
		out.find("insufficient_evidence", "The run recorded failures and the timing evidence does not establish their cause.", "inspect_error_breakdown", "Review transport errors, response statuses, or failed journey steps in the full report.")
	default:
		out.find("no_issue_detected", "The available report shows no issue in these checks.", "no_follow_up", "Use the run report or compare it with a matching baseline if you need a regression verdict.")
	}
}

// A p99 computed from fewer than 100 samples is effectively an extreme
// observation. Do not use that slice to point the agent at a location.
const minLocalizationSamples = 100

func largestP99Increase(base, candidate report.Summary) *LatencyChange {
	var best *LatencyChange
	consider := func(scope, label string, stage int, a, b report.Latency) {
		if a.Count < minLocalizationSamples || b.Count < minLocalizationSamples ||
			a.P99Ms <= 0 || b.P99Ms <= a.P99Ms {
			return
		}
		delta := b.P99Ms - a.P99Ms
		if finite(delta) == nil || best != nil && delta <= best.IncreaseMs {
			return
		}
		best = &LatencyChange{
			Scope: scope, Label: label, Stage: stage, BaselineP99Ms: a.P99Ms, CandidateP99Ms: b.P99Ms,
			IncreaseMs: delta, BaselineSamples: a.Count, CandidateSamples: b.Count,
		}
	}
	if base.Journey != nil && candidate.Journey != nil {
		steps := make(map[string]report.Latency, len(base.Endpoints))
		for _, step := range base.Endpoints {
			steps[step.Endpoint] = step.Corrected
		}
		for _, step := range candidate.Endpoints {
			consider("journey_step", step.Endpoint, 0, steps[step.Endpoint], step.Corrected)
		}
	}
	if best != nil || len(base.Stages) < 2 || len(base.Stages) != len(candidate.Stages) {
		return best
	}
	for i, a := range base.Stages {
		b := candidate.Stages[i]
		if a.Profile == b.Profile {
			consider("stage", a.Profile, i+1, a.Corrected, b.Corrected)
		}
	}
	return best
}
