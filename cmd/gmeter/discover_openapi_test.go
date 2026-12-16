package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/optimm/Gmeter/internal/mcpserver"
)

func TestDiscoverOpenAPICommandPaginatesAndHandsOffToDraft(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		requests.Add(1)
	}))
	t.Cleanup(server.Close)
	dir := t.TempDir()
	spec := filepath.Join(dir, "openapi.json")
	settings := filepath.Join(dir, "draft.json")
	if err := os.WriteFile(spec, []byte(fmt.Sprintf(`{
  "openapi":"3.1.0", "servers":[{"url":%q}],
  "paths":{
    "/a-health":{"get":{"operationId":"health"}},
    "/b-write":{"post":{"operationId":"write", "parameters":[{"$ref":%q}]}}
  }
}`, server.URL, server.URL+"/parameters.json")), 0600); err != nil {
		t.Fatal(err)
	}

	type selection struct {
		OperationID string `json:"operation_id"`
	}
	type page struct {
		Total               int         `json:"total"`
		NextOffset          *int        `json:"next_offset"`
		Operations          []selection `json:"operations"`
		SuggestedOperations []selection `json:"suggested_operations"`
	}
	var stdout, stderr bytes.Buffer
	args := []string{"discover-openapi", "-openapi", spec, "-limit", "1"}
	readPage := func(args []string) page {
		t.Helper()
		stdout.Reset()
		stderr.Reset()
		if code := run(t.Context(), args, &stdout, &stderr); code != 0 || stderr.Len() != 0 {
			t.Fatalf("discovery exit %d: %s %s", code, &stdout, &stderr)
		}
		var result page
		if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
			t.Fatalf("invalid discovery output %s: %v", &stdout, err)
		}
		return result
	}
	first := readPage(args)
	if first.Total != 2 || first.NextOffset == nil || *first.NextOffset != 1 || len(first.Operations) != 1 ||
		first.Operations[0].OperationID != "health" || len(first.SuggestedOperations) != 1 || first.SuggestedOperations[0].OperationID != "health" {
		t.Fatalf("unexpected first page: %+v", first)
	}
	last := readPage(append(args, "-offset", fmt.Sprint(*first.NextOffset)))
	if last.Total != 2 || last.NextOffset != nil || len(last.Operations) != 1 || last.Operations[0].OperationID != "write" ||
		len(last.SuggestedOperations) != 0 {
		t.Fatalf("unexpected last page: %+v", last)
	}

	config := fmt.Sprintf(`{"base_url":%q,"operations":[{"operation_id":%q,"baseline":"health-release"}]}`,
		server.URL+"/staging", first.SuggestedOperations[0].OperationID)
	if err := os.WriteFile(settings, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	if code := run(t.Context(), []string{"draft-suite", "-openapi", spec, "-config", settings, "-suite-only"}, &stdout, &stderr); code != 0 {
		t.Fatalf("draft exit %d: %s %s", code, &stdout, &stderr)
	}
	var suite mcpserver.RegressionSuiteInput
	if err := json.Unmarshal(stdout.Bytes(), &suite); err != nil || len(suite.Checks) != 1 ||
		suite.Checks[0].Check.Workload.URL != server.URL+"/staging/a-health" {
		t.Fatalf("unexpected suite %s: %v", &stdout, err)
	}
	if got := requests.Load(); got != 0 {
		t.Errorf("discovery or draft sent %d HTTP requests", got)
	}
}

func TestDiscoverOpenAPICommandRejectsInvalidInput(t *testing.T) {
	dir := t.TempDir()
	valid, invalid, oversized := filepath.Join(dir, "valid.yaml"), filepath.Join(dir, "invalid.yaml"), filepath.Join(dir, "large.yaml")
	for path, spec := range map[string]string{
		valid:     "openapi: 3.0.3\npaths: {/health: {get: {operationId: health}}}\n",
		invalid:   "openapi: 2.0\npaths: {}\n",
		oversized: strings.Repeat(" ", mcpserver.MaxOpenAPISpecBytes+1),
	} {
		if err := os.WriteFile(path, []byte(spec), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{
		nil,
		{"-openapi", invalid},
		{"-openapi", oversized},
		{"-openapi", filepath.Join(dir, "missing.yaml")},
		{"-openapi", valid, "-offset", "-1"},
		{"-openapi", valid, "-limit", "101"},
	} {
		var stdout, stderr bytes.Buffer
		if code := run(t.Context(), append([]string{"discover-openapi"}, args...), &stdout, &stderr); code != 2 || stdout.Len() != 0 || stderr.Len() == 0 {
			t.Errorf("args %v: want exit 2 and stderr diagnostic, got %d, stdout %q, stderr %q", args, code, &stdout, &stderr)
		}
	}
}
