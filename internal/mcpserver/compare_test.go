package mcpserver

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/optimm/Gmeter/internal/report"
)

func TestComparisonVerdictRequiresComparableEvidence(t *testing.T) {
	for _, tc := range []struct {
		name    string
		change  func(*report.Summary)
		outcome string
		reason  string
	}{
		{"same workload", func(*report.Summary) {}, "passed", ""},
		{"slower candidate", func(s *report.Summary) { *s = baselineSummary(30 * time.Millisecond) }, "regressed", "threshold"},
		{"generator limited", func(s *report.Summary) { s.Generator.Limited = true }, "inconclusive", "generator-limited"},
		{"late sends alone", func(s *report.Summary) { s.Generator.Late = 1; s.Warnings = []string{"late dispatches"} }, "passed", ""},
		{"dropped arrivals", func(s *report.Summary) { s.Dropped = 1 }, "inconclusive", "dropped"},
		{"empty run", func(s *report.Summary) { *s = baselineSummary(0); s.Scheduled = 0; s.Corrected.Count = 0 }, "inconclusive", "no scheduled"},
		{"different rate", func(s *report.Summary) { s.TargetRPS = 100 }, "inconclusive", "target rate"},
		{"different target", func(s *report.Summary) { s.Run.URL = "http://other/" }, "inconclusive", "URL"},
		{"different profile", func(s *report.Summary) { s.Run.Profile = "1s@1,1s@3" }, "inconclusive", "load profile"},
		{"different timeout", func(s *report.Summary) { s.Run.TimeoutSeconds = 2 }, "inconclusive", "timeout"},
		{"different stream", func(s *report.Summary) { s.Run.Streaming = "server" }, "inconclusive", "stream workload"},
		{"different journey", func(s *report.Summary) { s.Journey = &report.JourneyInfo{Name: "login", Steps: 2} }, "inconclusive", "journey"},
		{"different fingerprint", func(s *report.Summary) { s.Run.WorkloadFingerprint = "different" }, "inconclusive", "fingerprints differ"},
		{"legacy fingerprint", func(s *report.Summary) { s.Run.WorkloadFingerprint = "" }, "inconclusive", "fingerprint missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, b := baselineSummary(10*time.Millisecond), baselineSummary(10*time.Millisecond)
			a.Run.Profile, b.Run.Profile = "2s@2", "2s@2"
			tc.change(&b)
			// Keep the slow candidate's setup identical while changing its latency.
			if tc.name == "slower candidate" {
				b.Run = a.Run
			}
			s := &service{runs: newRunStore()}
			_, got, err := s.compareRuns(context.Background(), nil, CompareInput{Baseline: s.runs.add(a), Candidate: s.runs.add(b)})
			if err != nil {
				t.Fatal(err)
			}
			if got.Outcome != tc.outcome || got.Pass != (tc.outcome == "passed") {
				t.Fatalf("got %+v, want %s", got, tc.outcome)
			}
			if tc.reason != "" && !strings.Contains(strings.Join(got.Reasons, ";"), tc.reason) {
				t.Fatalf("reasons %v should contain %q", got.Reasons, tc.reason)
			}
		})
	}
}

func TestComparisonGatesJourneyErrorsByFailedSession(t *testing.T) {
	a, b := baselineSummary(10*time.Millisecond), baselineSummary(10*time.Millisecond)
	a.Scheduled, b.Scheduled = 20, 20
	a.Journey = &report.JourneyInfo{Name: "checkout", Steps: 3, SessionsStarted: 20, SessionsFailed: 1}
	b.Journey = &report.JourneyInfo{Name: "checkout", Steps: 3, SessionsStarted: 20, SessionsFailed: 2}
	b.BadStatus = 6 // three failed steps each; they should count as two failed sessions.
	for _, tc := range []struct {
		limit *float64
		want  string
	}{
		{nil, "passed"},
		{ptr(0.0), "regressed"},
		{ptr(5.0), "passed"},
	} {
		s := &service{runs: newRunStore()}
		_, got, err := s.compareRuns(context.Background(), nil, CompareInput{
			Baseline: s.runs.add(a), Candidate: s.runs.add(b), ErrorThresholdPoints: tc.limit,
		})
		if err != nil || got.Outcome != tc.want || got.Regressed ||
			got.ErrorRisePoints == nil || *got.ErrorRisePoints != 5 {
			t.Fatalf("comparison = %+v, error = %v, want %s with a 5-point rise", got, err, tc.want)
		}
	}
}

func TestComparisonCannotPassWithZeroBaselineP99(t *testing.T) {
	s := &service{runs: newRunStore()}
	id := s.runs.add(baselineSummary(0))
	_, got, err := s.compareRuns(context.Background(), nil, CompareInput{Baseline: id, Candidate: id})
	if err != nil {
		t.Fatal(err)
	}
	if got.Outcome != "inconclusive" || got.Pass {
		t.Fatalf("got %+v", got)
	}
}

func TestComparisonCanFlagErrorsWhenTheCandidateHasNoLatencySamples(t *testing.T) {
	s := &service{runs: newRunStore()}
	a, b := baselineSummary(10*time.Millisecond), baselineSummary(0)
	b.Corrected.Count = 0
	b.Failed = 1
	_, got, err := s.compareRuns(context.Background(), nil, CompareInput{
		Baseline: s.runs.add(a), Candidate: s.runs.add(b), ErrorThresholdPoints: ptr(0.0),
	})
	if err != nil || got.Outcome != "regressed" || got.ErrorsRegressed == nil || !*got.ErrorsRegressed {
		t.Fatalf("comparison = %+v, error = %v, want a conclusive error regression", got, err)
	}
}

func TestComparisonRejectsInvalidThreshold(t *testing.T) {
	for _, threshold := range []float64{-1, math.NaN(), math.Inf(1)} {
		_, _, err := (&service{}).compareRuns(context.Background(), nil, CompareInput{ThresholdPct: threshold})
		if err == nil || !strings.Contains(err.Error(), "threshold_pct") {
			t.Fatalf("threshold %v: %v", threshold, err)
		}
	}
}
