package mcpserver

import "fmt"

type RegressionTriage struct {
	Diagnosis        string            `json:"diagnosis"`
	Summary          string            `json:"summary"`
	NextAction       SuggestedAction   `json:"next_action"`
	Comparisons      int               `json:"comparisons"`
	P99Regressions   int               `json:"p99_regressions"`
	ErrorRegressions int               `json:"error_regressions"`
	Location         *RepeatedSlowdown `json:"location,omitempty"`
}

type RepeatedSlowdown struct {
	Scope         string  `json:"scope" jsonschema:"stage or journey_step"`
	Label         string  `json:"label"`
	Stage         int     `json:"stage,omitempty"`
	MinIncreaseMs float64 `json:"min_increase_ms"`
	MaxIncreaseMs float64 `json:"max_increase_ms"`
}

func (out *RegressionResult) triageTrials(runs []regressionRun) *RegressionTriage {
	result := &RegressionTriage{}
	var location *RepeatedSlowdown
	var passed, regressed, localized int
	var conflictingLocations bool
	for _, trial := range out.Trials {
		for _, pair := range trial.Comparisons {
			result.Comparisons++
			switch pair.Outcome {
			case "passed":
				passed++
			case "regressed":
				regressed++
			}
			if pair.ErrorsRegressed {
				result.ErrorRegressions++
			}
			if pair.P99Regressed {
				result.P99Regressions++
			}
			change := pair.LargestP99Increase
			if change == nil {
				continue
			}
			localized++
			switch {
			case location == nil:
				location = &RepeatedSlowdown{
					Scope: change.Scope, Label: change.Label, Stage: change.Stage,
					MinIncreaseMs: change.IncreaseMs, MaxIncreaseMs: change.IncreaseMs,
				}
			case location.Scope != change.Scope || location.Label != change.Label || location.Stage != change.Stage:
				conflictingLocations = true
			default:
				location.MinIncreaseMs = min(location.MinIncreaseMs, change.IncreaseMs)
				location.MaxIncreaseMs = max(location.MaxIncreaseMs, change.IncreaseMs)
			}
		}
	}

	for _, run := range runs {
		if run.Summary.Generator.Limited {
			return result.describe("generator_limited", "The load generator fell behind in at least one candidate trial.",
				"check_generator", "Review scheduler lag and generator capacity before using the timing comparisons.")
		}
	}
	if len(runs) != out.TrialCount {
		return result.describe("insufficient_evidence", "The batch ended before every trial returned a report.",
			"inspect_unfinished_trials", "Check why the batch stopped before drawing a conclusion.")
	}
	if out.Outcome == "inconclusive" {
		if passed > 0 && regressed > 0 {
			return result.describe("inconsistent_trials", "Some comparisons passed and others regressed.",
				"compare_trial_evidence", "Check which trials diverged and review their timing and error evidence.")
		}
		return result.describe("insufficient_evidence", "At least one comparison lacked usable evidence.",
			"resolve_comparison_reasons", "Review the per-trial reasons before drawing a conclusion.")
	}
	switch {
	case localized == result.Comparisons && location != nil && !conflictingLocations:
		result.Location = location
		where := fmt.Sprintf("journey step %q", location.Label)
		if location.Stage > 0 {
			where = fmt.Sprintf("stage %d (%s)", location.Stage, location.Label)
		}
		return result.describe("consistent_slowdown", "The largest corrected p99 increase was at "+where+" in every comparison.",
			"inspect_regression_location", "Inspect timing and server metrics for "+where+" first.")
	case result.ErrorRegressions == result.Comparisons && result.P99Regressions < result.Comparisons:
		return result.describe("error_regression", "Every comparison exceeded the error threshold.",
			"inspect_error_breakdown", "Compare failed requests, response statuses, or failed journey steps across trials.")
	case conflictingLocations:
		return result.describe("inconsistent_location", "The largest corrected p99 increase occurred at different locations across comparisons.",
			"compare_trial_breakdowns", "Compare the reported stages or steps across trials before choosing where to investigate.")
	default:
		return result.describe("insufficient_location_evidence", "The trials established a regression without enough consistent stage or step evidence to locate it.",
			"inspect_trial_evidence", "Review the overall latency and error evidence for each trial.")
	}
}

func (t *RegressionTriage) describe(diagnosis, summary, action, detail string) *RegressionTriage {
	t.Diagnosis, t.Summary = diagnosis, summary
	t.NextAction = SuggestedAction{Kind: action, Detail: detail}
	return t
}
