package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
)

func TestOpenAPIDiscoveryPagesAndSuggestions(t *testing.T) {
	spec := `
openapi: 3.1.1
servers:
  - url: https://production.example
paths:
  /z: {get: {operationId: duplicate}}
  /y: {get: {operationId: padded}}
  /h: {head: {operationId: headOnly}}
  /g: {get: {operationId: ' padded '}}
  /f: {get: {operationId: ready}}
  /e: {get: {operationId: duplicate}}
  /d: {post: {operationId: write}}
  /c: {get: {operationId: retired, deprecated: true}}
  /b: {$ref: 'https://external.example/paths.yaml?token=secret'}
  /a:
    head: {}
    get:
      operationId: needsQuery
      description: private-description
      parameters:
        - name: q
          in: query
          required: true
          schema: {type: string, default: private-default, example: private-example}
`
	out, err := DiscoverOpenAPI(t.Context(), OpenAPIDiscoveryInput{Spec: spec, Limit: 8})
	if err != nil {
		t.Fatal(err)
	}
	if out.Total != 11 || out.NextOffset == nil || *out.NextOffset != 8 || len(out.Operations) != 8 {
		t.Fatalf("unexpected first page %+v", out)
	}
	wantPaths := []string{"/a", "/a", "/b", "/c", "/d", "/e", "/f", "/g"}
	wantMethods := []string{"GET", "HEAD", "", "GET", "POST", "GET", "GET", "GET"}
	wantIssues := []string{"", "no operation ID", "could not be resolved", "", "GET and HEAD", "more than once", "", "after trimming"}
	for i, item := range out.Operations {
		if item.Path != wantPaths[i] || item.Method != wantMethods[i] || item.Supported != (wantIssues[i] == "") ||
			item.Deprecated != (i == 3) || !strings.Contains(strings.Join(item.Issues, " "), wantIssues[i]) {
			t.Errorf("unexpected row %d %+v", i, item)
		}
	}
	if required := out.Operations[0].RequiredInputs; len(required) != 1 || required[0].In != "query" || required[0].Name != "q" {
		t.Fatalf("unexpected query requirement %+v", required)
	}
	assertOpenAPISuggestions(t, out, "ready", "needsQuery")
	data, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"production.example", "external.example", "token=secret", "private-description", "private-default", "private-example"} {
		if strings.Contains(string(data), secret) {
			t.Errorf("output includes %q", secret)
		}
	}

	next, err := DiscoverOpenAPI(t.Context(), OpenAPIDiscoveryInput{Spec: spec, Offset: *out.NextOffset, Limit: 8})
	if err != nil {
		t.Fatal(err)
	}
	if next.Total != 11 || next.NextOffset != nil || len(next.Operations) != 3 || next.Operations[0].Path != "/h" ||
		next.Operations[1].Supported || next.Operations[2].Supported {
		t.Fatalf("unexpected second page %+v", next)
	}
	assertOpenAPISuggestions(t, next, "headOnly")
	empty, err := DiscoverOpenAPI(t.Context(), OpenAPIDiscoveryInput{Spec: spec, Offset: math.MaxInt})
	if err != nil || empty.Total != 11 || empty.NextOffset != nil || len(empty.Operations) != 0 || len(empty.SuggestedOperations) != 0 {
		t.Fatalf("unexpected empty page %+v, %v", empty, err)
	}
}

func assertOpenAPISuggestions(t *testing.T, out OpenAPIDiscoveryResult, want ...string) {
	t.Helper()
	ids := make([]string, 0, len(out.SuggestedOperations))
	for _, suggestion := range out.SuggestedOperations {
		ids = append(ids, suggestion.OperationID)
		if suggestion.Baseline != "" || suggestion.Environment != "" || len(suggestion.Path)+len(suggestion.Query)+len(suggestion.Headers) != 0 {
			t.Fatalf("suggestion includes values %+v", suggestion)
		}
	}
	if !slices.Equal(ids, want) {
		t.Fatalf("suggestions %q, want %q", ids, want)
	}
}

