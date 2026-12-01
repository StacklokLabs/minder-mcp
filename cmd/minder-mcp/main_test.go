package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	minderv1 "github.com/mindersec/minder/pkg/api/protobuf/go/minder/v1"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/stacklok/minder-mcp/internal/config"
	"github.com/stacklok/minder-mcp/internal/middleware"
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

			// Invalid notifications/cancelled POST (missing required Accept header -> 400)
			// must be rejected by SDK validation BEFORE cancelling the active call
			badAcceptReq, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/mcp", bytes.NewBufferString(otherCancelBody))
			require.NoError(t, err)
			badAcceptReq.Header.Set("Content-Type", "application/json")
			badAcceptReq.Header.Set("Mcp-Session-Id", sessionID)
			badAcceptResp, err := srv.Client().Do(badAcceptReq)
			require.NoError(t, err)
			_ = badAcceptResp.Body.Close()
			assert.Equal(t, http.StatusBadRequest, badAcceptResp.StatusCode)
			select {
			case <-healthSrv.cancelled:
				t.Fatal("rejected 400 notifications/cancelled must not cancel active RPC")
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

	// Unknown resource URIs must be rejected with -32602 (ResourceNotFoundError)
	// before allocating subscription entries
	for _, method := range []string{"resources/subscribe", "resources/unsubscribe"} {
		badBody := `{"jsonrpc":"2.0","id":3,"method":"` + method + `","params":{"uri":"ui://minder/does-not-exist"}}`
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/mcp", bytes.NewBufferString(badBody))
		require.NoError(t, reqErr)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Mcp-Session-Id", sessionID)

		resp, doErr := srv.Client().Do(req)
		require.NoError(t, doErr)
		raw, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		require.NoError(t, readErr)
		assert.Equal(t, http.StatusOK, resp.StatusCode)

		var errRPC struct {
			Error *struct {
				Code int `json:"code"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal(raw, &errRPC))
		require.NotNil(t, errRPC.Error, "%s should reject unknown URI: %s", method, string(raw))
		assert.Equal(t, -32602, errRPC.Error.Code)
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

func TestHTTPHandlerModernProtocolCancellationIsolation(t *testing.T) {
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
		"sub": "modern-isolation",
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

	// Start modern 2026-07-28 sessionless tools/call with id=1
	callCtx, cancelModernStream := context.WithCancel(ctx)
	defer cancelModernStream()
	modernCall := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}},"name":"minder_list_projects","arguments":{}}}`
	callReq, err := http.NewRequestWithContext(callCtx, http.MethodPost, srv.URL+"/mcp", bytes.NewBufferString(modernCall))
	require.NoError(t, err)
	callReq.Header.Set("Content-Type", "application/json")
	callReq.Header.Set("Accept", "application/json, text/event-stream")
	callReq.Header.Set("MCP-Protocol-Version", "2026-07-28")
	callReq.Header.Set("Mcp-Method", "tools/call")
	callReq.Header.Set("Mcp-Name", "minder_list_projects")

	go func() {
		resp, doErr := srv.Client().Do(callReq)
		if doErr == nil && resp != nil {
			_ = resp.Body.Close()
		}
	}()

	select {
	case <-healthSrv.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for modern tools/call to reach Minder")
	}

	// Modern calls must NOT populate activeCalls under a shared empty session key
	assert.Equal(t, 0, transportHandler.activeCallCount())

	// Cross-client notifications/cancelled for id=1 must NOT cancel the modern call
	cancelBody := `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}`
	cancelReq, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/mcp", bytes.NewBufferString(cancelBody))
	require.NoError(t, err)
	cancelReq.Header.Set("Content-Type", "application/json")
	cancelReq.Header.Set("Accept", "application/json, text/event-stream")
	cancelReq.Header.Set("MCP-Protocol-Version", "2026-07-28")
	cancelReq.Header.Set("Mcp-Method", "notifications/cancelled")
	cancelResp, err := srv.Client().Do(cancelReq)
	require.NoError(t, err)
	_ = cancelResp.Body.Close()

	select {
	case <-healthSrv.cancelled:
		t.Fatal("modern 2026-07-28 call must not be cancelled by another client's notifications/cancelled")
	case <-time.After(30 * time.Millisecond):
	}

	// Disconnecting the modern HTTP stream itself cancels the Minder RPC immediately
	cancelModernStream()
	select {
	case <-healthSrv.cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("disconnecting modern 2026-07-28 HTTP stream did not cancel Minder RPC")
	}
}

type perProjectBlockingServer struct {
	minderv1.UnimplementedHealthServiceServer
	minderv1.UnimplementedProjectsServiceServer

	mu        sync.Mutex
	entered   map[string]chan struct{}
	release   map[string]chan struct{}
	cancelled map[string]chan struct{}
}

func newPerProjectBlockingServer(ids ...string) *perProjectBlockingServer {
	s := &perProjectBlockingServer{
		entered:   make(map[string]chan struct{}, len(ids)),
		release:   make(map[string]chan struct{}, len(ids)),
		cancelled: make(map[string]chan struct{}, len(ids)),
	}
	for _, id := range ids {
		s.entered[id] = make(chan struct{}, 1)
		s.release[id] = make(chan struct{})
		s.cancelled[id] = make(chan struct{}, 1)
	}
	return s
}

func (*perProjectBlockingServer) CheckHealth(context.Context, *minderv1.CheckHealthRequest) (*minderv1.CheckHealthResponse, error) {
	return &minderv1.CheckHealthResponse{Status: "OK"}, nil
}

func (s *perProjectBlockingServer) ListChildProjects(
	ctx context.Context,
	req *minderv1.ListChildProjectsRequest,
) (*minderv1.ListChildProjectsResponse, error) {
	pid := req.GetContext().GetProjectId()
	s.mu.Lock()
	enteredCh := s.entered[pid]
	releaseCh := s.release[pid]
	cancelledCh := s.cancelled[pid]
	s.mu.Unlock()

	select {
	case enteredCh <- struct{}{}:
	default:
	}

	select {
	case <-releaseCh:
		return &minderv1.ListChildProjectsResponse{
			Projects: []*minderv1.Project{
				{ProjectId: "child-of-" + pid, Name: "child-of-" + pid},
			},
		}, nil
	case <-ctx.Done():
		select {
		case cancelledCh <- struct{}{}:
		default:
		}
		return nil, ctx.Err()
	}
}

func TestHTTPHandlerLegacyBatchPerCallCancellationIsolation(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = lis.Close() }()

	projSrv := newPerProjectBlockingServer("proj-11", "proj-12", "proj-21", "proj-22")
	grpcSrv := grpc.NewServer()
	minderv1.RegisterHealthServiceServer(grpcSrv, projSrv)
	minderv1.RegisterProjectsServiceServer(grpcSrv, projSrv)
	go func() { _ = grpcSrv.Serve(lis) }()
	defer grpcSrv.Stop()

	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub": "batch-isolation",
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

	// Initialize 2025-03-26 session (last spec version with JSON-RPC batching)
	initBody := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"batch-client","version":"1.0"}}}`
	initReq, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/mcp", bytes.NewBufferString(initBody))
	require.NoError(t, err)
	initReq.Header.Set("Content-Type", "application/json")
	initReq.Header.Set("Accept", "application/json, text/event-stream")
	initResp, err := srv.Client().Do(initReq)
	require.NoError(t, err)
	_ = initResp.Body.Close()
	sessionID := initResp.Header.Get("Mcp-Session-Id")
	require.NotEmpty(t, sessionID)

	// 1. Send batch [id:11, id:12], cancel ONLY id:11, and verify id:12 completes normally
	batchBody := `[` +
		`{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"minder_list_projects","arguments":{"project_id":"proj-11"}}},` +
		`{"jsonrpc":"2.0","id":12,"method":"tools/call","params":{"name":"minder_list_projects","arguments":{"project_id":"proj-12"}}}` +
		`]`
	type batchOutcome struct {
		status int
		body   []byte
	}
	batchDone := make(chan batchOutcome, 1)
	go func() {
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/mcp", bytes.NewBufferString(batchBody))
		if reqErr != nil {
			batchDone <- batchOutcome{}
			return
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("MCP-Protocol-Version", "2025-03-26")
		req.Header.Set("Mcp-Session-Id", sessionID)
		resp, doErr := srv.Client().Do(req)
		if doErr != nil || resp == nil {
			batchDone <- batchOutcome{}
			return
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		batchDone <- batchOutcome{status: resp.StatusCode, body: raw}
	}()

	// Wait until BOTH batch calls reach Minder
	for _, pid := range []string{"proj-11", "proj-12"} {
		select {
		case <-projSrv.entered[pid]:
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for %s to enter Minder", pid)
		}
	}

	// Cancel ONLY request 11
	cancel11 := `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":11}}`
	cancelReq, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/mcp", bytes.NewBufferString(cancel11))
	require.NoError(t, err)
	cancelReq.Header.Set("Content-Type", "application/json")
	cancelReq.Header.Set("Accept", "application/json, text/event-stream")
	cancelReq.Header.Set("MCP-Protocol-Version", "2025-03-26")
	cancelReq.Header.Set("Mcp-Session-Id", sessionID)
	cancelResp, err := srv.Client().Do(cancelReq)
	require.NoError(t, err)
	_ = cancelResp.Body.Close()
	assert.Equal(t, http.StatusAccepted, cancelResp.StatusCode)

	// Request 11 must cancel promptly while sibling 12 stays alive
	select {
	case <-projSrv.cancelled["proj-11"]:
	case <-time.After(2 * time.Second):
		t.Fatal("request 11 was not cancelled")
	}
	select {
	case <-projSrv.cancelled["proj-12"]:
		t.Fatal("cancelling batch member 11 must not cancel sibling 12")
	case <-time.After(30 * time.Millisecond):
	}

	// Release sibling 12 and verify batch response has 11 cancelled and 12 succeeded
	close(projSrv.release["proj-12"])
	outcome := <-batchDone
	assert.Equal(t, http.StatusOK, outcome.status, "batch body: %s", string(outcome.body))

	var batchResps []struct {
		ID     int `json:"id"`
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal(outcome.body, &batchResps), "batch body: %s", string(outcome.body))
	require.Len(t, batchResps, 2)
	byID := map[int]struct {
		isError bool
		text    string
	}{}
	for _, r := range batchResps {
		txt := ""
		if len(r.Result.Content) > 0 {
			txt = r.Result.Content[0].Text
		}
		byID[r.ID] = struct {
			isError bool
			text    string
		}{isError: r.Result.IsError, text: txt}
	}
	assert.True(t, byID[11].isError, "expected request 11 to fail with cancellation error")
	assert.False(t, byID[12].isError, "expected sibling request 12 to succeed, got: %s", byID[12].text)
	assert.Contains(t, byID[12].text, "child-of-proj-12")
	assert.Equal(t, 0, transportHandler.activeCallCount())

	// 2. Disconnecting the HTTP connection of a batch must still cancel ALL calls in that batch
	batch2Ctx, cancelBatch2HTTP := context.WithCancel(ctx)
	batch2Body := `[` +
		`{"jsonrpc":"2.0","id":21,"method":"tools/call","params":{"name":"minder_list_projects","arguments":{"project_id":"proj-21"}}},` +
		`{"jsonrpc":"2.0","id":22,"method":"tools/call","params":{"name":"minder_list_projects","arguments":{"project_id":"proj-22"}}}` +
		`]`
	go func() {
		req, reqErr := http.NewRequestWithContext(batch2Ctx, http.MethodPost, srv.URL+"/mcp", bytes.NewBufferString(batch2Body))
		if reqErr != nil {
			return
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("MCP-Protocol-Version", "2025-03-26")
		req.Header.Set("Mcp-Session-Id", sessionID)
		resp, doErr := srv.Client().Do(req)
		if doErr == nil && resp != nil {
			_ = resp.Body.Close()
		}
	}()

	for _, pid := range []string{"proj-21", "proj-22"} {
		select {
		case <-projSrv.entered[pid]:
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for %s to enter Minder", pid)
		}
	}

	cancelBatch2HTTP()
	for _, pid := range []string{"proj-21", "proj-22"} {
		select {
		case <-projSrv.cancelled[pid]:
		case <-time.After(2 * time.Second):
			t.Fatalf("expected %s to cancel when batch HTTP connection disconnected", pid)
		}
	}
}

