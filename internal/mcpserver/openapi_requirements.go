package mcpserver

import (
	"encoding/json"
	"maps"
	"slices"
)

type OpenAPIRequiredInput struct {
	In     string `json:"in"`
	Name   string `json:"name"`
	Scheme string `json:"scheme,omitempty"`
}

// OpenAPIAuthAlternative contains all inputs needed for one authentication option.
type OpenAPIAuthAlternative struct {
	Inputs []OpenAPIRequiredInput `json:"inputs"`
}

func (spec openAPISpec) discoveryRequirements(route openAPIRoute) ([]OpenAPIRequiredInput, []OpenAPIAuthAlternative, []string) {
	path, pathIssue := parseOpenAPIPath(route.path)
	params, issues := spec.parameters(route, path.variables)
	if pathIssue != "" {
		issues = append(issues, pathIssue)
	}
	var required []OpenAPIRequiredInput
	for _, name := range slices.Sorted(maps.Keys(path.variables)) {
		required = append(required, OpenAPIRequiredInput{In: "path", Name: name})
	}
	byLocation := make(map[string][]OpenAPIRequiredInput)
	for _, p := range params {
		if !p.Required && p.In != "path" {
			continue
		}
		if p.In != "path" {
			byLocation[p.In] = append(byLocation[p.In], OpenAPIRequiredInput{In: p.In, Name: p.Name})
		}
		if issue := spec.parameterIssue(p); issue != "" {
			issues = append(issues, issue)
		}
	}
	for _, location := range []string{"query", "header", "cookie"} {
		required = append(required, byLocation[location]...)
	}
	if issue := spec.requestBodyIssue(route); issue != "" {
		issues = append(issues, issue)
	}
	var alternatives []OpenAPIAuthAlternative
	var requiresAuth bool
	var authBytes int
	sizes := make(map[string]int)
	for alternative := range spec.securityInputs(route) {
		requiresAuth = true
		if slices.ContainsFunc(alternative, func(input OpenAPIRequiredInput) bool { return input.In == "" }) {
			continue
		}
		// A single local scheme can contribute a long name to many alternatives.
		// Bound that expansion before the operation is marshaled into the page.
		authBytes += len(`{"inputs":[]},`)
		for _, input := range alternative {
			size := sizes[input.Scheme]
			if size == 0 {
				encoded, _ := json.Marshal(input) // This struct contains only strings.
				size = len(encoded) + 1           // Include the separator between inputs.
				sizes[input.Scheme] = size
			}
			authBytes += size
		}
		if authBytes > MaxOpenAPISpecBytes {
			issues = append(issues, "authentication alternatives exceed the discovery response size limit")
			return required, nil, issues
		}
		alternatives = append(alternatives, OpenAPIAuthAlternative{Inputs: alternative})
	}
	if requiresAuth && len(alternatives) == 0 {
		issues = append(issues, "operation has no supported authentication alternative")
	}
	return required, alternatives, issues
}
