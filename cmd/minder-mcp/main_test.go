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
			Port:         8080,
			EndpointPath: "/custom-mcp",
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

func TestHTTPHandlerZeroRetainedStateOnClientChurn(t *testing.T) {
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
			Port:         8080,
			EndpointPath: "/mcp",
		},
	}

	mcpServer := newMCPServer(cfg, logger)
	tl := tools.New(cfg, logger)
	defer tl.Close()
	tl.Register(mcpServer)
	resources.New(logger).Register(mcpServer)

	transportHandler := newMCPTransportHandler(cfg, logger, mcpServer, 40*time.Millisecond)
	mux := http.NewServeMux()
	mux.Handle("/mcp", transportHandler)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	initBody := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"churn-client","version":"1.0"}}}`
	listBody := `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`

	// Simulate 30 clients initializing, calling tools/list, and disconnecting without DELETE
	for range 30 {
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

		listReq, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/mcp", bytes.NewBufferString(listBody))
		require.NoError(t, err)
		listReq.Header.Set("Content-Type", "application/json")
		listReq.Header.Set("Accept", "application/json, text/event-stream")
		listReq.Header.Set("Mcp-Session-Id", sessionID)
		listResp, err := srv.Client().Do(listReq)
		require.NoError(t, err)
		_ = listResp.Body.Close()
		require.Equal(t, http.StatusOK, listResp.StatusCode)
	}

	// Simulate 10 standalone GET SSE streams opening and disconnecting without DELETE
	for range 10 {
		sid := generateSessionID()
		getCtx, cancelGET := context.WithCancel(ctx)
		getReq, err := http.NewRequestWithContext(getCtx, http.MethodGet, srv.URL+"/mcp", nil)
		require.NoError(t, err)
		getReq.Header.Set("Accept", "text/event-stream")
		getReq.Header.Set("Mcp-Session-Id", sid)
		getResp, err := srv.Client().Do(getReq)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, getResp.StatusCode)
		cancelGET()
		_ = getResp.Body.Close()
	}

	// Wait briefly for server goroutines to unwind after client disconnects
	require.Eventually(t, func() bool {
		return transportHandler.openStreamSessionCount() == 0
	}, time.Second, 10*time.Millisecond, "open GET stream map should be completely empty after disconnects")

	activeServerSessions := 0
	for range mcpServer.Sessions() {
		activeServerSessions++
	}
	assert.Equal(t, 0, activeServerSessions, "mcp.Server should retain zero idle sessions after requests complete")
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
			Port:         8080,
			EndpointPath: "/mcp",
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

	// 3. Modern 2026-07-28 GET and DELETE must return 405 Method Not Allowed with Allow: POST
	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		mReq, reqErr := http.NewRequestWithContext(ctx, method, srv.URL+"/mcp", nil)
		require.NoError(t, reqErr)
		mReq.Header.Set("MCP-Protocol-Version", "2026-07-28")
		mResp, doErr := srv.Client().Do(mReq)
		require.NoError(t, doErr)
		_ = mResp.Body.Close()
		assert.Equal(t, http.StatusMethodNotAllowed, mResp.StatusCode, "method %s with 2026-07-28", method)
		assert.Equal(t, "POST", mResp.Header.Get("Allow"), "Allow header for method %s with 2026-07-28", method)
	}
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
			Port:         8080,
			EndpointPath: "/mcp",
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

	callToolsList := func(srv *httptest.Server, sid string) int {
		listBody := `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/mcp", bytes.NewBufferString(listBody))
		require.NoError(t, reqErr)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Mcp-Session-Id", sid)

		resp, doErr := srv.Client().Do(req)
		require.NoError(t, doErr)
		raw, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		require.NoError(t, readErr)
		if resp.StatusCode == http.StatusOK {
			assert.True(t, strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json"))
			var listRPC struct {
				Result struct {
					Tools []map[string]any `json:"tools"`
				} `json:"result"`
			}
			require.NoError(t, json.Unmarshal(raw, &listRPC))
			assert.Len(t, listRPC.Result.Tools, 16)
		}
		return resp.StatusCode
	}

	// Send four consecutive requests to Replica B, then switch back to Replica A
	for range 4 {
		assert.Equal(t, http.StatusOK, callToolsList(replicaB, sessionID))
	}
	assert.Equal(t, http.StatusOK, callToolsList(replicaA, sessionID), "switching back to Replica A must succeed")

	// Invalid format session ID must be rejected consistently with 404 on both replicas
	assert.Equal(t, http.StatusNotFound, callToolsList(replicaA, "not-a-valid-session-id"))
	assert.Equal(t, http.StatusNotFound, callToolsList(replicaB, "not-a-valid-session-id"))

	// Open a GET SSE stream on Replica A and verify DELETE closes it cleanly while
	// keeping Replica A and Replica B consistent on stateless session ID handling
	getReq, err := http.NewRequestWithContext(ctx, http.MethodGet, replicaA.URL+"/mcp", nil)
	require.NoError(t, err)
	getReq.Header.Set("Accept", "text/event-stream")
	getReq.Header.Set("Mcp-Session-Id", sessionID)
	getResp, err := replicaA.Client().Do(getReq)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, getResp.StatusCode)

	streamClosed := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, getResp.Body)
		_ = getResp.Body.Close()
		close(streamClosed)
	}()

	delReq, err := http.NewRequestWithContext(ctx, http.MethodDelete, replicaA.URL+"/mcp", nil)
	require.NoError(t, err)
	delReq.Header.Set("Mcp-Session-Id", sessionID)
	delResp, err := replicaA.Client().Do(delReq)
	require.NoError(t, err)
	_ = delResp.Body.Close()
	assert.Equal(t, http.StatusNoContent, delResp.StatusCode)

	select {
	case <-streamClosed:
	case <-time.After(time.Second):
		t.Fatal("expected DELETE to close active GET SSE stream")
	}

	assert.Equal(t, callToolsList(replicaA, sessionID), callToolsList(replicaB, sessionID),
		"Replica A and Replica B must behave identically after DELETE")
}

