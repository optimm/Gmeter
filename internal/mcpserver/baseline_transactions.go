package mcpserver

import (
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

func (s *baselineStore) cacheTransaction(items []savedBaseline) {
	for _, item := range items {
		s.all[item.Name] = item
	}
	s.transactions++
}

func baselineTransactionFilename(sequence int) string {
	return fmt.Sprintf("%020d.json", sequence)
}
