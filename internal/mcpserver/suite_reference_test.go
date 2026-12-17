package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func suiteReferenceFixture(url, release string) RegressionSuiteInput {
	suite := baselineCaptureSuite(url, "search", "product")
	for i := range suite.Checks {
		suite.Checks[i].Check.Baseline += "-" + release
	}
	suite.Checks[0].Check.Workload.URL += "?token=fixture-secret"
	return suite
}

func saveSuiteReferenceFixture(t *testing.T, s *service, suite RegressionSuiteInput, ineligible bool) {
	t.Helper()
	key, err := readOrCreateWorkloadKey(s.baselines.dir)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(suite.Checks))
	runs := make([][]regressionRun, 0, len(suite.Checks))
	for i, check := range suite.Checks {
		load, err := s.compileLoad(t.Context(), check.Check.Workload)
		if err != nil {
			t.Fatal(err)
		}
		summary := baselineSummary(10 * time.Millisecond)
		summary.Run.WorkloadFingerprint, err = workloadFingerprint(key, load.cfg)
		if err != nil {
			t.Fatal(err)
		}
		if ineligible && i == len(suite.Checks)-1 {
			summary.BadStatus = 1
		}
		names = append(names, check.Check.Baseline)
		var trials []regressionRun
		for j := range max(1, check.Check.Trials) {
			trials = append(trials, regressionRun{RunID: fmt.Sprintf("%s-%d", check.Check.Baseline, j), Summary: summary})
		}
		runs = append(runs, trials)
	}
	if _, err := s.baselines.saveSuite(t.Context(), names, runs); err != nil {
		t.Fatal(err)
	}
}

func TestSuiteReferencePromotionAndRollback(t *testing.T) {
	url := target(t, func(http.ResponseWriter, *http.Request) { t.Error("promotion sent test traffic") })
	opts := Options{BaselineDir: t.TempDir(), Policy: Policy{MaxTotalRequests: 3, MaxTotalDuration: 600 * time.Millisecond}}
	s := newService(opts)
	first := suiteReferenceFixture(url, "one")
	first.Checks[0].Check.Trials = 2
	first.Checks[0].Check.MaxRequestUnits = 2
	first.Checks[0].Check.MaxLoadDuration = "400ms"
	first.MaxRequestUnits, first.MaxLoadDuration = 3, "600ms"
	saveSuiteReferenceFixture(t, s, first, false)
	second := suiteReferenceFixture(url, "two")
	saveSuiteReferenceFixture(t, s, second, false)

	ctx := t.Context()
	commitA, commitB := strings.Repeat("A", 40), strings.Repeat("b", 64)
	single, err := PromoteBaseline(ctx, opts.BaselineDir, BaselinePromotionInput{Environment: "staging", Baseline: first.Checks[0].Check.Baseline, Commit: commitB})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.baselines.getSuiteReference("staging"); err == nil || !strings.Contains(err.Error(), "no suite baseline promoted") {
		t.Fatalf("suite lookup resolved a single reference: %v", err)
	}

	budget, _, _ := s.budget.preview(loadCost{})
	slices.Reverse(first.Checks)
	refA, err := s.promoteSuiteBaseline(ctx, "staging", commitA, first)
	wantChecks := []SuiteReferenceCheck{{Name: "product", Baseline: "product-good-one"}, {Name: "search", Baseline: "search-good-one"}}
	if err != nil || refA.Environment != "staging" || refA.Commit != strings.ToLower(commitA) || refA.PromotedAt.IsZero() || !slices.Equal(refA.Checks, wantChecks) {
		t.Fatalf("reordered promotion = %+v, %v", refA, err)
	}
	if after, _, _ := s.budget.preview(loadCost{}); !reflect.DeepEqual(after, budget) {
		t.Fatalf("promotion changed the shared budget from %+v to %+v", budget, after)
	}
	path := filepath.Join(opts.BaselineDir, ".refs", "suites", baselineFilename("staging"))
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want, err := json.MarshalIndent(refA, "", "  ")
	if err != nil || !bytes.Equal(raw, want) || bytes.Contains(raw, []byte("fixture-secret")) || bytes.Contains(raw, []byte(url)) {
		t.Fatalf("reference persisted unexpected fields: %s, %v", raw, err)
	}
	info, err := os.Stat(path)
	if err != nil || runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0 {
		t.Fatalf("want private reference file, got %v, %v", info, err)
	}

	refB, err := PromoteSuiteBaseline(ctx, opts, "staging", commitB, second)
	if err != nil || refB.Commit != commitB || refB.Checks[0].Baseline != "search-good-two" {
		t.Fatalf("second promotion = %+v, %v", refB, err)
	}
	if got, err := s.baselines.getSuiteReference("staging"); err != nil || !reflect.DeepEqual(got, refB) {
		t.Fatalf("existing reader = %+v, %v", got, err)
	}
	if _, err := PromoteSuiteBaseline(ctx, opts, "staging", commitA, first); err != nil {
		t.Fatal(err)
	}
	if got, err := GetSuiteReference(ctx, opts.BaselineDir, "staging"); err != nil || got.Commit != refA.Commit || !slices.Equal(got.Checks, wantChecks) {
		t.Fatalf("rollback = %+v, %v", got, err)
	}
	if got, err := GetBaselineReference(ctx, opts.BaselineDir, "staging"); err != nil || got != single {
		t.Fatalf("suite promotion changed the single-baseline reference: %+v, %v", got, err)
	}
}

