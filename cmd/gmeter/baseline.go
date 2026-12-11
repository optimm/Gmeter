package main

import (
	"context"
	"encoding/json"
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
	dir := fs.String("baseline-dir", "", "private directory containing saved baselines (required)")
	fs.StringVar(&in.Environment, "environment", "", "environment such as staging (required)")
	if command == "promote" {
		fs.StringVar(&in.Baseline, "baseline", "", "saved baseline to promote (required)")
		fs.StringVar(&in.Commit, "commit", "", "full Git commit ID of the known-good deployment (required)")
	}
	if err := fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 || *dir == "" || in.Environment == "" || command == "promote" && (in.Baseline == "" || in.Commit == "") {
		fs.Usage()
		return 2
	}

	var ref mcpserver.BaselineReference
	var err error
	if command == "promote" {
		ref, err = mcpserver.PromoteBaseline(ctx, *dir, in)
	} else {
		ref, err = mcpserver.GetBaselineReference(ctx, *dir, in.Environment)
	}
	if err == nil {
		encoder := json.NewEncoder(stdout)
		encoder.SetIndent("", "  ")
		err = encoder.Encode(ref)
	}
	if err != nil {
		fmt.Fprintf(stderr, "gmeter baseline %s: %v\n", command, err)
		return 2
	}
	return 0
}
