package mcpserver

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/optimm/Gmeter"
	"github.com/optimm/Gmeter/internal/journey"
	"github.com/optimm/Gmeter/internal/report"
	"github.com/optimm/Gmeter/internal/runner"
)

// StageInput is one step or ramp of a load profile.
type StageInput struct {
	Duration string  `json:"duration" jsonschema:"how long the stage lasts, such as 30s or 2m"`
	From     float64 `json:"from" jsonschema:"requests per second at the start of the stage"`
	To       float64 `json:"to" jsonschema:"requests per second at the end: the same as from holds the rate, higher ramps up, 0 for both pauses"`
}

// GRPCInput says which gRPC method to call, unary or streaming.
type GRPCInput struct {
	Method    string              `json:"method" jsonschema:"the method to call, as package.Service/Method; its schema is read from the server by reflection"`
	Data      string              `json:"data,omitempty" jsonschema:"the request message as JSON in the protobuf mapping; empty sends the empty message"`
	Plaintext bool                `json:"plaintext,omitempty" jsonschema:"speak gRPC without TLS, for a server that does not use it"`
	Metadata  map[string][]string `json:"metadata,omitempty" jsonschema:"metadata sent with every call, gRPC's counterpart of headers"`
	// SendMessages and RecvMessages describe a streaming method; both are
	// refused for a unary one.
	SendMessages int `json:"send_messages,omitempty" jsonschema:"for a streaming method, how many request messages each stream sends; 0 is one for a client or bidirectional stream, and a server stream always sends one"`
	RecvMessages int `json:"recv_messages,omitempty" jsonschema:"for a streaming method, how many responses each stream reads; 0 reads until the server closes"`
}

// TargetInput says what to send load to: the part of a request every tool shares.
type TargetInput struct {
	URL      string            `json:"url" jsonschema:"what to load: http://host:port/path or https://..., or host:port for gRPC"`
	Method   string            `json:"method,omitempty" jsonschema:"HTTP method, default GET; not for gRPC"`
	Headers  map[string]string `json:"headers,omitempty" jsonschema:"HTTP headers sent with every request; not for gRPC"`
	Body     string            `json:"body,omitempty" jsonschema:"HTTP request body sent with every request; not for gRPC"`
	GRPC     *GRPCInput        `json:"grpc,omitempty" jsonschema:"call a gRPC method (unary or streaming) instead of sending HTTP requests"`
	Workers  int               `json:"workers,omitempty" jsonschema:"most requests in flight, which is also the most connections; default 50"`
	Timeout  string            `json:"timeout,omitempty" jsonschema:"per request, such as 5s; default 10s"`
	HTTP2    bool              `json:"http2,omitempty" jsonschema:"send over HTTP/2 only"`
	Insecure bool              `json:"insecure_skip_verify,omitempty" jsonschema:"do not verify the server's TLS certificate, for a self-signed one"`
}

// JourneyInput names a journey scenario file in the server's scenario
// directory; rate and duration then say the session rate and the test length,
// since a journey has no requests of its own.
type JourneyInput struct {
	File     string  `json:"file" jsonschema:"a scenario file by name in the server's scenario directory"`
	Rate     float64 `json:"rate,omitempty" jsonschema:"sessions per second; multiplied by the scenario's steps against the rate limit"`
	Duration string  `json:"duration,omitempty" jsonschema:"how long to send, such as 10s"`
}

// LoadTestInput is what the load_test tool takes.
type LoadTestInput struct {
	TargetInput
	Rate     float64       `json:"rate,omitempty" jsonschema:"requests per second, held for duration; give this and duration, or stages"`
	Duration string        `json:"duration,omitempty" jsonschema:"how long to send at rate, such as 10s"`
	Stages   []StageInput  `json:"stages,omitempty" jsonschema:"a load profile of steps and ramps, instead of rate and duration"`
	Poisson  bool          `json:"poisson,omitempty" jsonschema:"spread requests at random with the same average rate, as real traffic arrives in bursts"`
	Seed     uint64        `json:"seed,omitempty" jsonschema:"with poisson, repeat the same arrival times"`
	Journey  *JourneyInput `json:"journey,omitempty" jsonschema:"a journey scenario instead of sending one request at a time; rate is then the session rate, and every step is checked and extracted by the scenario"`
}

// LatencyMS is a latency distribution in milliseconds.
type LatencyMS struct {
	MeanMs float64 `json:"mean_ms"`
	P50Ms  float64 `json:"p50_ms"`
	P90Ms  float64 `json:"p90_ms"`
	P99Ms  float64 `json:"p99_ms"`
	P999Ms float64 `json:"p999_ms"`
	MaxMs  float64 `json:"max_ms"`
}

// StageOutput is how one stage of the profile went.
type StageOutput struct {
	Profile   string    `json:"profile"`
	TargetRPS float64   `json:"target_rps"`
	Scheduled uint64    `json:"scheduled"`
	Failed    uint64    `json:"failed"`
	Corrected LatencyMS `json:"corrected"`
}

// LoadTestResult is what load_test returns.
type LoadTestResult struct {
	Summary          string            `json:"summary" jsonschema:"the result in one or two sentences"`
	Verdict          string            `json:"verdict" jsonschema:"ok; errors if requests failed or were left unsent; generator_limited if the load generator could not keep time, in which case the latencies are not the server's"`
	RunID            string            `json:"run_id" jsonschema:"refers to this run in later calls"`
	TargetRPS        float64           `json:"target_rps"`
	AchievedRPS      float64           `json:"achieved_rps"`
	Scheduled        uint64            `json:"scheduled"`
	Dropped          uint64            `json:"dropped" jsonschema:"requests that were due but never sent: the generator could not keep up"`
	Responses        uint64            `json:"responses"`
	OK               uint64            `json:"ok"`
	BadStatus        uint64            `json:"bad_status" jsonschema:"responses with a status of 400 or more"`
	Failed           uint64            `json:"failed" jsonschema:"requests that got no response: timeout, refused, reset"`
	Statuses         map[string]uint64 `json:"statuses"`
	Codes            map[string]uint64 `json:"codes,omitempty" jsonschema:"gRPC status codes of the answers"`
	Errors           map[string]uint64 `json:"errors"`
	Corrected        LatencyMS         `json:"corrected" jsonschema:"latency from when each request was due: what users experienced"`
	Service          LatencyMS         `json:"service" jsonschema:"latency from when each request was sent: what a closed-loop tester would report"`
	GeneratorLimited bool              `json:"generator_limited"`
	GeneratorReason  string            `json:"generator_reason,omitempty" jsonschema:"why the generator could not keep time; present only when generator_limited is true"`
	TimerLagP99Ms    float64           `json:"timer_lag_p99_ms" jsonschema:"how late the generator's timers fired: over 5 is one sign it was starved"`
	Warnings         []string          `json:"warnings"`
	Stages           []StageOutput     `json:"stages,omitempty" jsonschema:"one entry per stage, when there was more than one"`
	Journey          *JourneyOutput    `json:"journey,omitempty" jsonschema:"the journey run's counters, when the tool sent a journey"`
}

// JourneyOutput is what load_test returns of a journey run: the scenario's
// counters. Extracted values never appear here or in any other tool output.
type JourneyOutput struct {
	Name              string            `json:"name" jsonschema:"the scenario's name"`
	Steps             int               `json:"steps" jsonschema:"the scenario's steps"`
	SessionsStarted   uint64            `json:"sessions_started" jsonschema:"sessions scheduled"`
	SessionsCompleted uint64            `json:"sessions_completed" jsonschema:"sessions that ran every step"`
	SessionsAborted   uint64            `json:"sessions_aborted" jsonschema:"sessions that ended early"`
	SessionsFailed    uint64            `json:"sessions_failed" jsonschema:"sessions with at least one failed step or bad status"`
	Failures          map[string]uint64 `json:"failures,omitempty" jsonschema:"counts by failure kind: render, check, extraction"`
}

