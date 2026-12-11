package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/optimm/Gmeter/internal/mcpserver"
)

func runDraftSuite(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("gmeter draft-suite", flag.ContinueOnError)
	fs.SetOutput(stderr)
	specPath := fs.String("openapi", "", "local OpenAPI YAML or JSON document (required)")
	configPath := fs.String("config", "", "JSON file with the base URL, operation IDs and workload settings (required)")
	suiteOnly := fs.Bool("suite-only", false, "print only the generated regression suite config on success")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "Usage: gmeter draft-suite -openapi FILE -config FILE [-suite-only]")
		fmt.Fprintln(stderr, "Exit codes: 0 drafted, 2 command error, 3 operation inputs needed.")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 || *specPath == "" || *configPath == "" {
		fs.Usage()
		return 2
	}
	var in mcpserver.OpenAPISuiteInput
	if err := loadRegressionConfig(*configPath, "", &in.OpenAPISuiteSettings); err != nil {
		fmt.Fprintf(stderr, "gmeter draft-suite: read config: %v\n", err)
		return 2
	}
	f, err := os.Open(*specPath)
	if err != nil {
		fmt.Fprintf(stderr, "gmeter draft-suite: read spec: %v\n", err)
		return 2
	}
	defer f.Close()
	spec, err := io.ReadAll(io.LimitReader(f, mcpserver.MaxOpenAPISpecBytes+1))
	if err != nil {
		fmt.Fprintf(stderr, "gmeter draft-suite: read spec: %v\n", err)
		return 2
	}
	in.Spec = string(spec)
	out, err := mcpserver.DraftOpenAPISuite(ctx, in)
	if err != nil {
		fmt.Fprintf(stderr, "gmeter draft-suite: %v\n", err)
		return 2
	}
	exitCode, output, result := 0, stdout, any(out)
	if out.Suite == nil {
		exitCode = 3
		if *suiteOnly {
			output = stderr
		}
	} else if *suiteOnly {
		result = out.Suite
	}
	if err := writeRegressionResult("", output, result); err != nil {
		fmt.Fprintf(stderr, "gmeter draft-suite: write result: %v\n", err)
		return 2
	}
	return exitCode
}
