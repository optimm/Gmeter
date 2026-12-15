package mcpserver

import (
	"context"
	"fmt"
	"io"
	"math"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"gopkg.in/yaml.v3"

	"github.com/optimm/Gmeter/internal/pacer"
)

const MaxOpenAPISpecBytes = 1 << 20

type OpenAPISuiteInput struct {
	Spec string `json:"spec" jsonschema:"OpenAPI 3.0 or 3.1 spec contents in JSON or YAML; up to 1 MiB"`
	OpenAPISuiteSettings
}

type OpenAPISuiteSettings struct {
	BaseURL    string             `json:"base_url" jsonschema:"explicit staging HTTP(S) base URL including any API prefix; spec server URLs are ignored"`
	Operations []OpenAPIOperation `json:"operations" jsonschema:"one to ten GET or HEAD operation IDs in suite order, with any required request values and a baseline reference"`
	Rate       float64            `json:"rate,omitempty" jsonschema:"requests per second per workload; default 5"`
	Duration   string             `json:"duration,omitempty" jsonschema:"scheduled load time per trial; default 2s"`
	Workers    int                `json:"workers,omitempty" jsonschema:"workers per workload; default one"`
	Trials     int                `json:"trials,omitempty" jsonschema:"trials per workload, between one and ten; default one"`
}

type OpenAPIOperation struct {
	OperationID string            `json:"operation_id" jsonschema:"case-sensitive operationId from the spec"`
	Baseline    string            `json:"baseline,omitempty" jsonschema:"named baseline for the workload; choose this or environment"`
	Environment string            `json:"environment,omitempty" jsonschema:"promoted baseline environment for this workload; choose this or baseline"`
	Path        map[string]string `json:"path,omitempty" jsonschema:"scalar values for path placeholders"`
	Query       map[string]string `json:"query,omitempty" jsonschema:"scalar query values to URL-encode"`
	Headers     map[string]string `json:"headers,omitempty" jsonschema:"request header values, including Cookie or Authorization if required; copied into the draft"`
}

type OpenAPISuiteDraft struct {
	Outcome      string                  `json:"outcome" jsonschema:"drafted or needs_input; a drafted suite still requires review and preflight"`
	Summary      string                  `json:"summary"`
	RequestUnits int64                   `json:"request_units"`
	LoadSeconds  float64                 `json:"load_seconds"`
	Operations   []OpenAPIOperationDraft `json:"operations"`
	Suite        *RegressionSuiteInput   `json:"suite,omitempty" jsonschema:"suite config for all requested operations; only included when every operation can be drafted"`
}

type OpenAPIOperationDraft struct {
	OperationID string   `json:"operation_id"`
	Method      string   `json:"method,omitempty"`
	Path        string   `json:"path,omitempty" jsonschema:"route template from the spec"`
	Issues      []string `json:"issues,omitempty"`
}

type openAPISpec struct {
	Version    string                `yaml:"openapi"`
	Paths      map[string]yaml.Node  `yaml:"paths"`
	Security   []map[string][]string `yaml:"security"`
	Components struct {
		PathItems       map[string]yaml.Node `yaml:"pathItems"`
		Parameters      map[string]yaml.Node `yaml:"parameters"`
		RequestBodies   map[string]yaml.Node `yaml:"requestBodies"`
		SecuritySchemes map[string]yaml.Node `yaml:"securitySchemes"`
	} `yaml:"components"`
}

type openAPIAction struct {
	ID          string                 `yaml:"operationId"`
	Parameters  []yaml.Node            `yaml:"parameters"`
	RequestBody yaml.Node              `yaml:"requestBody"`
	Security    *[]map[string][]string `yaml:"security"`
}

type openAPIRoute struct {
	method, path string
	params       []yaml.Node
	action       openAPIAction
}

var (
	openAPIVersion = regexp.MustCompile(`^3\.[01]\.[0-9]+$`)
	openAPIPathVar = regexp.MustCompile(`\{([^{}]+)\}`)
)