func TestHTTPHandlerMixedBatchValidationBeforeCancellation(t *testing.T) {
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
		"sub": "mixed-batch-test",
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

	// Initialize 2025-03-26 session
	initBody := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"mixed-batch","version":"1.0"}}}`
	initReq, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/mcp", bytes.NewBufferString(initBody))
	require.NoError(t, err)
	initReq.Header.Set("Content-Type", "application/json")
	initReq.Header.Set("Accept", "application/json, text/event-stream")
	initResp, err := srv.Client().Do(initReq)
	require.NoError(t, err)
	_ = initResp.Body.Close()
	sessionID := initResp.Header.Get("Mcp-Session-Id")
	require.NotEmpty(t, sessionID)

	// Start blocked call id=1
	callDone := make(chan struct{})
	go func() {
		defer close(callDone)
		callBody := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"minder_list_projects","arguments":{}}}`
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/mcp", bytes.NewBufferString(callBody))
		if reqErr != nil {
			return
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("MCP-Protocol-Version", "2025-03-26")
		req.Header.Set("Mcp-Session-Id", sessionID)
		resp, doErr := srv.Client().Do(req)
		if doErr == nil && resp != nil {
			_ = resp.Body.Close()
		}
	}()

	select {
	case <-healthSrv.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for call id=1 to enter Minder")
	}

	// Invalid batches mixing notifications/cancelled with any malformed item or disallowed
	// protocol version must be rejected with 400 and MUST NOT cancel call id=1
	invalidBatches := []struct {
		name            string
		protocolVersion string
		payload         string
	}{
		{
			name:            "unknown method sibling",
			protocolVersion: "2025-03-26",
			payload:         `[{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}},{"jsonrpc":"2.0","id":2,"method":"nonexistent/method"}]`,
		},
		{
			name:            "missing required params on tools/call sibling",
			protocolVersion: "2025-03-26",
			payload:         `[{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}},{"jsonrpc":"2.0","id":2,"method":"tools/call"}]`,
		},
		{
			name:            "non-object batch element",
			protocolVersion: "2025-03-26",
			payload:         `[{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}},123]`,
		},
		{
			name:            "batching disallowed in 2025-11-25",
			protocolVersion: "2025-11-25",
			payload:         `[{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}},{"jsonrpc":"2.0","id":2,"method":"tools/list"}]`,
		},
	}

	for _, ib := range invalidBatches {
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/mcp", bytes.NewBufferString(ib.payload))
		require.NoError(t, reqErr)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("MCP-Protocol-Version", ib.protocolVersion)
		req.Header.Set("Mcp-Session-Id", sessionID)

		resp, doErr := srv.Client().Do(req)
		require.NoError(t, doErr)
		_ = resp.Body.Close()
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode, "case %s should return 400", ib.name)

		select {
		case <-healthSrv.cancelled:
			t.Fatalf("invalid batch (%s) must not cancel in-flight call id=1", ib.name)
		case <-time.After(20 * time.Millisecond):
		}
	}

	// A valid 2025-03-26 mixed batch (notifications/cancelled for id=1 + valid tools/list id=2)
	// must cancel id=1 and return the batch response for id=2
	validMixedBatch := `[{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}},{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}]`
	validReq, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/mcp", bytes.NewBufferString(validMixedBatch))
	require.NoError(t, err)
	validReq.Header.Set("Content-Type", "application/json")
	validReq.Header.Set("Accept", "application/json, text/event-stream")
	validReq.Header.Set("MCP-Protocol-Version", "2025-03-26")
	validReq.Header.Set("Mcp-Session-Id", sessionID)

	validResp, err := srv.Client().Do(validReq)
	require.NoError(t, err)
	validRaw, err := io.ReadAll(validResp.Body)
	_ = validResp.Body.Close()
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, validResp.StatusCode, "valid mixed batch body: %s", string(validRaw))

	select {
	case <-healthSrv.cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("valid mixed batch did not cancel call id=1")
	}

	<-callDone
	assert.Equal(t, 0, transportHandler.activeCallCount())
}

