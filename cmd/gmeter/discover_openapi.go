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

func runDiscoverOpenAPI(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("gmeter discover-openapi", flag.ContinueOnError)
	fs.SetOutput(stderr)
	specPath := fs.String("openapi", "", "local OpenAPI YAML or JSON document (required)")
	offset := fs.Int("offset", 0, "zero-based operation offset")
	limit := fs.Int("limit", 0, "operations per page (default 50, maximum 100)")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "Usage: gmeter discover-openapi -openapi FILE [-offset N] [-limit N]")
		fmt.Fprintln(stderr, "Print an offline operation inventory and suite suggestions as JSON.")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 || *specPath == "" {
		fs.Usage()
		return 2
	}
	spec, err := readOpenAPIFile(*specPath)
	if err != nil {
		fmt.Fprintf(stderr, "gmeter discover-openapi: read spec: %v\n", err)
		return 2
	}
	out, err := mcpserver.DiscoverOpenAPI(ctx, mcpserver.OpenAPIDiscoveryInput{
		Spec: spec, Offset: *offset, Limit: *limit,
	})
	if err != nil {
		fmt.Fprintf(stderr, "gmeter discover-openapi: %v\n", err)
		return 2
	}
	if err := writeRegressionResult("", stdout, out); err != nil {
		fmt.Fprintf(stderr, "gmeter discover-openapi: write result: %v\n", err)
		return 2
	}
	return 0
}

func readOpenAPIFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	spec, err := io.ReadAll(io.LimitReader(f, mcpserver.MaxOpenAPISpecBytes+1))
	if err != nil {
		return "", err
	}
	if len(spec) > mcpserver.MaxOpenAPISpecBytes {
		return "", fmt.Errorf("OpenAPI spec exceeds %d bytes", mcpserver.MaxOpenAPISpecBytes)
	}
	return string(spec), nil
}
