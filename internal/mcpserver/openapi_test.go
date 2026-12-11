package mcpserver

import (
	"context"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const draftTestSpec = `
openapi: 3.1.1
servers:
  - url: https://production.example
security:
  - key: []
    cookies: []
  - token: []
paths:
  /products/{id}:
    $ref: '#/components/pathItems/product'
  /search:
    parameters:
      - {name: q, in: query, required: true}
    head:
      operationId: search
      security: []
  /write:
    post:
      operationId: write
  /external:
    $ref: https://external.example/paths.yaml
components:
  pathItems:
    product:
      parameters:
        - $ref: '#/components/parameters/productID'
        - {name: locale, in: query, required: true}
      get:
        operationId: product
        parameters:
          - {name: locale, in: query}
          - {name: X-Region, in: header, required: true}
  parameters:
    productID: {name: id, in: path, required: true}
  securitySchemes:
    key: {type: apiKey, in: query, name: key}
    cookies: {type: apiKey, in: cookie, name: session}
    token: {type: http, scheme: bearer}
`

func TestOpenAPIDraftMCPAndSuitePreflight(t *testing.T) {
	var hit, lookup atomic.Int32
	baseURL := target(t, func(w http.ResponseWriter, _ *http.Request) { hit.Add(1) })
	opts := Options{BaselineDir: t.TempDir(), Policy: Policy{
		lookup: func(context.Context, string) ([]net.IP, error) {
			lookup.Add(1)
			return []net.IP{net.IPv4(127, 0, 0, 1)}, nil
		},
	}}
	cs := connect(t, opts)
	in := OpenAPISuiteInput{Spec: draftTestSpec, OpenAPISuiteSettings: OpenAPISuiteSettings{
		BaseURL: strings.Replace(baseURL, "127.0.0.1", "localhost", 1) + "/staging/v1/",
		Rate:    2.5, Duration: "1s", Trials: 2,
		Operations: []OpenAPIOperation{
			{OperationID: "search", Baseline: "search-main", Query: map[string]string{"q": "coffee & milk"}},
			{OperationID: "product", Baseline: "product-main", Path: map[string]string{"id": "a/b?"}},
		},
	}}
	draft := func() OpenAPISuiteDraft {
		t.Helper()
		var out OpenAPISuiteDraft
		if e := call(t, cs, "draft_openapi_suite", in, &out); e != "" {
			t.Fatal(e)
		}
		return out
	}
	out := draft()
	if out.Outcome != "needs_input" || out.Suite != nil || out.RequestUnits != 12 || out.LoadSeconds != 4 ||
		len(out.Operations) != 2 || len(out.Operations[0].Issues) > 0 || lookup.Load() != 0 || hit.Load() != 0 {
		t.Fatalf("want missing inputs and full cost without network: %+v", out)
	}
	issues := strings.Join(out.Operations[1].Issues, "\n")
	for _, want := range []string{"X-Region", "Authorization", "session", "query \"key\""} {
		if !strings.Contains(issues, want) {
			t.Errorf("missing %q in %s", want, issues)
		}
	}
	in.Operations[1].Headers = map[string]string{"x-region": "test", "Authorization": "Bearer fake"}
	out = draft()
	if out.Outcome != "drafted" || out.Suite == nil || lookup.Load() != 0 || hit.Load() != 0 {
		t.Fatalf("want complete offline draft: %+v", out)
	}
	if out.Suite.Checks[0].Check.Workload.URL != strings.TrimSuffix(in.BaseURL, "/")+"/search?q=coffee+%26+milk" ||
		out.Suite.Checks[0].Check.Workload.Method != "HEAD" ||
		out.Suite.Checks[1].Check.Workload.URL != strings.TrimSuffix(in.BaseURL, "/")+"/products/a%2Fb%3F" ||
		out.Suite.Checks[1].Check.Workload.Headers["X-Region"] != "test" ||
		out.Suite.Checks[1].Check.Workload.Workers != 1 {
		t.Fatalf("unexpected generated workloads: %+v", out.Suite.Checks)
	}

	s := newService(opts)
	for _, item := range out.Suite.Checks {
		load, err := s.prepareLoad(context.Background(), item.Check.Workload)
		if err != nil {
			t.Fatal(err)
		}
		a, b := baselineSummary(10*time.Millisecond), baselineSummary(10*time.Millisecond)
		a.Run.WorkloadFingerprint, b.Run.WorkloadFingerprint = load.fingerprint, load.fingerprint
		_, err = s.baselines.saveTrials(item.Check.Baseline, []regressionRun{{RunID: "fixture1", Summary: a}, {RunID: "fixture2", Summary: b}})
		if err != nil {
			t.Fatal(err)
		}
	}
	var plan RegressionSuiteResult
	if e := call(t, cs, "plan_regression_suite", out.Suite, &plan); e != "" {
		t.Fatal(e)
	}
	if plan.Outcome != "ready" || plan.RequestUnits == nil || *plan.RequestUnits != out.RequestUnits ||
		plan.LoadSeconds == nil || *plan.LoadSeconds != out.LoadSeconds || hit.Load() != 0 {
		t.Fatalf("generated suite should pass preflight at the estimated cost without traffic: %+v", plan)
	}
}

func TestOpenAPIDraftIssuesDoNotExportAPartialSuite(t *testing.T) {
	in := OpenAPISuiteInput{Spec: draftTestSpec, OpenAPISuiteSettings: OpenAPISuiteSettings{
		BaseURL: "https://staging.example",
		Operations: []OpenAPIOperation{
			{OperationID: "search"},
			{OperationID: "product"},
			{OperationID: "write", Baseline: "main"},
			{OperationID: "unknown", Baseline: "main"},
		},
	}}
	out, err := DraftOpenAPISuite(t.Context(), in)
	if err != nil || out.Outcome != "needs_input" || out.Suite != nil || len(out.Operations) != 4 {
		t.Fatalf("want issues for the requested operations, got %+v, %v", out, err)
	}
	for i, want := range []string{"required query", "required path", "GET and HEAD", "was not found"} {
		if !strings.Contains(strings.Join(out.Operations[i].Issues, " "), want) {
			t.Errorf("operation %d should report %q, got %v", i, want, out.Operations[i].Issues)
		}
	}
}

func TestOpenAPIDraftRejectsInvalidInputs(t *testing.T) {
	valid := OpenAPISuiteInput{Spec: draftTestSpec, OpenAPISuiteSettings: OpenAPISuiteSettings{
		BaseURL: "https://staging.example", Operations: []OpenAPIOperation{{OperationID: "search"}},
	}}
	for _, test := range []struct {
		name string
		set  func(*OpenAPISuiteInput)
	}{
		{"invalid URL", func(in *OpenAPISuiteInput) { in.BaseURL = "https://user@staging.example" }},
		{"multiple documents", func(in *OpenAPISuiteInput) { in.Spec += "\n---\nother: value\n" }},
		{"oversized spec", func(in *OpenAPISuiteInput) { in.Spec = strings.Repeat(" ", MaxOpenAPISpecBytes+1) }},
		{"overflow", func(in *OpenAPISuiteInput) { in.Duration, in.Trials = "1000000h", 10 }},
		{"repeated selection", func(in *OpenAPISuiteInput) { in.Operations = append(in.Operations, in.Operations[0]) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			in := valid
			test.set(&in)
			if out, err := DraftOpenAPISuite(t.Context(), in); err == nil {
				t.Fatalf("expected invalid input error, got %+v", out)
			}
		})
	}
}
