package mcpserver

import (
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"golang.org/x/net/http/httpguts"
	"gopkg.in/yaml.v3"
)

type openAPIParameter struct {
	Name     string    `yaml:"name"`
	In       string    `yaml:"in"`
	Required bool      `yaml:"required"`
	Style    string    `yaml:"style"`
	Content  yaml.Node `yaml:"content"`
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
	checks, parameterIssues := spec.parameters(route)
	issues = append(issues, parameterIssues...)
	for _, p := range checks {
		_, present := requestValue(p.In, p.Name, op, request)
		if p.In != "path" && p.Required && !present {
			issues = append(issues, fmt.Sprintf("provide required %s parameter %q", p.In, p.Name))
		}
		if (present || p.Required) && !p.scalarStyle() {
			issues = append(issues, fmt.Sprintf("%s parameter %q uses an unsupported serialization style", p.In, p.Name))
		}
	}
	targetURL, pathIssues := openAPITargetURL(base, route.path, op)
	issues = append(issues, pathIssues...)

	if route.action.RequestBody.Kind != 0 {
		var body struct {
			Required bool `yaml:"required"`
		}
		if err := openAPIDecode(route.action.RequestBody, "requestBodies", spec.Components.RequestBodies, &body); err != nil {
			issues = append(issues, err.Error())
		} else if body.Required {
			issues = append(issues, "operations with a required request body are unsupported")
		}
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

func (spec openAPISpec) parameters(route openAPIRoute) ([]openAPIParameter, []string) {
	params := make(map[string]openAPIParameter)
	var issues []string
	// Operation parameters override path parameters with the same name and location.
	for _, entries := range [][]yaml.Node{route.params, route.action.Parameters} {
		for _, node := range entries {
			var p openAPIParameter
			if err := openAPIDecode(node, "parameters", spec.Components.Parameters, &p); err != nil {
				issues = append(issues, err.Error())
				continue
			}
			if p.Name == "" || (p.In != "path" && p.In != "query" && p.In != "header" && p.In != "cookie") {
				issues = append(issues, "a parameter has no name or uses an unsupported location")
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
			params[p.In+":"+name] = p
		}
	}
	ordered := make([]openAPIParameter, 0, len(params))
	for _, key := range slices.Sorted(maps.Keys(params)) {
		ordered = append(ordered, params[key])
	}
	return ordered, issues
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

func openAPITargetURL(base *url.URL, path string, op OpenAPIOperation) (string, []string) {
	if strings.ContainsAny(path, "?#") || strings.ContainsAny(openAPIPathVar.ReplaceAllString(path, ""), "{}") {
		return "", []string{"operation has an invalid path template"}
	}
	var issues []string
	missing := make(map[string]bool)
	escaped := openAPIPathVar.ReplaceAllStringFunc(path, func(variable string) string {
		name := variable[1 : len(variable)-1]
		if value := op.Path[name]; value != "" {
			return url.PathEscape(value)
		}
		if !missing[name] {
			issues = append(issues, fmt.Sprintf("provide required path parameter %q", name))
			missing[name] = true
		}
		return variable
	})
	if len(issues) > 0 {
		return "", issues
	}
	for segment := range strings.SplitSeq(escaped, "/") {
		part, err := url.PathUnescape(segment)
		if err != nil || part == "." || part == ".." {
			return "", []string{"operation path contains an invalid escape or dot segment"}
		}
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
	security := spec.Security
	if route.action.Security != nil {
		security = *route.action.Security
	}
	if len(security) == 0 {
		return ""
	}
	var alternatives []string
	for _, alternative := range security {
		var missing []string
		for _, name := range slices.Sorted(maps.Keys(alternative)) {
			var scheme struct {
				Type string `yaml:"type"`
				In   string `yaml:"in"`
				Name string `yaml:"name"`
			}
			if err := openAPIDecode(spec.Components.SecuritySchemes[name], "securitySchemes", spec.Components.SecuritySchemes, &scheme); err != nil {
				missing = append(missing, fmt.Sprintf("a supported security scheme for %q", name))
				continue
			}
			switch scheme.Type {
			case "http", "oauth2", "openIdConnect":
				scheme.In, scheme.Name = "header", "Authorization"
			case "apiKey":
				// Use the location and name declared by the spec.
			default:
				scheme.In = ""
			}
			if scheme.Name == "" || (scheme.In != "header" && scheme.In != "query" && scheme.In != "cookie") {
				missing = append(missing, fmt.Sprintf("a supported security scheme for %q", name))
				continue
			}
			if value, _ := requestValue(scheme.In, scheme.Name, op, req); value == "" {
				missing = append(missing, fmt.Sprintf("%s %q for %q", scheme.In, scheme.Name, name))
			}
		}
		if len(missing) == 0 {
			return ""
		}
		alternatives = append(alternatives, strings.Join(missing, " and "))
	}
	return "provide authentication inputs for one of the alternatives (" + strings.Join(alternatives, " or ") + ")"
}
