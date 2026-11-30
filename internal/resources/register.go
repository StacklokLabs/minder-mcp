// Package resources implements MCP resource handlers for the Minder MCP server.
package resources

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	// DashboardURI is the resource URI for the compliance dashboard.
	DashboardURI = "ui://minder/compliance-dashboard"
	// DashboardMIMEType is the MIME type for the compliance dashboard.
	// The profile=mcp-app suffix indicates this is an MCP App that should be
	// rendered in a sandboxed iframe with full MCP Apps capabilities.
	DashboardMIMEType = "text/html;profile=mcp-app"
)

// Resources holds the resource handlers and configuration.
type Resources struct {
	logger *slog.Logger
}

// New creates a new Resources instance.
func New(logger *slog.Logger) *Resources {
	return &Resources{
		logger: logger,
	}
}

// Register registers all MCP resources with the server.
func (r *Resources) Register(s *mcp.Server) {
	// Compliance Dashboard resource
	s.AddResource(
		&mcp.Resource{
			URI:  DashboardURI,
			Name: "Compliance Dashboard",
			Description: "Interactive compliance status dashboard showing real-time " +
				"compliance across repositories with drill-down capabilities",
			MIMEType: DashboardMIMEType,
		},
		r.wrapHandler(DashboardURI, r.serveDashboardHTML),
	)
}

// wrapHandler wraps a resource handler with debug logging.
func (r *Resources) wrapHandler(uri string, handler mcp.ResourceHandler) mcp.ResourceHandler {
	return func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		start := time.Now()
		r.logger.DebugContext(ctx, "resource requested", "uri", uri)
		result, err := handler(ctx, req)
		hasError := err != nil
		r.logger.DebugContext(ctx, "resource served",
			"uri", uri,
			"duration", time.Since(start),
			"error", hasError,
			"content_length", len(dashboardHTML),
		)
		return result, err
	}
}

// serveDashboardHTML serves the embedded compliance dashboard HTML.
func (*Resources) serveDashboardHTML(_ context.Context, _ *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
	if dashboardHTML == "" {
		return nil, fmt.Errorf("dashboard HTML content is empty - ensure dist/index.html was built before compiling")
	}
	return &mcp.ReadResourceResult{
		Contents: []*mcp.ResourceContents{
			{
				URI:      DashboardURI,
				MIMEType: DashboardMIMEType,
				Text:     dashboardHTML,
			},
		},
	}, nil
}