const loadTestDescription = `Send a steady or shaped load at an HTTP or gRPC service and report its latency.

Requests are sent on a clock, at the rate asked for, whatever the server does; latency is measured from the
intended send time ("corrected"), so queueing behind a slow server counts. Give either rate and duration,
or stages for steps and ramps, or journey for a stateful scenario.

The verdict is ok, errors, or generator_limited. generator_limited means the load generator itself could not
keep time (timer lag p99 over 5ms). A saturated generator that has stopped sleeping is not detected by this
signal and only gets the late-dispatch warning. When it fires, the numbers describe the generator and not the
server: lower the rate or run elsewhere before concluding anything.

Only loopback targets are allowed unless the operator started the server with -allow; rate, duration,
workers, timeout and stream messages have ceilings that a refusal names. Do not try to get around a
refusal: tell the operator.`

func (s *service) addTools(srv *mcp.Server) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "plan_test",
		Title:       "Preview a load test without sending traffic",
		Description: "Validate the same workload as load_test, estimate its traffic and scheduled time, and show the shared budget. Planning does not send load or reserve budget. Pass plan_id to run_plan.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: ptr(false), OpenWorldHint: ptr(true)},
	}, s.planTest)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "run_plan",
		Title:       "Execute a previously planned load test",
		Description: "Run the workload saved by plan_test using only its plan_id. Plans are temporary and may be executed once. Execution checks target policy and remaining shared budget again.",
		Annotations: &mcp.ToolAnnotations{OpenWorldHint: ptr(true), DestructiveHint: ptr(false)},
	}, s.runPlan)
	s.addRunTools(srv)
	mcp.AddTool(srv, &mcp.Tool{
		Name: "explain_run", Title: "Explain a load test and suggest a next step",
		Description: "Read a run's report by ID and explain generator limits, late dispatch, or insufficient evidence. Give a baseline to also explain a comparable regression. Returns evidence and a suggested action without starting any load.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, s.explainRun)
	mcp.AddTool(srv, &mcp.Tool{
		Name: "plan_regression", Title: "Preview a regression check without sending traffic",
		Description: "Use the same inputs as check_regression to verify the saved baseline, workload, trial count, target policy, and full batch budget. Returns readiness and reasons without sending test load or reserving budget.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: ptr(true)},
	}, s.planRegression)
	mcp.AddTool(srv, &mcp.Tool{
		Name: "check_regression", Title: "Run a bounded regression check",
		Description: "Run a workload against a named baseline or the baseline promoted for an environment. Match the baseline's trial count. Explicit request and scheduled duration caps apply to the full batch.",
		Annotations: &mcp.ToolAnnotations{OpenWorldHint: ptr(true), DestructiveHint: ptr(false)},
	}, s.checkRegression)
	mcp.AddTool(srv, &mcp.Tool{
		Name: "discover_openapi", Title: "Discover operations in an OpenAPI spec",
		Description: "Inspect supplied OpenAPI YAML or JSON offline. Lists operations, required input names, authentication alternatives, and suggested GET or HEAD operations for review. Use next_offset to retrieve another page. References resolve within the supplied document. Review selected operation IDs before passing them with explicit settings to draft_openapi_suite.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: ptr(false)},
	}, discoverOpenAPI)
	mcp.AddTool(srv, &mcp.Tool{
		Name: "draft_openapi_suite", Title: "Draft a regression suite from an OpenAPI spec",
		Description: "Use supplied OpenAPI YAML or JSON, an explicit staging base URL, and selected GET or HEAD operation IDs to draft a bounded suite. Returns scheduled request and time estimates and missing inputs. Review the suite and use plan_suite_baselines for new baselines or plan_regression_suite for existing baselines. Drafting uses no network and sends no load.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: ptr(false)},
	}, draftOpenAPISuite)
	mcp.AddTool(srv, &mcp.Tool{
		Name: "plan_suite_baselines", Title: "Preview baseline capture for a regression suite",
		Description: "Validate every workload, new explicit baseline name, trial count, and the combined budget before capturing on a known-good deployment. Reports readiness and costs without sending test traffic or reserving budget. Requires -baseline-dir.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: ptr(true)},
	}, s.planSuiteBaselines)
	mcp.AddTool(srv, &mcp.Tool{
		Name: "capture_suite_baselines", Title: "Capture all baselines for a regression suite",
		Description: "Run the suite on a known-good deployment. Uses the same input as plan_suite_baselines. Charges the combined budget before running workloads sequentially and publishes the new named baselines together if every trial is usable. Requires -baseline-dir.",
		Annotations: &mcp.ToolAnnotations{OpenWorldHint: ptr(true), DestructiveHint: ptr(false)},
	}, s.captureSuiteBaselines)
	mcp.AddTool(srv, &mcp.Tool{
		Name: "plan_regression_suite", Title: "Preview a suite of regression checks",
		Description: "Check every workload and the combined suite budget without sending test traffic. Use a top-level environment to resolve the promoted suite by check name. Returns readiness for every workload.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: ptr(true)},
	}, s.planRegressionSuite)
	mcp.AddTool(srv, &mcp.Tool{
		Name: "check_regression_suite", Title: "Run a suite of regression checks",
		Description: "Check named workloads sequentially within one shared request and time budget. For a promoted suite, use the top-level environment and optionally pass preflight's suite_reference.commit as expected_commit. Only a passed suite clears the gate.",
		Annotations: &mcp.ToolAnnotations{OpenWorldHint: ptr(true), DestructiveHint: ptr(false)},
	}, s.checkRegressionSuite)
	mcp.AddTool(srv, &mcp.Tool{
		Name: "capture_regression_baseline", Title: "Capture a known-good regression baseline",
		Description: "Run the regression workload on a known-good deployment and save a new immutable named baseline when every trial is usable. Uses the same workload, trial count, and full-batch limits as check_regression. Requires -baseline-dir.",
		Annotations: &mcp.ToolAnnotations{OpenWorldHint: ptr(true), DestructiveHint: ptr(false)},
	}, s.captureRegressionBaseline)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "load_test",
		Title:       "Load test an HTTP or gRPC service",
		Description: loadTestDescription,
		Annotations: &mcp.ToolAnnotations{OpenWorldHint: ptr(true), DestructiveHint: ptr(false)},
	}, s.loadTest)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "find_capacity",
		Title:       "Find the highest rate a service holds",
		Description: capacityDescription,
		Annotations: &mcp.ToolAnnotations{OpenWorldHint: ptr(true), DestructiveHint: ptr(false)},
	}, s.findCapacity)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "check_slo",
		Title:       "Check a service against a latency target",
		Description: checkDescription,
		Annotations: &mcp.ToolAnnotations{OpenWorldHint: ptr(true), DestructiveHint: ptr(false)},
	}, s.checkSLO)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "compare_runs",
		Title:       "Compare two runs",
		Description: compareDescription,
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, s.compareRuns)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "save_baseline",
		Title:       "Save a run as a durable baseline",
		Description: saveBaselineDescription,
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: ptr(false)},
	}, s.saveBaseline)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "get_baseline_reference",
		Title:       "Read an environment's promoted baseline",
		Description: "Read the saved baseline name, operator-supplied Git commit, and promotion time for an environment. Sends no test traffic.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, s.getBaselineReference)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "get_suite_reference",
		Title:       "Read an environment's promoted regression suite",
		Description: "Read the saved baseline for each check, the operator-supplied Git commit, and the promotion time for an environment. Sends no test traffic.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: ptr(false)},
	}, s.getSuiteReference)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_baselines",
		Title:       "List saved baselines",
		Description: "List named baselines in the configured directory, with a run ID for single-run baselines or a trial count for repeated baselines. Use the name with check_regression.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, s.listBaselines)
	srv.AddResourceTemplate(&mcp.ResourceTemplate{
		URITemplate: runURIPrefix + "{run_id}",
		Name:        "run",
		Title:       "A run's full report",
		Description: "The full JSON report of a run made by this server, including its latency histograms, as gmeter diff reads it.",
		MIMEType:    "application/json",
	}, s.readRun)
}

