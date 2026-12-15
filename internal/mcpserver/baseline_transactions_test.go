package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/optimm/Gmeter/internal/report"
)

func TestBaselineTransactionVisibleAcrossStores(t *testing.T) {
	dir := t.TempDir()
	summary := baselineSummary(10 * time.Millisecond)
	legacy, err := json.Marshal(savedBaseline{BaselineInfo: BaselineInfo{Name: "legacy", RunID: "original"}, Summary: summary})
	if err != nil {
		t.Fatal(err)
	}
	if err := publishPrivateFile(dir, filepath.Join(dir, baselineFilename("legacy")), legacy); err != nil {
		t.Fatal(err)
	}
	writer, observer := newBaselineStore(dir), newBaselineStore(dir)
	if err := writer.checkNewName("legacy"); err == nil {
		t.Fatal("legacy baseline name was accepted")
	}
	ctx := context.Background()
	infos, err := writer.saveSuite(ctx, []string{"search", "products"}, [][]regressionRun{
		{{RunID: "search-1", Summary: summary}},
		{{RunID: "products-1", Summary: summary}, {RunID: "products-2", Summary: summary}},
	})
	if err != nil || len(infos) != 2 || infos[0].Name != "search" || infos[1].Name != "products" || infos[1].TrialCount != 2 {
		t.Fatalf("saveSuite = %+v, %v", infos, err)
	}
	if err := observer.checkNewName("products"); err == nil {
		t.Fatal("another store accepted a recently published name")
	}
	for _, store := range []*baselineStore{observer, newBaselineStore(dir)} {
		items, err := store.list()
		if err != nil || len(items) != 3 || items[0].Name != "legacy" || !reflect.DeepEqual(items[1:], []BaselineInfo{infos[1], infos[0]}) {
			t.Fatalf("list = %+v, %v", items, err)
		}
		products, ok, err := store.get("products")
		if err != nil || !ok || len(products.reports()) != 2 || products.reports()[1].RunID != "products-2" {
			t.Fatalf("get = %+v, %t, %v", products, ok, err)
		}
	}
	if _, err := readOrCreateWorkloadKey(dir); err != nil {
		t.Fatal(err)
	}
	if ref, err := PromoteBaseline(ctx, dir, BaselinePromotionInput{Environment: "staging", Baseline: "products", Commit: strings.Repeat("a", 40)}); err != nil || ref.Baseline != "products" {
		t.Fatalf("promote = %+v, %v", ref, err)
	}
	transactionDir := filepath.Join(dir, baselineTransactionsDir)
	entries, err := os.ReadDir(transactionDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("want one complete transaction: %v, %v", entries, err)
	}
	info, err := entries[0].Info()
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0 {
		t.Fatalf("transaction is readable outside its owner: %v", info.Mode())
	}
}

func TestBaselineTransactionConcurrentWriters(t *testing.T) {
	for _, tc := range []struct {
		name       string
		otherNames []string
		wantCount  int
	}{
		{name: "shared single", otherNames: []string{"shared"}, wantCount: 1},
		{name: "shared suite", otherNames: []string{"shared", "inventory"}, wantCount: 1},
		{name: "disjoint suite", otherNames: []string{"cart", "inventory"}, wantCount: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			names := [][]string{{"search", "shared"}, tc.otherNames}
			start := make(chan struct{})
			results := make([]chan error, len(names))
			for i, set := range names {
				store := newBaselineStore(dir)
				results[i] = make(chan error, 1)
				go func() {
					<-start
					if len(set) == 1 {
						_, err := store.save(set[0], "single", report.Summary{})
						results[i] <- err
						return
					}
					_, err := store.saveSuite(context.Background(), set, testTransactionRuns(set))
					results[i] <- err
				}()
			}
			close(start)
			published := make(map[string]bool)
			count := 0
			for i, result := range results {
				if err := <-result; err != nil {
					if !strings.Contains(err.Error(), `baseline "shared" already exists`) {
						t.Fatal(err)
					}
					continue
				}
				count++
				for _, name := range names[i] {
					published[name] = true
				}
			}
			items, err := newBaselineStore(dir).list()
			if err != nil || count != tc.wantCount || len(items) != len(published) {
				t.Fatalf("%d successful writers, names %v, list %+v, error %v", count, published, items, err)
			}
			for _, item := range items {
				if !published[item.Name] {
					t.Fatalf("published part of a losing transaction: %+v", item)
				}
			}
		})
	}
}

func TestBaselineTransactionRejectsCanceledAndInvalidWrites(t *testing.T) {
	dir := t.TempDir()
	store, observer := newBaselineStore(dir), newBaselineStore(dir)
	names := []string{"search", "products"}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := store.saveSuite(ctx, names, testTransactionRuns(names)); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled save = %v", err)
	}
	duplicate := []string{"search", "search"}
	if _, err := store.saveSuite(context.Background(), duplicate, testTransactionRuns(duplicate)); err == nil {
		t.Fatal("duplicate names were accepted")
	}
	if _, err := store.saveSuite(context.Background(), names, [][]regressionRun{{{RunID: "valid"}}, nil}); err == nil {
		t.Fatal("missing trials were accepted")
	}
	if _, err := observer.save("products", "existing", report.Summary{}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.saveSuite(context.Background(), names, testTransactionRuns(names)); err == nil {
		t.Fatal("an existing name was overwritten")
	}
	items, err := observer.list()
	if err != nil || len(items) != 1 || items[0].Name != "products" || items[0].RunID != "existing" {
		t.Fatalf("failed writes changed the store: %+v, %v", items, err)
	}
}

func TestBaselineTransactionRejectsGaps(t *testing.T) {
	dir := t.TempDir()
	store := newBaselineStore(dir)
	for _, name := range []string{"search", "products"} {
		if _, err := store.save(name, name, report.Summary{}); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Remove(filepath.Join(dir, baselineTransactionsDir, baselineTransactionFilename(1))); err != nil {
		t.Fatal(err)
	}
	if _, err := newBaselineStore(dir).save("checkout", "checkout", report.Summary{}); err == nil || !strings.Contains(err.Error(), "unexpected baseline transaction") {
		t.Fatalf("save through a sequence gap = %v", err)
	}
	if _, err := store.list(); err == nil || !strings.Contains(err.Error(), "unexpected baseline transaction") {
		t.Fatalf("cached list through a sequence gap = %v", err)
	}
}

func testTransactionRuns(names []string) [][]regressionRun {
	runs := make([][]regressionRun, len(names))
	for i, name := range names {
		runs[i] = []regressionRun{{RunID: name}}
	}
	return runs
}
