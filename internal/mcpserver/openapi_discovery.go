package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"gopkg.in/yaml.v3"
)

const (
	defaultOpenAPIDiscoveryLimit = 50
	maxOpenAPIDiscoveryLimit     = 100
	maxOpenAPIAliasNodes         = 1 << 18
)

type OpenAPIDiscoveryInput struct {
	Spec   string `json:"spec" jsonschema:"OpenAPI 3.0 or 3.1 spec contents in JSON or YAML, up to 1 MiB"`
	Offset int    `json:"offset,omitempty" jsonschema:"number of rows to skip in path and method order, default 0"`
	Limit  int    `json:"limit,omitempty" jsonschema:"number of rows to return, default 50 and max 100"`
}

type OpenAPIDiscoveryResult struct {
	Total               int                          `json:"total"`
	NextOffset          *int                         `json:"next_offset,omitempty"`
	Operations          []OpenAPIDiscoveredOperation `json:"operations"`
	SuggestedOperations []OpenAPIOperation           `json:"suggested_operations"`
	Summary             string                       `json:"summary"`
}

type OpenAPIDiscoveredOperation struct {
	OperationID      string                   `json:"operation_id"`
	Method           string                   `json:"method"`
	Path             string                   `json:"path"`
	Supported        bool                     `json:"supported"`
	Deprecated       bool                     `json:"deprecated"`
	RequiredInputs   []OpenAPIRequiredInput   `json:"required_inputs,omitempty"`
	AuthAlternatives []OpenAPIAuthAlternative `json:"auth_alternatives,omitempty"`
	Issues           []string                 `json:"issues,omitempty"`
}

// DiscoverOpenAPI lists operations and suite-drafting inputs from an inline document.
func DiscoverOpenAPI(ctx context.Context, in OpenAPIDiscoveryInput) (OpenAPIDiscoveryResult, error) {
	var out OpenAPIDiscoveryResult
	if in.Offset < 0 {
		return out, fmt.Errorf("offset must be non-negative")
	}
	if in.Limit < 0 || in.Limit > maxOpenAPIDiscoveryLimit {
		return out, fmt.Errorf("limit must be between 1 and %d, or 0 for the default", maxOpenAPIDiscoveryLimit)
	}
	limit := in.Limit
	if limit == 0 {
		limit = defaultOpenAPIDiscoveryLimit
	}
	spec, err := parseOpenAPISpec(ctx, in.Spec)
	if err != nil {
		return out, err
	}

	page := make([]openAPIRoute, 0, limit)
	idCounts := make(map[string]int)
	trimmedIDCounts := make(map[string]int)
	references := make(map[*openAPIPathItem]int)
	countIDs := func(item *openAPIPathItem, count int) {
		for _, operation := range item.operations {
			id := operation.action.ID
			if name := strings.TrimSpace(id); name != "" {
				idCounts[id] += count
				trimmedIDCounts[name] += count
			}
		}
	}
	add := func(route openAPIRoute) {
		if out.Total >= in.Offset && len(page) < limit {
			page = append(page, route)
		}
		out.Total++
	}
	err = spec.walkPaths(ctx, func(path string, item *openAPIPathItem, err error) error {
		if err != nil {
			return fmt.Errorf("invalid OpenAPI path item")
		}
		if item == nil {
			add(openAPIRoute{path: path})
			return nil
		}
		if item.invalid != nil {
			return fmt.Errorf("invalid OpenAPI operation or path parameters")
		}
		if _, isReference := openAPIRefField(spec.Paths[path]); isReference {
			references[item]++
		} else {
			countIDs(item, 1)
		}
		for _, operation := range item.operations {
			add(openAPIRoute{method: operation.method, path: path, params: item.parameters, action: operation.action})
		}
		return nil
	})
	if err != nil {
		return OpenAPIDiscoveryResult{}, err
	}
	for item, count := range references {
		if err := ctx.Err(); err != nil {
			return OpenAPIDiscoveryResult{}, err
		}
		countIDs(item, count)
	}

	out.Operations = make([]OpenAPIDiscoveredOperation, 0, len(page))
	out.SuggestedOperations = make([]OpenAPIOperation, 0, maxSuiteChecks)
	withInputs := make([]OpenAPIOperation, 0, maxSuiteChecks)
	rowBytes := 0
	for _, route := range page {
		if err := ctx.Err(); err != nil {
			return OpenAPIDiscoveryResult{}, err
		}
		item := spec.describeOperation(route, idCounts, trimmedIDCounts)
		encoded, err := json.Marshal(item)
		if err != nil {
			return OpenAPIDiscoveryResult{}, err
		}
		rowBytes += len(encoded)
		if rowBytes > MaxOpenAPISpecBytes {
			return OpenAPIDiscoveryResult{}, fmt.Errorf("OpenAPI discovery response is too large; request a smaller page")
		}
		out.Operations = append(out.Operations, item)
		if item.Supported && !item.Deprecated {
			suggestion := OpenAPIOperation{OperationID: item.OperationID}
			if len(item.RequiredInputs) == 0 && len(item.AuthAlternatives) == 0 {
				if len(out.SuggestedOperations) < maxSuiteChecks {
					out.SuggestedOperations = append(out.SuggestedOperations, suggestion)
				}
			} else if len(withInputs) < maxSuiteChecks {
				withInputs = append(withInputs, suggestion)
			}
		}
	}
	out.SuggestedOperations = append(out.SuggestedOperations, withInputs[:min(len(withInputs), maxSuiteChecks-len(out.SuggestedOperations))]...)
	if in.Offset < out.Total-len(page) {
		next := in.Offset + len(page)
		out.NextOffset = &next
	}
	out.Summary = "To draft a suite, choose a staging base URL and one baseline or environment for each selected operation. Supply the required inputs and any authentication values."
	encoded, err := json.Marshal(out)
	if err != nil {
		return OpenAPIDiscoveryResult{}, err
	}
	if len(encoded) > MaxOpenAPISpecBytes {
		return OpenAPIDiscoveryResult{}, fmt.Errorf("OpenAPI discovery response is too large; request a smaller page")
	}
	if err := ctx.Err(); err != nil {
		return OpenAPIDiscoveryResult{}, err
	}
	return out, nil
}