func ptr[T any](v T) *T { return &v }

// target turns the target settings into a gmeter.Config with no load, refusing a
// target the policy does not allow.
func (s *service) target(ctx context.Context, in TargetInput) (cfg gmeter.Config, err error) {
	if in.URL == "" {
		return cfg, fmt.Errorf("url is required")
	}
	if err := s.policy.CheckTarget(ctx, in.URL); err != nil {
		return cfg, err
	}
	cfg = gmeter.Config{URL: in.URL, Method: in.Method, Workers: in.Workers, HTTP2: in.HTTP2}
	if in.Body != "" { // an empty body is not "no body" to a gRPC call, which refuses one
		cfg.Body = []byte(in.Body)
	}
	if len(in.Headers) > 0 {
		cfg.Header = http.Header{}
		for k, v := range in.Headers {
			cfg.Header.Set(k, v)
		}
	}
	if in.Timeout != "" {
		if cfg.Timeout, err = time.ParseDuration(in.Timeout); err != nil {
			return cfg, fmt.Errorf("timeout %q is not a duration such as 5s", in.Timeout)
		}
		if err := s.policy.CheckTimeout(cfg.Timeout); err != nil {
			return cfg, err
		}
	}
	if in.Insecure {
		cfg.TLS = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // asked for, for a self-signed server
	}
	if g := in.GRPC; g != nil {
		// One stream is one scheduled request, so its messages need their own
		// ceiling: 10 messages/s at 100 messages per stream is 1000/s on the wire.
		if err := s.policy.CheckStreamMessages(g.SendMessages, g.RecvMessages); err != nil {
			return cfg, err
		}
		cfg.GRPC = &gmeter.GRPC{Method: g.Method, Plaintext: g.Plaintext, Metadata: g.Metadata, SendMessages: g.SendMessages, RecvMessages: g.RecvMessages}
		if g.Data != "" {
			cfg.GRPC.Data = []byte(g.Data)
		}
	}
	return cfg, nil
}