// DraftOpenAPISuite uses only the supplied document and explicit request values.
func DraftOpenAPISuite(ctx context.Context, in OpenAPISuiteInput) (OpenAPISuiteDraft, error) {
	var out OpenAPISuiteDraft
	if len(in.Spec) > MaxOpenAPISpecBytes {
		return out, fmt.Errorf("OpenAPI spec exceeds %d bytes", MaxOpenAPISpecBytes)
	}
	decoder := yaml.NewDecoder(strings.NewReader(in.Spec))
	var spec openAPISpec
	if err := decoder.Decode(&spec); err != nil {
		return out, fmt.Errorf("expected an OpenAPI YAML or JSON document: %w", err)
	}
	var extra yaml.Node
	if err := decoder.Decode(&extra); err != io.EOF {
		return out, fmt.Errorf("expected exactly one OpenAPI document")
	}
	if !openAPIVersion.MatchString(spec.Version) || len(spec.Paths) == 0 {
		return out, fmt.Errorf("expected an OpenAPI 3.0 or 3.1 document with paths")
	}
	base, err := url.Parse(in.BaseURL)
	if err != nil || (base.Scheme != "https" && base.Scheme != "http") || base.Hostname() == "" ||
		base.User != nil || base.ForceQuery || base.RawQuery != "" || strings.Contains(in.BaseURL, "#") {
		return out, fmt.Errorf("base_url must be an absolute HTTP(S) URL without credentials, query or fragment")
	}
	n := len(in.Operations)
	if n == 0 || n > maxSuiteChecks {
		return out, fmt.Errorf("choose between 1 and %d operations", maxSuiteChecks)
	}
	workload, cost, err := in.OpenAPISuiteSettings.schedule(ctx)
	if err != nil {
		return out, err
	}
	trials := max(1, in.Trials)
	if cost.requests > math.MaxInt64/int64(trials*n) || cost.duration > time.Duration(math.MaxInt64)/time.Duration(trials*n) {
		return out, fmt.Errorf("the scheduled regression suite is too large to estimate")
	}
	suite := RegressionSuiteInput{
		MaxRequestUnits: cost.requests * int64(trials*n),
		MaxLoadDuration: (cost.duration * time.Duration(trials*n)).String(),
	}
	out = OpenAPISuiteDraft{
		Outcome: "drafted", Summary: "Review the draft, then preview baseline capture for new names or preview regression checks with saved baselines.",
		RequestUnits: suite.MaxRequestUnits, LoadSeconds: (cost.duration * time.Duration(trials*n)).Seconds(),
	}
	routes, duplicateIDs, err := spec.routes(ctx)
	if err != nil {
		return OpenAPISuiteDraft{}, err
	}
	seen := make(map[string]bool, n)
	for _, op := range in.Operations {
		if err := ctx.Err(); err != nil {
			return OpenAPISuiteDraft{}, err
		}
		name := strings.TrimSpace(op.OperationID)
		if name == "" || seen[name] {
			return OpenAPISuiteDraft{}, fmt.Errorf("choose operation IDs that give the suite unique, non-empty names")
		}
		seen[name] = true
		item := OpenAPIOperationDraft{OperationID: op.OperationID}
		route, exists := routes[op.OperationID]
		switch {
		case duplicateIDs[op.OperationID]:
			item.Issues = []string{"operation ID occurs more than once in the spec"}
		case !exists:
			item.Issues = []string{"operation ID was not found in the spec's inline or local component paths"}
		default:
			item.Method, item.Path = route.method, route.path
			var target TargetInput
			target, item.Issues = spec.draftTarget(base, route, op)
			switch {
			case (op.Baseline == "") == (op.Environment == ""):
				item.Issues = append(item.Issues, "provide one baseline or environment for this workload")
			case !baselineNamePattern.MatchString(op.Baseline + op.Environment):
				item.Issues = append(item.Issues, "use a valid baseline or environment name")
			}
			if len(item.Issues) == 0 {
				cfg := workload
				target.Workers = workload.Workers
				cfg.TargetInput = target
				suite.Checks = append(suite.Checks, RegressionSuiteCheck{Name: name, Check: RegressionInput{
					Workload: cfg, Baseline: op.Baseline, Environment: op.Environment, Trials: trials,
					MaxRequestUnits: cost.requests * int64(trials), MaxLoadDuration: (cost.duration * time.Duration(trials)).String(),
				}})
			}
		}
		out.Operations = append(out.Operations, item)
	}
	if len(suite.Checks) != n {
		out.Outcome, out.Summary = "needs_input", "Address the issues listed for each operation to draft the suite."
		return out, nil
	}
	out.Suite = &suite
	return out, nil
}

