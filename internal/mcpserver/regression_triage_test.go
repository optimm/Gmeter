package mcpserver

import (
	"testing"
	"time"

	"github.com/optimm/Gmeter/internal/report"
)

func TestRepeatedRegressionTriage(t *testing.T) {
	stageRun := func(id string, p99, first, second float64, samples uint64) regressionRun {
		summary := baselineSummary(time.Duration(p99) * time.Millisecond)
		summary.Scheduled, summary.Responses = 240, 240
		summary.Corrected.Count = 240
		summary.Stages = []report.StageSummary{
			{Profile: "15s@10", Corrected: report.Latency{P99Ms: first, Count: 120}},
			{Profile: "15s@15", Corrected: report.Latency{P99Ms: second, Count: samples}},
		}
		return regressionRun{RunID: id, Summary: summary}
	}
	baselines := []regressionRun{
		stageRun("baseline-1", 30, 20, 30, 120),
		stageRun("baseline-2", 35, 21, 35, 120),
	}
	slower := stageRun("candidate-1", 55, 20, 50, 120)
	slowerAgain := stageRun("candidate-2", 60, 20, 55, 120)
	moved := stageRun("candidate-2", 80, 80, 36, 120)
	small := stageRun("candidate-2", 65, 20, 55, minLocalizationSamples-1)
	passed := stageRun("candidate-2", 30, 20, 28, 120)
	limited := slowerAgain
	limited.Summary.Generator.Limited = true
	failed := passed
	failed.Summary.BadStatus = 120

	for _, tc := range []struct {
		name, outcome, diagnosis string
		runs                     []regressionRun
	}{
		{"consistent", "regressed", "consistent_slowdown", []regressionRun{slower, slowerAgain}},
		{"different locations", "regressed", "inconsistent_location", []regressionRun{slower, moved}},
		{"small breakdown", "regressed", "insufficient_location_evidence", []regressionRun{slower, small}},
		{"missed verdict", "inconclusive", "inconsistent_trials", []regressionRun{slower, passed}},
		{"generator limited", "inconclusive", "generator_limited", []regressionRun{slower, limited}},
		{"early stop", "inconclusive", "insufficient_evidence", []regressionRun{slower}},
		{"errors only", "regressed", "error_regression", []regressionRun{failed, failed}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := RegressionResult{TrialCount: 2}
			if err := out.compareTrials(baselines, tc.runs, CompareInput{ErrorThresholdPoints: ptr(0.0)}); err != nil {
				t.Fatal(err)
			}
			got := out.Triage
			if out.Outcome != tc.outcome || got == nil || got.Diagnosis != tc.diagnosis || got.NextAction.Kind == "" {
				t.Fatalf("want %s with %s, got %s with %+v", tc.outcome, tc.diagnosis, out.Outcome, got)
			}
			if tc.diagnosis == "consistent_slowdown" {
				if got.Location == nil || got.Location.Scope != "stage" || got.Location.Stage != 2 ||
					got.Location.MinIncreaseMs != 15 || got.Location.MaxIncreaseMs != 25 || got.P99Regressions != 4 {
					t.Fatalf("want 15–25ms p99 increase in stage 2 across four comparisons, got %+v", got)
				}
			} else if got.Location != nil {
				t.Fatalf("should withhold location for %s: %+v", tc.name, got)
			}
		})
	}
}

func TestRepeatedRegressionTriageIdentifiesAJourneyStep(t *testing.T) {
	journey := func(id string, ms int) regressionRun {
		summary := baselineSummary(time.Duration(ms) * time.Millisecond)
		summary.Journey = &report.JourneyInfo{SessionsStarted: 120}
		summary.Endpoints = []report.EndpointSummary{
			{Endpoint: "payment confirmation", Corrected: report.Latency{Count: 120, P99Ms: float64(ms)}},
		}
		return regressionRun{RunID: id, Summary: summary}
	}
	base := []regressionRun{journey("base-1", 10), journey("base-2", 11)}
	runs := []regressionRun{journey("candidate-1", 25), journey("candidate-2", 26)}
	out := RegressionResult{TrialCount: 2}
	if err := out.compareTrials(base, runs, CompareInput{}); err != nil {
		t.Fatal(err)
	}
	if out.Triage == nil || out.Triage.Location == nil || out.Triage.Location.Scope != "journey_step" ||
		out.Triage.Location.Label != "payment confirmation" || out.Triage.Location.MinIncreaseMs != 14 {
		t.Fatalf("want consistent slowdown at payment confirmation, got %+v", out.Triage)
	}
}