// effectiveWorkers is how many workers a config runs with.
func effectiveWorkers(cfg gmeter.Config) int {
	if cfg.Workers == 0 {
		return 50
	}
	return cfg.Workers
}

// config turns the tool's input into a gmeter.Config, refusing what the policy
// does not allow. It returns the total duration of the load, which is what the
// progress is measured against.
func (s *service) config(ctx context.Context, in LoadTestInput) (cfg gmeter.Config, total time.Duration, err error) {
	if cfg, err = s.target(ctx, in.TargetInput); err != nil {
		return cfg, 0, err
	}
	cfg.Poisson, cfg.Seed = in.Poisson, in.Seed
	if in.Journey != nil {
		sc, dur, err := s.compileJourney(ctx, in.Journey, effectiveWorkers(cfg))
		if err != nil {
			return cfg, 0, err
		}
		cfg.Journey, cfg.Rate, cfg.Duration = sc, in.Journey.Rate, dur
		return cfg, dur, nil // the journey's own rate and duration replace the plain load's
	}

	var peak float64
	switch {
	case len(in.Stages) > 0 && (in.Rate != 0 || in.Duration != ""):
		return cfg, 0, fmt.Errorf("give either rate and duration, or stages, not both")
	case len(in.Stages) > 0:
		for i, st := range in.Stages {
			d, err := time.ParseDuration(st.Duration)
			if err != nil || d <= 0 {
				return cfg, 0, fmt.Errorf("stage %d: duration %q is not a positive duration such as 30s", i+1, st.Duration)
			}
			if d > s.policy.withDefaults().MaxDuration-total {
				return cfg, 0, fmt.Errorf("stage %d would exceed the server's duration limit (-max-duration)", i+1)
			}
			cfg.Stages = append(cfg.Stages, gmeter.Stage{Duration: d, From: st.From, To: st.To})
			total += d
			peak = max(peak, st.From, st.To)
		}
	case in.Rate > 0 && in.Duration != "":
		if cfg.Duration, err = time.ParseDuration(in.Duration); err != nil || cfg.Duration <= 0 {
			return cfg, 0, fmt.Errorf("duration %q is not a positive duration such as 10s", in.Duration)
		}
		cfg.Rate, peak, total = in.Rate, in.Rate, cfg.Duration
	default:
		return cfg, 0, fmt.Errorf("give a load: rate and duration (such as rate 100, duration 10s), or stages")
	}
	return cfg, total, s.policy.CheckLoad(peak, total, effectiveWorkers(cfg))
}