func TestHTTPHandlerExact4MiBClientBodyLimit(t *testing.T) {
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

	// Initialize legacy session
	initBody := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"4mib-client","version":"1.0"}}}`
	initReq, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/mcp", bytes.NewBufferString(initBody))
	require.NoError(t, err)
	initReq.Header.Set("Content-Type", "application/json")
	initReq.Header.Set("Accept", "application/json, text/event-stream")
	initResp, err := srv.Client().Do(initReq)
	require.NoError(t, err)
	_ = initResp.Body.Close()
	sessionID := initResp.Header.Get("Mcp-Session-Id")
	require.NotEmpty(t, sessionID)

	// Construct a zero-whitespace JSON body of EXACTLY 4 MiB (mcp.DefaultMaxRequestBodyBytes).
	// After internal _meta injection, the rewritten body exceeds 4 MiB, yet must still succeed!
	prefix := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"minder_show_dashboard","arguments":{},"_meta":{"pad":"`
	suffix := `"}}}`
	padLen := int(mcp.DefaultMaxRequestBodyBytes) - len(prefix) - len(suffix)
	require.Positive(t, padLen)
	exact4MiBBody := prefix + strings.Repeat("a", padLen) + suffix
	require.Equal(t, int(mcp.DefaultMaxRequestBodyBytes), len(exact4MiBBody))

	okReq, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/mcp", strings.NewReader(exact4MiBBody))
	require.NoError(t, err)
	okReq.Header.Set("Content-Type", "application/json")
	okReq.Header.Set("Accept", "application/json, text/event-stream")
	okReq.Header.Set("Mcp-Session-Id", sessionID)

	okResp, err := srv.Client().Do(okReq)
	require.NoError(t, err)
	okRaw, err := io.ReadAll(okResp.Body)
	_ = okResp.Body.Close()
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, okResp.StatusCode, "exact 4 MiB body failed: %s", string(okRaw))

	// A client body of 4 MiB + 1 byte must be rejected with 413 Request Entity Too Large
	overLimitBody := prefix + strings.Repeat("a", padLen+1) + suffix
	require.Equal(t, int(mcp.DefaultMaxRequestBodyBytes)+1, len(overLimitBody))

	overReq, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/mcp", strings.NewReader(overLimitBody))
	require.NoError(t, err)
	overReq.Header.Set("Content-Type", "application/json")
	overReq.Header.Set("Accept", "application/json, text/event-stream")
	overReq.Header.Set("Mcp-Session-Id", sessionID)

	overResp, err := srv.Client().Do(overReq)
	require.NoError(t, err)
	_ = overResp.Body.Close()
	assert.Equal(t, http.StatusRequestEntityTooLarge, overResp.StatusCode)
}

