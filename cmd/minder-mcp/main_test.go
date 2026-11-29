package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	minderv1 "github.com/mindersec/minder/pkg/api/protobuf/go/minder/v1"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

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

	// Verify MCP client connects on both /custom-mcp and /custom-mcp/ (negotiating 2026-07-28),
	// advertises exact capabilities, and legacy 2025-11-25 initialize mints Mcp-Session-Id
	for _, path := range []string{"/custom-mcp", "/custom-mcp/"} {
		client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
		session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
			Endpoint:             srv.URL + path,
			DisableStandaloneSSE: true,
		}, nil)
		require.NoError(t, err, "connect failed on path %s", path)
		assert.Empty(t, session.ID(), "2026-07-28 sessionless protocol should not mint Mcp-Session-Id")

		initRes := session.InitializeResult()
		require.NotNil(t, initRes)
		assert.Equal(t, "2026-07-28", initRes.ProtocolVersion)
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

		// Also verify legacy 2025-11-25 initialize mints mcp-session-<uuid> on this path
		legacyInit := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"legacy","version":"1.0"}}}`
		legacyReq, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+path, bytes.NewBufferString(legacyInit))
		require.NoError(t, err)
		legacyReq.Header.Set("Content-Type", "application/json")
		legacyReq.Header.Set("Accept", "application/json, text/event-stream")
		legacyResp, err := srv.Client().Do(legacyReq)
		require.NoError(t, err)
		_ = legacyResp.Body.Close()
		assert.Equal(t, http.StatusOK, legacyResp.StatusCode)
		assert.True(t, strings.HasPrefix(legacyResp.Header.Get("Mcp-Session-Id"), "mcp-session-"))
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

	// Initialize a stateful legacy 2025-11-25 session
	initBody := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"timeout-client","version":"1.0"}}}`
	initReq, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/mcp", bytes.NewBufferString(initBody))
	require.NoError(t, err)
	initReq.Header.Set("Content-Type", "application/json")
	initReq.Header.Set("Accept", "application/json, text/event-stream")

	initResp, err := srv.Client().Do(initReq)
	require.NoError(t, err)
	_ = initResp.Body.Close()
	require.Equal(t, http.StatusOK, initResp.StatusCode)
	sessionID := initResp.Header.Get("Mcp-Session-Id")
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

func TestHTTPHandlerModernProtocol20260728(t *testing.T) {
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

	// 1. server/discover (SEP-2575) must advertise 2026-07-28 and return application/json
	discoverBody := `{"jsonrpc":"2.0","id":1,"method":"server/discover","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`
	discReq, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/mcp", bytes.NewBufferString(discoverBody))
	require.NoError(t, err)
	discReq.Header.Set("Content-Type", "application/json")
	discReq.Header.Set("Accept", "application/json, text/event-stream")
	discReq.Header.Set("MCP-Protocol-Version", "2026-07-28")
	discReq.Header.Set("Mcp-Method", "server/discover")

	discResp, err := srv.Client().Do(discReq)
	require.NoError(t, err)
	discRaw, err := io.ReadAll(discResp.Body)
	_ = discResp.Body.Close()
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, discResp.StatusCode, "discover body: %s", string(discRaw))
	assert.True(t, strings.HasPrefix(discResp.Header.Get("Content-Type"), "application/json"))

	var discRPC struct {
		Result struct {
			SupportedVersions []string       `json:"supportedVersions"`
			Capabilities      map[string]any `json:"capabilities"`
		} `json:"result"`
		Error any `json:"error"`
	}
	require.NoError(t, json.Unmarshal(discRaw, &discRPC))
	assert.Nil(t, discRPC.Error)
	assert.Contains(t, discRPC.Result.SupportedVersions, "2026-07-28")
	assert.NotContains(t, discRPC.Result.Capabilities, "logging")

	// 2. Sessionless 2026-07-28 tools/list must return all 16 tools with application/json
	modernToolsBody := `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`
	toolsReq, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/mcp", bytes.NewBufferString(modernToolsBody))
	require.NoError(t, err)
	toolsReq.Header.Set("Content-Type", "application/json")
	toolsReq.Header.Set("Accept", "application/json, text/event-stream")
	toolsReq.Header.Set("MCP-Protocol-Version", "2026-07-28")
	toolsReq.Header.Set("Mcp-Method", "tools/list")

	toolsResp, err := srv.Client().Do(toolsReq)
	require.NoError(t, err)
	toolsRaw, err := io.ReadAll(toolsResp.Body)
	_ = toolsResp.Body.Close()
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, toolsResp.StatusCode, "modern tools/list body: %s", string(toolsRaw))
	assert.True(t, strings.HasPrefix(toolsResp.Header.Get("Content-Type"), "application/json"))
	assert.Empty(t, toolsResp.Header.Get("Mcp-Session-Id"))

	var toolsRPC struct {
		Result struct {
			Tools []map[string]any `json:"tools"`
		} `json:"result"`
		Error any `json:"error"`
	}
	require.NoError(t, json.Unmarshal(toolsRaw, &toolsRPC))
	assert.Nil(t, toolsRPC.Error)
	assert.Len(t, toolsRPC.Result.Tools, 16)
}