func (s *service) loadTest(ctx context.Context, req *mcp.CallToolRequest, in LoadTestInput) (*mcp.CallToolResult, LoadTestResult, error) {
	out, _, err := s.runLoad(ctx, req, in)
	return nil, out, err
}

// compileJourney compiles a journey from the named scenario file, refusing
// what the policy does not allow: the scenario must live in the server's
// scenario directory, its effective request rate (session rate times steps)
// must be within the limits, and its mutating methods must be enabled.
func (s *service) compileJourney(ctx context.Context, in *JourneyInput, workers int) (*runner.Journey, time.Duration, error) {
	if s.scenarioDir == "" {
		return nil, 0, fmt.Errorf("journeys are not enabled: start the server with -scenario-dir DIR of named scenarios")
	}
	if in.File == "" {
		return nil, 0, fmt.Errorf("journey.file is required: the scenario's name in the scenario directory")
	}
	sc, err := journey.LoadNamed(s.scenarioDir, in.File, s.policy.AllowRawJourneyYAML)
	if err != nil {
		return nil, 0, err
	}
	if in.Rate <= 0 {
		return nil, 0, fmt.Errorf("journey rate must be positive, got %g", in.Rate)
	}
	var total time.Duration
	if in.Duration != "" {
		if total, err = time.ParseDuration(in.Duration); err != nil || total <= 0 {
			return nil, 0, fmt.Errorf("journey duration %q is not a positive duration such as 10s", in.Duration)
		}
	} else {
		total = 10 * time.Second
	}
	if err := s.policy.CheckJourney(in.Rate, len(sc.Steps), total, workers); err != nil {
		return nil, 0, err
	}
	for _, st := range sc.Steps {
		if isWriteMethod(st.Method) {
			if err := s.policy.CheckWriteMethod(st.Method); err != nil {
				return nil, 0, fmt.Errorf("step %q: %w", st.Label, err)
			}
		}
	}
	return sc, total, nil
}

func isWriteMethod(m string) bool {
	switch strings.ToUpper(m) {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	}
	return false
}

// runLoad runs the load and records the run. It returns the gmeter.Result as
// well, for a tool that judges it.
func (s *service) runLoad(ctx context.Context, req *mcp.CallToolRequest, in LoadTestInput) (LoadTestResult, *gmeter.Result, error) {
	load, err := s.prepareLoad(ctx, in)
	if err != nil {
		return LoadTestResult{}, nil, err
	}
	release, err := s.budget.begin()
	if err != nil {
		return LoadTestResult{}, nil, err
	}
	defer release()
	if err := s.budget.charge(load.cost); err != nil {
		return LoadTestResult{}, nil, err
	}
	id, sum, res, err := s.executeLoad(ctx, req, load)
	if err != nil {
		return LoadTestResult{}, nil, err
	}
	out := resultOf(sum)
	out.RunID = id
	return out, res, nil
}

func (s *service) executeLoad(ctx context.Context, req *mcp.CallToolRequest, load preparedLoad) (string, report.Summary, *gmeter.Result, error) {
	stop := reportProgress(ctx, req, "load test", load.cost.duration)
	defer stop()
	sum, res, err := runPrepared(ctx, load)
	if err != nil {
		return "", report.Summary{}, nil, err
	}
	return s.runs.add(sum), sum, res, nil
}