func TestOpenAPIDiscoveryDraftHandoff(t *testing.T) {
	out, err := DiscoverOpenAPI(t.Context(), OpenAPIDiscoveryInput{Spec: draftTestSpec})
	if err != nil {
		t.Fatal(err)
	}
	if out.Total != 4 || len(out.Operations) != 4 || out.Operations[1].OperationID != "product" {
		t.Fatalf("unexpected discovery %+v", out)
	}
	assertOpenAPISuggestions(t, out, "product", "search")
	for i := range out.SuggestedOperations {
		op := &out.SuggestedOperations[i]
		op.Baseline = op.OperationID
		switch op.OperationID {
		case "product":
			op.Path = map[string]string{"id": "item/1"}
			op.Headers = map[string]string{"X-Region": "test", "Authorization": "Bearer fixture"}
		case "search":
			op.Query = map[string]string{"q": "book"}
		}
	}
	draft, err := DraftOpenAPISuite(t.Context(), OpenAPISuiteInput{Spec: draftTestSpec, OpenAPISuiteSettings: OpenAPISuiteSettings{
		BaseURL: "https://staging.example/v1", Operations: out.SuggestedOperations,
	}})
	if err != nil || draft.Outcome != "drafted" || draft.Suite == nil || len(draft.Suite.Checks) != 2 {
		t.Fatalf("suggestions should draft once completed, got %+v, %v", draft, err)
	}
	if url := draft.Suite.Checks[0].Check.Workload.URL; url != "https://staging.example/v1/products/item%2F1" {
		t.Fatalf("unexpected draft URL %s", url)
	}
}

func TestOpenAPIDiscoveryDefaultAndMaximumPage(t *testing.T) {
	var spec strings.Builder
	spec.WriteString("openapi: 3.0.4\npaths:\n")
	for i := 110; i >= 0; i-- {
		fmt.Fprintf(&spec, "  /r%03d: {get: {operationId: op%03d}}\n", i, i)
	}
	for _, tc := range []struct{ requested, expected int }{{0, 50}, {100, 100}} {
		out, err := DiscoverOpenAPI(t.Context(), OpenAPIDiscoveryInput{Spec: spec.String(), Limit: tc.requested})
		if err != nil || out.Total != 111 || out.NextOffset == nil || *out.NextOffset != tc.expected ||
			len(out.Operations) != tc.expected || len(out.SuggestedOperations) != maxSuiteChecks ||
			out.SuggestedOperations[0].OperationID != "op000" || out.SuggestedOperations[9].OperationID != "op009" {
			t.Fatalf("unexpected page for limit %d, got %+v, %v", tc.requested, out, err)
		}
	}
}

func TestOpenAPIDiscoveryLocalPathReferences(t *testing.T) {
	spec := `
openapi: 3.1.0
paths:
  /a: {$ref: '#/components/pathItems/hop'}
  /b: {$ref: '#/components/pathItems/cycle'}
  /c: {$ref: '#/components/pathItems/missing'}
  /d: {$ref: '', get: {operationId: ignored}}
  /e: {$ref: {}}
components:
  pathItems:
    hop: {$ref: '#/components/pathItems/target'}
    target: {get: {operationId: endpoint}}
    cycle: {$ref: '#/components/pathItems/cycle'}
`
	out, err := DiscoverOpenAPI(t.Context(), OpenAPIDiscoveryInput{Spec: spec})
	if err != nil || out.Total != 5 || len(out.Operations) != 5 {
		t.Fatalf("unexpected result %+v, %v", out, err)
	}
	assertOpenAPISuggestions(t, out, "endpoint")
	for _, item := range out.Operations[1:] {
		if item.OperationID != "" || item.Method != "" || item.Supported || len(item.Issues) != 1 ||
			!strings.Contains(item.Issues[0], "local component") || strings.Contains(item.Issues[0], "#/components") {
			t.Errorf("expected path-only reference issue, got %+v", item)
		}
	}
}

