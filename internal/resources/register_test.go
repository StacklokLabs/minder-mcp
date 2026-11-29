package resources

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRegister(t *testing.T) {
	ctx := context.Background()
	mcpServer := mcp.NewServer(&mcp.Implementation{
		Name:    "test-server",
		Version: "1.0.0",
	}, nil)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	r := New(logger)

	// Should not panic
	r.Register(mcpServer)
	r.Register(mcpServer)
	assert.NotNil(t, r)

	// Verify resource listing and reading via in-memory transport
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := mcpServer.Connect(ctx, serverTransport, nil)
	require.NoError(t, err)
	defer func() { _ = serverSession.Close() }()

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	clientSession, err := client.Connect(ctx, clientTransport, nil)
	require.NoError(t, err)
	defer func() { _ = clientSession.Close() }()

	listRes, err := clientSession.ListResources(ctx, nil)
	require.NoError(t, err)
	require.Len(t, listRes.Resources, 1)
	assert.Equal(t, DashboardURI, listRes.Resources[0].URI)
	assert.Equal(t, "Compliance Dashboard", listRes.Resources[0].Name)
	assert.Equal(t, DashboardMIMEType, listRes.Resources[0].MIMEType)

	readRes, err := clientSession.ReadResource(ctx, &mcp.ReadResourceParams{URI: DashboardURI})
	require.NoError(t, err)
	require.Len(t, readRes.Contents, 1)
	assert.Equal(t, DashboardURI, readRes.Contents[0].URI)
	assert.Equal(t, DashboardMIMEType, readRes.Contents[0].MIMEType)
	assert.Contains(t, readRes.Contents[0].Text, "<!DOCTYPE html>")
}

func TestServeDashboardHTML(t *testing.T) {
	ctx := context.Background()
	req := &mcp.ReadResourceRequest{}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	r := New(logger)

	result, err := r.serveDashboardHTML(ctx, req)

	require.NoError(t, err)
	require.NotNil(t, result)
	require.Len(t, result.Contents, 1)

	textContent := result.Contents[0]
	require.NotNil(t, textContent)

	assert.Equal(t, DashboardURI, textContent.URI)
	assert.Equal(t, DashboardMIMEType, textContent.MIMEType)
	assert.Contains(t, textContent.Text, "<!DOCTYPE html>")
	assert.Contains(t, textContent.Text, "Minder Compliance Dashboard")
}

func TestDashboardHTMLContent(t *testing.T) {
	// Verify the dashboard HTML contains expected elements
	assert.NotEmpty(t, dashboardHTML)
	assert.Contains(t, dashboardHTML, "<!DOCTYPE html>")
	assert.Contains(t, dashboardHTML, "<title>Minder Compliance Dashboard</title>")

	// Check for key UI elements (these are in the HTML template, not minified JS)
	assert.Contains(t, dashboardHTML, "summary-cards")
	assert.Contains(t, dashboardHTML, "profiles-list")
	assert.Contains(t, dashboardHTML, "repositories-list")

	// Check for MCP tool names (these appear as string literals in the bundled JS)
	assert.Contains(t, dashboardHTML, "minder_list_profiles")
	assert.Contains(t, dashboardHTML, "minder_get_profile_status")
	assert.Contains(t, dashboardHTML, "minder_list_repositories")
}

func TestDashboardURIFormat(t *testing.T) {
	// Verify the URI follows the expected ui:// scheme
	assert.True(t, strings.HasPrefix(DashboardURI, "ui://"), "Dashboard URI should use ui:// scheme")
}