func runPrepared(ctx context.Context, load preparedLoad) (report.Summary, *gmeter.Result, error) {
	if err := ctx.Err(); err != nil {
		return report.Summary{}, nil, err
	}
	cfg := load.cfg
	started := time.Now()
	res, err := gmeter.Run(ctx, cfg)
	if err != nil {
		return report.Summary{}, nil, err
	}
	sum, err := summarize(res)
	if err != nil {
		return report.Summary{}, nil, err
	}
	sum.Run = runInfo(cfg, started, res.JourneyStats())
	sum.Run.WorkloadFingerprint = load.fingerprint
	sum.Run.Incomplete = ctx.Err() != nil
	return sum, res, nil
}

// summarize reads the report a Result writes, which is the one record of a run
// that carries the generator's health and the per-stage figures.
func summarize(res *gmeter.Result) (report.Summary, error) {
	var buf bytes.Buffer
	if err := res.WriteJSON(&buf); err != nil {
		return report.Summary{}, err
	}
	var sum report.Summary
	if err := json.Unmarshal(buf.Bytes(), &sum); err != nil {
		return report.Summary{}, err
	}
	return sum, nil
}

// runInfo records the readable setup. Sensitive request details are represented
// only by the workload fingerprint.
func runInfo(cfg gmeter.Config, started time.Time, journey *runner.JourneyResult) report.RunInfo {
	info := report.RunInfo{
		URL: targetOrigin(cfg.URL), Method: cfg.Method, Workers: effectiveWorkers(cfg), Arrivals: "even",
		TimeoutSeconds: effectiveTimeout(cfg).Seconds(),
		Seed:           cfg.Seed, StartedAt: started.UTC().Format(time.RFC3339),
	}
	var profile []string
	for _, stage := range loadStages(cfg) {
		info.DurationSeconds += stage.Duration.Seconds()
		profile = append(profile, stage.String())
	}
	info.Profile = strings.Join(profile, ",")
	if cfg.Poisson {
		info.Arrivals = "poisson"
	}
	if cfg.GRPC != nil {
		info.Method = "gRPC " + cfg.GRPC.Method
		info.Protocol, info.StreamSend, info.StreamRecv = "gRPC", cfg.GRPC.SendMessages, cfg.GRPC.RecvMessages
	} else if info.Method == "" {
		info.Method = http.MethodGet
	}
	if journey != nil {
		info.Journey = &report.JourneyInfo{
			Name:              journey.Name,
			Steps:             journey.Steps,
			SessionsStarted:   journey.SessionsStarted,
			SessionsCompleted: journey.SessionsCompleted,
			SessionsAborted:   journey.SessionsAborted,
			SessionsFailed:    journey.SessionsFailed,
			Failures:          journey.Failures,
		}
	}
	if cfg.HTTP2 {
		info.Protocol = "HTTP/2"
	}
	return info
}

