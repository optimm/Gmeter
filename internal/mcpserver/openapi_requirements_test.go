package mcpserver

import (
	"reflect"
	"strings"
	"testing"
)

func TestOpenAPIDiscoveryRequirementsMatchDraft(t *testing.T) {
	const spec = `
openapi: 3.1.1
security:
  - sessionAlias: []
    apiKey: []
  - bearer: []
  - clientCertificate: []
paths:
  /resource/{resourceId}/{undeclared}/{resourceId}:
    $ref: '#/components/pathItems/resource'
  /anonymous:
    head:
      operationId: anonymous
      security: []
  /public:
    get:
      operationId: public
      security:
        - clientCertificate: []
        - {}
  /restricted:
    get:
      operationId: restricted
      security:
        - clientCertificate: []
          bearer: []
components:
  pathItems:
    resource:
      parameters:
        - {name: resourceId, in: path, schema: {type: string}}
        - {name: overridden, in: query, required: true, schema: {type: array}}
        - {name: X-overridden, in: header, required: true}
      get:
        operationId: resource
        parameters:
          - {name: overridden, in: query}
          - {name: x-Overridden, in: header}
          - {name: Authorization, in: header, required: true}
          - {name: preference, in: cookie, required: true, schema: {type: [string, 'null']}}
          - $ref: '#/components/parameters/region'
          - $ref: '#/components/parameters/limit'
        requestBody:
          $ref: '#/components/requestBodies/optional'
  parameters:
    region: {name: X-Region, in: header, required: true, style: simple}
    limit:
      name: limit
      in: query
      required: true
      schema:
        $ref: '#/components/schemas/scalarAlias'
  schemas:
    scalarAlias:
      $ref: '#/components/schemas/limit'
    limit: {type: integer, default: 9001, example: 9876}
  requestBodies:
    optional: {required: false}
  securitySchemes:
    sessionAlias:
      $ref: '#/components/securitySchemes/session'
    session: {type: apiKey, in: cookie, name: session}
    apiKey: {type: apiKey, in: query, name: accessKey}
    bearer: {type: http, scheme: bearer}
    clientCertificate: {type: mutualTLS}
`
	discovery, err := DiscoverOpenAPI(t.Context(), OpenAPIDiscoveryInput{Spec: spec})
	if err != nil {
		t.Fatal(err)
	}
	byID := make(map[string]OpenAPIDiscoveredOperation)
	for _, item := range discovery.Operations {
		byID[item.OperationID] = item
	}
	resource := byID["resource"]
	wantRequired := []OpenAPIRequiredInput{
		{In: "path", Name: "resourceId"},
		{In: "path", Name: "undeclared"},
		{In: "query", Name: "limit"},
		{In: "header", Name: "X-Region"},
		{In: "cookie", Name: "preference"},
	}
	wantAuth := []OpenAPIAuthAlternative{
		{Inputs: []OpenAPIRequiredInput{
			{In: "query", Name: "accessKey", Scheme: "apiKey"},
			{In: "cookie", Name: "session", Scheme: "sessionAlias"},
		}},
		{Inputs: []OpenAPIRequiredInput{{In: "header", Name: "Authorization", Scheme: "bearer"}}},
	}
	if !resource.Supported || !reflect.DeepEqual(resource.RequiredInputs, wantRequired) || !reflect.DeepEqual(resource.AuthAlternatives, wantAuth) {
		t.Errorf("unexpected resource requirements: %+v", resource)
	}
	for _, id := range []string{"anonymous", "public"} {
		item := byID[id]
		if !item.Supported || len(item.AuthAlternatives) != 0 {
			t.Errorf("expected anonymous access to %q, got %+v", id, item)
		}
	}
	restricted := byID["restricted"]
	if restricted.Supported || len(restricted.AuthAlternatives) != 0 ||
		!strings.Contains(strings.Join(restricted.Issues, " "), "no supported authentication alternative") {
		t.Errorf("unexpected restrictions: %+v", restricted)
	}

	settings := OpenAPISuiteSettings{
		BaseURL: "https://staging.example/api",
		Operations: []OpenAPIOperation{{
			OperationID: "resource", Baseline: "main",
			Path:    map[string]string{"resourceId": "a/b", "undeclared": "x"},
			Query:   map[string]string{"limit": "1", "accessKey": "supplied"},
			Headers: map[string]string{"X-Region": "west", "Cookie": "preference=one; session=two"},
		}},
	}
	in := OpenAPISuiteInput{Spec: spec, OpenAPISuiteSettings: settings}
	draft, err := DraftOpenAPISuite(t.Context(), in)
	if err != nil || draft.Outcome != "drafted" || draft.Suite == nil {
		t.Fatalf("expected discovered inputs to draft the operation, got %+v, %v", draft, err)
	}
	if got := draft.Suite.Checks[0].Check.Workload.URL; got != "https://staging.example/api/resource/a%2Fb/x/a%2Fb?accessKey=supplied&limit=1" {
		t.Errorf("unexpected draft URL %q", got)
	}
	in.Operations[0].Headers["Cookie"] = "preference=one"
	draft, err = DraftOpenAPISuite(t.Context(), in)
	if err != nil || draft.Outcome != "needs_input" || !strings.Contains(strings.Join(draft.Operations[0].Issues, " "), `cookie "session"`) {
		t.Errorf("missing half of a security alternative should block the draft, got %+v, %v", draft, err)
	}
	in.Operations[0].Headers["Authorization"] = "Bearer supplied"
	draft, err = DraftOpenAPISuite(t.Context(), in)
	if err != nil || draft.Outcome != "drafted" || draft.Suite == nil {
		t.Errorf("an independent security alternative should draft successfully, got %+v, %v", draft, err)
	}
}

func TestOpenAPIDiscoveryInvalidRequirementsHideDecoderInput(t *testing.T) {
	const spec = `
openapi: 3.1.1
paths:
  /body:
    get:
      operationId: body
      requestBody:
        $ref: '#/components/requestBodies/required'
  /malformed-ref:
    get:
      operationId: malformedRef
      parameters:
        - {$ref: null, name: q, in: query, required: true}
      requestBody: {$ref: '', required: false}
  /refs:
    get:
      operationId: refs
      parameters:
        - $ref: https://private-param.example/hidden
        - $ref: '#/components/parameters/cycle'
        - {name: broken, in: query, required: [private-parameter-data]}
      requestBody:
        $ref: https://private-body.example/hidden
      security:
        - remote: []
  /serialization/{id}:
    get:
      operationId: serialization
      parameters:
        - {name: id, in: path, style: matrix}
        - {name: absentFromPath, in: path, required: true}
        - {name: record, in: query, required: true, schema: {type: object}}
        - {name: list, in: query, required: true, schema: {type: array}}
        - {name: shaped, in: query, required: true, style: deepObject}
        - {name: ignored, in: query, schema: {type: array}}
        - name: remote
          in: query
          required: true
          schema:
            $ref: https://private-schema.example/hidden
        - {name: 'broken header', in: header, required: true}
        - {name: "line\nbreak", in: query, required: true}
        - {name: "bad;cookie", in: cookie, required: true}
components:
  parameters:
    cycle:
      $ref: '#/components/parameters/cycle'
  requestBodies:
    required: {required: true}
  securitySchemes:
    remote:
      $ref: https://private-auth.example/hidden
`
	discovery, err := DiscoverOpenAPI(t.Context(), OpenAPIDiscoveryInput{Spec: spec})
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range discovery.Operations {
		if item.Supported {
			t.Errorf("invalid operation %q was marked supported", item.OperationID)
		}
		issues := strings.Join(item.Issues, "\n")
		for _, hidden := range []string{"private-", "hidden", "ignored", "cycle", "broken header", "line\nbreak", "bad;cookie"} {
			if strings.Contains(issues, hidden) {
				t.Errorf("diagnostics exposed %q: %s", hidden, issues)
			}
		}
		for _, want := range map[string][]string{
			"body":         {"required request body"},
			"malformedRef": {"a parameter", "request body"},
			"refs":         {"a parameter", "request body", "no supported authentication alternative"},
			"serialization": {
				`path parameter "id" uses an unsupported serialization style`,
				`path parameter "absentFromPath" has no matching placeholder`,
				`query parameter "record" has an unsupported schema type`,
				`query parameter "list" has an unsupported schema type`,
				`query parameter "shaped" uses an unsupported serialization style`,
				`query parameter "remote" has an invalid or unresolved schema`,
				"invalid name",
			},
		}[item.OperationID] {
			if !strings.Contains(issues, want) {
				t.Errorf("operation %q missing %q in %s", item.OperationID, want, issues)
			}
		}
	}
}

func TestOpenAPIDiscoveryPathStaticValidation(t *testing.T) {
	for _, test := range []struct{ path, issue string }{
		{"/bad/{id", "invalid path template"},
		{"/bad/{}", "invalid path template"},
		{"/bad/{seg/ment}", "invalid path template"},
		{"/bad/{seg ment}", "invalid path template"},
		{"/bad/{id}?query", "invalid path template"},
		{"/bad/%a{id}", "invalid escape"},
		{"/bad/{id}/%zz", "invalid escape"},
		{"/bad/{id}/%2e%2e", "dot segment"},
		{"/bad/{id}/.", "dot segment"},
		{"/bad/{id}/has space", "URL-escaped"},
	} {
		t.Run(test.path, func(t *testing.T) {
			_, _, issues := (openAPISpec{}).discoveryRequirements(openAPIRoute{method: "GET", path: test.path})
			if !strings.Contains(strings.Join(issues, " "), test.issue) {
				t.Errorf("expected %q, got %v", test.issue, issues)
			}
		})
	}
}

func TestOpenAPIDiscoveryBoundsAuthAlternativeExpansion(t *testing.T) {
	spec := "openapi: 3.1.1\nsecurity:\n" + strings.Repeat("  - key: []\n", 128) + `
paths:
  /lookup:
    get: {operationId: lookup}
components:
  securitySchemes:
    key:
      type: apiKey
      in: query
      name: ` + strings.Repeat("x", 8192) + "\n"
	discovery, err := DiscoverOpenAPI(t.Context(), OpenAPIDiscoveryInput{Spec: spec})
	if err != nil || len(discovery.Operations) != 1 {
		t.Fatalf("expected a bounded discovery result, got %+v, %v", discovery, err)
	}
	item := discovery.Operations[0]
	if item.Supported || len(item.AuthAlternatives) != 0 || !strings.Contains(strings.Join(item.Issues, " "), "size limit") {
		t.Errorf("expected an operation diagnostic about expansion, got %+v", item)
	}
}
