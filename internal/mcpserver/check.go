package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/optimm/Gmeter"
)

// SLOInput is what the check_slo tool takes: a load, and the target to judge it by.
type SLOInput struct {
	LoadTestInput
	SLO          string  `json:"slo" jsonschema:"the target to meet, as quantile=latency: p99=50ms, or p99.9=200ms"`
	MaxErrorRate float64 `json:"max_error_rate,omitempty" jsonschema:"the share of requests that may fail or get a bad status, or journey sessions with a failed step, as a fraction: 0.01 allows 1%; default none"`
}

// SLOResult is what check_slo returns.
type SLOResult struct {
	Summary  string         `json:"summary"`
	Outcome  string         `json:"outcome" jsonschema:"met, missed or inconclusive for the requested workload"`
	Evidence SLOEvidence    `json:"evidence"`
	Pass     bool           `json:"pass"`
	Reasons  []string       `json:"reasons" jsonschema:"why the target was missed or could not be judged; empty on a pass"`
	Run      LoadTestResult `json:"run" jsonschema:"the run it was judged on"`
}

// SLOEvidence records the workload that could actually be judged. Starts are
// attributed to the stage in which each request or session was due.
type SLOEvidence struct {
	Unit           string   `json:"unit" jsonschema:"requests or journey sessions"`
	TargetRate     float64  `json:"target_rate" jsonschema:"configured average per second"`
	WindowSeconds  float64  `json:"window_seconds"`
	Planned        uint64   `json:"planned" jsonschema:"realized schedule including dropped arrivals"`
	StartedInStage uint64   `json:"started_in_stage" jsonschema:"arrivals workers started before their own stage ended"`
	StartedRate    float64  `json:"started_rate" jsonschema:"started_in_stage divided by the planned window in seconds"`
	Quantile       float64  `json:"quantile"`
	LatencyLimitMs float64  `json:"latency_limit_ms"`
	LatencyUnit    string   `json:"latency_unit" jsonschema:"request or journey step"`
	LatencySamples uint64   `json:"latency_samples"`
	ObservedMs     *float64 `json:"observed_ms,omitempty" jsonschema:"corrected latency at the requested quantile when samples exist"`
	ErrorRate      float64  `json:"error_rate" jsonschema:"failed requests plus bad statuses per scheduled request, or sessions with a failed step per scheduled journey session"`
	ErrorCount     uint64   `json:"error_count"`
	ErrorDenom     uint64   `json:"error_denominator"`
	MaxErrorRate   float64  `json:"max_error_rate"`
}

const checkDescription = `Check a latency and error target for the requested workload.
Read outcome first: met or missed judges the target; inconclusive means the run could not establish it.
Evidence gives the scheduled and measured load, corrected latency at the requested quantile and error budget.
Pass is true only for met. The full run is available under run.run_id.`

func (s *service) checkSLO(ctx context.Context, req *mcp.CallToolRequest, in SLOInput) (*mcp.CallToolResult, SLOResult, error) {
	slo, err := parseSLO(in.SLO, in.MaxErrorRate)
	if err != nil {
		return nil, SLOResult{}, err
	}
	run, res, err := s.runLoad(ctx, req, in.LoadTestInput)
	if err != nil {
		return nil, SLOResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return nil, SLOResult{}, err
	}
	window, started := res.LoadWindow()
	e := SLOEvidence{
		Unit: "requests", TargetRate: run.TargetRPS, WindowSeconds: window.Seconds(),
		Planned: run.Scheduled + run.Dropped, StartedInStage: started,
		Quantile: slo.Quantile, LatencyLimitMs: float64(slo.Latency) / float64(time.Millisecond),
		LatencyUnit: "request", LatencySamples: res.LatencySamples(), ErrorRate: res.ErrorRate(), MaxErrorRate: slo.MaxErrorRate,
		ErrorCount: run.Failed + run.BadStatus, ErrorDenom: run.Scheduled,
	}
	if run.Journey != nil {
		e.Unit = "sessions"
		e.LatencyUnit = "journey step"
		e.ErrorCount = run.Journey.SessionsFailed
		e.ErrorDenom = run.Journey.SessionsStarted
	}
	if window > 0 {
		e.StartedRate = float64(started) / window.Seconds()
	}
	if e.LatencySamples > 0 {
		ms := float64(res.Corrected(slo.Quantile)) / float64(time.Millisecond)
		e.ObservedMs = &ms
	}
	out, err := judgeSLO(in.SLO, run, e, res.Meets(slo))
	return nil, out, err
}

func judgeSLO(target string, run LoadTestResult, e SLOEvidence, assessment error) (SLOResult, error) {
	if assessment != nil && !errors.Is(assessment, gmeter.ErrTargetMissed) {
		return SLOResult{}, assessment
	}
	out := SLOResult{Run: run, Evidence: e, Reasons: []string{}}
	if run.GeneratorLimited {
		reason := run.GeneratorReason
		if reason == "" {
			reason = "the load generator could not keep time"
		}
		out.Reasons = append(out.Reasons, reason)
	}
	if e.Planned == 0 {
		out.Reasons = append(out.Reasons, "the schedule produced no arrivals")
	} else if e.StartedInStage < e.Planned {
		out.Reasons = append(out.Reasons, fmt.Sprintf("workers started %d of %d planned %s within their stages", e.StartedInStage, e.Planned, e.Unit))
	}
	if run.Dropped > 0 {
		out.Reasons = append(out.Reasons, fmt.Sprintf("%d planned %s were never dispatched", run.Dropped, e.Unit))
	}
	if e.LatencySamples == 0 && e.ErrorRate <= e.MaxErrorRate {
		out.Reasons = append(out.Reasons, "no corrected latency samples")
	}
	switch {
	case len(out.Reasons) > 0:
		out.Outcome = "inconclusive"
		out.Summary = fmt.Sprintf("Inconclusive for %s: %s.", target, strings.Join(out.Reasons, "; "))
	case assessment != nil:
		out.Outcome = "missed"
		out.Reasons = strings.Split(strings.TrimPrefix(assessment.Error(), gmeter.ErrTargetMissed.Error()+": "), "; ")
		out.Summary = fmt.Sprintf("Missed %s: %s.", target, strings.Join(out.Reasons, "; "))
	default:
		out.Outcome, out.Pass = "met", true
		out.Summary = fmt.Sprintf("Met %s: corrected p%.6g %.3gms over %d latency samples.", target, e.Quantile*100, *e.ObservedMs, e.LatencySamples)
	}
	return out, nil
}
