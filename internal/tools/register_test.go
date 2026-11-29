package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	minderv1 "github.com/mindersec/minder/pkg/api/protobuf/go/minder/v1"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/stacklok/minder-mcp/internal/config"
	"github.com/stacklok/minder-mcp/internal/middleware"
	"github.com/stacklok/minder-mcp/internal/resources"
)

type headerRoundTripper struct {
	base  http.RoundTripper
	mu    sync.RWMutex
	token string
}

func (h *headerRoundTripper) setToken(tok string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.token = tok
}

func (h *headerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	h.mu.RLock()
	tok := h.token
	h.mu.RUnlock()

	cloned := req.Clone(req.Context())
	if tok != "" {
		cloned.Header.Set("Authorization", "Bearer "+tok)
	}
	return h.base.RoundTrip(cloned)
}

func TestStreamableHTTP_ToolsSchemasAuthAndResources(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := &config.Config{
		Minder: config.MinderConfig{
			AuthToken: "fallback-config-token",
			Host:      "localhost",
			Port:      443,
		},
		MCP: config.MCPConfig{
			Port:         8080,
			EndpointPath: "/mcp",
		},
	}

	mockClient := newMockClient()
	mockClient.projects.listResp = &minderv1.ListProjectsResponse{
		Projects: []*minderv1.Project{
			{Name: "e2e-project", ProjectId: "proj-e2e"},
		},
	}

	var (
		mu             sync.Mutex
		capturedTokens []string
	)
	toolsInstance := NewWithClientFactory(cfg, logger, func(callCtx context.Context) (MinderClient, error) {
		mu.Lock()
		capturedTokens = append(capturedTokens, middleware.TokenFromContext(callCtx))
		mu.Unlock()
		return mockClient, nil
	})
	defer toolsInstance.Close()

	mcpServer := mcp.NewServer(&mcp.Implementation{
		Name:    "minder-mcp",
		Version: "0.1.0",
	}, &mcp.ServerOptions{
		Logger:       logger,
		Capabilities: &mcp.ServerCapabilities{},
	})
	mcpServer.AddReceivingMiddleware(middleware.MCPAuthMiddleware(cfg.Minder.AuthToken))
	toolsInstance.Register(mcpServer)
	resources.New(logger).Register(mcpServer)

	mcpHandler := mcp.NewStreamableHTTPHandler(func(_ *http.Request) *mcp.Server {
		return mcpServer
	}, &mcp.StreamableHTTPOptions{Logger: logger})
	mux := http.NewServeMux()
	mux.Handle("/mcp", mcpHandler)

	httpSrv := httptest.NewServer(mux)
	defer httpSrv.Close()

	rt := &headerRoundTripper{base: httpSrv.Client().Transport}
	if rt.base == nil {
		rt.base = http.DefaultTransport
	}
	httpClient := &http.Client{Transport: rt}

	client := mcp.NewClient(&mcp.Implementation{
		Name:    "test-client",
		Version: "1.0.0",
	}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:             httpSrv.URL + "/mcp",
		HTTPClient:           httpClient,
		DisableStandaloneSSE: true,
	}, nil)
	require.NoError(t, err)
	defer func() { _ = session.Close() }()

	// Verify server advertises only tools and resources (no historical logging capability)
	initRes := session.InitializeResult()
	require.NotNil(t, initRes)
	require.NotNil(t, initRes.Capabilities)
	//nolint:staticcheck // SA1019 - verifying go-sdk's default deprecated logging capability is suppressed
	assert.Nil(t, initRes.Capabilities.Logging)
	assert.NotNil(t, initRes.Capabilities.Tools)
	assert.NotNil(t, initRes.Capabilities.Resources)

	// 1. Verify all 16 tools, read-only annotations, UI metadata, and input schema constraints
	toolsRes, err := session.ListTools(ctx, nil)
	require.NoError(t, err)
	require.Len(t, toolsRes.Tools, 16)

	byName := make(map[string]*mcp.Tool, len(toolsRes.Tools))
	for _, tool := range toolsRes.Tools {
		byName[tool.Name] = tool
		require.NotNil(t, tool.Annotations, "tool %s missing annotations", tool.Name)
		assert.True(t, tool.Annotations.ReadOnlyHint, "tool %s should have readOnlyHint=true", tool.Name)
		assert.NotEmpty(t, tool.Annotations.Title, "tool %s should have display title", tool.Name)
	}

	// Verify _meta.ui.resourceUri on minder_show_dashboard
	dashTool := byName["minder_show_dashboard"]
	require.NotNil(t, dashTool)
	uiMeta, ok := dashTool.Meta["ui"].(map[string]any)
	require.True(t, ok, "expected _meta.ui on minder_show_dashboard")
	assert.Equal(t, resources.DashboardURI, uiMeta["resourceUri"])

	// Verify required parameter on minder_get_provider
	getProvSchema, ok := byName["minder_get_provider"].InputSchema.(map[string]any)
	require.True(t, ok)
	assert.Equal(t, []any{"name"}, getProvSchema["required"])

	// Verify min/max bounds on minder_list_repositories.limit
	listRepoSchema, ok := byName["minder_list_repositories"].InputSchema.(map[string]any)
	require.True(t, ok)
	repoProps, ok := listRepoSchema["properties"].(map[string]any)
	require.True(t, ok)
	limitProp, ok := repoProps["limit"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "Page Size", limitProp["title"])
	assert.Equal(t, float64(1), limitProp["minimum"])
	assert.Equal(t, float64(100), limitProp["maximum"])

	// Verify filter patterns and bounds on minder_list_evaluation_history
	evalSchema, ok := byName["minder_list_evaluation_history"].InputSchema.(map[string]any)
	require.True(t, ok)
	evalProps, ok := evalSchema["properties"].(map[string]any)
	require.True(t, ok)

	entityTypeProp, ok := evalProps["entity_type"].(map[string]any)
	require.True(t, ok)
	assert.Contains(t, entityTypeProp["pattern"], "build_environment")

	evalStatusProp, ok := evalProps["evaluation_status"].(map[string]any)
	require.True(t, ok)
	assert.Contains(t, evalStatusProp["pattern"], "failure")

	remedStatusProp, ok := evalProps["remediation_status"].(map[string]any)
	require.True(t, ok)
	assert.Contains(t, remedStatusProp["pattern"], "not_available")

	alertStatusProp, ok := evalProps["alert_status"].(map[string]any)
	require.True(t, ok)
	assert.Contains(t, alertStatusProp["pattern"], "not_available")

	pageSizeProp, ok := evalProps["page_size"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, float64(1), pageSizeProp["minimum"])
	assert.Equal(t, float64(100), pageSizeProp["maximum"])

	// 2. Verify auth fallback vs per-request Authorization: Bearer header across the same session
	resFallback, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "minder_list_projects",
		Arguments: map[string]any{},
	})
	require.NoError(t, err)
	assert.False(t, resFallback.IsError)
	assert.Contains(t, getResultText(t, resFallback), "e2e-project")

	rt.setToken("bearer-token-one")
	resBearer1, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "minder_list_projects",
		Arguments: map[string]any{},
	})
	require.NoError(t, err)
	assert.False(t, resBearer1.IsError)

	rt.setToken("bearer-token-two")
	resBearer2, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "minder_list_projects",
		Arguments: map[string]any{},
	})
	require.NoError(t, err)
	assert.False(t, resBearer2.IsError)

	mu.Lock()
	assert.Equal(t, []string{"fallback-config-token", "bearer-token-one", "bearer-token-two"}, capturedTokens)
	mu.Unlock()

	// 3. Verify schema validation accepts build_environment, comma-separated, and '!' exclusion filters,
	// while rejecting invalid values and out-of-range limits as tool errors (IsError: true)
	buildEnvRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "minder_list_evaluation_history",
		Arguments: map[string]any{
			"project_id":        "proj-e2e",
			"entity_type":       "build_environment",
			"evaluation_status": "failure,error",
			"alert_status":      "!off,!not_available",
		},
	})
	require.NoError(t, err)
	assert.False(t, buildEnvRes.IsError, "expected valid Minder filters to pass, got: %s", getResultText(t, buildEnvRes))
	require.NotNil(t, mockClient.evalResults.listReq)
	assert.Equal(t, []string{"build_environment"}, mockClient.evalResults.listReq.EntityType)
	assert.Equal(t, []string{"failure,error"}, mockClient.evalResults.listReq.Status)
	assert.Equal(t, []string{"!off,!not_available"}, mockClient.evalResults.listReq.Alert)

	invalidEntityRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "minder_list_evaluation_history",
		Arguments: map[string]any{
			"entity_type": "not_an_entity",
		},
	})
	require.NoError(t, err)
	assert.True(t, invalidEntityRes.IsError)

	invalidCommaStatusRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "minder_list_evaluation_history",
		Arguments: map[string]any{
			"evaluation_status": "failure,bogus",
		},
	})
	require.NoError(t, err)
	assert.True(t, invalidCommaStatusRes.IsError)

	mixedIncExcRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "minder_list_evaluation_history",
		Arguments: map[string]any{
			"evaluation_status": "failure,!skipped",
		},
	})
	require.NoError(t, err)
	assert.True(t, mixedIncExcRes.IsError)

	invalidLimitRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "minder_list_repositories",
		Arguments: map[string]any{
			"limit": 101,
		},
	})
	require.NoError(t, err)
	assert.True(t, invalidLimitRes.IsError)

	// 4. Verify evaluation history default label_filter="*" vs explicit ""
	evalDefaultRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "minder_list_evaluation_history",
		Arguments: map[string]any{
			"project_id": "proj-e2e",
		},
	})
	require.NoError(t, err)
	assert.False(t, evalDefaultRes.IsError)
	require.NotNil(t, mockClient.evalResults.listReq)
	assert.Equal(t, []string{"*"}, mockClient.evalResults.listReq.LabelFilter)

	evalUnlabeledRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "minder_list_evaluation_history",
		Arguments: map[string]any{
			"project_id":   "proj-e2e",
			"label_filter": "",
		},
	})
	require.NoError(t, err)
	assert.False(t, evalUnlabeledRes.IsError)
	require.NotNil(t, mockClient.evalResults.listReq)
	assert.Empty(t, mockClient.evalResults.listReq.LabelFilter)

	// 5. Verify reading compliance dashboard resource over Streamable HTTP
	readRes, err := session.ReadResource(ctx, &mcp.ReadResourceParams{
		URI: resources.DashboardURI,
	})
	require.NoError(t, err)
	require.Len(t, readRes.Contents, 1)
	assert.Equal(t, resources.DashboardURI, readRes.Contents[0].URI)
	assert.Equal(t, resources.DashboardMIMEType, readRes.Contents[0].MIMEType)
	assert.Contains(t, readRes.Contents[0].Text, "<!DOCTYPE html>")
}

