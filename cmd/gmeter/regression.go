package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/optimm/Gmeter/internal/mcpserver"
)

func runRegression(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("gmeter regression", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var opts mcpserver.Options
	addLoadPolicyFlags(fs, &opts.Policy)
	fs.StringVar(&opts.BaselineDir, "baseline-dir", "", "private directory for saved baselines and their workload key (required)")
	fs.StringVar(&opts.ScenarioDir, "scenario-dir", "", "directory of named journey scenarios")
	configPath := fs.String("config", "", "file containing the check_regression JSON arguments (required)")
	capture := fs.Bool("capture-baseline", false, "capture a new named baseline on a known-good deployment")
	preflight := fs.Bool("preflight", false, "check regression readiness without sending test traffic")
	jsonPath := fs.String("json", "-", "where to write the JSON result (outside -baseline-dir, or - for stdout)")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "Usage: gmeter regression -config FILE -baseline-dir DIR [flags]")
		fmt.Fprintln(stderr, "Exit codes: 0 passed, captured or ready, 1 regressed, 2 command error, 3 inconclusive or blocked.")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 || *configPath == "" || opts.BaselineDir == "" {
		fs.Usage()
		return 2
	}
	if *capture && *preflight {
		fmt.Fprintln(stderr, "gmeter regression: use either -capture-baseline or -preflight")
		return 2
	}
	if err := opts.Policy.Validate(); err != nil {
		fmt.Fprintf(stderr, "gmeter regression: %v\n", err)
		return 2
	}
	outputPath := *jsonPath
	if outputPath == "-" {
		outputPath = ""
	}
	in, err := loadRegressionConfig(*configPath, outputPath)
	if err != nil {
		fmt.Fprintf(stderr, "gmeter regression: read config %q: %v\n", *configPath, err)
		return 2
	}
	if err := checkRegressionOutput(outputPath, opts.BaselineDir); err != nil {
		fmt.Fprintf(stderr, "gmeter regression: %v\n", err)
		return 2
	}
	var result any
	var outcome string
	switch {
	case *preflight:
		out, planErr := mcpserver.PlanRegression(ctx, opts, in)
		result, err = out, planErr
		outcome = "blocked"
		if out.Ready {
			outcome = "ready"
		}
	case *capture:
		out, captureErr := mcpserver.CaptureRegressionBaseline(ctx, opts, in)
		result, outcome, err = out, out.Outcome, captureErr
	default:
		out, checkErr := mcpserver.RunRegression(ctx, opts, in)
		result, outcome, err = out, out.Outcome, checkErr
	}
	if err != nil {
		fmt.Fprintf(stderr, "gmeter regression: %v\n", err)
		return 2
	}
	if err := writeRegressionResult(outputPath, stdout, result); err != nil {
		fmt.Fprintf(stderr, "gmeter regression: write result: %v\n", err)
		return 2
	}
	switch outcome {
	case "passed", "captured", "ready":
		return 0
	case "regressed":
		return 1
	case "inconclusive", "blocked":
		return 3
	default:
		fmt.Fprintf(stderr, "gmeter regression: unknown outcome %q\n", outcome)
		return 2
	}
}

func checkRegressionOutput(path, baselineDir string) error {
	if path == "" {
		return nil
	}
	dir := filepath.Dir(path)
	outputDir, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("open JSON output directory: %w", err)
	}
	if !outputDir.IsDir() {
		return fmt.Errorf("JSON output parent %q must be a directory", dir)
	}
	store, err := os.Stat(baselineDir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err == nil && os.SameFile(outputDir, store) {
		return fmt.Errorf("-json must be outside -baseline-dir")
	}
	return nil
}

func writeRegressionResult(path string, stdout io.Writer, result any) error {
	encode := func(w io.Writer) error {
		encoder := json.NewEncoder(w)
		encoder.SetIndent("", "  ")
		return encoder.Encode(result)
	}
	if path == "" {
		return encode(stdout)
	}
	// Replace the destination atomically instead of truncating files that a
	// symlink or hard link might point to, including private baseline data.
	temp, err := os.CreateTemp(filepath.Dir(path), ".gmeter-result-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	err = encode(temp)
	closeErr := temp.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(temp.Name(), path)
}

func loadRegressionConfig(path, outputPath string) (mcpserver.RegressionInput, error) {
	var in mcpserver.RegressionInput
	f, err := os.Open(path)
	if err != nil {
		return in, err
	}
	defer f.Close()
	if outputPath != "" {
		input, err := f.Stat()
		if err != nil {
			return in, err
		}
		output, err := os.Stat(outputPath)
		switch {
		case err == nil && os.SameFile(input, output):
			return in, fmt.Errorf("-json must differ from -config")
		case err != nil && !errors.Is(err, os.ErrNotExist):
			return in, err
		}
	}
	decoder := json.NewDecoder(f)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&in); err != nil {
		return in, err
	}
	var extra json.RawMessage
	if err := decoder.Decode(&extra); err != io.EOF {
		return in, fmt.Errorf("expected exactly one JSON value")
	}
	return in, nil
}