func TestHTTPHandlerDuplicateInFlightRequestIDRejected(t *testing.T) {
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
		"sub": "dup-id-test",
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

	initSession := func() string {
		initBody := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"dup-client","version":"1.0"}}}`
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/mcp", bytes.NewBufferString(initBody))
		require.NoError(t, reqErr)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		resp, doErr := srv.Client().Do(req)
		require.NoError(t, doErr)
		_ = resp.Body.Close()
		sid := resp.Header.Get("Mcp-Session-Id")
		require.NotEmpty(t, sid)
		return sid
	}

	sessionA := initSession()
	sessionB := initSession()

	// Start blocked call id=7 on sessionA
	firstCallDone := make(chan int, 1)
	go func() {
		callBody := `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"minder_list_projects","arguments":{}}}`
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/mcp", bytes.NewBufferString(callBody))
		if reqErr != nil {
			firstCallDone <- 0
			return
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Mcp-Session-Id", sessionA)
		resp, doErr := srv.Client().Do(req)
		if doErr != nil || resp == nil {
			firstCallDone <- 0
			return
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		firstCallDone <- resp.StatusCode
	}()

	select {
	case <-healthSrv.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for first id=7 call to enter Minder")
	}

	// 1. Duplicate in-flight id=7 on sessionA must be rejected with HTTP 400 / -32600
	dupBody := `{"jsonrpc":"2.0","id":7,"method":"tools/list","params":{}}`
	dupReq, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/mcp", bytes.NewBufferString(dupBody))
	require.NoError(t, err)
	dupReq.Header.Set("Content-Type", "application/json")
	dupReq.Header.Set("Accept", "application/json, text/event-stream")
	dupReq.Header.Set("Mcp-Session-Id", sessionA)
	dupResp, err := srv.Client().Do(dupReq)
	require.NoError(t, err)
	dupRaw, err := io.ReadAll(dupResp.Body)
	_ = dupResp.Body.Close()
	require.NoError(t, err)
	assert.Equal(t, http.StatusBadRequest, dupResp.StatusCode)

	var dupRPC struct {
		ID    int `json:"id"`
		Error *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(dupRaw, &dupRPC))
	assert.Equal(t, 7, dupRPC.ID)
	require.NotNil(t, dupRPC.Error)
	assert.Equal(t, -32600, dupRPC.Error.Code)
	assert.Contains(t, dupRPC.Error.Message, "duplicate in-flight request ID")

	// 2. Batch [id:99, id:7] on sessionA must fail atomically without leaving id:99 registered
	atomicBatch := `[{"jsonrpc":"2.0","id":99,"method":"tools/list","params":{}},{"jsonrpc":"2.0","id":7,"method":"tools/list","params":{}}]`
	batchReq, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/mcp", bytes.NewBufferString(atomicBatch))
	require.NoError(t, err)
	batchReq.Header.Set("Content-Type", "application/json")
	batchReq.Header.Set("Accept", "application/json, text/event-stream")
	batchReq.Header.Set("MCP-Protocol-Version", "2025-03-26")
	batchReq.Header.Set("Mcp-Session-Id", sessionA)
	batchResp, err := srv.Client().Do(batchReq)
	require.NoError(t, err)
	_ = batchResp.Body.Close()
	assert.Equal(t, http.StatusBadRequest, batchResp.StatusCode)
	assert.Equal(t, 1, transportHandler.activeCallCount(), "only original id=7 should remain registered")

	// Intra-batch duplicate [id:88, id:88] must also be rejected with 400
	intraDupBatch := `[{"jsonrpc":"2.0","id":88,"method":"tools/list","params":{}},{"jsonrpc":"2.0","id":88,"method":"tools/list","params":{}}]`
	intraReq, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/mcp", bytes.NewBufferString(intraDupBatch))
	require.NoError(t, err)
	intraReq.Header.Set("Content-Type", "application/json")
	intraReq.Header.Set("Accept", "application/json, text/event-stream")
	intraReq.Header.Set("MCP-Protocol-Version", "2025-03-26")
	intraReq.Header.Set("Mcp-Session-Id", sessionA)
	intraResp, err := srv.Client().Do(intraReq)
	require.NoError(t, err)
	_ = intraResp.Body.Close()
	assert.Equal(t, http.StatusBadRequest, intraResp.StatusCode)

	// 3. Same id=7 on a DIFFERENT session (sessionB) must succeed concurrently
	otherSessReq, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/mcp", bytes.NewBufferString(dupBody))
	require.NoError(t, err)
	otherSessReq.Header.Set("Content-Type", "application/json")
	otherSessReq.Header.Set("Accept", "application/json, text/event-stream")
	otherSessReq.Header.Set("Mcp-Session-Id", sessionB)
	otherSessResp, err := srv.Client().Do(otherSessReq)
	require.NoError(t, err)
	_ = otherSessResp.Body.Close()
	assert.Equal(t, http.StatusOK, otherSessResp.StatusCode)

	// 4. Release first id=7 call on sessionA; once completed, reusing id=7 on sessionA must succeed
	close(healthSrv.release)
	assert.Equal(t, http.StatusOK, <-firstCallDone)
	assert.Eventually(t, func() bool {
		return transportHandler.activeCallCount() == 0
	}, time.Second, time.Millisecond)

	reuseReq, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/mcp", bytes.NewBufferString(dupBody))
	require.NoError(t, err)
	reuseReq.Header.Set("Content-Type", "application/json")
	reuseReq.Header.Set("Accept", "application/json, text/event-stream")
	reuseReq.Header.Set("Mcp-Session-Id", sessionA)
	reuseResp, err := srv.Client().Do(reuseReq)
	require.NoError(t, err)
	_ = reuseResp.Body.Close()
	assert.Equal(t, http.StatusOK, reuseResp.StatusCode)
}

func TestHTTPHandlerNumericRequestIDNormalization(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = lis.Close() }()

	projSrv := newPerProjectBlockingServer("proj-int", "proj-float", "proj-big")
	grpcSrv := grpc.NewServer()
	minderv1.RegisterHealthServiceServer(grpcSrv, projSrv)
	minderv1.RegisterProjectsServiceServer(grpcSrv, projSrv)
	go func() { _ = grpcSrv.Serve(lis) }()
	defer grpcSrv.Stop()

	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub": "num-norm-test",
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

	initBody := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"num-norm","version":"1.0"}}}`
	initReq, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/mcp", bytes.NewBufferString(initBody))
	require.NoError(t, err)
	initReq.Header.Set("Content-Type", "application/json")
	initReq.Header.Set("Accept", "application/json, text/event-stream")
	initResp, err := srv.Client().Do(initReq)
	require.NoError(t, err)
	_ = initResp.Body.Close()
	sessionID := initResp.Header.Get("Mcp-Session-Id")
	require.NotEmpty(t, sessionID)

	doPOST := func(payload string) (int, []byte) {
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/mcp", bytes.NewBufferString(payload))
		require.NoError(t, reqErr)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("MCP-Protocol-Version", "2025-03-26")
		req.Header.Set("Mcp-Session-Id", sessionID)
		resp, doErr := srv.Client().Do(req)
		require.NoError(t, doErr)
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode, raw
	}

	// Start blocked call with integer id=1
	call1Done := make(chan struct{})
	go func() {
		defer close(call1Done)
		doPOST(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"minder_list_projects","arguments":{"project_id":"proj-int"}}}`)
	}()

	select {
	case <-projSrv.entered["proj-int"]:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for id=1 to enter Minder")
	}

	// 1. Equivalent numeric encodings (1.0, 1.00, 1e0) must be rejected as duplicates of id=1
	for _, eqID := range []string{"1.0", "1.00", "1e0"} {
		statusCode, raw := doPOST(`{"jsonrpc":"2.0","id":` + eqID + `,"method":"tools/list","params":{}}`)
		assert.Equal(t, http.StatusBadRequest, statusCode, "id=%s should collide with id=1: %s", eqID, string(raw))
		assert.Contains(t, string(raw), "duplicate in-flight request ID")
	}

	// String id="1" is distinct from numeric id=1 and must succeed
	strStatus, _ := doPOST(`{"jsonrpc":"2.0","id":"1","method":"tools/list","params":{}}`)
	assert.Equal(t, http.StatusOK, strStatus)

	// Intra-batch equivalent numeric encodings (10 vs 10.0, 0 vs -0.0) must be rejected with 400
	for _, batch := range []string{
		`[{"jsonrpc":"2.0","id":10,"method":"tools/list"},{"jsonrpc":"2.0","id":10.0,"method":"tools/list"}]`,
		`[{"jsonrpc":"2.0","id":0,"method":"tools/list"},{"jsonrpc":"2.0","id":-0.0,"method":"tools/list"}]`,
	} {
		bStatus, bRaw := doPOST(batch)
		assert.Equal(t, http.StatusBadRequest, bStatus, "batch should fail duplicate check: %s", string(bRaw))
	}

	// 2. Cancelling with requestId=1.0 must cancel in-flight id=1
	cStatus, _ := doPOST(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1.0}}`)
	assert.Equal(t, http.StatusAccepted, cStatus)
	select {
	case <-projSrv.cancelled["proj-int"]:
	case <-time.After(2 * time.Second):
		t.Fatal("requestId=1.0 did not cancel in-flight id=1")
	}
	<-call1Done

	// 3. Reverse direction: in-flight id=2.0 must be cancelled by integer requestId=2
	call2Done := make(chan struct{})
	go func() {
		defer close(call2Done)
		doPOST(`{"jsonrpc":"2.0","id":2.0,"method":"tools/call","params":{"name":"minder_list_projects","arguments":{"project_id":"proj-float"}}}`)
	}()

	select {
	case <-projSrv.entered["proj-float"]:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for id=2.0 to enter Minder")
	}

	c2Status, _ := doPOST(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":2}}`)
	assert.Equal(t, http.StatusAccepted, c2Status)
	select {
	case <-projSrv.cancelled["proj-float"]:
	case <-time.After(2 * time.Second):
		t.Fatal("requestId=2 did not cancel in-flight id=2.0")
	}
	<-call2Done

	// 4. Exact 64-bit integer IDs above 2^53 (9007199254740993 vs 9007199254740992, go-sdk v1.9.0 #1401)
	callBigDone := make(chan struct{})
	go func() {
		defer close(callBigDone)
		doPOST(`{"jsonrpc":"2.0","id":9007199254740993,"method":"tools/call","params":{"name":"minder_list_projects","arguments":{"project_id":"proj-big"}}}`)
	}()

	select {
	case <-projSrv.entered["proj-big"]:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for id=9007199254740993 to enter Minder")
	}

	// Neighbouring integer 9007199254740992 (2^53) must NOT cancel 9007199254740993 (2^53+1)
	wrongBigStatus, _ := doPOST(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":9007199254740992}}`)
	assert.Equal(t, http.StatusAccepted, wrongBigStatus)
	select {
	case <-projSrv.cancelled["proj-big"]:
		t.Fatal("requestId=9007199254740992 must not cancel distinct id=9007199254740993")
	case <-time.After(40 * time.Millisecond):
	}

	// Exact integer 9007199254740993 MUST cancel 9007199254740993
	exactBigStatus, _ := doPOST(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":9007199254740993}}`)
	assert.Equal(t, http.StatusAccepted, exactBigStatus)
	select {
	case <-projSrv.cancelled["proj-big"]:
	case <-time.After(2 * time.Second):
		t.Fatal("requestId=9007199254740993 did not cancel in-flight id=9007199254740993")
	}
	<-callBigDone
	assert.Eventually(t, func() bool {
		return transportHandler.activeCallCount() == 0
	}, time.Second, time.Millisecond)
}

func TestHTTPHandlerInvalidCancelNotificationsIgnored(t *testing.T) {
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
		"sub": "invalid-cancel-test",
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

	initBody := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"inv-cancel","version":"1.0"}}}`
	initReq, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/mcp", bytes.NewBufferString(initBody))
	require.NoError(t, err)
	initReq.Header.Set("Content-Type", "application/json")
	initReq.Header.Set("Accept", "application/json, text/event-stream")
	initResp, err := srv.Client().Do(initReq)
	require.NoError(t, err)
	_ = initResp.Body.Close()
	sessionID := initResp.Header.Get("Mcp-Session-Id")
	require.NotEmpty(t, sessionID)

	doPOST := func(payload string) int {
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/mcp", bytes.NewBufferString(payload))
		require.NoError(t, reqErr)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("MCP-Protocol-Version", "2025-03-26")
		req.Header.Set("Mcp-Session-Id", sessionID)
		resp, doErr := srv.Client().Do(req)
		require.NoError(t, doErr)
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	callDone := make(chan struct{})
	go func() {
		defer close(callDone)
		doPOST(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"minder_list_projects","arguments":{}}}`)
	}()

	select {
	case <-healthSrv.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for id=1 to enter Minder")
	}

	malformedCancels := []struct {
		name string
		raw  string
	}{
		{name: "non-string reason", raw: `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1,"reason":123}}`},
		{name: "non-object _meta", raw: `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1,"_meta":"bad"}}`},
		{name: "null id member on notification", raw: `{"jsonrpc":"2.0","id":null,"method":"notifications/cancelled","params":{"requestId":1}}`},
		{name: "boolean requestId", raw: `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":true}}`},
		{name: "null requestId", raw: `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":null}}`},
		{name: "missing requestId", raw: `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{}}`},
		{name: "wrong case RequestId", raw: `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"RequestId":1}}`},
	}

	for _, mc := range malformedCancels {
		// Standalone malformed notification
		doPOST(mc.raw)
		// Malformed notification bundled inside a valid 2025-03-26 batch alongside a valid call
		doPOST(`[` + mc.raw + `,{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}]`)

		select {
		case <-healthSrv.cancelled:
			t.Fatalf("malformed cancellation (%s) must not cancel in-flight id=1", mc.name)
		case <-time.After(15 * time.Millisecond):
		}
	}

	// Valid notifications/cancelled bundled in a valid HTTP batch alongside a call whose
	// params fail handler unmarshaling (-32602) must still cancel id=1 cleanly
	mixedWithInvalidCallParams := `[` +
		`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1,"reason":"valid cancel"}},` +
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":"not-an-object"}` +
		`]`
	assert.Equal(t, http.StatusOK, doPOST(mixedWithInvalidCallParams))

	select {
	case <-healthSrv.cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("valid cancellation in accepted batch did not cancel id=1")
	}

	<-callDone
	assert.Equal(t, 0, transportHandler.activeCallCount())
}

