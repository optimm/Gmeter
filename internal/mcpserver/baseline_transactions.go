package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

const baselineTransactionsDir = ".transactions"

// Single baselines and suites share one ordered sequence of immutable files.
// Claiming the next filename commits the entire transaction and lets concurrent
// writers discover any new name conflicts before they try to publish again.
func (s *baselineStore) saveSuite(ctx context.Context, names []string, runs [][]regressionRun) ([]BaselineInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	items, err := newBaselineTransaction(names, runs)
	if err != nil {
		return nil, err
	}
	data, err := json.MarshalIndent(items, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encode baseline transaction: %w", err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkDurable(); err != nil {
		return nil, err
	}
	dir := filepath.Join(s.dir, baselineTransactionsDir)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := s.refreshTransactions(); err != nil {
			return nil, err
		}
		for _, name := range names {
			if err := s.checkUnusedName(name); err != nil {
				return nil, err
			}
		}
		if err := os.MkdirAll(dir, 0700); err != nil {
			return nil, fmt.Errorf("create baseline transactions directory: %w", err)
		}
		path := filepath.Join(dir, baselineTransactionFilename(s.transactions+1))
		err := writePrivateFile(dir, path, data, func(temp, path string) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			return os.Link(temp, path)
		})
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("publish baseline transaction: %w", err)
		}
		s.cacheTransaction(items)
		infos := make([]BaselineInfo, len(items))
		for i, item := range items {
			infos[i] = item.BaselineInfo
		}
		return infos, nil
	}
}

func newBaselineTransaction(names []string, runs [][]regressionRun) ([]savedBaseline, error) {
	if len(names) == 0 || len(names) > maxSuiteChecks || len(names) != len(runs) {
		return nil, fmt.Errorf("baseline transaction requires between 1 and %d names with matching trial sets", maxSuiteChecks)
	}
	seen := make(map[string]bool, len(names))
	items := make([]savedBaseline, len(names))
	createdAt := time.Now().UTC()
	for i, name := range names {
		if err := validateBaselineName(name); err != nil {
			return nil, err
		}
		if seen[name] {
			return nil, fmt.Errorf("baseline name %q occurs more than once in the transaction", name)
		}
		seen[name] = true
		item := savedBaseline{BaselineInfo: BaselineInfo{Name: name, CreatedAt: createdAt}}
		if trials := runs[i]; len(trials) == 1 {
			item.RunID, item.Summary = trials[0].RunID, trials[0].Summary
		} else {
			item.TrialCount, item.Trials = len(trials), trials
		}
		if !item.valid() {
			return nil, fmt.Errorf("invalid run reports for baseline %q", name)
		}
		items[i] = item
	}
	return items, nil
}

// refreshTransactions requires s.mu to be held. It validates the sequence on
// disk and only decodes reports from commits newer than the current cache.
func (s *baselineStore) refreshTransactions() error {
	dir := filepath.Join(s.dir, baselineTransactionsDir)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) && s.transactions == 0 {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read baseline transactions: %w", err)
	}
	sequence := 0
	for _, entry := range entries {
		name := entry.Name()
		if filepath.Ext(name) != ".json" {
			continue
		}
		sequence++
		if expected := baselineTransactionFilename(sequence); name != expected || entry.IsDir() {
			return fmt.Errorf("unexpected baseline transaction %q: expected %q", name, expected)
		}
		if sequence <= s.transactions {
			continue
		}
		path := filepath.Join(dir, name)
		items, err := readBaselineTransaction(path)
		if err != nil {
			return err
		}
		for _, item := range items {
			if err := s.checkUnusedName(item.Name); err != nil {
				return fmt.Errorf("read baseline transaction %q: %w", path, err)
			}
		}
		s.cacheTransaction(items)
	}
	if sequence < s.transactions {
		return fmt.Errorf("baseline transaction %q is missing", baselineTransactionFilename(sequence+1))
	}
	return nil
}

func readBaselineTransaction(path string) ([]savedBaseline, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read baseline transaction %q: %w", path, err)
	}
	var items []savedBaseline
	if err := json.Unmarshal(data, &items); err != nil {
		return nil, fmt.Errorf("decode baseline transaction %q: %w", path, err)
	}
	if len(items) == 0 || len(items) > maxSuiteChecks {
		return nil, fmt.Errorf("invalid baseline transaction %q", path)
	}
	seen := make(map[string]bool, len(items))
	for _, item := range items {
		if !baselineNamePattern.MatchString(item.Name) || !item.valid() || seen[item.Name] {
			return nil, fmt.Errorf("invalid baseline %q in transaction %q", item.Name, path)
		}
		seen[item.Name] = true
	}
	return items, nil
}

func (s *baselineStore) readSuiteReferenceTransaction(checks []SuiteReferenceCheck) ([]savedBaseline, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkDurable(); err != nil {
		return nil, err
	}
	first := checks[0].Baseline
	if s.transactionFor[first] == 0 {
		if err := s.refreshTransactions(); err != nil {
			return nil, err
		}
	}
	sequence := s.transactionFor[first]
	if sequence == 0 {
		return nil, fmt.Errorf("no suite capture transaction contains baseline %q", first)
	}
	for _, check := range checks {
		if s.transactionFor[check.Baseline] != sequence {
			return nil, fmt.Errorf("suite baselines must come from one complete suite capture transaction: %q and %q do not belong to the same transaction", first, check.Baseline)
		}
	}
	// Reopen the selected transaction so a long-running server detects files
	// that became missing or corrupt after it cached their immutable names.
	path := filepath.Join(s.dir, baselineTransactionsDir, baselineTransactionFilename(sequence))
	items, err := readBaselineTransaction(path)
	if err != nil {
		return nil, err
	}
	if len(items) != len(checks) {
		return nil, fmt.Errorf("suite baseline names must match one complete suite capture transaction: configured %d baselines, transaction contains %d", len(checks), len(items))
	}
	byName := make(map[string]savedBaseline, len(items))
	for _, item := range items {
		byName[item.Name] = item
	}
	ordered := make([]savedBaseline, 0, len(checks))
	for _, check := range checks {
		item, ok := byName[check.Baseline]
		if !ok {
			return nil, fmt.Errorf("baseline %q is missing from suite capture transaction %q", check.Baseline, path)
		}
		// The gate will use the cached reports for these names. Compare their
		// serialized values so omitted empty fields can round-trip through JSON.
		cached, err := json.Marshal(s.all[check.Baseline])
		if err != nil {
			return nil, fmt.Errorf("encode cached baseline %q: %w", check.Baseline, err)
		}
		persisted, err := json.Marshal(item)
		if err != nil {
			return nil, fmt.Errorf("encode stored baseline %q: %w", check.Baseline, err)
		}
		if !bytes.Equal(cached, persisted) {
			return nil, fmt.Errorf("cached baseline %q differs from suite capture transaction %q", check.Baseline, path)
		}
		ordered = append(ordered, item)
	}
	return ordered, nil
}

func (s *baselineStore) cacheTransaction(items []savedBaseline) {
	s.transactions++
	for _, item := range items {
		s.all[item.Name] = item
		s.transactionFor[item.Name] = s.transactions
	}
}

func baselineTransactionFilename(sequence int) string {
	return fmt.Sprintf("%020d.json", sequence)
}
