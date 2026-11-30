package tools

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/stacklok/minder-mcp/internal/resources"
)

type showDashboardInput struct{}

// showComplianceDashboard displays the interactive Minder Compliance Dashboard.
// This tool returns metadata that triggers MCP Apps-enabled clients to render the embedded
// TypeScript dashboard showing repository security posture and profile compliance.
func (*Tools) showComplianceDashboard(_ context.Context, _ showDashboardInput) (*mcp.CallToolResult, error) {
	return &mcp.CallToolResult{
		Meta: mcp.Meta{
			"ui": map[string]any{
				"resourceUri": resources.DashboardURI,
			},
		},
		Content: []mcp.Content{
			&mcp.TextContent{
				Text: "Opening Minder Compliance Dashboard...",
			},
		},
	}, nil
}
