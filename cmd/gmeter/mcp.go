package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/optimm/Gmeter/internal/mcpserver"
)

// mcpInput is where `gmeter mcp` reads the client's messages. A variable so that
// a test of run can replace it.
var mcpInput io.Reader = os.Stdin

// listFlag is a flag that can be given several times, each with a comma-separated
// list, and collects all of them.
type listFlag []string

func (l *listFlag) String() string { return strings.Join(*l, ",") }
func (l *listFlag) Set(v string) error {
	for _, item := range strings.Split(v, ",") {
		*l = append(*l, strings.TrimSpace(item))
	}
	return nil
}

func addLoadPolicyFlags(fs *flag.FlagSet, policy *mcpserver.Policy) {
	fs.Var((*listFlag)(&policy.Allow), "allow", "a target host or range to allow besides loopback (repeat or separate with commas)")
	fs.Float64Var(&policy.MaxRate, "max-rate", mcpserver.DefaultMaxRate, "maximum requests per second")
	fs.DurationVar(&policy.MaxDuration, "max-duration", mcpserver.DefaultMaxDuration, "maximum scheduled time for a run or search trial")
	fs.IntVar(&policy.MaxWorkers, "max-workers", mcpserver.DefaultMaxWorkers, "maximum number of workers")
	fs.DurationVar(&policy.MaxTimeout, "max-timeout", mcpserver.DefaultMaxTimeout, "maximum per-request timeout")
	fs.IntVar(&policy.MaxStreamMessages, "max-stream-messages", mcpserver.DefaultMaxStreamMessages, "maximum messages one gRPC streaming call may send or read")
	fs.Int64Var(&policy.MaxTotalRequests, "max-total-requests", mcpserver.DefaultMaxTotalRequests, "total scheduled request units available to this process")
	fs.DurationVar(&policy.MaxTotalDuration, "max-total-duration", mcpserver.DefaultMaxTotalDuration, "total scheduled load time available to this process")
}

// runMCP implements `gmeter mcp`: it serves Gmeter's tools to an AI agent over
// the Model Context Protocol, on stdin and stdout, until the client goes away or
// ctx ends. Stdout carries the protocol and nothing else, so everything meant for
// the operator goes to stderr. Exit code: 0 stopped, 1 failed, 2 bad usage.
func runMCP(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("gmeter mcp", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var policy mcpserver.Policy
	addLoadPolicyFlags(fs, &policy)
	scenarioDir := fs.String("scenario-dir", "", "a directory of named journey scenarios (see docs/journeys.md); the agent picks one by name in load_test's journey.file")
	baselineDir := fs.String("baseline-dir", "", "a directory for named saved run baselines that persist across server restarts")
	runDir := fs.String("run-dir", "", "a directory for retrieving background run results across server restarts")
	fs.IntVar(&policy.MaxConcurrentRuns, "max-concurrent-runs", mcpserver.DefaultMaxConcurrentRuns, "the most load runs or capacity searches that may run at once")
	fs.Usage = func() {
		fmt.Fprintf(stderr, "Usage: gmeter mcp [flags]\n\n"+
			"Serves Gmeter to an AI agent over the Model Context Protocol, on stdin and stdout:\n"+
			"tools to plan and run load tests, find capacity, check a latency target and\n"+
			"compare runs and save baselines. Start it from an MCP client's configuration, not by hand.\n\n"+
			"An agent can target only loopback unless you allow more, and its load is capped.\n\n")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "gmeter mcp: unexpected argument %q: it takes only flags\n", fs.Arg(0))
		return 2
	}
	if err := policy.Validate(); err != nil {
		fmt.Fprintf(stderr, "gmeter mcp: %v\n", err)
		return 2
	}

	fmt.Fprintf(stderr, "gmeter mcp %s: serving on stdin and stdout; %s\n", versionString(), policy.Describe())
	srv := mcpserver.New(mcpserver.Options{
		Version: versionString(), Policy: policy, ScenarioDir: *scenarioDir, BaselineDir: *baselineDir, RunDir: *runDir,
	})
	err := srv.Run(ctx, &mcp.IOTransport{Reader: io.NopCloser(stdin), Writer: nopWriteCloser{stdout}})
	// The client going away, or being told to stop, is how this normally ends.
	if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, io.EOF) && !strings.Contains(err.Error(), "closed") {
		fmt.Fprintf(stderr, "gmeter mcp: %v\n", err)
		return 1
	}
	return 0
}

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }
