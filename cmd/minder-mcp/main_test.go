package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/stacklok/minder-mcp/internal/config"
	"github.com/stacklok/minder-mcp/internal/resources"
	"github.com/stacklok/minder-mcp/internal/tools"
)

func TestHTTPHandlerRoutingAndCORS(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := &config.Config{
		Minder: config.MinderConfig{
			AuthToken: "test-token",
			Host:      "localhost",
			Port:      443,
		},
		MCP: config.MCPConfig{
			Port:           8080,
			EndpointPath:   "/custom-mcp",
			SessionTimeout: config.DefaultSessionTimeout,
		},
	}

	mcpServer := newMCPServer(cfg, logger)
	tl := tools.New(cfg, logger)
	defer tl.Close()
	tl.Register(mcpServer)
	resources.New(logger).Register(mcpServer)

	srv := httptest.NewServer(newHTTPHandler(cfg, logger, mcpServer))
	defer srv.Close()

	// Verify CORS preflight exposes Mcp-Session-Id
	preflightReq, err := http.NewRequestWithContext(ctx, http.MethodOptions, srv.URL+"/custom-mcp", nil)
	require.NoError(t, err)
	preflightReq.Header.Set("Origin", "http://localhost:8080")
	preflightReq.Header.Set("Access-Control-Request-Method", "POST")
	preflightReq.Header.Set("Access-Control-Request-Headers", "Authorization, Content-Type, Mcp-Session-Id")

	preflightResp, err := srv.Client().Do(preflightReq)
	require.NoError(t, err)
	_ = preflightResp.Body.Close()

	// Verify non-MCP paths return 404
	notFoundResp, err := srv.Client().Get(srv.URL + "/other")
	require.NoError(t, err)
	_ = notFoundResp.Body.Close()
	assert.Equal(t, http.StatusNotFound, notFoundResp.StatusCode)

	subPathResp, err := srv.Client().Get(srv.URL + "/custom-mcp/extra")
	require.NoError(t, err)
	_ = subPathResp.Body.Close()
	assert.Equal(t, http.StatusNotFound, subPathResp.StatusCode)

	// Verify MCP client connects on both /custom-mcp and /custom-mcp/, advertises exact capabilities, and CORS exposes Mcp-Session-Id
	for _, path := range []string{"/custom-mcp", "/custom-mcp/"} {
		client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
		session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
			Endpoint:             srv.URL + path,
			DisableStandaloneSSE: true,
		}, nil)
		require.NoError(t, err, "connect failed on path %s", path)
		assert.NotEmpty(t, session.ID())

		initRes := session.InitializeResult()
		require.NotNil(t, initRes)
		require.NotNil(t, initRes.Capabilities)
		//nolint:staticcheck // SA1019 - verifying go-sdk's default deprecated logging capability is suppressed
		assert.Nil(t, initRes.Capabilities.Logging, "logging capability should not be advertised")
		assert.Nil(t, initRes.Capabilities.Prompts, "prompts capability should not be advertised")
		assert.NotNil(t, initRes.Capabilities.Tools, "tools capability should be advertised")
		assert.NotNil(t, initRes.Capabilities.Resources, "resources capability should be advertised")

		dashRes, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name:      "minder_show_dashboard",
			Arguments: map[string]any{},
		})
		require.NoError(t, err)
		assert.False(t, dashRes.IsError)

		readRes, err := session.ReadResource(ctx, &mcp.ReadResourceParams{
			URI: resources.DashboardURI,
		})
		require.NoError(t, err)
		require.Len(t, readRes.Contents, 1)
		assert.Equal(t, resources.DashboardMIMEType, readRes.Contents[0].MIMEType)

		_ = session.Close()
	}

	// Verify actual cross-origin request receives Access-Control-Expose-Headers: Mcp-Session-Id
	corsCheckReq, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/other", nil)
	require.NoError(t, err)
	corsCheckReq.Header.Set("Origin", "http://localhost:8080")
	corsCheckResp, err := srv.Client().Do(corsCheckReq)
	require.NoError(t, err)
	_ = corsCheckResp.Body.Close()
	assert.Contains(t, corsCheckResp.Header.Get("Access-Control-Expose-Headers"), "Mcp-Session-Id")
}

