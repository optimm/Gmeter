package mcpserver

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func discoverOpenAPI(ctx context.Context, _ *mcp.CallToolRequest, in OpenAPIDiscoveryInput) (*mcp.CallToolResult, OpenAPIDiscoveryResult, error) {
	out, err := DiscoverOpenAPI(ctx, in)
	return nil, out, err
}
