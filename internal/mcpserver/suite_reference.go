package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type SuiteReference struct {
	Environment string                `json:"environment"`
	Commit      string                `json:"commit"`
	PromotedAt  time.Time             `json:"promoted_at"`
	Checks      []SuiteReferenceCheck `json:"checks"`
}

type SuiteReferenceCheck struct {
	Name     string `json:"name"`
	Baseline string `json:"baseline"`
}

// PromoteSuiteBaseline points an environment at one complete baseline capture.
func PromoteSuiteBaseline(ctx context.Context, opts Options, environment, commit string, suite RegressionSuiteInput) (SuiteReference, error) {
	return newService(opts).promoteSuiteBaseline(ctx, environment, commit, suite)
}

func (s *service) promoteSuiteBaseline(ctx context.Context, environment, commit string, suite RegressionSuiteInput) (SuiteReference, error) {
	if err := ctx.Err(); err != nil {
		return SuiteReference{}, err
	}
	path, err := s.baselines.suiteReferencePath(environment)
	if err != nil {
		return SuiteReference{}, err
	}
	if !fullCommitID(commit) {
		return SuiteReference{}, fmt.Errorf("commit must be the full 40- or 64-character hexadecimal Git commit ID")
	}
	if suite.Environment != "" || suite.ExpectedCommit != "" {
		return SuiteReference{}, fmt.Errorf("suite promotion requires an explicit capture configuration without environment or expected_commit")
	}
	checks := make([]SuiteReferenceCheck, 0, len(suite.Checks))
	for _, check := range suite.Checks {
		if check.Check.Baseline == "" || check.Check.Environment != "" {
			return SuiteReference{}, fmt.Errorf("check %q requires an explicit baseline name without an environment", check.Name)
		}
		checks = append(checks, SuiteReferenceCheck{Name: check.Name, Baseline: check.Check.Baseline})
	}
	if err := validateSuiteReferenceChecks(checks); err != nil {
		return SuiteReference{}, err
	}
	if err := s.baselines.validateSuiteReferenceTransaction(checks); err != nil {
		return SuiteReference{}, err
	}
	plan, _, _, err := s.prepareRegressionSuite(ctx, suite)
	if err != nil {
		return SuiteReference{}, err
	}
	if plan.Outcome != "ready" {
		reasons := plan.Reasons
		for _, check := range plan.Checks {
			if len(check.Reasons) > 0 {
				reasons = append(reasons, fmt.Sprintf("check %q: %s", check.Name, strings.Join(check.Reasons, ". ")))
			}
		}
		return SuiteReference{}, fmt.Errorf("suite promotion is blocked: %s", strings.Join(reasons, ". "))
	}
	if err := ctx.Err(); err != nil {
		return SuiteReference{}, err
	}

	ref := SuiteReference{
		Environment: environment, Commit: strings.ToLower(commit), PromotedAt: time.Now().UTC(), Checks: checks,
	}
	raw, err := json.MarshalIndent(ref, "", "  ")
	if err != nil {
		return SuiteReference{}, err
	}
	parent := filepath.Dir(path)
	if err := os.MkdirAll(parent, 0700); err != nil {
		return SuiteReference{}, fmt.Errorf("create suite references directory: %w", err)
	}
	if err := writePrivateFile(parent, path, raw, func(temp, path string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return renameReferenceFile(temp, path)
	}); err != nil {
		return SuiteReference{}, fmt.Errorf("promote suite baseline for %q: %w", environment, err)
	}
	return ref, nil
}

// GetSuiteReference reads the current suite promotion for an environment.
func GetSuiteReference(ctx context.Context, dir, environment string) (SuiteReference, error) {
	if err := ctx.Err(); err != nil {
		return SuiteReference{}, err
	}
	ref, err := newBaselineStore(dir).getSuiteReference(environment)
	if err != nil {
		return SuiteReference{}, err
	}
	if err := ctx.Err(); err != nil {
		return SuiteReference{}, err
	}
	return ref, nil
}

func (s *baselineStore) getSuiteReference(environment string) (SuiteReference, error) {
	path, err := s.suiteReferencePath(environment)
	if err != nil {
		return SuiteReference{}, err
	}
	raw, err := readReferenceFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return SuiteReference{}, fmt.Errorf("no suite baseline promoted for environment %q", environment)
	}
	if err != nil {
		return SuiteReference{}, fmt.Errorf("read suite reference for %q: %w", environment, err)
	}
	var ref SuiteReference
	if err := json.Unmarshal(raw, &ref); err != nil {
		return SuiteReference{}, fmt.Errorf("decode suite reference for %q: %w", environment, err)
	}
	if ref.Environment != environment || !fullCommitID(ref.Commit) || ref.PromotedAt.IsZero() {
		return SuiteReference{}, fmt.Errorf("invalid suite reference metadata for %q", environment)
	}
	if err := validateSuiteReferenceChecks(ref.Checks); err != nil {
		return SuiteReference{}, fmt.Errorf("invalid suite reference for %q: %w", environment, err)
	}
	if err := s.validateSuiteReferenceTransaction(ref.Checks); err != nil {
		return SuiteReference{}, fmt.Errorf("invalid suite reference for %q: %w", environment, err)
	}
	return ref, nil
}

func (s *baselineStore) suiteReferencePath(environment string) (string, error) {
	path, err := s.referencePath(environment)
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(path), "suites", filepath.Base(path)), nil
}

func (s *baselineStore) validateSuiteReferenceTransaction(checks []SuiteReferenceCheck) error {
	items, err := s.readSuiteReferenceTransaction(checks)
	if err != nil {
		return err
	}
	for i, item := range items {
		if err := validateBaselinePromotion(item); err != nil {
			return fmt.Errorf("check %q baseline %q: %w", checks[i].Name, item.Name, err)
		}
	}
	return nil
}

func validateSuiteReferenceChecks(checks []SuiteReferenceCheck) error {
	if len(checks) == 0 || len(checks) > maxSuiteChecks {
		return fmt.Errorf("a suite reference must have between 1 and %d checks", maxSuiteChecks)
	}
	names := make(map[string]bool, len(checks))
	baselines := make(map[string]bool, len(checks))
	for _, check := range checks {
		name := strings.TrimSpace(check.Name)
		if name == "" || names[name] {
			return fmt.Errorf("every suite reference check needs a unique non-empty name")
		}
		if err := validateBaselineName(check.Baseline); err != nil {
			return fmt.Errorf("check %q: %w", check.Name, err)
		}
		if baselines[check.Baseline] {
			return fmt.Errorf("baseline %q must be unique within the suite", check.Baseline)
		}
		names[name] = true
		baselines[check.Baseline] = true
	}
	return nil
}
