package mcpserver

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func (s *service) getSuiteReference(ctx context.Context, _ *mcp.CallToolRequest, in BaselineReferenceInput) (*mcp.CallToolResult, SuiteReference, error) {
	if err := ctx.Err(); err != nil {
		return nil, SuiteReference{}, err
	}
	ref, err := s.baselines.getSuiteReference(in.Environment)
	return nil, ref, err
}