type blockingHealthServer struct {
	minderv1.UnimplementedHealthServiceServer
	entered   chan struct{}
	release   chan struct{}
	cancelled chan struct{}
}

func (b *blockingHealthServer) CheckHealth(ctx context.Context, _ *minderv1.CheckHealthRequest) (*minderv1.CheckHealthResponse, error) {
	select {
	case b.entered <- struct{}{}:
	default:
	}
	select {
	case <-b.release:
		return &minderv1.CheckHealthResponse{Status: "OK"}, nil
	case <-ctx.Done():
		select {
		case b.cancelled <- struct{}{}:
		default:
		}
		return nil, ctx.Err()
	}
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
		release:   make(chan struct{}),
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
			Port:         8080,
			EndpointPath: "/mcp",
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
			Port:         8080,
			EndpointPath: "/mcp",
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

func TestHTTPHandlerConcurrentCallDuringSlowMinderRPC(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = lis.Close() }()

	healthSrv := &blockingHealthServer{
		entered:   make(chan struct{}, 1),
		release:   make(chan struct{}),
		cancelled: make(chan struct{}, 1),
	}
	grpcSrv := grpc.NewServer()
	minderv1.RegisterHealthServiceServer(grpcSrv, healthSrv)
	go func() { _ = grpcSrv.Serve(lis) }()
	defer grpcSrv.Stop()

	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub": "concurrent-test",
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
			Port:         8080,
			EndpointPath: "/mcp",
		},
	}

	mcpServer := newMCPServer(cfg, logger)
	tl := tools.New(cfg, logger)
	defer tl.Close()
	tl.Register(mcpServer)
	resources.New(logger).Register(mcpServer)

	srv := httptest.NewServer(newHTTPHandler(cfg, logger, mcpServer))
	defer srv.Close()

	// Initialize session
	initBody := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"concurrent-client","version":"1.0"}}}`
	initReq, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/mcp", bytes.NewBufferString(initBody))
	require.NoError(t, err)
	initReq.Header.Set("Content-Type", "application/json")
	initReq.Header.Set("Accept", "application/json, text/event-stream")
	initResp, err := srv.Client().Do(initReq)
	require.NoError(t, err)
	_ = initResp.Body.Close()
	sessionID := initResp.Header.Get("Mcp-Session-Id")
	require.NotEmpty(t, sessionID)

	// Start slow tools/call that blocks in Minder CheckHealth
	callDone := make(chan struct{})
	go func() {
		defer close(callDone)
		callBody := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"minder_list_projects","arguments":{}}}`
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/mcp", bytes.NewBufferString(callBody))
		if reqErr != nil {
			return
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Mcp-Session-Id", sessionID)
		resp, doErr := srv.Client().Do(req)
		if doErr == nil && resp != nil {
			_ = resp.Body.Close()
		}
	}()

	select {
	case <-healthSrv.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for CheckHealth to start")
	}

	// While the Minder RPC is still running, a concurrent tools/list on the same session must succeed
	listBody := `{"jsonrpc":"2.0","id":3,"method":"tools/list","params":{}}`
	listReq, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/mcp", bytes.NewBufferString(listBody))
	require.NoError(t, err)
	listReq.Header.Set("Content-Type", "application/json")
	listReq.Header.Set("Accept", "application/json, text/event-stream")
	listReq.Header.Set("Mcp-Session-Id", sessionID)

	listResp, err := srv.Client().Do(listReq)
	require.NoError(t, err)
	listRaw, err := io.ReadAll(listResp.Body)
	_ = listResp.Body.Close()
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, listResp.StatusCode, "concurrent tools/list body: %s", string(listRaw))

	close(healthSrv.release)
	<-callDone
}