func TestHTTPHandlerMultiReplicaSessionContinuity(t *testing.T) {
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
			SessionTimeout: config.DefaultSessionTimeout,
		},
	}

	buildReplica := func() (*httptest.Server, func()) {
		s := newMCPServer(cfg, logger)
		tl := tools.New(cfg, logger)
		tl.Register(s)
		resources.New(logger).Register(s)
		srv := httptest.NewServer(newHTTPHandlerWithHeartbeat(cfg, logger, s, 40*time.Millisecond))
		return srv, func() {
			srv.Close()
			tl.Close()
		}
	}

	replicaA, closeA := buildReplica()
	defer closeA()
	replicaB, closeB := buildReplica()
	defer closeB()

	// Initialize 2025-11-25 session on Replica A
	initBody := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"lb-client","version":"1.0"}}}`
	initReq, err := http.NewRequestWithContext(ctx, http.MethodPost, replicaA.URL+"/mcp", bytes.NewBufferString(initBody))
	require.NoError(t, err)
	initReq.Header.Set("Content-Type", "application/json")
	initReq.Header.Set("Accept", "application/json, text/event-stream")

	initResp, err := replicaA.Client().Do(initReq)
	require.NoError(t, err)
	_ = initResp.Body.Close()
	require.Equal(t, http.StatusOK, initResp.StatusCode)
	sessionID := initResp.Header.Get("Mcp-Session-Id")
	require.True(t, strings.HasPrefix(sessionID, "mcp-session-"), "unexpected session ID format: %s", sessionID)

	// Send tools/list with Replica A's session ID to Replica B
	listBody := `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`
	listReq, err := http.NewRequestWithContext(ctx, http.MethodPost, replicaB.URL+"/mcp", bytes.NewBufferString(listBody))
	require.NoError(t, err)
	listReq.Header.Set("Content-Type", "application/json")
	listReq.Header.Set("Accept", "application/json, text/event-stream")
	listReq.Header.Set("Mcp-Session-Id", sessionID)

	listResp, err := replicaB.Client().Do(listReq)
	require.NoError(t, err)
	listRaw, err := io.ReadAll(listResp.Body)
	_ = listResp.Body.Close()
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, listResp.StatusCode, "replicaB body: %s", string(listRaw))
	assert.True(t, strings.HasPrefix(listResp.Header.Get("Content-Type"), "application/json"))

	var listRPC struct {
		Result struct {
			Tools []map[string]any `json:"tools"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal(listRaw, &listRPC))
	assert.Len(t, listRPC.Result.Tools, 16)

	// Invalid format session ID must still be rejected with 404
	badReq, err := http.NewRequestWithContext(ctx, http.MethodPost, replicaB.URL+"/mcp", bytes.NewBufferString(listBody))
	require.NoError(t, err)
	badReq.Header.Set("Content-Type", "application/json")
	badReq.Header.Set("Accept", "application/json, text/event-stream")
	badReq.Header.Set("Mcp-Session-Id", "not-a-valid-session-id")
	badResp, err := replicaB.Client().Do(badReq)
	require.NoError(t, err)
	_ = badResp.Body.Close()
	assert.Equal(t, http.StatusNotFound, badResp.StatusCode)

	// DELETE on Replica B terminates that session on Replica B and subsequent POST returns 404
	delReq, err := http.NewRequestWithContext(ctx, http.MethodDelete, replicaB.URL+"/mcp", nil)
	require.NoError(t, err)
	delReq.Header.Set("Mcp-Session-Id", sessionID)
	delResp, err := replicaB.Client().Do(delReq)
	require.NoError(t, err)
	_ = delResp.Body.Close()
	assert.Equal(t, http.StatusNoContent, delResp.StatusCode)

	afterDelReq, err := http.NewRequestWithContext(ctx, http.MethodPost, replicaB.URL+"/mcp", bytes.NewBufferString(listBody))
	require.NoError(t, err)
	afterDelReq.Header.Set("Content-Type", "application/json")
	afterDelReq.Header.Set("Accept", "application/json, text/event-stream")
	afterDelReq.Header.Set("Mcp-Session-Id", sessionID)
	afterDelResp, err := replicaB.Client().Do(afterDelReq)
	require.NoError(t, err)
	_ = afterDelResp.Body.Close()
	assert.Equal(t, http.StatusNotFound, afterDelResp.StatusCode)
}

type blockingHealthServer struct {
	minderv1.UnimplementedHealthServiceServer
	entered   chan struct{}
	cancelled chan struct{}
}

func (b *blockingHealthServer) CheckHealth(ctx context.Context, _ *minderv1.CheckHealthRequest) (*minderv1.CheckHealthResponse, error) {
	select {
	case b.entered <- struct{}{}:
	default:
	}
	<-ctx.Done()
	select {
	case b.cancelled <- struct{}{}:
	default:
	}
	return nil, ctx.Err()
}

func TestHTTPHandlerClientDisconnectCancelsGRPC(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = lis.Close() }()

	healthSrv := &blockingHealthServer{
		entered:   make(chan struct{}, 1),
		cancelled: make(chan struct{}, 1),
	}
	grpcSrv := grpc.NewServer()
	minderv1.RegisterHealthServiceServer(grpcSrv, healthSrv)
	go func() { _ = grpcSrv.Serve(lis) }()
	defer grpcSrv.Stop()

	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub": "disconnect-test",
		"exp": time.Now().Add(time.Hour).Unix(),
	})
	signedTok, err := tok.SignedString([]byte("secret"))
	require.NoError(t, err)

	cfg := &config.Config{
		Minder: config.MinderConfig{
			AuthToken: signedTok,
			Host:      "127.0.0.1",
			Port:      lis.Addr().(*net.TCPAddr).Port,
			Insecure:  true,
		},
		MCP: config.MCPConfig{
			Port:           8080,
			EndpointPath:   "/mcp",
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

	// Initialize legacy 2025-11-25 session
	initBody := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"cancel-client","version":"1.0"}}}`
	initReq, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/mcp", bytes.NewBufferString(initBody))
	require.NoError(t, err)
	initReq.Header.Set("Content-Type", "application/json")
	initReq.Header.Set("Accept", "application/json, text/event-stream")
	initResp, err := srv.Client().Do(initReq)
	require.NoError(t, err)
	_ = initResp.Body.Close()
	sessionID := initResp.Header.Get("Mcp-Session-Id")
	require.NotEmpty(t, sessionID)

	// Start in-flight tools/call and abort HTTP connection as soon as CheckHealth is entered
	callCtx, cancelCall := context.WithCancel(ctx)
	callBody := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"minder_list_projects","arguments":{}}}`
	callReq, err := http.NewRequestWithContext(callCtx, http.MethodPost, srv.URL+"/mcp", bytes.NewBufferString(callBody))
	require.NoError(t, err)
	callReq.Header.Set("Content-Type", "application/json")
	callReq.Header.Set("Accept", "application/json, text/event-stream")
	callReq.Header.Set("Mcp-Session-Id", sessionID)

	go func() {
		resp, doErr := srv.Client().Do(callReq)
		if doErr == nil && resp != nil {
			_ = resp.Body.Close()
		}
	}()

	select {
	case <-healthSrv.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Minder gRPC CheckHealth to be entered")
	}

	disconnectStart := time.Now()
	cancelCall()

	select {
	case <-healthSrv.cancelled:
		assert.Less(t, time.Since(disconnectStart), 500*time.Millisecond, "gRPC context should cancel promptly on HTTP disconnect")
	case <-time.After(2 * time.Second):
		t.Fatal("Minder gRPC context was not cancelled after client HTTP disconnect")
	}
}

func TestHTTPHandlerGETStreamHeartbeat(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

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
			SessionTimeout: config.DefaultSessionTimeout,
		},
	}

	mcpServer := newMCPServer(cfg, logger)
	tl := tools.New(cfg, logger)
	defer tl.Close()
	tl.Register(mcpServer)
	resources.New(logger).Register(mcpServer)

	srv := httptest.NewServer(newHTTPHandlerWithHeartbeat(cfg, logger, mcpServer, 40*time.Millisecond))
	defer srv.Close()

	// Initialize session
	initBody := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"sse-client","version":"1.0"}}}`
	initReq, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/mcp", bytes.NewBufferString(initBody))
	require.NoError(t, err)
	initReq.Header.Set("Content-Type", "application/json")
	initReq.Header.Set("Accept", "application/json, text/event-stream")
	initResp, err := srv.Client().Do(initReq)
	require.NoError(t, err)
	_ = initResp.Body.Close()
	sessionID := initResp.Header.Get("Mcp-Session-Id")
	require.NotEmpty(t, sessionID)

	// Open standalone GET SSE stream and verify : ok priming comment + periodic ping events arrive
	getCtx, cancelGET := context.WithCancel(ctx)
	defer cancelGET()
	getReq, err := http.NewRequestWithContext(getCtx, http.MethodGet, srv.URL+"/mcp", nil)
	require.NoError(t, err)
	getReq.Header.Set("Accept", "text/event-stream")
	getReq.Header.Set("Mcp-Session-Id", sessionID)

	getResp, err := srv.Client().Do(getReq)
	require.NoError(t, err)
	defer func() { _ = getResp.Body.Close() }()
	require.Equal(t, http.StatusOK, getResp.StatusCode)
	assert.True(t, strings.HasPrefix(getResp.Header.Get("Content-Type"), "text/event-stream"))

	scanner := bufio.NewScanner(getResp.Body)
	var sawOKComment bool
	var pingCount int
	for scanner.Scan() {
		line := scanner.Text()
		if line == ": ok" {
			sawOKComment = true
		}
		if strings.Contains(line, `"method":"ping"`) {
			pingCount++
			if pingCount >= 2 {
				cancelGET()
				break
			}
		}
	}
	assert.True(t, sawOKComment, "expected initial ': ok' SSE comment")
	assert.GreaterOrEqual(t, pingCount, 2, "expected periodic ping heartbeats on open GET SSE stream")
}