func TestParseFlags(t *testing.T) {
	t.Parallel()

	t.Run("defaults to HTTP when no flags and MCP_STDIO unset", func(t *testing.T) {
		t.Parallel()
		cfg := &config.Config{}
		var stderr bytes.Buffer
		require.NoError(t, parseFlags(nil, cfg, &stderr))
		assert.False(t, cfg.MCP.Stdio)
		assert.Empty(t, stderr.String())
	})

	t.Run("enables stdio when --stdio passed", func(t *testing.T) {
		t.Parallel()
		cfg := &config.Config{}
		var stderr bytes.Buffer
		require.NoError(t, parseFlags([]string{"--stdio"}, cfg, &stderr))
		assert.True(t, cfg.MCP.Stdio)
		assert.Empty(t, stderr.String())
	})

	t.Run("preserves MCP_STDIO=true when flag omitted", func(t *testing.T) {
		t.Parallel()
		cfg := &config.Config{MCP: config.MCPConfig{Stdio: true}}
		var stderr bytes.Buffer
		require.NoError(t, parseFlags(nil, cfg, &stderr))
		assert.True(t, cfg.MCP.Stdio)
	})

	t.Run("explicit --stdio=false overrides MCP_STDIO=true", func(t *testing.T) {
		t.Parallel()
		cfg := &config.Config{MCP: config.MCPConfig{Stdio: true}}
		var stderr bytes.Buffer
		require.NoError(t, parseFlags([]string{"--stdio=false"}, cfg, &stderr))
		assert.False(t, cfg.MCP.Stdio)
	})

	t.Run("--help returns ErrHelp and writes usage to stderr", func(t *testing.T) {
		t.Parallel()
		cfg := &config.Config{}
		var stderr bytes.Buffer
		err := parseFlags([]string{"--help"}, cfg, &stderr)
		assert.ErrorIs(t, err, flag.ErrHelp)
		assert.Contains(t, stderr.String(), "-stdio")
	})

	t.Run("unknown flag fails and writes to stderr", func(t *testing.T) {
		t.Parallel()
		cfg := &config.Config{}
		var stderr bytes.Buffer
		err := parseFlags([]string{"--bogus"}, cfg, &stderr)
		require.Error(t, err)
		assert.Contains(t, stderr.String(), "flag provided but not defined")
	})

	t.Run("unexpected positional argument fails and writes to stderr", func(t *testing.T) {
		t.Parallel()
		cfg := &config.Config{}
		var stderr bytes.Buffer
		err := parseFlags([]string{"extra-arg"}, cfg, &stderr)
		require.Error(t, err)
		assert.Contains(t, stderr.String(), "unexpected positional arguments: extra-arg")
	})
}

func TestRunExitCodes(t *testing.T) {
	t.Run("help exits 0 and writes to stderr", func(t *testing.T) {
		var stderr bytes.Buffer
		code := run([]string{"--help"}, &stderr)
		assert.Equal(t, 0, code)
		assert.Contains(t, stderr.String(), "-stdio")
	})

	t.Run("unknown flag exits 2", func(t *testing.T) {
		var stderr bytes.Buffer
		code := run([]string{"--unknown-flag"}, &stderr)
		assert.Equal(t, 2, code)
		assert.NotEmpty(t, stderr.String())
	})

	t.Run("stdio without MINDER_AUTH_TOKEN exits 1 with clear error", func(t *testing.T) {
		t.Setenv("MINDER_SERVER_HOST", "localhost")
		t.Setenv("MINDER_AUTH_TOKEN", "")
		t.Setenv("MCP_STDIO", "")

		var stderr bytes.Buffer
		code := run([]string{"--stdio"}, &stderr)
		assert.Equal(t, 1, code)
		assert.Contains(t, stderr.String(), "MINDER_AUTH_TOKEN is required when running with --stdio")
	})
}

func TestRunStdioCancellation(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := &config.Config{
		Minder: config.MinderConfig{
			AuthToken: "test-token",
			Host:      "localhost",
			Port:      443,
		},
		MCP: config.MCPConfig{Stdio: true},
	}

	tracker := middleware.NewInflightTracker()
	mcpServer := newMCPServerWithShutdown(ctx, cfg, logger, tracker)
	serverTransport, clientTransport := mcp.NewInMemoryTransports()

	errCh := make(chan error, 1)
	go func() {
		errCh <- runStdio(ctx, mcpServer, serverTransport, tracker)
	}()

	client := mcp.NewClient(&mcp.Implementation{Name: "mem-client", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, clientTransport, nil)
	require.NoError(t, err)
	defer func() { _ = session.Close() }()

	cancel()
	require.NoError(t, <-errCh)
}

var (
	sharedBinOnce sync.Once
	sharedBinDir  string
	sharedBinPath string
	sharedBinErr  error
)

func TestMain(m *testing.M) {
	code := m.Run()
	if sharedBinDir != "" {
		_ = os.RemoveAll(sharedBinDir)
	}
	os.Exit(code)
}

func sharedTestBinary(t *testing.T) string {
	t.Helper()
	sharedBinOnce.Do(func() {
		dir, err := os.MkdirTemp("", "minder-mcp-test-bin-*")
		if err != nil {
			sharedBinErr = err
			return
		}
		sharedBinDir = dir
		bin := filepath.Join(dir, "minder-mcp")
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, "go", "build", "-o", bin, ".").CombinedOutput()
		if err != nil {
			sharedBinErr = fmt.Errorf("go build failed: %w: %s", err, string(out))
			return
		}
		sharedBinPath = bin
	})
	require.NoError(t, sharedBinErr)
	return sharedBinPath
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type fakeMinderGRPCServer struct {
	minderv1.UnimplementedHealthServiceServer
	minderv1.UnimplementedProjectsServiceServer
	expectedAuth string
}

func (*fakeMinderGRPCServer) CheckHealth(
	_ context.Context,
	_ *minderv1.CheckHealthRequest,
) (*minderv1.CheckHealthResponse, error) {
	return &minderv1.CheckHealthResponse{Status: "OK"}, nil
}

func (s *fakeMinderGRPCServer) ListProjects(
	ctx context.Context,
	_ *minderv1.ListProjectsRequest,
) (*minderv1.ListProjectsResponse, error) {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "missing metadata")
	}
	authVals := md.Get("authorization")
	if len(authVals) != 1 || authVals[0] != s.expectedAuth {
		return nil, status.Errorf(codes.Unauthenticated, "unexpected auth header: %v", authVals)
	}
	return &minderv1.ListProjectsResponse{
		Projects: []*minderv1.Project{
			{
				ProjectId: "proj-stdio-123",
				Name:      "stdio-verified-project",
			},
		},
	}, nil
}

func TestStdioSubprocessEndToEnd(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	tokenObj := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub": "stdio-test-user",
		"exp": time.Now().Add(time.Hour).Unix(),
	})
	validJWT, err := tokenObj.SignedString([]byte("test-signing-secret"))
	require.NoError(t, err)

	// Start an in-process Minder gRPC server on an ephemeral loopback port
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = lis.Close() }()

	grpcSrv := grpc.NewServer()
	fakeSvc := &fakeMinderGRPCServer{expectedAuth: "Bearer " + validJWT}
	minderv1.RegisterHealthServiceServer(grpcSrv, fakeSvc)
	minderv1.RegisterProjectsServiceServer(grpcSrv, fakeSvc)
	go func() {
		_ = grpcSrv.Serve(lis)
	}()
	defer grpcSrv.Stop()

	grpcPort := lis.Addr().(*net.TCPAddr).Port
	binPath := sharedTestBinary(t)

	// Run minder-mcp --stdio via CommandTransport; non-JSON-RPC output on stdout would break framing
	var stderrBuf syncBuffer
	cmd := exec.Command(binPath, "--stdio")
	cmd.Stderr = &stderrBuf
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"MINDER_SERVER_HOST=127.0.0.1",
		fmt.Sprintf("MINDER_SERVER_PORT=%d", grpcPort),
		"MINDER_INSECURE=true",
		"MINDER_AUTH_TOKEN=" + validJWT,
		"LOG_LEVEL=info",
	}

	client := mcp.NewClient(&mcp.Implementation{Name: "stdio-e2e-client", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	require.NoError(t, err, "failed to connect over stdio; stderr: %s", stderrBuf.String())

	// 1. Verify initialize result and server capabilities
	initRes := session.InitializeResult()
	require.NotNil(t, initRes)
	require.NotNil(t, initRes.ServerInfo)
	assert.Equal(t, "minder-mcp", initRes.ServerInfo.Name)
	require.NotNil(t, initRes.Capabilities)
	//nolint:staticcheck // SA1019 - verifying go-sdk's default deprecated logging capability is suppressed
	assert.Nil(t, initRes.Capabilities.Logging)
	assert.Nil(t, initRes.Capabilities.Prompts)
	assert.NotNil(t, initRes.Capabilities.Tools)
	assert.NotNil(t, initRes.Capabilities.Resources)

	// 2. Verify tools/list
	toolsRes, err := session.ListTools(ctx, &mcp.ListToolsParams{})
	require.NoError(t, err)
	toolNames := make([]string, 0, len(toolsRes.Tools))
	for _, tl := range toolsRes.Tools {
		toolNames = append(toolNames, tl.Name)
	}
	assert.Contains(t, toolNames, "minder_list_projects")
	assert.Contains(t, toolNames, "minder_show_dashboard")

	// 3. Verify authenticated tools/call via MINDER_AUTH_TOKEN against local gRPC server
	callRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "minder_list_projects",
		Arguments: map[string]any{},
	})
	require.NoError(t, err)
	assert.False(t, callRes.IsError, "unexpected tool error: %+v", callRes.Content)
	require.Len(t, callRes.Content, 1)
	textContent, ok := callRes.Content[0].(*mcp.TextContent)
	require.True(t, ok)
	assert.Contains(t, textContent.Text, "proj-stdio-123")
	assert.Contains(t, textContent.Text, "stdio-verified-project")

	// 4. Verify resources/read for compliance dashboard
	readRes, err := session.ReadResource(ctx, &mcp.ReadResourceParams{
		URI: resources.DashboardURI,
	})
	require.NoError(t, err)
	require.Len(t, readRes.Contents, 1)
	assert.Equal(t, resources.DashboardMIMEType, readRes.Contents[0].MIMEType)
	assert.NotEmpty(t, readRes.Contents[0].Text)

	// 5. Close session (closes stdin -> clean EOF exit) and inspect stderr logs
	require.NoError(t, session.Close())

	stderrOutput := stderrBuf.String()
	assert.Contains(t, stderrOutput, "WARNING: Running in insecure mode - TLS is disabled")

	var sawStartupLog bool
	for _, line := range strings.Split(strings.TrimSpace(stderrOutput), "\n") {
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err == nil &&
			entry["msg"] == "Starting Minder MCP server" &&
			entry["transport"] == "stdio" {
			sawStartupLog = true
		}
	}
	assert.True(t, sawStartupLog, "expected JSON startup log on stderr, got:\n%s", stderrOutput)
}

func TestStdioSubprocessSignalCancelsBlockedRPC(t *testing.T) {
	t.Parallel()

	binPath := sharedTestBinary(t)

	tokenObj := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub": "stdio-signal-user",
		"exp": time.Now().Add(time.Hour).Unix(),
	})
	validJWT, err := tokenObj.SignedString([]byte("test-signing-secret"))
	require.NoError(t, err)

	signals := []struct {
		name string
		sig  os.Signal
	}{
		{name: "SIGTERM", sig: syscall.SIGTERM},
		{name: "SIGINT", sig: os.Interrupt},
	}

	for _, tc := range signals {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			lis, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			defer func() { _ = lis.Close() }()

			healthSrv := &blockingHealthServer{
				entered:   make(chan struct{}, 1),
				release:   make(chan struct{}),
				cancelled: make(chan struct{}, 1),
			}
			defer close(healthSrv.release)

			grpcSrv := grpc.NewServer()
			minderv1.RegisterHealthServiceServer(grpcSrv, healthSrv)
			go func() { _ = grpcSrv.Serve(lis) }()
			defer grpcSrv.Stop()

			grpcPort := lis.Addr().(*net.TCPAddr).Port

			var stderrBuf syncBuffer
			cmd := exec.Command(binPath, "--stdio")
			cmd.Stderr = &stderrBuf
			cmd.Env = []string{
				"PATH=" + os.Getenv("PATH"),
				"MINDER_SERVER_HOST=127.0.0.1",
				fmt.Sprintf("MINDER_SERVER_PORT=%d", grpcPort),
				"MINDER_INSECURE=true",
				"MINDER_AUTH_TOKEN=" + validJWT,
				"LOG_LEVEL=info",
			}

			// Keep stdinPipe open throughout the signal test so shutdown cannot rely on stdin EOF
			stdinPipe, err := cmd.StdinPipe()
			require.NoError(t, err)
			defer func() { _ = stdinPipe.Close() }()

			stdoutPipe, err := cmd.StdoutPipe()
			require.NoError(t, err)

			require.NoError(t, cmd.Start())

			waitCh := make(chan error, 1)
			go func() {
				waitCh <- cmd.Wait()
			}()

			// Complete MCP handshake over raw stdio pipes
			initLine := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"sig-client","version":"1.0"}}}` + "\n"
			_, err = io.WriteString(stdinPipe, initLine)
			require.NoError(t, err)

			stdoutReader := bufio.NewReader(stdoutPipe)
			initRespLine, err := stdoutReader.ReadString('\n')
			require.NoError(t, err, "failed reading initialize response; stderr: %s", stderrBuf.String())
			assert.Contains(t, initRespLine, `"minder-mcp"`)

			// Drain any further stdout frames asynchronously so stdout never blocks
			go func() {
				_, _ = io.Copy(io.Discard, stdoutReader)
			}()

			// Trigger tools/call while keeping stdinPipe open
			callLines := `{"jsonrpc":"2.0","method":"notifications/initialized","params":{}}` + "\n" +
				`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"minder_list_projects","arguments":{}}}` + "\n"
			_, err = io.WriteString(stdinPipe, callLines)
			require.NoError(t, err)

			select {
			case <-healthSrv.entered:
			case <-time.After(5 * time.Second):
				t.Fatalf("timed out waiting for CheckHealth to be entered; stderr: %s", stderrBuf.String())
			}

			sigStart := time.Now()
			require.NoError(t, cmd.Process.Signal(tc.sig))

			select {
			case <-healthSrv.cancelled:
				assert.Less(t, time.Since(sigStart), 500*time.Millisecond,
					"gRPC CheckHealth context should cancel promptly on %s", tc.name)
			case <-time.After(2 * time.Second):
				t.Fatalf("Minder gRPC context was not cancelled on %s while stdin remained open", tc.name)
			}

			select {
			case waitErr := <-waitCh:
				require.NoError(t, waitErr, "expected clean exit code 0 on %s; stderr: %s", tc.name, stderrBuf.String())
				assert.Less(t, time.Since(sigStart), 500*time.Millisecond,
					"subprocess should exit promptly on %s even with open stdin", tc.name)
			case <-time.After(2 * time.Second):
				_ = cmd.Process.Kill()
				t.Fatalf("minder-mcp --stdio hung after %s with stdin open; stderr: %s", tc.name, stderrBuf.String())
			}
		})
	}
}

func reserveFreeTCPPort(t *testing.T) int {
	t.Helper()
	lis, err := net.Listen("tcp", ":0")
	require.NoError(t, err)
	port := lis.Addr().(*net.TCPAddr).Port
	require.NoError(t, lis.Close())
	return port
}

func TestHTTPSubprocessSignalShutdown(t *testing.T) {
	t.Parallel()

	binPath := sharedTestBinary(t)

	tokenObj := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub": "http-signal-user",
		"exp": time.Now().Add(time.Hour).Unix(),
	})
	validJWT, err := tokenObj.SignedString([]byte("test-signing-secret"))
	require.NoError(t, err)

	signals := []struct {
		name string
		sig  os.Signal
	}{
		{name: "SIGTERM", sig: syscall.SIGTERM},
		{name: "SIGINT", sig: os.Interrupt},
	}

	for _, tc := range signals {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			subCtx, subCancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer subCancel()

			grpcLis, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			defer func() { _ = grpcLis.Close() }()

			healthSrv := &blockingHealthServer{
				entered:   make(chan struct{}, 1),
				release:   make(chan struct{}),
				cancelled: make(chan struct{}, 1),
			}
			defer close(healthSrv.release)

			grpcSrv := grpc.NewServer()
			minderv1.RegisterHealthServiceServer(grpcSrv, healthSrv)
			go func() { _ = grpcSrv.Serve(grpcLis) }()
			defer grpcSrv.Stop()

			grpcPort := grpcLis.Addr().(*net.TCPAddr).Port
			httpPort := reserveFreeTCPPort(t)
			mcpURL := fmt.Sprintf("http://127.0.0.1:%d/mcp", httpPort)

			var stderrBuf syncBuffer
			// Launch default HTTP mode (WITHOUT --stdio)
			cmd := exec.Command(binPath)
			cmd.Stderr = &stderrBuf
			cmd.Env = []string{
				"PATH=" + os.Getenv("PATH"),
				"MINDER_SERVER_HOST=127.0.0.1",
				fmt.Sprintf("MINDER_SERVER_PORT=%d", grpcPort),
				"MINDER_INSECURE=true",
				"MINDER_AUTH_TOKEN=" + validJWT,
				fmt.Sprintf("MCP_PORT=%d", httpPort),
				"LOG_LEVEL=info",
			}
			require.NoError(t, cmd.Start())

			waitCh := make(chan error, 1)
			go func() {
				waitCh <- cmd.Wait()
			}()
			t.Cleanup(func() {
				if cmd.Process != nil {
					_ = cmd.Process.Kill()
				}
			})

			httpClient := &http.Client{Timeout: 5 * time.Second}

			// Wait for the HTTP listener to accept MCP initialize and return a session ID
			initBody := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"http-sig-client","version":"1.0"}}}`
			var (
				sessionID  string
				lastStatus int
				lastBody   string
				lastErr    error
			)
			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				req, reqErr := http.NewRequestWithContext(subCtx, http.MethodPost, mcpURL, bytes.NewBufferString(initBody))
				require.NoError(t, reqErr)
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Accept", "application/json, text/event-stream")

				resp, doErr := httpClient.Do(req)
				if doErr != nil {
					lastErr = doErr
				} else {
					raw, _ := io.ReadAll(resp.Body)
					_ = resp.Body.Close()
					lastStatus = resp.StatusCode
					lastBody = string(raw)
					if resp.StatusCode == http.StatusOK {
						sessionID = resp.Header.Get("Mcp-Session-Id")
						break
					}
				}
				time.Sleep(15 * time.Millisecond)
			}
			require.NotEmpty(t, sessionID,
				"HTTP server did not become ready (status=%d, err=%v, body=%q); stderr: %s",
				lastStatus, lastErr, lastBody, stderrBuf.String())

			// Also open a long-lived standalone GET SSE stream to verify Shutdown doesn't hang on SSE
			sseReq, err := http.NewRequestWithContext(subCtx, http.MethodGet, mcpURL, nil)
			require.NoError(t, err)
			sseReq.Header.Set("Accept", "text/event-stream")
			sseReq.Header.Set("Mcp-Session-Id", sessionID)
			sseResp, err := (&http.Client{}).Do(sseReq)
			require.NoError(t, err)
			defer func() { _ = sseResp.Body.Close() }()
			require.Equal(t, http.StatusOK, sseResp.StatusCode)

			// Start an in-flight POST tools/call that blocks in Minder CheckHealth
			go func() {
				callBody := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"minder_list_projects","arguments":{}}}`
				callReq, reqErr := http.NewRequestWithContext(subCtx, http.MethodPost, mcpURL, bytes.NewBufferString(callBody))
				if reqErr != nil {
					return
				}
				callReq.Header.Set("Content-Type", "application/json")
				callReq.Header.Set("Accept", "application/json, text/event-stream")
				callReq.Header.Set("Mcp-Session-Id", sessionID)
				resp, doErr := (&http.Client{}).Do(callReq)
				if doErr == nil && resp != nil {
					_ = resp.Body.Close()
				}
			}()

			select {
			case <-healthSrv.entered:
			case <-time.After(5 * time.Second):
				_ = cmd.Process.Kill()
				t.Fatalf("timed out waiting for HTTP tools/call to enter CheckHealth; stderr: %s", stderrBuf.String())
			}

			// Also open an unread TCP preconnection (http.StateNew, zero HTTP bytes sent) alongside active work
			preConn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", httpPort), 2*time.Second)
			require.NoError(t, err)
			defer func() { _ = preConn.Close() }()
			time.Sleep(25 * time.Millisecond)

			sigStart := time.Now()
			require.NoError(t, cmd.Process.Signal(tc.sig))

			// 1. Active Minder gRPC CheckHealth must cancel promptly
			select {
			case <-healthSrv.cancelled:
				assert.Less(t, time.Since(sigStart), 500*time.Millisecond,
					"gRPC CheckHealth context should cancel promptly on %s in HTTP mode", tc.name)
			case <-time.After(2 * time.Second):
				_ = cmd.Process.Kill()
				t.Fatalf("Minder gRPC context was not cancelled on %s in HTTP mode", tc.name)
			}

			// 2. HTTP server subprocess must exit cleanly with code 0 promptly
			select {
			case waitErr := <-waitCh:
				require.NoError(t, waitErr, "expected clean exit code 0 on %s in HTTP mode; stderr: %s", tc.name, stderrBuf.String())
				assert.Less(t, time.Since(sigStart), 500*time.Millisecond,
					"HTTP subprocess should exit promptly on %s", tc.name)
			case <-time.After(2 * time.Second):
				_ = cmd.Process.Kill()
				t.Fatalf("minder-mcp HTTP server stayed alive after %s; stderr: %s", tc.name, stderrBuf.String())
			}
			assert.NotContains(t, stderrBuf.String(), "Failed to start server")
			assert.NotContains(t, stderrBuf.String(), "context deadline exceeded")

			// 3. Subsequent TCP connections to MCP_PORT must be refused
			conn, dialErr := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", httpPort), 200*time.Millisecond)
			if conn != nil {
				_ = conn.Close()
			}
			require.Error(t, dialErr, "expected TCP listener on port %d to be closed after %s", httpPort, tc.name)
		})
	}
}

func TestHTTPSubprocessPreconnectIdleShutdown(t *testing.T) {
	t.Parallel()

	binPath := sharedTestBinary(t)

	signals := []struct {
		name string
		sig  os.Signal
	}{
		{name: "SIGTERM", sig: syscall.SIGTERM},
		{name: "SIGINT", sig: os.Interrupt},
	}

	for _, tc := range signals {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			subCtx, subCancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer subCancel()

			httpPort := reserveFreeTCPPort(t)
			addr := fmt.Sprintf("127.0.0.1:%d", httpPort)
			mcpURL := fmt.Sprintf("http://%s/mcp", addr)

			var stderrBuf syncBuffer
			cmd := exec.Command(binPath)
			cmd.Stderr = &stderrBuf
			cmd.Env = []string{
				"PATH=" + os.Getenv("PATH"),
				"MINDER_SERVER_HOST=127.0.0.1",
				"MINDER_SERVER_PORT=443",
				"MINDER_INSECURE=true",
				fmt.Sprintf("MCP_PORT=%d", httpPort),
				"LOG_LEVEL=info",
			}
			require.NoError(t, cmd.Start())

			waitCh := make(chan error, 1)
			go func() {
				waitCh <- cmd.Wait()
			}()
			t.Cleanup(func() {
				if cmd.Process != nil {
					_ = cmd.Process.Kill()
				}
			})

			httpClient := &http.Client{Timeout: 2 * time.Second}
			initBody := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2026-07-28","capabilities":{},"clientInfo":{"name":"preconnect-probe","version":"1.0"}}}`
			var ready bool
			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				req, reqErr := http.NewRequestWithContext(subCtx, http.MethodPost, mcpURL, bytes.NewBufferString(initBody))
				require.NoError(t, reqErr)
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Accept", "application/json, text/event-stream")

				resp, doErr := httpClient.Do(req)
				if doErr == nil {
					_ = resp.Body.Close()
					if resp.StatusCode == http.StatusOK {
						ready = true
						break
					}
				}
				time.Sleep(15 * time.Millisecond)
			}
			require.True(t, ready, "HTTP server did not become ready; stderr: %s", stderrBuf.String())
			httpClient.CloseIdleConnections()

			// Open a raw TCP preconnection that sends zero HTTP bytes (http.StateNew) with no active work
			preConn, err := net.DialTimeout("tcp", addr, 2*time.Second)
			require.NoError(t, err)
			defer func() { _ = preConn.Close() }()
			time.Sleep(25 * time.Millisecond)

			sigStart := time.Now()
			require.NoError(t, cmd.Process.Signal(tc.sig))

			select {
			case waitErr := <-waitCh:
				require.NoError(t, waitErr,
					"expected exit code 0 on %s with unread TCP preconnection; stderr: %s",
					tc.name, stderrBuf.String())
				assert.Less(t, time.Since(sigStart), 500*time.Millisecond,
					"unread TCP preconnection must not delay %s shutdown by 5s", tc.name)
			case <-time.After(2 * time.Second):
				_ = cmd.Process.Kill()
				t.Fatalf("HTTP shutdown stalled on unread TCP preconnection after %s; stderr: %s",
					tc.name, stderrBuf.String())
			}

			stderrOut := stderrBuf.String()
			assert.NotContains(t, stderrOut, "Failed to start server")
			assert.NotContains(t, stderrOut, "context deadline exceeded")
		})
	}
}