func TestOpenAPIDiscoveryInputLimitsAndCancellation(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   OpenAPIDiscoveryInput
		want string
	}{
		{"negative offset", OpenAPIDiscoveryInput{Spec: draftTestSpec, Offset: -1}, "offset"},
		{"negative limit", OpenAPIDiscoveryInput{Spec: draftTestSpec, Limit: -1}, "limit"},
		{"too many rows", OpenAPIDiscoveryInput{Spec: draftTestSpec, Limit: 101}, "limit"},
		{"oversized spec", OpenAPIDiscoveryInput{Spec: strings.Repeat(" ", MaxOpenAPISpecBytes+1)}, "exceeds"},
		{"multiple documents", OpenAPIDiscoveryInput{Spec: draftTestSpec + "\n---\nother: value\n"}, "exactly one"},
		{"wrong version", OpenAPIDiscoveryInput{Spec: strings.Replace(draftTestSpec, "3.1.1", "3.2.0", 1)}, "3.0 or 3.1"},
		{"private parse error", OpenAPIDiscoveryInput{Spec: draftTestSpec + "\npaths: private-value\n"}, "expected an OpenAPI"},
		{"unrelated malformed operation", OpenAPIDiscoveryInput{Spec: "openapi: 3.0.4\npaths:\n  /a: {get: {operationId: a}}\n  /b: {get: private-value}"}, "invalid OpenAPI operation"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := DiscoverOpenAPI(t.Context(), tc.in)
			if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "private-value") || len(out.Operations) != 0 {
				t.Fatalf("unexpected result %+v, %v, wanted %q", out, err, tc.want)
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := DiscoverOpenAPI(ctx, OpenAPIDiscoveryInput{Spec: draftTestSpec}); !errors.Is(err, context.Canceled) {
		t.Fatalf("wanted cancellation, got %v", err)
	}
}

func TestOpenAPIDiscoveryBoundsExpandedInputs(t *testing.T) {
	var spec strings.Builder
	spec.WriteString("openapi: 3.1.1\npaths:\n")
	for i := range 100 {
		fmt.Fprintf(&spec, "  /r%03d: {$ref: '#/components/pathItems/shared'}\n", i)
	}
	spec.WriteString("components:\n  pathItems:\n    shared: {get: {operationId: ")
	spec.WriteString(strings.Repeat("x", 20000))
	spec.WriteString("}}\n")
	out, err := DiscoverOpenAPI(t.Context(), OpenAPIDiscoveryInput{Spec: spec.String(), Limit: 100})
	if err == nil || !strings.Contains(err.Error(), "smaller page") || len(out.Operations) != 0 {
		t.Fatalf("expected response growth to be bounded, got %d operations, %v", len(out.Operations), err)
	}
	out, err = DiscoverOpenAPI(t.Context(), OpenAPIDiscoveryInput{Spec: spec.String(), Limit: 1})
	if err != nil || out.Total != 100 || len(out.Operations) != 1 || out.Operations[0].Supported {
		t.Fatalf("a small page should succeed and show the duplicated operation, got %d operations, %v", len(out.Operations), err)
	}

	spec.Reset()
	spec.WriteString("openapi: 3.1.1\npaths: {/a: {get: {operationId: a}}}\nx-0: &list0 [0]\n")
	for i := 1; i < 8; i++ {
		fmt.Fprintf(&spec, "x-%d: &list%d [%s*list%d]\n", i, i, strings.Repeat(fmt.Sprintf("*list%d,", i-1), 9), i-1)
	}
	if _, err := DiscoverOpenAPI(t.Context(), OpenAPIDiscoveryInput{Spec: spec.String()}); err == nil || !strings.Contains(err.Error(), "aliases expand") {
		t.Fatalf("expected bounded alias expansion, got %v", err)
	}
}