func (spec openAPISpec) describeOperation(route openAPIRoute, idCounts, trimmedIDCounts map[string]int) OpenAPIDiscoveredOperation {
	item := OpenAPIDiscoveredOperation{Path: route.path, Method: route.method, OperationID: route.action.ID}
	if route.method == "" {
		item.Issues = []string{"path item reference could not be resolved to a local component"}
		return item
	}
	if flag := route.action.Deprecated; flag.Kind != 0 {
		if err := flag.Decode(&item.Deprecated); err != nil {
			item.Issues = append(item.Issues, "operation has an invalid deprecated flag")
		}
	}
	switch trimmedID := strings.TrimSpace(item.OperationID); {
	case trimmedID == "":
		item.Issues = append(item.Issues, "operation has no operation ID")
	case idCounts[item.OperationID] > 1:
		item.Issues = append(item.Issues, "operation ID occurs more than once in the spec")
	case trimmedIDCounts[trimmedID] > 1:
		item.Issues = append(item.Issues, "operation ID conflicts with another ID after trimming whitespace")
	}
	if route.method != http.MethodGet && route.method != http.MethodHead {
		item.Issues = append(item.Issues, "suite drafting supports GET and HEAD operations")
		return item
	}
	var issues []string
	item.RequiredInputs, item.AuthAlternatives, issues = spec.discoveryRequirements(route)
	item.Issues = append(item.Issues, issues...)
	item.Supported = len(item.Issues) == 0
	return item
}

// checkOpenAPIAliasExpansion bounds aggregate alias work across separate Node.Decode calls.
func checkOpenAPIAliasExpansion(ctx context.Context, doc *yaml.Node) error {
	anchors := make(map[*yaml.Node]int)
	remaining := maxOpenAPIAliasNodes
	var walk func(*yaml.Node) (int, error)
	walk = func(node *yaml.Node) (int, error) {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if size, ok := anchors[node]; ok {
			if size == 0 {
				return 0, fmt.Errorf("OpenAPI YAML contains a cyclic alias")
			}
			return size, nil
		}
		if node.Anchor != "" {
			anchors[node] = 0
		}
		size := 1 + len(node.Value)/64
		for _, child := range node.Content {
			n, err := walk(child)
			if err != nil {
				return 0, err
			}
			size = min(maxOpenAPIAliasNodes+1, size+n)
		}
		if node.Alias != nil {
			n, err := walk(node.Alias)
			if err != nil {
				return 0, err
			}
			remaining -= n
			if remaining < 0 {
				return 0, fmt.Errorf("OpenAPI YAML aliases expand the document too much")
			}
			size = min(maxOpenAPIAliasNodes+1, size+n)
		}
		if node.Anchor != "" {
			anchors[node] = size
		}
		return size, nil
	}
	_, err := walk(doc)
	return err
}