func targetOrigin(raw string) string {
	if !strings.Contains(raw, "://") {
		raw = "//" + raw // gRPC host:port
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	if u.Scheme == "" {
		return u.Host
	}
	return u.Scheme + "://" + u.Host
}

func latency(l report.Latency) LatencyMS {
	return LatencyMS{MeanMs: l.MeanMs, P50Ms: l.P50Ms, P90Ms: l.P90Ms, P99Ms: l.P99Ms, P999Ms: l.P999Ms, MaxMs: l.MaxMs}
}

// journeyOf turns the report's journey section into what the tool returns:
// counters only, never the values the scenario extracted from responses.
func journeyOf(j *report.JourneyInfo) *JourneyOutput {
	if j == nil {
		return nil
	}
	return &JourneyOutput{
		Name:              j.Name,
		Steps:             j.Steps,
		SessionsStarted:   j.SessionsStarted,
		SessionsCompleted: j.SessionsCompleted,
		SessionsAborted:   j.SessionsAborted,
		SessionsFailed:    j.SessionsFailed,
		Failures:          j.Failures,
	}
}

// resultOf turns a run's summary into what the tool returns.
func resultOf(sum report.Summary) LoadTestResult {
	out := LoadTestResult{
		TargetRPS: sum.TargetRPS, AchievedRPS: sum.AchievedRPS,
		Scheduled: sum.Scheduled, Dropped: sum.Dropped, Responses: sum.Responses,
		OK: sum.OK, BadStatus: sum.BadStatus, Failed: sum.Failed,
		Statuses: map[string]uint64{}, Errors: map[string]uint64{},
		Corrected: latency(sum.Corrected), Service: latency(sum.Service),
		TimerLagP99Ms:    sum.Generator.TimerLagP99Ms,
		GeneratorLimited: sum.Generator.Limited,
		GeneratorReason:  sum.Generator.Reason,
		Warnings:         append([]string{}, sum.Warnings...),
		Journey:          journeyOf(sum.Journey),
	}
	for code, n := range sum.Statuses {
		out.Statuses[fmt.Sprint(code)] = n
	}
	for k, n := range sum.Errors {
		out.Errors[k] = n
	}
	if len(sum.Codes) > 0 {
		out.Codes = map[string]uint64{}
		for k, n := range sum.Codes {
			out.Codes[k] = n
		}
	}
	switch {
	case out.GeneratorLimited:
		out.Verdict = "generator_limited"
	case out.Failed+out.BadStatus+out.Dropped > 0:
		out.Verdict = "errors"
	default:
		out.Verdict = "ok"
	}
	if len(sum.Stages) > 1 {
		for _, st := range sum.Stages {
			out.Stages = append(out.Stages, StageOutput{
				Profile: st.Profile, TargetRPS: st.TargetRPS, Scheduled: st.Scheduled, Failed: st.Failed,
				Corrected: latency(st.Corrected),
			})
		}
	}
	out.Summary = sentence(out)
	return out
}

// sentence says the result in a line, with the figure that matters most for its
// verdict first.
func sentence(r LoadTestResult) string {
	var b strings.Builder
	unit := "requests"
	if r.Journey != nil {
		unit = "sessions"
	}
	fmt.Fprintf(&b, "Sent %d %s at %.0f/s target (%.0f/s achieved): %d ok", r.Scheduled, unit, r.TargetRPS, r.AchievedRPS, r.OK)
	if r.BadStatus > 0 {
		bad := counts(r.Statuses, func(k string) bool { return k >= "400" })
		if codes := counts(r.Codes, func(k string) bool { return k != "OK" }); codes != "" {
			bad = codes
		}
		fmt.Fprintf(&b, ", %d bad status (%s)", r.BadStatus, bad)
	}
	if r.Failed > 0 {
		fmt.Fprintf(&b, ", %d failed (%s)", r.Failed, counts(r.Errors, nil))
	}
	if r.Dropped > 0 {
		fmt.Fprintf(&b, ", %d never sent", r.Dropped)
	}
	fmt.Fprintf(&b, ". Corrected p99 %.1fms (p50 %.1fms, max %.1fms); service p99 %.1fms.", r.Corrected.P99Ms, r.Corrected.P50Ms, r.Corrected.MaxMs, r.Service.P99Ms)
	if r.GeneratorLimited {
		reason := r.GeneratorReason
		if reason == "" {
			reason = fmt.Sprintf("timer lag p99 %.1fms", r.TimerLagP99Ms)
		}
		fmt.Fprintf(&b, " The generator could not keep time: %s. These latencies are not the server's.", reason)
	}
	return b.String()
}

// counts writes "503 x40, 500 x2", the largest first, for the keys keep accepts.
func counts(m map[string]uint64, keep func(string) bool) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		if keep == nil || keep(k) {
			keys = append(keys, k)
		}
	}
	sort.Slice(keys, func(i, j int) bool {
		if m[keys[i]] != m[keys[j]] {
			return m[keys[i]] > m[keys[j]]
		}
		return keys[i] < keys[j]
	})
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = fmt.Sprintf("%s x%d", k, m[k])
	}
	return strings.Join(parts, ", ")
}
