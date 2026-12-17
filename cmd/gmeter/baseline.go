package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"

	"github.com/optimm/Gmeter/internal/mcpserver"
)

func runBaseline(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || (args[0] != "promote" && args[0] != "show") {
		fmt.Fprintln(stderr, "Usage: gmeter baseline {promote|show} [flags]")
		if len(args) == 1 && (args[0] == "-h" || args[0] == "--help") {
			return 0
		}
		return 2
	}
	command := args[0]
	fs := flag.NewFlagSet("gmeter baseline "+command, flag.ContinueOnError)
	fs.SetOutput(stderr)
	var in mcpserver.BaselinePromotionInput
	var opts mcpserver.Options
	var configPath string
	suiteMode := fs.Bool("suite", false, "use a promoted regression suite reference")
	fs.StringVar(&opts.BaselineDir, "baseline-dir", "", "private directory containing saved baselines (required)")
	fs.StringVar(&in.Environment, "environment", "", "environment such as staging (required)")
	if command == "promote" {
		fs.StringVar(&in.Baseline, "baseline", "", "saved baseline to promote (required without -suite)")
		fs.StringVar(&in.Commit, "commit", "", "full Git commit ID of the known-good deployment (required)")
		fs.StringVar(&configPath, "config", "", "JSON config used to capture the suite (required with -suite)")
		fs.StringVar(&opts.ScenarioDir, "scenario-dir", "", "directory of named journey scenarios for suite promotion")
		addLoadPolicyFlags(fs, &opts.Policy)
	}
	if err := fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 || opts.BaselineDir == "" || in.Environment == "" {
		fs.Usage()
		return 2
	}
	if command == "promote" {
		var conflict string
		fs.Visit(func(f *flag.Flag) {
			switch f.Name {
			case "baseline-dir", "commit", "environment", "suite":
			case "baseline":
				if *suiteMode {
					conflict = "-baseline cannot be used with -suite"
				}
			default:
				if !*suiteMode {
					conflict = "-" + f.Name + " requires -suite"
				}
			}
		})
		if conflict != "" {
			fmt.Fprintf(stderr, "gmeter baseline %s: %s\n", command, conflict)
			return 2
		}
		if in.Commit == "" || (*suiteMode && configPath == "") || (!*suiteMode && in.Baseline == "") {
			fs.Usage()
			return 2
		}
	}

	var ref any
	var err error
	switch {
	case command == "promote" && *suiteMode:
		var suite mcpserver.RegressionSuiteInput
		if err = opts.Policy.Validate(); err == nil {
			if err = loadRegressionConfig(configPath, "", &suite); err != nil {
				err = fmt.Errorf("read config %q: %w", configPath, err)
			} else {
				ref, err = mcpserver.PromoteSuiteBaseline(ctx, opts, in.Environment, in.Commit, suite)
			}
		}
	case command == "promote":
		ref, err = mcpserver.PromoteBaseline(ctx, opts.BaselineDir, in)
	case *suiteMode:
		ref, err = mcpserver.GetSuiteReference(ctx, opts.BaselineDir, in.Environment)
	default:
		ref, err = mcpserver.GetBaselineReference(ctx, opts.BaselineDir, in.Environment)
	}
	if err == nil {
		err = writeRegressionResult("", stdout, ref)
	}
	if err != nil {
		fmt.Fprintf(stderr, "gmeter baseline %s: %v\n", command, err)
		return 2
	}
	return 0
}
