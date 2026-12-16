package mcpserver

import (
	"fmt"
	"iter"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"unicode"

	"golang.org/x/net/http/httpguts"
	"gopkg.in/yaml.v3"
)

type openAPIParameter struct {
	Name     string    `yaml:"name"`
	In       string    `yaml:"in"`
	Required bool      `yaml:"required"`
	Style    string    `yaml:"style"`
	Content  yaml.Node `yaml:"content"`
	Schema   yaml.Node `yaml:"schema"`
}

func openAPIHeaders(values map[string]string) (http.Header, error) {
	h := make(http.Header, len(values))
	for name, value := range values {
		if !httpguts.ValidHeaderFieldName(name) || !httpguts.ValidHeaderFieldValue(value) {
			return nil, fmt.Errorf("invalid request header %q", name)
		}
		if _, exists := h[http.CanonicalHeaderKey(name)]; exists {
			return nil, fmt.Errorf("duplicate request header %q", name)
		}
		h.Set(name, value)
	}
	return h, nil
}

func (spec openAPISpec) draftTarget(base *url.URL, route openAPIRoute, op OpenAPIOperation) (TargetInput, []string) {
	if route.method != http.MethodGet && route.method != http.MethodHead {
		return TargetInput{}, []string{"suite drafting supports GET and HEAD operations"}
	}

	var issues []string
	headers, err := openAPIHeaders(op.Headers)
	if err != nil {
		issues = append(issues, err.Error())
	}
	request := &http.Request{Header: headers}
	path, pathIssue := parseOpenAPIPath(route.path)
	if pathIssue != "" {
		issues = append(issues, pathIssue)
	}
	checks, parameterIssues := spec.parameters(route, path.variables)
	issues = append(issues, parameterIssues...)
	for _, p := range checks {
		_, present := requestValue(p.In, p.Name, op, request)
		if p.In != "path" && p.Required && !present {
			issues = append(issues, fmt.Sprintf("provide required %s parameter %q", p.In, p.Name))
		}
		if present || p.Required || p.In == "path" {
			if issue := spec.parameterIssue(p); issue != "" {
				issues = append(issues, issue)
			}
		}
	}
	var targetURL string
	if pathIssue == "" {
		var pathIssues []string
		targetURL, pathIssues = path.targetURL(base, op)
		issues = append(issues, pathIssues...)
	}
	if issue := spec.requestBodyIssue(route); issue != "" {
		issues = append(issues, issue)
	}
	if issue := spec.securityIssue(route, op, request); issue != "" {
		issues = append(issues, issue)
	}
	if len(issues) > 0 {
		return TargetInput{}, issues
	}
	target := TargetInput{URL: targetURL, Method: route.method}
	if len(headers) > 0 {
		target.Headers = make(map[string]string, len(headers))
		for name := range headers {
			target.Headers[name] = headers.Get(name)
		}
	}
	return target, nil
}

func (spec openAPISpec) parameters(route openAPIRoute, pathVariables map[string]bool) ([]openAPIParameter, []string) {
	params := make(map[string]openAPIParameter)
	refs := make(map[string]*openAPIParameter)
	var issues []string
	// Operation parameters override path parameters with the same name and location.
	for _, entries := range [][]yaml.Node{route.params, route.action.Parameters} {
		for _, node := range entries {
			ref := openAPIRef(node)
			p, cached := refs[ref]
			if !cached {
				p = new(openAPIParameter)
				if err := openAPIDecode(node, "parameters", spec.Components.Parameters, p); err != nil {
					p = nil
				}
				if ref != "" {
					refs[ref] = p
				}
			}
			if p == nil {
				issues = appendOpenAPIIssue(issues, "a parameter is invalid or has an unresolved reference")
				continue
			}
			if !validOpenAPIInputName(p.In, p.Name) {
				issues = appendOpenAPIIssue(issues, "a parameter has an invalid name or uses an unsupported location")
				continue
			}
			name := p.Name
			if p.In == "header" {
				name = http.CanonicalHeaderKey(name)
				switch name {
				case "Accept", "Content-Type", "Authorization":
					continue // OpenAPI ignores these as Parameter Objects.
				}
			}
			params[p.In+":"+name] = *p
		}
	}
	ordered := make([]openAPIParameter, 0, len(params))
	for _, key := range slices.Sorted(maps.Keys(params)) {
		p := params[key]
		if p.In == "path" && pathVariables != nil && !pathVariables[p.Name] {
			issues = append(issues, fmt.Sprintf("path parameter %q has no matching placeholder", p.Name))
			continue
		}
		ordered = append(ordered, p)
	}
	return ordered, issues
}