func TestSuiteReferenceRejectsInvalidPromotions(t *testing.T) {
	url := target(t, func(http.ResponseWriter, *http.Request) { t.Error("blocked promotion sent test traffic") })
	opts := Options{BaselineDir: t.TempDir()}
	s := newService(opts)
	first := suiteReferenceFixture(url, "one")
	saveSuiteReferenceFixture(t, s, first, false)
	second := suiteReferenceFixture(url, "two")
	saveSuiteReferenceFixture(t, s, second, false)
	bad := suiteReferenceFixture(url, "bad")
	saveSuiteReferenceFixture(t, s, bad, true)
	commit := strings.Repeat("a", 40)
	ref, err := PromoteSuiteBaseline(t.Context(), opts, "staging", commit, first)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name   string
		reason string
		change func(*RegressionSuiteInput)
	}{
		{"mixed capture", "one complete suite capture transaction", func(in *RegressionSuiteInput) { in.Checks[0] = second.Checks[0] }},
		{"partial capture", "one complete suite capture transaction", func(in *RegressionSuiteInput) { in.Checks = in.Checks[:1] }},
		{"unknown capture", "no suite capture transaction", func(in *RegressionSuiteInput) { in.Checks[0].Check.Baseline = "unknown" }},
		{"conflicting baseline names", "must be unique", func(in *RegressionSuiteInput) { in.Checks[0].Check.Baseline = in.Checks[1].Check.Baseline }},
		{"conflicting check names", "unique non-empty name", func(in *RegressionSuiteInput) { in.Checks[0].Name = " " + in.Checks[1].Name }},
		{"invalid baseline name", "baseline name must start", func(in *RegressionSuiteInput) { in.Checks[0].Check.Baseline = "../base" }},
		{"check environment", "explicit baseline name", func(in *RegressionSuiteInput) { in.Checks[0].Check.Environment = "staging" }},
		{"suite environment", "explicit capture configuration", func(in *RegressionSuiteInput) { in.Environment = "staging" }},
		{"expected commit", "explicit capture configuration", func(in *RegressionSuiteInput) { in.ExpectedCommit = commit }},
		{"unusable trial", "ineligible for promotion", func(in *RegressionSuiteInput) { *in = bad }},
		{"changed workload", "workload fingerprint differs", func(in *RegressionSuiteInput) { in.Checks[0].Check.Workload.URL = url + "/different" }},
		{"suite budget", "above the suite limits", func(in *RegressionSuiteInput) { in.MaxRequestUnits = 1 }},
		{"trial count", "baseline trial count", func(in *RegressionSuiteInput) {
			in.Checks[0].Check.Trials = 2
			in.Checks[0].Check.MaxRequestUnits = 2
			in.Checks[0].Check.MaxLoadDuration = "400ms"
			in.MaxRequestUnits, in.MaxLoadDuration = 3, "600ms"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := first
			in.Checks = slices.Clone(first.Checks)
			tc.change(&in)
			if _, err := PromoteSuiteBaseline(t.Context(), opts, "staging", strings.Repeat("b", 40), in); err == nil || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("want rejection containing %q, got %v", tc.reason, err)
			}
			if got, err := GetSuiteReference(t.Context(), opts.BaselineDir, "staging"); err != nil || !reflect.DeepEqual(got, ref) {
				t.Fatalf("rejected promotion changed the reference: %+v, %v", got, err)
			}
		})
	}
	if _, err := PromoteSuiteBaseline(t.Context(), opts, "../staging", commit, first); err == nil || !strings.Contains(err.Error(), "environment must start") {
		t.Fatalf("invalid environment: %v", err)
	}
	if _, err := PromoteSuiteBaseline(t.Context(), opts, "staging", "abc123", first); err == nil || !strings.Contains(err.Error(), "full 40- or 64-character") {
		t.Fatalf("abbreviated commit: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := PromoteSuiteBaseline(ctx, opts, "staging", commit, second); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled promotion: %v", err)
	}
	keyPath := filepath.Join(opts.BaselineDir, workloadKeyFile)
	if err := os.Remove(keyPath); err != nil {
		t.Fatal(err)
	}
	if _, err := PromoteSuiteBaseline(t.Context(), opts, "staging", commit, second); err == nil || !strings.Contains(err.Error(), "restore the baseline directory's .workload-key") {
		t.Fatalf("missing workload key: %v", err)
	}
	if _, err := os.Stat(keyPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("promotion regenerated the workload key: %v", err)
	}
	if got, err := s.baselines.getSuiteReference("staging"); err != nil || !reflect.DeepEqual(got, ref) {
		t.Fatalf("rejected promotion changed the reference: %+v, %v", got, err)
	}
}

