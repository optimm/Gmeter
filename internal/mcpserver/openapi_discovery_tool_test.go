package mcpserver

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

func TestOpenAPIDiscoveryMCPHandoff(t *testing.T) {
	var hits, lookups atomic.Int32
	server := target(t, func(http.ResponseWriter, *http.Request) { hits.Add(1) })
	cs := connect(t, Options{Policy: Policy{
		lookup: func(context.Context, string) ([]net.IP, error) {
			lookups.Add(1)
			return []net.IP{net.IPv4(127, 0, 0, 1)}, nil
		},
	}})
	spec := fmt.Sprintf(`
openapi: 3.1.0
servers:
  - url: %s
paths:
  /a-search:
    head:
      operationId: search
      parameters:
        - {name: q, in: query, required: true, example: example-is-not-an-input}
      security:
        - bearer: []
  /b-remote:
    get:
      operationId: remote
      parameters:
        - $ref: %s/parameter.yaml
components:
  securitySchemes:
    bearer: {type: http, scheme: bearer}
`, server, server)
	type input struct {
		In   string `json:"in"`
		Name string `json:"name"`
	}
	type operation struct {
		OperationID      string  `json:"operation_id"`
		Method           string  `json:"method"`
		Supported        bool    `json:"supported"`
		RequiredInputs   []input `json:"required_inputs"`
		AuthAlternatives []struct {
			Inputs []input `json:"inputs"`
		} `json:"auth_alternatives"`
	}
	type discoveryPage struct {
		Total               int         `json:"total"`
		NextOffset          *int        `json:"next_offset"`
		Operations          []operation `json:"operations"`
		SuggestedOperations []struct {
			OperationID string `json:"operation_id"`
		} `json:"suggested_operations"`
	}
	var discovery discoveryPage
	if e := call(t, cs, "discover_openapi", OpenAPIDiscoveryInput{Spec: spec, Limit: 1}, &discovery); e != "" {
		t.Fatal(e)
	}
	if discovery.Total != 2 || discovery.NextOffset == nil || *discovery.NextOffset != 1 || len(discovery.Operations) != 1 ||
		len(discovery.SuggestedOperations) != 1 || discovery.SuggestedOperations[0].OperationID != "search" {
		t.Fatalf("unexpected discovery page: %+v", discovery)
	}
	op := discovery.Operations[0]
	if op.OperationID != "search" || op.Method != "HEAD" || !op.Supported || len(op.RequiredInputs) != 1 ||
		op.RequiredInputs[0] != (input{In: "query", Name: "q"}) || len(op.AuthAlternatives) != 1 ||
		len(op.AuthAlternatives[0].Inputs) != 1 || op.AuthAlternatives[0].Inputs[0] != (input{In: "header", Name: "Authorization"}) {
		t.Fatalf("unexpected operation requirements: %+v", op)
	}
	var next discoveryPage
	if e := call(t, cs, "discover_openapi", OpenAPIDiscoveryInput{Spec: spec, Offset: *discovery.NextOffset, Limit: 1}, &next); e != "" {
		t.Fatal(e)
	}
	if next.Total != 2 || next.NextOffset != nil || len(next.Operations) != 1 || next.Operations[0].OperationID != "remote" ||
		next.Operations[0].Supported || len(next.SuggestedOperations) != 0 {
		t.Fatalf("unexpected page with unavailable external parameter: %+v", next)
	}
	base := strings.Replace(server, "127.0.0.1", "localhost", 1) + "/staging"
	in := OpenAPISuiteInput{Spec: spec, OpenAPISuiteSettings: OpenAPISuiteSettings{
		BaseURL: base,
		Operations: []OpenAPIOperation{{
			OperationID: discovery.SuggestedOperations[0].OperationID,
			Baseline:    "search-release",
			Query:       map[string]string{"q": "test search"},
			Headers:     map[string]string{"Authorization": "Bearer test"},
		}},
	}}
	var draft OpenAPISuiteDraft
	if e := call(t, cs, "draft_openapi_suite", in, &draft); e != "" {
		t.Fatal(e)
	}
	if draft.Outcome != "drafted" || draft.Suite == nil || len(draft.Suite.Checks) != 1 ||
		draft.Suite.Checks[0].Check.Workload.URL != base+"/a-search?q=test+search" {
		t.Fatalf("unexpected offline draft: %+v", draft)
	}
	if hits.Load() != 0 || lookups.Load() != 0 {
		t.Errorf("discovery or draft used the network: %d requests, %d policy lookups", hits.Load(), lookups.Load())
	}
}