func appendOpenAPIIssue(issues []string, issue string) []string {
	if !slices.Contains(issues, issue) {
		return append(issues, issue)
	}
	return issues
}

func validOpenAPIInputName(location, name string) bool {
	if name == "" || strings.ContainsFunc(name, unicode.IsControl) {
		return false
	}
	switch location {
	case "path", "query":
		return true
	case "header", "cookie":
		return httpguts.ValidHeaderFieldName(name)
	default:
		return false
	}
}

func (p openAPIParameter) scalarStyle() bool {
	if p.Content.Kind != 0 {
		return false
	}
	if p.Style == "" {
		return true
	}
	switch p.In {
	case "path", "header":
		return p.Style == "simple"
	default:
		return p.Style == "form"
	}
}

func (spec openAPISpec) parameterIssue(p openAPIParameter) string {
	if !p.scalarStyle() {
		return fmt.Sprintf("%s parameter %q uses an unsupported serialization style", p.In, p.Name)
	}
	if p.Schema.Kind == 0 {
		return ""
	}
	var schema struct {
		Type yaml.Node `yaml:"type"`
	}
	if p.Schema.Kind == yaml.ScalarNode && p.Schema.ShortTag() == "!!bool" && strings.EqualFold(p.Schema.Value, "true") {
		return ""
	}
	if err := openAPIDecode(p.Schema, "schemas", spec.Components.Schemas, &schema); err != nil {
		return fmt.Sprintf("%s parameter %q has an invalid or unresolved schema", p.In, p.Name)
	}
	if !scalarOpenAPIType(schema.Type) {
		return fmt.Sprintf("%s parameter %q has an unsupported schema type for scalar values", p.In, p.Name)
	}
	return ""
}

func scalarOpenAPIType(node yaml.Node) bool {
	if node.Kind == 0 {
		return true // No explicit type restriction.
	}
	types := node.Content
	if node.Kind != yaml.SequenceNode {
		types = []*yaml.Node{&node}
	}
	var scalar bool
	for _, kind := range types {
		if kind.Kind != yaml.ScalarNode || kind.ShortTag() != "!!str" {
			return false
		}
		switch kind.Value {
		case "boolean", "integer", "number", "string":
			scalar = true
		case "null":
			// In 3.1, a nullable scalar may list null alongside its scalar type.
		default:
			return false
		}
	}
	return scalar
}

func (spec openAPISpec) requestBodyIssue(route openAPIRoute) string {
	if route.action.RequestBody.Kind == 0 {
		return ""
	}
	var body struct {
		Required bool `yaml:"required"`
	}
	if err := openAPIDecode(route.action.RequestBody, "requestBodies", spec.Components.RequestBodies, &body); err != nil {
		return "request body is invalid or has an unresolved reference"
	}
	if body.Required {
		return "operations with a required request body are unsupported"
	}
	return ""
}

func requestValue(location, name string, op OpenAPIOperation, req *http.Request) (string, bool) {
	switch location {
	case "path":
		value, ok := op.Path[name]
		return value, ok
	case "query":
		value, ok := op.Query[name]
		return value, ok
	case "header":
		values := req.Header.Values(name)
		if len(values) > 0 {
			return values[0], true
		}
	case "cookie":
		if cookie, err := req.Cookie(name); err == nil {
			return cookie.Value, true
		}
	}
	return "", false
}

type openAPIPathTemplate struct {
	path      string
	variables map[string]bool
}

func parseOpenAPIPath(path string) (openAPIPathTemplate, string) {
	const invalidTemplate = "operation has an invalid path template"
	if !strings.HasPrefix(path, "/") || strings.ContainsAny(path, "?#") {
		return openAPIPathTemplate{}, invalidTemplate
	}
	variables := make(map[string]bool)
	var invalidName bool
	shape := openAPIPathVar.ReplaceAllStringFunc(path, func(variable string) string {
		name := variable[1 : len(variable)-1]
		if strings.Contains(name, "/") || strings.ContainsFunc(name, unicode.IsSpace) || !validOpenAPIInputName("path", name) {
			invalidName = true
		}
		variables[name] = true
		return "x"
	})
	if invalidName || strings.ContainsAny(shape, "{}") {
		return openAPIPathTemplate{}, invalidTemplate
	}
	return openAPIPathTemplate{path: path, variables: variables}, openAPIEscapedPathIssue(shape)
}