func TestHTTPHandlerNotificationsCancelledCancelsGRPC(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		callIDRaw string
	}{
		{name: "numeric requestId", callIDRaw: `7`},
		{name: "string requestId", callIDRaw: `"req-str-7"`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctx := context.Background()
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))

			lis, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			defer func() { _ = lis.Close() }()

			healthSrv := &blockingHealthServer{
				entered:   make(chan struct{}, 1),
				release:   make(chan struct{}),
				cancelled: make(chan struct{}, 1),
			}
			grpcSrv := grpc.NewServer()
			minderv1.RegisterHealthServiceServer(grpcSrv, healthSrv)
			go func() { _ = grpcSrv.Serve(lis) }()
			defer grpcSrv.Stop()

			tok := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
				"sub": "notify-cancel-test",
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
					Port:         8080,
					EndpointPath: "/mcp",
				},
			}

			mcpServer := newMCPServer(cfg, logger)
			tl := tools.New(cfg, logger)
			defer tl.Close()
			tl.Register(mcpServer)
			resources.New(logger).Register(mcpServer)

			transportHandler := newMCPTransportHandler(cfg, logger, mcpServer, defaultHeartbeatInterval)
			mux := http.NewServeMux()
			mux.Handle("/mcp", transportHandler)
			srv := httptest.NewServer(mux)
			defer srv.Close()

			// Initialize legacy 2025-11-25 session
			initBody := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"notify-cancel-client","version":"1.0"}}}`
			initReq, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/mcp", bytes.NewBufferString(initBody))
			require.NoError(t, err)
			initReq.Header.Set("Content-Type", "application/json")
			initReq.Header.Set("Accept", "application/json, text/event-stream")
			initResp, err := srv.Client().Do(initReq)
			require.NoError(t, err)
			_ = initResp.Body.Close()
			sessionID := initResp.Header.Get("Mcp-Session-Id")
			require.NotEmpty(t, sessionID)

			// Start blocked tools/call and keep its HTTP connection open
			callDone := make(chan int, 1)
			go func() {
				callBody := `{"jsonrpc":"2.0","id":` + tc.callIDRaw + `,"method":"tools/call","params":{"name":"minder_list_projects","arguments":{}}}`
				req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/mcp", bytes.NewBufferString(callBody))
				if reqErr != nil {
					callDone <- 0
					return
				}
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Accept", "application/json, text/event-stream")
				req.Header.Set("Mcp-Session-Id", sessionID)
				resp, doErr := srv.Client().Do(req)
				if doErr != nil || resp == nil {
					callDone <- 0
					return
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				callDone <- resp.StatusCode
			}()

			select {
			case <-healthSrv.entered:
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for Minder CheckHealth to start")
			}

			// Unrelated session's notifications/cancelled must NOT cancel this session's call
			otherCancelBody := `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":` + tc.callIDRaw + `}}`
			otherReq, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/mcp", bytes.NewBufferString(otherCancelBody))
			require.NoError(t, err)
			otherReq.Header.Set("Content-Type", "application/json")
			otherReq.Header.Set("Accept", "application/json, text/event-stream")
			otherReq.Header.Set("Mcp-Session-Id", generateSessionID())
			otherResp, err := srv.Client().Do(otherReq)
			require.NoError(t, err)
			_ = otherResp.Body.Close()
			assert.Equal(t, http.StatusAccepted, otherResp.StatusCode)
			select {
			case <-healthSrv.cancelled:
				t.Fatal("notifications/cancelled from another session should not cancel this session's RPC")
			case <-time.After(25 * time.Millisecond):
			}

			// Same-session notifications/cancelled must cancel the blocked Minder RPC immediately
			cancelStart := time.Now()
			cancelReq, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/mcp", bytes.NewBufferString(otherCancelBody))
			require.NoError(t, err)
			cancelReq.Header.Set("Content-Type", "application/json")
			cancelReq.Header.Set("Accept", "application/json, text/event-stream")
			cancelReq.Header.Set("Mcp-Session-Id", sessionID)
			cancelResp, err := srv.Client().Do(cancelReq)
			require.NoError(t, err)
			_ = cancelResp.Body.Close()
			assert.Equal(t, http.StatusAccepted, cancelResp.StatusCode)

			select {
			case <-healthSrv.cancelled:
				assert.Less(t, time.Since(cancelStart), 200*time.Millisecond)
			case <-time.After(2 * time.Second):
				t.Fatal("Minder gRPC context was not cancelled after notifications/cancelled")
			}

			select {
			case statusCode := <-callDone:
				assert.Equal(t, http.StatusOK, statusCode)
			case <-time.After(2 * time.Second):
				t.Fatal("in-flight HTTP POST did not finish after cancellation")
			}

			assert.Equal(t, 0, transportHandler.activeCallCount(), "active call registry must be empty after call finishes")
		})
	}
}

