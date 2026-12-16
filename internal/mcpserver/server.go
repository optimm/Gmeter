package mcpserver

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Options configures the server.
type Options struct {
	// Version is the Gmeter version, reported to the client.
	Version string
	// Policy says what an agent may target and how much load it may ask for.
	Policy Policy
	// ScenarioDir is a directory of named journey scenarios; agents refer to
	// them by name in load_test's journey.file. Empty disables journeys.
	ScenarioDir string
	// BaselineDir stores named reports so agents can compare runs across sessions.
	// Empty disables saving durable baselines.
	BaselineDir string
	// RunDir keeps background run statuses and results across restarts.
	RunDir string
}

// Server owns the lifecycle of background load tests.
type Server struct {
	*mcp.Server
	runs *runStore
}

// Run serves one transport and stops background load when the server exits.
func (s *Server) Run(ctx context.Context, transport mcp.Transport) error {
	defer s.runs.stop()
	return s.Server.Run(ctx, transport)
}

// New returns an MCP server with Gmeter's tools. Serve it with Run on a
// transport, such as mcp.StdioTransport.
func New(opts Options) *Server {
	if opts.Version == "" {
		opts.Version = "dev"
	}
	s := newService(opts)
	srv := mcp.NewServer(&mcp.Implementation{Name: "gmeter", Title: "Gmeter load tester", Version: opts.Version}, &mcp.ServerOptions{
		Instructions: instructions,
	})
	s.addTools(srv)
	return &Server{Server: srv, runs: s.runs}
}

func newService(opts Options) *service {
	policy := opts.Policy.withDefaults()
	runs := newRunStore()
	runs.dir = opts.RunDir
	keyDir := opts.BaselineDir
	if keyDir == "" {
		keyDir = opts.RunDir
	}
	return &service{
		policy: policy, runs: runs, baselines: newBaselineStore(opts.BaselineDir), scenarioDir: opts.ScenarioDir,
		budget: newLoadBudget(policy), plans: planStore{items: make(map[string]savedPlan)},
		workloads: workloadKey{dir: keyDir},
	}
}

// instructions is what the client shows the model about the server as a whole.
const instructions = `Gmeter load-tests HTTP and gRPC services (unary or streaming) and reports honest latency. Use plan_test to preview a workload and its cost without sending test traffic, then run_plan to execute it. All load tools share one budget. When started with -baseline-dir, Gmeter can save named run baselines for comparison across server sessions.

Use start_run with a plan ID to return immediately, get_run to check it later, and cancel_run to stop it. Use the run's state to distinguish a completed report from a partial one.
Use explain_run for the recorded evidence and a suggested next step. Supply a baseline if you want it to explain a regression.
Use capture_regression_baseline on a known-good deployment. On the candidate, use plan_regression to check readiness without sending traffic, then pass the same workload, trial count and explicit batch caps to check_regression. Only a passed outcome clears the regression gate.
Use get_baseline_reference to look up the baseline promoted by the operator for an environment. For regression planning or checking, you can supply the environment instead of a baseline name.
Use discover_openapi to inspect a supplied OpenAPI spec offline and show suggested GET or HEAD operations for review. After reviewing the selection, use draft_openapi_suite with the same spec, an explicit base URL, and a baseline name or environment and required request values for each selected operation. Ask for missing inputs and review the draft before preflight.
For a suite with new explicit baseline names, use plan_suite_baselines, then capture_suite_baselines on a known-good deployment. Capture publishes the baselines together after every workload produces usable trials.
Use plan_regression_suite and check_regression_suite for multiple named workloads under one shared suite budget.
Use get_suite_reference to look up the suite promoted by the operator for an environment. To plan or check it, supply the top-level environment, the full set of named checks with their workloads and caps, and omit each check's baseline and environment. Supply expected_commit to require the same operator-supplied commit for planning and checking.

Latency is measured from when each request was due, not when it was sent, so a server that stalls cannot hide
the requests that queued behind the stall (coordinated omission). Read "corrected" latency as what users saw
and "service" latency as what a closed-loop tester would have reported.

If a result says generator_limited, the load generator could not keep time and the numbers are not the
server's: do not draw conclusions from the latency, run it again with a lower rate or fewer workers.

By default only loopback targets are allowed, with ceilings on rate, duration and workers; a refusal says
which flag the operator can use to change it. Ask the operator, never work around a refusal.`

// service holds what the tools share.
type service struct {
	policy      Policy
	runs        *runStore
	baselines   *baselineStore
	scenarioDir string // journeys are read from here, if set
	budget      *loadBudget
	plans       planStore
	workloads   workloadKey
}