func openAPIEscapedPathIssue(escaped string) string {
	for segment := range strings.SplitSeq(escaped, "/") {
		part, err := url.PathUnescape(segment)
		if err != nil || part == "." || part == ".." {
			return "operation path contains an invalid escape or dot segment"
		}
	}
	decoded, _ := url.PathUnescape(escaped) // Each segment passed above.
	u := url.URL{Path: decoded, RawPath: escaped}
	if u.EscapedPath() != escaped {
		return "operation path contains characters that must be URL-escaped in the spec"
	}
	return ""
}

func (path openAPIPathTemplate) targetURL(base *url.URL, op OpenAPIOperation) (string, []string) {
	var issues []string
	for _, name := range slices.Sorted(maps.Keys(path.variables)) {
		if op.Path[name] == "" {
			issues = append(issues, fmt.Sprintf("provide required path parameter %q", name))
		}
	}
	if len(issues) > 0 {
		return "", issues
	}
	escaped := openAPIPathVar.ReplaceAllStringFunc(path.path, func(variable string) string {
		return url.PathEscape(op.Path[variable[1:len(variable)-1]])
	})
	if issue := openAPIEscapedPathIssue(escaped); issue != "" {
		return "", []string{issue}
	}
	u := *base
	u.RawPath = strings.TrimRight(base.EscapedPath(), "/") + escaped
	u.Path, _ = url.PathUnescape(u.RawPath) // both parts have been checked
	if u.EscapedPath() != u.RawPath {
		return "", []string{"operation path contains characters that must be URL-escaped in the spec"}
	}
	query := make(url.Values, len(op.Query))
	for name, value := range op.Query {
		query.Set(name, value)
	}
	u.RawQuery = query.Encode()
	if _, err := http.NewRequest(http.MethodGet, u.String(), nil); err != nil {
		return "", []string{"could not form the operation's HTTP URL"}
	}
	return u.String(), nil
}

func (spec openAPISpec) securityIssue(route openAPIRoute, op OpenAPIOperation, req *http.Request) string {
	var alternatives []string
	for alternative := range spec.securityInputs(route) {
		var missing []string
		for _, input := range alternative {
			if input.In == "" {
				missing = append(missing, fmt.Sprintf("a supported security scheme for %q", input.Scheme))
				continue
			}
			if value, _ := requestValue(input.In, input.Name, op, req); value == "" {
				missing = append(missing, fmt.Sprintf("%s %q for %q", input.In, input.Name, input.Scheme))
			}
		}
		if len(missing) == 0 {
			return ""
		}
		alternatives = append(alternatives, strings.Join(missing, " and "))
	}
	if len(alternatives) == 0 {
		return ""
	}
	return "provide authentication inputs for one of the alternatives (" + strings.Join(alternatives, " or ") + ")"
}

func (spec openAPISpec) securityInputs(route openAPIRoute) iter.Seq[[]OpenAPIRequiredInput] {
	return func(yield func([]OpenAPIRequiredInput) bool) {
		security := spec.Security
		if route.action.Security != nil {
			security = *route.action.Security
		}
		for _, alternative := range security {
			if len(alternative) == 0 {
				return // An empty requirement makes authentication optional.
			}
		}
		cached := make(map[string]OpenAPIRequiredInput)
		for _, alternative := range security {
			inputs := make([]OpenAPIRequiredInput, 0, len(alternative))
			for _, name := range slices.Sorted(maps.Keys(alternative)) {
				input, ok := cached[name]
				if !ok {
					input = spec.securityInput(name)
					cached[name] = input
				}
				inputs = append(inputs, input)
			}
			if !yield(inputs) {
				return
			}
		}
	}
}

func (spec openAPISpec) securityInput(name string) OpenAPIRequiredInput {
	input := OpenAPIRequiredInput{Scheme: name}
	var scheme struct {
		Type string `yaml:"type"`
		In   string `yaml:"in"`
		Name string `yaml:"name"`
	}
	if name == "" || strings.ContainsFunc(name, unicode.IsControl) {
		return input
	}
	if err := openAPIDecode(spec.Components.SecuritySchemes[name], "securitySchemes", spec.Components.SecuritySchemes, &scheme); err != nil {
		return input
	}
	switch scheme.Type {
	case "http", "oauth2", "openIdConnect":
		input.In, input.Name = "header", "Authorization"
	case "apiKey":
		if scheme.In != "path" && validOpenAPIInputName(scheme.In, scheme.Name) {
			input.In, input.Name = scheme.In, scheme.Name
		}
	}
	return input
}