func TestHTTPHandlerResourceSubscribeUnsubscribe(t *testing.T) {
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
			Port:         8080,
			EndpointPath: "/mcp",
		},
	}

	mcpServer := newMCPServer(cfg, logger)
	tl := tools.New(cfg, logger)
	defer tl.Close()
	tl.Register(mcpServer)
	resources.New(logger).Register(mcpServer)

	srv := httptest.NewServer(newHTTPHandler(cfg, logger, mcpServer))
	defer srv.Close()

	// Initialize legacy 2025-11-25 session and verify resources.subscribe capability is advertised
	initBody := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"sub-client","version":"1.0"}}}`
	initReq, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/mcp", bytes.NewBufferString(initBody))
	require.NoError(t, err)
	initReq.Header.Set("Content-Type", "application/json")
	initReq.Header.Set("Accept", "application/json, text/event-stream")
	initResp, err := srv.Client().Do(initReq)
	require.NoError(t, err)
	initRaw, err := io.ReadAll(initResp.Body)
	_ = initResp.Body.Close()
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, initResp.StatusCode)
	sessionID := initResp.Header.Get("Mcp-Session-Id")
	require.NotEmpty(t, sessionID)
	assert.Contains(t, string(initRaw), `"subscribe":true`)

	for _, method := range []string{"resources/subscribe", "resources/unsubscribe"} {
		body := `{"jsonrpc":"2.0","id":2,"method":"` + method + `","params":{"uri":"` + resources.DashboardURI + `"}}`
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/mcp", bytes.NewBufferString(body))
		require.NoError(t, reqErr)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Mcp-Session-Id", sessionID)

		resp, doErr := srv.Client().Do(req)
		require.NoError(t, doErr)
		raw, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		require.NoError(t, readErr)
		assert.Equal(t, http.StatusOK, resp.StatusCode, "%s status; body=%s", method, string(raw))

		var rpcResp struct {
			Error any `json:"error"`
		}
		require.NoError(t, json.Unmarshal(raw, &rpcResp))
		assert.Nil(t, rpcResp.Error, "%s returned JSON-RPC error: %s", method, string(raw))
	}
}

func TestHTTPHandlerLegacyMissingSessionIDBehavior(t *testing.T) {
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
			Port:         8080,
			EndpointPath: "/mcp",
		},
	}

	mcpServer := newMCPServer(cfg, logger)
	tl := tools.New(cfg, logger)
	defer tl.Close()
	tl.Register(mcpServer)
	resources.New(logger).Register(mcpServer)

	transportHandler := newMCPTransportHandler(cfg, logger, mcpServer, 40*time.Millisecond)
	mux := http.NewServeMux()
	mux.Handle("/mcp", transportHandler)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	// 1. Legacy non-initialize POST missing Mcp-Session-Id must return 404 Not Found
	listBody := `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`
	postReq, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/mcp", bytes.NewBufferString(listBody))
	require.NoError(t, err)
	postReq.Header.Set("Content-Type", "application/json")
	postReq.Header.Set("Accept", "application/json, text/event-stream")
	postResp, err := srv.Client().Do(postReq)
	require.NoError(t, err)
	_ = postResp.Body.Close()
	assert.Equal(t, http.StatusNotFound, postResp.StatusCode)

	// 2. Legacy standalone GET missing Mcp-Session-Id must open an SSE stream (200 OK)
	getCtx, cancelGET := context.WithCancel(ctx)
	defer cancelGET()
	getReq, err := http.NewRequestWithContext(getCtx, http.MethodGet, srv.URL+"/mcp", nil)
	require.NoError(t, err)
	getReq.Header.Set("Accept", "text/event-stream")
	getResp, err := srv.Client().Do(getReq)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, getResp.StatusCode)

	scanner := bufio.NewScanner(getResp.Body)
	var sawOK bool
	for scanner.Scan() {
		if scanner.Text() == ": ok" {
			sawOK = true
			cancelGET()
			break
		}
	}
	_ = getResp.Body.Close()
	assert.True(t, sawOK)

	require.Eventually(t, func() bool {
		return transportHandler.openStreamSessionCount() == 0
	}, time.Second, 10*time.Millisecond)

	// 3. Legacy GET with malformed Mcp-Session-Id must return 404 Not Found
	badGetReq, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/mcp", nil)
	require.NoError(t, err)
	badGetReq.Header.Set("Accept", "text/event-stream")
	badGetReq.Header.Set("Mcp-Session-Id", "malformed-id")
	badGetResp, err := srv.Client().Do(badGetReq)
	require.NoError(t, err)
	_ = badGetResp.Body.Close()
	assert.Equal(t, http.StatusNotFound, badGetResp.StatusCode)
}

func TestHTTPHandlerRootEndpointExactMatch(t *testing.T) {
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
			Port:         8080,
			EndpointPath: "/",
		},
	}

	mcpServer := newMCPServer(cfg, logger)
	tl := tools.New(cfg, logger)
	defer tl.Close()
	tl.Register(mcpServer)
	resources.New(logger).Register(mcpServer)

	srv := httptest.NewServer(newHTTPHandler(cfg, logger, mcpServer))
	defer srv.Close()

	initBody := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"root-client","version":"1.0"}}}`

	// Exact root "/" must succeed
	rootReq, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/", bytes.NewBufferString(initBody))
	require.NoError(t, err)
	rootReq.Header.Set("Content-Type", "application/json")
	rootReq.Header.Set("Accept", "application/json, text/event-stream")
	rootResp, err := srv.Client().Do(rootReq)
	require.NoError(t, err)
	_ = rootResp.Body.Close()
	assert.Equal(t, http.StatusOK, rootResp.StatusCode)

	// Child paths like "/unregistered" must return 404 Not Found even when MCP_ENDPOINT_PATH=/
	unregReq, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/unregistered", bytes.NewBufferString(initBody))
	require.NoError(t, err)
	unregReq.Header.Set("Content-Type", "application/json")
	unregReq.Header.Set("Accept", "application/json, text/event-stream")
	unregResp, err := srv.Client().Do(unregReq)
	require.NoError(t, err)
	_ = unregResp.Body.Close()
	assert.Equal(t, http.StatusNotFound, unregResp.StatusCode)
}