func TestHTTPSubprocessPartialRequestShutdown(t *testing.T) {
	t.Parallel()

	binPath := sharedTestBinary(t)

	cases := []struct {
		name    string
		payload string
	}{
		{
			name:    "partial_headers_StateActive",
			payload: "POST /mcp HTTP/1.1\r\nHost: 127.0.0.1\r\nContent-Type: application/json\r\n",
		},
		{
			name: "partial_body_inside_ServeHTTP",
			payload: "POST /mcp HTTP/1.1\r\n" +
				"Host: 127.0.0.1\r\n" +
				"Content-Type: application/json\r\n" +
				"Accept: application/json, text/event-stream\r\n" +
				"Content-Length: 4096\r\n\r\n{",
		},
	}

	signals := []struct {
		name string
		sig  os.Signal
	}{
		{name: "SIGTERM", sig: syscall.SIGTERM},
		{name: "SIGINT", sig: os.Interrupt},
	}

	for _, sc := range cases {
		for _, tc := range signals {
			t.Run(sc.name+"_"+tc.name, func(t *testing.T) {
				t.Parallel()

				subCtx, subCancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer subCancel()

				httpPort := reserveFreeTCPPort(t)
				addr := fmt.Sprintf("127.0.0.1:%d", httpPort)
				mcpURL := fmt.Sprintf("http://%s/mcp", addr)

				var stderrBuf syncBuffer
				cmd := exec.Command(binPath)
				cmd.Stderr = &stderrBuf
				cmd.Env = []string{
					"PATH=" + os.Getenv("PATH"),
					"MINDER_SERVER_HOST=127.0.0.1",
					"MINDER_SERVER_PORT=443",
					"MINDER_INSECURE=true",
					fmt.Sprintf("MCP_PORT=%d", httpPort),
					"LOG_LEVEL=info",
				}
				require.NoError(t, cmd.Start())

				waitCh := make(chan error, 1)
				go func() {
					waitCh <- cmd.Wait()
				}()
				t.Cleanup(func() {
					if cmd.Process != nil {
						_ = cmd.Process.Kill()
					}
				})

				httpClient := &http.Client{Timeout: 2 * time.Second}
				initBody := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2026-07-28","capabilities":{},"clientInfo":{"name":"partial-probe","version":"1.0"}}}`
				var ready bool
				deadline := time.Now().Add(5 * time.Second)
				for time.Now().Before(deadline) {
					req, reqErr := http.NewRequestWithContext(subCtx, http.MethodPost, mcpURL, bytes.NewBufferString(initBody))
					require.NoError(t, reqErr)
					req.Header.Set("Content-Type", "application/json")
					req.Header.Set("Accept", "application/json, text/event-stream")

					resp, doErr := httpClient.Do(req)
					if doErr == nil {
						_ = resp.Body.Close()
						if resp.StatusCode == http.StatusOK {
							ready = true
							break
						}
					}
					time.Sleep(15 * time.Millisecond)
				}
				require.True(t, ready, "HTTP server did not become ready; stderr: %s", stderrBuf.String())
				httpClient.CloseIdleConnections()

				// Open TCP connection and send partial headers or partial POST body
				partialConn, err := net.DialTimeout("tcp", addr, 2*time.Second)
				require.NoError(t, err)
				defer func() { _ = partialConn.Close() }()
				_, err = io.WriteString(partialConn, sc.payload)
				require.NoError(t, err)
				time.Sleep(25 * time.Millisecond)

				sigStart := time.Now()
				require.NoError(t, cmd.Process.Signal(tc.sig))

				select {
				case waitErr := <-waitCh:
					require.NoError(t, waitErr,
						"expected exit code 0 on %s (%s); stderr: %s",
						tc.name, sc.name, stderrBuf.String())
					assert.Less(t, time.Since(sigStart), 1500*time.Millisecond,
						"%s must not delay %s shutdown", sc.name, tc.name)
				case <-time.After(3 * time.Second):
					_ = cmd.Process.Kill()
					t.Fatalf("HTTP shutdown stalled on %s after %s; stderr: %s",
						sc.name, tc.name, stderrBuf.String())
				}

				stderrOut := stderrBuf.String()
				assert.NotContains(t, stderrOut, "Failed to start server")
				assert.NotContains(t, stderrOut, "context deadline exceeded")
			})
		}
	}
}