func TestWrapToolStructuredJSONLogging(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{
		Level: slog.LevelDebug,
	}))

	mockClient := newMockClient()
	mockClient.repositories.listResp = &minderv1.ListRepositoriesResponse{}

	toolsInstance := NewWithClientFactory(&config.Config{}, logger, func(_ context.Context) (MinderClient, error) {
		return mockClient, nil
	})
	defer toolsInstance.Close()

	mcpServer := mcp.NewServer(&mcp.Implementation{
		Name:    "minder-mcp",
		Version: "0.1.0",
	}, &mcp.ServerOptions{Capabilities: &mcp.ServerCapabilities{}})
	toolsInstance.Register(mcpServer)

	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := mcpServer.Connect(ctx, serverTransport, nil)
	require.NoError(t, err)
	defer func() { _ = serverSession.Close() }()

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	clientSession, err := client.Connect(ctx, clientTransport, nil)
	require.NoError(t, err)
	defer func() { _ = clientSession.Close() }()

	res, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name: "minder_list_repositories",
		Arguments: map[string]any{
			"project_id": "proj-structured-log",
			"limit":      5,
		},
	})
	require.NoError(t, err)
	assert.False(t, res.IsError)

	// Parse JSON log lines and verify "tool invoked" emits "params" as a JSON object (not base64)
	var foundInvoked bool
	for _, line := range strings.Split(strings.TrimSpace(logBuf.String()), "\n") {
		if line == "" {
			continue
		}
		var entry map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &entry))
		if entry["msg"] == "tool invoked" {
			foundInvoked = true
			assert.Equal(t, "minder_list_repositories", entry["tool"])
			paramsObj, ok := entry["params"].(map[string]any)
			require.True(t, ok, "expected params to be structured JSON object, got %T (%v)", entry["params"], entry["params"])
			assert.Equal(t, "proj-structured-log", paramsObj["project_id"])
			assert.Equal(t, float64(5), paramsObj["limit"])
		}
	}
	assert.True(t, foundInvoked, "expected to find 'tool invoked' JSON log entry")
}
