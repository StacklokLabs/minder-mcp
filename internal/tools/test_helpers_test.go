package tools

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/stacklok/minder-mcp/internal/config"
)

// ptr returns a pointer to the given value.
func ptr[T any](v T) *T {
	return &v
}

// getResultText extracts the text content from a tool result.
func getResultText(t *testing.T, result *mcp.CallToolResult) string {
	t.Helper()
	if len(result.Content) == 0 {
		return ""
	}
	textContent, ok := result.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("content is not *mcp.TextContent, got %T", result.Content[0])
	}
	return textContent.Text
}

// newTestTools creates a Tools instance with a mock client factory for testing.
func newTestTools(mockClient *mockMinderClient) *Tools {
	// Use a discarding logger for tests
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	return NewWithClientFactory(&config.Config{}, logger, func(_ context.Context) (MinderClient, error) {
		return mockClient, nil
	})
}
