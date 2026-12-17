package mcpserver

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type BaselinePromotionInput struct {
	Environment string
	Baseline    string
	Commit      string
}

type BaselineReference struct {
	Environment string    `json:"environment"`
	Baseline    string    `json:"baseline"`
	Commit      string    `json:"commit"`
	PromotedAt  time.Time `json:"promoted_at"`
}

type BaselineReferenceInput struct {
	Environment string `json:"environment" jsonschema:"the environment whose current reference you want, such as staging"`
}

// PromoteBaseline points an environment at a saved known-good baseline.
func PromoteBaseline(ctx context.Context, dir string, in BaselinePromotionInput) (BaselineReference, error) {
	store := newBaselineStore(dir)
	path, err := store.referencePath(in.Environment)
	if err != nil {
		return BaselineReference{}, err
	}
	if !fullCommitID(in.Commit) {
		return BaselineReference{}, fmt.Errorf("commit must be the full 40- or 64-character hexadecimal Git commit ID")
	}
	base, ok, err := store.get(in.Baseline)
	if err != nil {
		return BaselineReference{}, err
	}
	if !ok {
		return BaselineReference{}, fmt.Errorf("no saved baseline %q", in.Baseline)
	}
	if _, err := readWorkloadKey(filepath.Join(store.dir, workloadKeyFile)); err != nil {
		return BaselineReference{}, fmt.Errorf("read baseline workload key: %w", err)
	}
	if err := validateBaselinePromotion(base); err != nil {
		return BaselineReference{}, err
	}
	if err := ctx.Err(); err != nil {
		return BaselineReference{}, err
	}

	ref := BaselineReference{
		Environment: in.Environment, Baseline: base.Name, Commit: strings.ToLower(in.Commit), PromotedAt: time.Now().UTC(),
	}
	raw, err := json.MarshalIndent(ref, "", "  ")
	if err != nil {
		return BaselineReference{}, err
	}
	parent := filepath.Dir(path)
	if err := os.MkdirAll(parent, 0700); err != nil {
		return BaselineReference{}, fmt.Errorf("create baseline references directory: %w", err)
	}
	if err := writePrivateFile(parent, path, raw, renameReferenceFile); err != nil {
		return BaselineReference{}, fmt.Errorf("promote baseline for %q: %w", in.Environment, err)
	}
	return ref, nil
}

func validateBaselinePromotion(base savedBaseline) error {
	reports := base.reports()
	fingerprint := reports[0].Summary.Run.WorkloadFingerprint
	for _, run := range reports {
		issues := captureBaselineIssues(run.Summary)
		if run.Summary.Run.WorkloadFingerprint != fingerprint {
			issues = append(issues, "workload fingerprints differ across baseline trials")
		}
		comparison, err := compareReports(run.Summary, run.Summary, CompareInput{})
		if err != nil {
			return fmt.Errorf("validate baseline trial %q: %w", run.RunID, err)
		}
		if len(issues) == 0 && !comparison.Pass {
			issues = comparison.Reasons
		}
		if len(issues) > 0 {
			return fmt.Errorf("baseline trial %q is ineligible for promotion: %s", run.RunID, strings.Join(issues, ". "))
		}
	}
	return nil
}

// GetBaselineReference reads the current promotion for a CLI caller.
func GetBaselineReference(ctx context.Context, dir, environment string) (BaselineReference, error) {
	if err := ctx.Err(); err != nil {
		return BaselineReference{}, err
	}
	return newBaselineStore(dir).getReference(environment)
}

func (s *service) getBaselineReference(ctx context.Context, _ *mcp.CallToolRequest, in BaselineReferenceInput) (*mcp.CallToolResult, BaselineReference, error) {
	if err := ctx.Err(); err != nil {
		return nil, BaselineReference{}, err
	}
	ref, err := s.baselines.getReference(in.Environment)
	return nil, ref, err
}

func (s *baselineStore) getReference(environment string) (BaselineReference, error) {
	ref, err := s.readReference(environment)
	if err != nil {
		return BaselineReference{}, err
	}
	if _, ok, err := s.get(ref.Baseline); err != nil {
		return BaselineReference{}, err
	} else if !ok {
		return BaselineReference{}, fmt.Errorf("no saved baseline %q for environment %q", ref.Baseline, environment)
	}
	return ref, nil
}

func (s *baselineStore) readReference(environment string) (BaselineReference, error) {
	path, err := s.referencePath(environment)
	if err != nil {
		return BaselineReference{}, err
	}
	raw, err := readReferenceFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return BaselineReference{}, fmt.Errorf("no baseline promoted for environment %q", environment)
	}
	if err != nil {
		return BaselineReference{}, fmt.Errorf("read baseline reference for %q: %w", environment, err)
	}
	var ref BaselineReference
	if err := json.Unmarshal(raw, &ref); err != nil {
		return BaselineReference{}, fmt.Errorf("decode baseline reference for %q: %w", environment, err)
	}
	if ref.Environment != environment || !baselineNamePattern.MatchString(ref.Baseline) || !fullCommitID(ref.Commit) || ref.PromotedAt.IsZero() {
		return BaselineReference{}, fmt.Errorf("invalid baseline reference for %q", environment)
	}
	return ref, nil
}

func (s *baselineStore) referencePath(environment string) (string, error) {
	if !baselineNamePattern.MatchString(environment) {
		return "", fmt.Errorf("environment must start with a letter or number and contain only letters, numbers, dots, underscores or hyphens, up to 64 characters")
	}
	if s.dir == "" {
		return "", fmt.Errorf("durable baselines are disabled. Start Gmeter with -baseline-dir DIR")
	}
	return filepath.Join(s.dir, ".refs", baselineFilename(environment)), nil
}

func fullCommitID(commit string) bool {
	if len(commit) != 40 && len(commit) != 64 {
		return false
	}
	_, err := hex.DecodeString(commit)
	return err == nil
}
