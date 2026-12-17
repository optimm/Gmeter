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
	configPath := fs.String("config", "", "file containing a regression check or suite JSON config (required)")
	suiteMode := fs.Bool("suite", false, "use a config with multiple named workloads")
	capture := fs.Bool("capture-baseline", false, "capture new named baselines on a known-good deployment")
	preflight := fs.Bool("preflight", false, "preview a regression check or suite capture without sending test traffic")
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
	if *capture && *preflight && !*suiteMode {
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
	var in mcpserver.RegressionInput
	var suite mcpserver.RegressionSuiteInput
	config := any(&in)
	if *suiteMode {
		config = &suite
	}
	if err := loadRegressionConfig(*configPath, outputPath, config); err != nil {
		fmt.Fprintf(stderr, "gmeter regression: read config %q: %v\n", *configPath, err)
		return 2
	}
	if err := checkRegressionOutput(outputPath, opts.BaselineDir); err != nil {
		fmt.Fprintf(stderr, "gmeter regression: %v\n", err)
		return 2
	}
	var result any
	var outcome string
	var err error
	switch {
	case *suiteMode && *capture && *preflight:
		out, planErr := mcpserver.PlanSuiteBaselines(ctx, opts, suite)
		result, outcome, err = out, out.Outcome, planErr
	case *suiteMode && *capture:
		out, captureErr := mcpserver.CaptureSuiteBaselines(ctx, opts, suite)
		result, outcome, err = out, out.Outcome, captureErr
	case *suiteMode && *preflight:
		out, planErr := mcpserver.PlanRegressionSuite(ctx, opts, suite)
		result, outcome, err = out, out.Outcome, planErr
	case *suiteMode:
		out, checkErr := mcpserver.RunRegressionSuite(ctx, opts, suite)
		result, outcome, err = out, out.Outcome, checkErr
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
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	dir, err = filepath.Abs(dir)
	if err != nil {
		return err
	}
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return fmt.Errorf("resolve JSON output directory: %w", err)
	}
	for {
		if os.SameFile(outputDir, store) {
			return fmt.Errorf("-json must be outside -baseline-dir")
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return nil
		}
		outputDir, err = os.Stat(parent)
		if err != nil {
			return fmt.Errorf("open JSON output ancestor: %w", err)
		}
		dir = parent
	}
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

func loadRegressionConfig(path, outputPath string, in any) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	if outputPath != "" {
		input, err := f.Stat()
		if err != nil {
			return err
		}
		output, err := os.Stat(outputPath)
		switch {
		case err == nil && os.SameFile(input, output):
			return fmt.Errorf("-json must differ from -config")
		case err != nil && !errors.Is(err, os.ErrNotExist):
			return err
		}
	}
	decoder := json.NewDecoder(f)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(in); err != nil {
		return err
	}
	var extra json.RawMessage
	if err := decoder.Decode(&extra); err != io.EOF {
		return fmt.Errorf("expected exactly one JSON value")
	}
	return nil
}