func (in OpenAPISuiteSettings) schedule(ctx context.Context) (LoadTestInput, loadCost, error) {
	rate, durationText, workers := in.Rate, in.Duration, in.Workers
	if rate == 0 {
		rate = 5
	}
	if durationText == "" {
		durationText = "2s"
	}
	if workers == 0 {
		workers = 1
	}
	duration, err := time.ParseDuration(durationText)
	if err != nil || duration <= 0 || math.IsNaN(rate) || math.IsInf(rate, 0) || rate <= 0 || workers < 0 ||
		in.Trials < 0 || in.Trials > maxRegressionTrials {
		return LoadTestInput{}, loadCost{}, fmt.Errorf("provide a positive rate, duration and workers, and up to %d trials", maxRegressionTrials)
	}
	cost, err := costOfSchedule(ctx, pacer.ConstantRate(rate, duration), false, 0, 1, 0)
	if err != nil {
		return LoadTestInput{}, loadCost{}, err
	}
	if cost.requests == 0 {
		return LoadTestInput{}, loadCost{}, fmt.Errorf("the schedule must include at least one request")
	}
	return LoadTestInput{TargetInput: TargetInput{Workers: workers}, Rate: rate, Duration: duration.String()}, cost, nil
}

func (spec openAPISpec) routes(ctx context.Context) (map[string]openAPIRoute, map[string]bool, error) {
	routes := make(map[string]openAPIRoute)
	duplicates := make(map[string]bool)
	for path, node := range spec.Paths {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		if !strings.HasPrefix(path, "/") {
			continue
		}
		var fields map[string]yaml.Node
		if err := openAPIDecode(node, "pathItems", spec.Components.PathItems, &fields); err != nil {
			if openAPIRef(node) != "" {
				continue // a referenced path outside the document cannot be discovered
			}
			return nil, nil, fmt.Errorf("invalid OpenAPI path item %q: %w", path, err)
		}
		var params []yaml.Node
		if node, ok := fields["parameters"]; ok {
			if err := node.Decode(&params); err != nil {
				return nil, nil, fmt.Errorf("invalid parameters for OpenAPI path %q: %w", path, err)
			}
		}
		for _, method := range []string{"get", "head", "post", "put", "patch", "delete", "options", "trace"} {
			node, ok := fields[method]
			if !ok {
				continue
			}
			var action openAPIAction
			if err := node.Decode(&action); err != nil {
				return nil, nil, fmt.Errorf("invalid OpenAPI operation %s %q: %w", strings.ToUpper(method), path, err)
			}
			if action.ID != "" {
				if _, exists := routes[action.ID]; exists {
					duplicates[action.ID] = true
				} else {
					routes[action.ID] = openAPIRoute{method: strings.ToUpper(method), path: path, params: params, action: action}
				}
			}
		}
	}
	return routes, duplicates, nil
}

func openAPIRef(node yaml.Node) string {
	if node.Kind == yaml.MappingNode {
		for i := 0; i < len(node.Content); i += 2 {
			if node.Content[i].Value == "$ref" {
				return node.Content[i+1].Value
			}
		}
	}
	return ""
}

func openAPIDecode(node yaml.Node, category string, components map[string]yaml.Node, out any) error {
	seen := make(map[string]bool)
	for {
		if node.Kind != yaml.MappingNode {
			return fmt.Errorf("expected an object")
		}
		ref := openAPIRef(node)
		if ref == "" {
			return node.Decode(out)
		}
		name, local := strings.CutPrefix(ref, "#/components/"+category+"/")
		next, exists := components[name]
		if !local || !exists || seen[name] {
			return fmt.Errorf("unresolved %s reference %q; supply a resolvable local component", category, ref)
		}
		seen[name] = true
		node = next
	}
}

func draftOpenAPISuite(ctx context.Context, _ *mcp.CallToolRequest, in OpenAPISuiteInput) (*mcp.CallToolResult, OpenAPISuiteDraft, error) {
	out, err := DraftOpenAPISuite(ctx, in)
	return nil, out, err
}