func TestHTTPHandlerSessionTimeout(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := &config.Config{
		Minder: config.MinderConfig{
			AuthToken: "test-token",
			Host:      "localhost",
			Port:      443,
		},
		MCP: config.MCPConfig{
			Port:           8080,
			EndpointPath:   "/mcp",
			SessionTimeout: 60 * time.Millisecond,
		},
	}

	mcpServer := newMCPServer(cfg, logger)
	tl := tools.New(cfg, logger)
	defer tl.Close()
	tl.Register(mcpServer)
	resources.New(logger).Register(mcpServer)

	srv := httptest.NewServer(newHTTPHandler(cfg, logger, mcpServer))
	defer srv.Close()

	client := mcp.NewClient(&mcp.Implementation{Name: "timeout-client", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:             srv.URL + "/mcp",
		DisableStandaloneSSE: true,
	}, nil)
	require.NoError(t, err)
	sessionID := session.ID()
	require.NotEmpty(t, sessionID)

	// Wait past the idle session timeout without sending any requests
	time.Sleep(150 * time.Millisecond)

	// Subsequent request using the expired session ID must return 404 Not Found
	body := bytes.NewBufferString(`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/mcp", body)
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Mcp-Session-Id", sessionID)

	resp, err := srv.Client().Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
}

func TestHTTPHandlerLocalhostProtectionToggle(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	initPayload := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"test","version":"1.0"}}}`

	t.Run("rejects non-loopback Host header by default", func(t *testing.T) {
		t.Parallel()
		cfg := &config.Config{
			Minder: config.MinderConfig{Host: "localhost", Port: 443},
			MCP: config.MCPConfig{
				EndpointPath:               "/mcp",
				DisableLocalhostProtection: false,
			},
		}
		mcpServer := newMCPServer(cfg, logger)
		srv := httptest.NewServer(newHTTPHandler(cfg, logger, mcpServer))
		defer srv.Close()

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/mcp", bytes.NewBufferString(initPayload))
		require.NoError(t, err)
		req.Host = "host.docker.internal:8080"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")

		resp, err := srv.Client().Do(req)
		require.NoError(t, err)
		_ = resp.Body.Close()
		assert.Equal(t, http.StatusForbidden, resp.StatusCode)
	})

	t.Run("allows non-loopback Host header when protection disabled", func(t *testing.T) {
		t.Parallel()
		cfg := &config.Config{
			Minder: config.MinderConfig{Host: "localhost", Port: 443},
			MCP: config.MCPConfig{
				EndpointPath:               "/mcp",
				DisableLocalhostProtection: true,
			},
		}
		mcpServer := newMCPServer(cfg, logger)
		srv := httptest.NewServer(newHTTPHandler(cfg, logger, mcpServer))
		defer srv.Close()

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/mcp", bytes.NewBufferString(initPayload))
		require.NoError(t, err)
		req.Host = "host.docker.internal:8080"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")

		resp, err := srv.Client().Do(req)
		require.NoError(t, err)
		_ = resp.Body.Close()
		assert.Equal(t, http.StatusOK, resp.StatusCode)
	})
}

func TestNormalizeEndpointPath(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "/mcp", normalizeEndpointPath("/mcp"))
	assert.Equal(t, "/mcp", normalizeEndpointPath("mcp"))
	assert.Equal(t, "/mcp", normalizeEndpointPath("/mcp/"))
	assert.Equal(t, "/", normalizeEndpointPath("/"))
	assert.Equal(t, "/", normalizeEndpointPath(""))
}