func TestHTTPShutdownPreservesCompletedInitializeResponse(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name              string
		body              string
		headers           map[string]string
		expectSessionHdr  bool
		expectFieldInBody string
	}{
		{
			name: "initialize_2025-11-25",
			body: `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"shutdown-race-client","version":"1.0"}}}`,
			headers: map[string]string{
				"Content-Type": "application/json",
				"Accept":       "application/json, text/event-stream",
			},
			expectSessionHdr:  true,
			expectFieldInBody: `"minder-mcp"`,
		},
		{
			name: "server_discover_2026-07-28",
			body: `{"jsonrpc":"2.0","id":1,"method":"server/discover","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`,
			headers: map[string]string{
				"Content-Type":         "application/json",
				"Accept":               "application/json, text/event-stream",
				"MCP-Protocol-Version": "2026-07-28",
				"Mcp-Method":           "server/discover",
			},
			expectSessionHdr:  false,
			expectFieldInBody: `"2026-07-28"`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			serverCtx, triggerShutdown := context.WithCancel(context.Background())
			defer triggerShutdown()

			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			cfg := &config.Config{
				Minder: config.MinderConfig{
					AuthToken: "test-token",
					Host:      "localhost",
					Port:      443,
				},
				MCP: config.MCPConfig{
					EndpointPath: "/mcp",
				},
			}

			mcpServer := newMCPServerWithShutdown(serverCtx, cfg, logger, nil)
			tl := tools.New(cfg, logger)
			defer tl.Close()
			tl.Register(mcpServer)
			resources.New(logger).Register(mcpServer)

			innerHandler := newHTTPHandler(cfg, logger, mcpServer)
			connTracker := newHTTPConnTracker()

			// Deterministically trigger shutdown AFTER innerHandler wrote the HTTP 200
			// JSON result to w, BEFORE connTracker.WrapHandler returns to net/http.
			hookedHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				innerHandler.ServeHTTP(w, r)
				triggerShutdown()
				deadline := time.Now().Add(time.Second)
				for !connTracker.isClosing() && time.Now().Before(deadline) {
					time.Sleep(time.Millisecond)
				}
			})

			httpPort := reserveFreeTCPPort(t)
			srv := &http.Server{
				Addr:              fmt.Sprintf("127.0.0.1:%d", httpPort),
				Handler:           connTracker.WrapHandler(hookedHandler),
				ReadHeaderTimeout: 10 * time.Second,
				ConnState:         connTracker.OnConnState,
				ConnContext:       connTracker.ConnContext,
				BaseContext: func(_ net.Listener) context.Context {
					return serverCtx
				},
			}

			listening := make(chan struct{})
			runErrCh := make(chan error, 1)
			go func() {
				runErrCh <- runHTTP(serverCtx, srv, connTracker, func() {
					close(listening)
				})
			}()

			select {
			case <-listening:
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for runHTTP listener")
			}

			reqCtx, cancelReq := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancelReq()

			req, err := http.NewRequestWithContext(
				reqCtx,
				http.MethodPost,
				fmt.Sprintf("http://127.0.0.1:%d/mcp", httpPort),
				bytes.NewBufferString(tc.body),
			)
			require.NoError(t, err)
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}

			resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
			require.NoError(t, err)
			rawBody, readErr := io.ReadAll(resp.Body)
			_ = resp.Body.Close()

			require.NoError(t, readErr, "completed response must not return unexpected EOF during shutdown")
			assert.Equal(t, http.StatusOK, resp.StatusCode)
			require.NotEmpty(t, rawBody, "completed response body must not be truncated during shutdown")

			var rpcResp map[string]any
			require.NoError(t, json.Unmarshal(rawBody, &rpcResp), "invalid JSON body: %q", string(rawBody))
			assert.Equal(t, "2.0", rpcResp["jsonrpc"])
			assert.NotNil(t, rpcResp["result"])
			assert.Contains(t, string(rawBody), tc.expectFieldInBody)
			if tc.expectSessionHdr {
				assert.NotEmpty(t, resp.Header.Get("Mcp-Session-Id"))
			}

			select {
			case runErr := <-runErrCh:
				require.NoError(t, runErr)
			case <-time.After(2 * time.Second):
				t.Fatal("runHTTP did not exit cleanly after shutdown")
			}
		})
	}
}