func TestSuiteReferenceRejectsCorruptStorage(t *testing.T) {
	opts := Options{BaselineDir: t.TempDir()}
	s := newService(opts)
	first := suiteReferenceFixture("http://127.0.0.1", "one")
	saveSuiteReferenceFixture(t, s, first, false)
	second := suiteReferenceFixture("http://127.0.0.1", "two")
	saveSuiteReferenceFixture(t, s, second, false)
	ref, err := PromoteSuiteBaseline(t.Context(), opts, "staging", strings.Repeat("a", 40), first)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.baselines.getSuiteReference("staging"); err != nil {
		t.Fatal(err)
	}

	refPath := filepath.Join(opts.BaselineDir, ".refs", "suites", baselineFilename("staging"))
	writeJSON := func(path string, value any) {
		t.Helper()
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name   string
		reason string
		change func(*SuiteReference)
	}{
		{"wrong environment", "invalid suite reference metadata", func(in *SuiteReference) { in.Environment = "production" }},
		{"bad commit", "invalid suite reference metadata", func(in *SuiteReference) { in.Commit = "abc" }},
		{"missing timestamp", "invalid suite reference metadata", func(in *SuiteReference) { in.PromotedAt = time.Time{} }},
		{"duplicate name", "unique non-empty name", func(in *SuiteReference) { in.Checks[0].Name = in.Checks[1].Name }},
		{"mixed capture", "one complete suite capture transaction", func(in *SuiteReference) { in.Checks[0].Baseline = second.Checks[0].Check.Baseline }},
		{"partial capture", "one complete suite capture transaction", func(in *SuiteReference) { in.Checks = in.Checks[:1] }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			corrupt := ref
			corrupt.Checks = slices.Clone(ref.Checks)
			tc.change(&corrupt)
			writeJSON(refPath, corrupt)
			if _, err := s.baselines.getSuiteReference("staging"); err == nil || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("want rejection containing %q, got %v", tc.reason, err)
			}
		})
	}
	writeJSON(refPath, ref)

	transaction := filepath.Join(opts.BaselineDir, baselineTransactionsDir, baselineTransactionFilename(1))
	items, err := readBaselineTransaction(transaction)
	if err != nil {
		t.Fatal(err)
	}
	items[0].RunID = "different-valid-report"
	writeJSON(transaction, items)
	if _, err := s.baselines.getSuiteReference("staging"); err == nil || !strings.Contains(err.Error(), "differs from suite capture transaction") {
		t.Fatalf("cached lookup accepted a replaced transaction: %v", err)
	}
	if err := os.WriteFile(transaction, []byte("["), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.baselines.getSuiteReference("staging"); err == nil || !strings.Contains(err.Error(), "decode baseline transaction") {
		t.Fatalf("cached lookup accepted a corrupt transaction: %v", err)
	}
	if err := os.Remove(transaction); err != nil {
		t.Fatal(err)
	}
	if _, err := s.baselines.getSuiteReference("staging"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cached lookup accepted a missing transaction: %v", err)
	}
}

func TestSuiteReferenceConcurrentReplacements(t *testing.T) {
	opts := Options{BaselineDir: t.TempDir()}
	s := newService(opts)
	ctx := t.Context()
	type release struct {
		config RegressionSuiteInput
		commit string
	}
	releases := []release{
		{suiteReferenceFixture("http://127.0.0.1", "one"), strings.Repeat("a", 40)},
		{suiteReferenceFixture("http://127.0.0.1", "two"), strings.Repeat("b", 40)},
	}
	for _, item := range releases {
		saveSuiteReferenceFixture(t, s, item.config, false)
	}
	if _, err := PromoteSuiteBaseline(ctx, opts, "staging", releases[0].commit, releases[0].config); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	results := make(chan error, len(releases))
	for _, item := range releases {
		go func() {
			<-start
			for range 3 {
				if _, err := PromoteSuiteBaseline(ctx, opts, "staging", item.commit, item.config); err != nil {
					results <- err
					return
				}
			}
			results <- nil
		}()
	}
	close(start)
	for i := 0; i < len(releases); {
		select {
		case err := <-results:
			if err != nil {
				t.Fatal(err)
			}
			i++
		default:
		}
		ref, err := s.baselines.getSuiteReference("staging")
		if err != nil || len(ref.Checks) != 2 {
			t.Fatalf("lookup during promotion = %+v, %v", ref, err)
		}
		index := slices.IndexFunc(releases, func(item release) bool { return item.commit == ref.Commit })
		if index < 0 {
			t.Fatalf("lookup returned unknown commit: %+v", ref)
		}
		for j, check := range releases[index].config.Checks {
			if ref.Checks[j] != (SuiteReferenceCheck{Name: check.Name, Baseline: check.Check.Baseline}) {
				t.Fatalf("lookup returned mixed releases: %+v", ref)
			}
		}
	}
}
