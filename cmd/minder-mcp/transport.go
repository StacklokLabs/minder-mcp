package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/stacklok/minder-mcp/internal/config"
	"github.com/stacklok/minder-mcp/internal/middleware"
)

const (
	defaultHeartbeatInterval = 30 * time.Second
	mcpSessionIDHeader       = "Mcp-Session-Id"
	mcpProtocolVersionHeader = "MCP-Protocol-Version"
	protocolVersionModern    = "2026-07-28"
	sessionIDPrefix          = "mcp-session-"
)

func generateSessionID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	// RFC 4122 version 4 UUID bits
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%s%x-%x-%x-%x-%x",
		sessionIDPrefix, b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func isValidSessionIDFormat(id string) bool {
	if !strings.HasPrefix(id, sessionIDPrefix) {
		return false
	}
	u := id[len(sessionIDPrefix):]
	if len(u) != 36 || u[8] != '-' || u[13] != '-' || u[18] != '-' || u[23] != '-' {
		return false
	}
	hexPart := u[0:8] + u[9:13] + u[14:18] + u[19:23] + u[24:36]
	var decoded [16]byte
	_, err := hex.Decode(decoded[:], []byte(hexPart))
	return err == nil
}

type sessionState int

const (
	sessionInvalid sessionState = iota
	sessionTerminated
	sessionLocalActive
	sessionForeignActive
)

type sessionTracker struct {
	mu         sync.Mutex
	local      map[string]time.Time
	terminated map[string]time.Time
}

func newSessionTracker() *sessionTracker {
	return &sessionTracker{
		local:      make(map[string]time.Time),
		terminated: make(map[string]time.Time),
	}
}

func (t *sessionTracker) recordCreated(id string, now time.Time) {
	if id == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.local[id] = now
	delete(t.terminated, id)
	if len(t.terminated) > 1024 {
		cutoff := now.Add(-2 * time.Hour)
		for k, ts := range t.terminated {
			if ts.Before(cutoff) {
				delete(t.terminated, k)
			}
		}
	}
}

func (t *sessionTracker) markTerminated(id string, now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.local, id)
	t.terminated[id] = now
}

func (t *sessionTracker) classify(id string, now time.Time, timeout time.Duration) sessionState {
	if !isValidSessionIDFormat(id) {
		return sessionInvalid
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, dead := t.terminated[id]; dead {
		return sessionTerminated
	}
	if lastActive, ok := t.local[id]; ok {
		if timeout > 0 && now.Sub(lastActive) >= timeout {
			delete(t.local, id)
			t.terminated[id] = now
			return sessionTerminated
		}
		t.local[id] = now
		return sessionLocalActive
	}
	return sessionForeignActive
}

func isLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = strings.Trim(addr, "[]")
	}
	if host == "localhost" {
		return true
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	return ip.IsLoopback()
}

func rejectLocalhostRebinding(w http.ResponseWriter, r *http.Request) bool {
	localAddr, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
	if ok && localAddr != nil && isLoopbackAddr(localAddr.String()) && !isLoopbackAddr(r.Host) {
		http.Error(w, fmt.Sprintf("Forbidden: invalid Host header %q", r.Host), http.StatusForbidden)
		return true
	}
	return false
}

func findServerSession(mcpServer *mcp.Server, sessionID string) *mcp.ServerSession {
	for sess := range mcpServer.Sessions() {
		if sess.ID() == sessionID {
			return sess
		}
	}
	return nil
}

type rpcEnvelope struct {
	Method string `json:"method"`
	Params struct {
		Meta map[string]any `json:"_meta"`
	} `json:"params"`
}

func isModernOrDiscoverPayload(header http.Header, body []byte) bool {
	if header.Get(mcpProtocolVersionHeader) >= protocolVersionModern {
		return true
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return false
	}
	checkEnv := func(env rpcEnvelope) bool {
		if env.Method == "server/discover" || env.Method == "subscriptions/listen" {
			return true
		}
		if env.Params.Meta != nil {
			if v, ok := env.Params.Meta[mcp.MetaKeyProtocolVersion].(string); ok && v != "" {
				return true
			}
		}
		return false
	}
	if trimmed[0] == '{' {
		var env rpcEnvelope
		if json.Unmarshal(trimmed, &env) == nil {
			return checkEnv(env)
		}
		return false
	}
	if trimmed[0] == '[' {
		var batch []rpcEnvelope
		if json.Unmarshal(trimmed, &batch) == nil {
			for _, env := range batch {
				if checkEnv(env) {
					return true
				}
			}
		}
	}
	return false
}

func acceptsEventStream(values []string) bool {
	for _, val := range values {
		for _, part := range strings.Split(val, ",") {
			media, _, _ := strings.Cut(strings.TrimSpace(part), ";")
			switch strings.ToLower(strings.TrimSpace(media)) {
			case "text/event-stream", "text/*", "*/*":
				return true
			}
		}
	}
	return false
}

type sessionCapturingWriter struct {
	http.ResponseWriter
	onHeader func(sessionID string)
	captured bool
}

func (w *sessionCapturingWriter) recordOnce() {
	if w.captured {
		return
	}
	w.captured = true
	if sid := w.Header().Get(mcpSessionIDHeader); sid != "" && w.onHeader != nil {
		w.onHeader(sid)
	}
}

func (w *sessionCapturingWriter) WriteHeader(statusCode int) {
	w.recordOnce()
	w.ResponseWriter.WriteHeader(statusCode)
}

func (w *sessionCapturingWriter) Write(b []byte) (int, error) {
	w.recordOnce()
	return w.ResponseWriter.Write(b)
}

func (w *sessionCapturingWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *sessionCapturingWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// mcpTransportHandler coordinates stateful legacy sessions, stateless modern (2026-07-28+)
// requests, cross-replica session continuity, 30s GET SSE heartbeats, and immediate
// in-flight gRPC cancellation on client HTTP disconnect.
type mcpTransportHandler struct {
	cfg               *config.Config
	mcpServer         *mcp.Server
	statefulHandler   *mcp.StreamableHTTPHandler
	statelessHandler  *mcp.StreamableHTTPHandler
	sessions          *sessionTracker
	heartbeatInterval time.Duration
	foreignPingSeq    atomic.Int64
}

func newMCPTransportHandler(
	cfg *config.Config,
	logger *slog.Logger,
	mcpServer *mcp.Server,
	heartbeatInterval time.Duration,
) *mcpTransportHandler {
	getServer := func(_ *http.Request) *mcp.Server {
		return mcpServer
	}

	stateful := mcp.NewStreamableHTTPHandler(getServer, &mcp.StreamableHTTPOptions{
		Stateless:                    false,
		JSONResponse:                 true,
		Logger:                       logger,
		SessionTimeout:               cfg.MCP.SessionTimeout,
		DisableLocalhostProtection:   cfg.MCP.DisableLocalhostProtection,
		PropagateRequestCancellation: true,
	})

	stateless := mcp.NewStreamableHTTPHandler(getServer, &mcp.StreamableHTTPOptions{
		Stateless:                    true,
		JSONResponse:                 true,
		Logger:                       logger,
		DisableLocalhostProtection:   cfg.MCP.DisableLocalhostProtection,
		PropagateRequestCancellation: true,
	})

	return &mcpTransportHandler{
		cfg:               cfg,
		mcpServer:         mcpServer,
		statefulHandler:   stateful,
		statelessHandler:  stateless,
		sessions:          newSessionTracker(),
		heartbeatInterval: heartbeatInterval,
	}
}

func (h *mcpTransportHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !h.cfg.MCP.DisableLocalhostProtection && rejectLocalhostRebinding(w, r) {
		return
	}

	switch r.Method {
	case http.MethodPost:
		h.servePOST(w, r)
	case http.MethodGet:
		h.serveGET(w, r)
	case http.MethodDelete:
		h.serveDELETE(w, r)
	default:
		h.statefulHandler.ServeHTTP(w, r)
	}
}

func (h *mcpTransportHandler) servePOST(w http.ResponseWriter, r *http.Request) {
	// Bind MCP handler context cancellation to this HTTP request's lifetime.
	reqCtx, cancelReq := context.WithCancel(r.Context())
	defer cancelReq()

	r = r.Clone(reqCtx)
	r.Header.Del(middleware.InternalRequestIDHeader)
	internalReqID := middleware.RegisterRequestContext(reqCtx)
	defer middleware.UnregisterRequestContext(internalReqID)
	r.Header.Set(middleware.InternalRequestIDHeader, internalReqID)

	// Read bounded body once so we can inspect protocol/method and replay cleanly.
	var body []byte
	if r.Body != nil {
		limited := http.MaxBytesReader(w, r.Body, mcp.DefaultMaxRequestBodyBytes)
		var err error
		body, err = io.ReadAll(limited)
		_ = r.Body.Close()
		if err != nil {
			var mbe *http.MaxBytesError
			if errors.As(err, &mbe) {
				http.Error(w, fmt.Sprintf("request body exceeds %d bytes", mbe.Limit), http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(w, "failed to read body", http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
	}

	// Route modern >= 2026-07-28 requests and server/discover to the stateless handler.
	if isModernOrDiscoverPayload(r.Header, body) {
		h.statelessHandler.ServeHTTP(w, r)
		return
	}

	sessionID := r.Header.Get(mcpSessionIDHeader)
	if sessionID == "" {
		// Initial handshake or un-sessioned legacy call: capture newly minted session IDs.
		cw := &sessionCapturingWriter{
			ResponseWriter: w,
			onHeader: func(sid string) {
				h.sessions.recordCreated(sid, time.Now())
			},
		}
		h.statefulHandler.ServeHTTP(cw, r)
		return
	}

	switch h.sessions.classify(sessionID, time.Now(), h.cfg.MCP.SessionTimeout) {
	case sessionInvalid, sessionTerminated:
		http.Error(w, "session not found", http.StatusNotFound)
		return
	case sessionLocalActive:
		if findServerSession(h.mcpServer, sessionID) != nil {
			h.statefulHandler.ServeHTTP(w, r)
			return
		}
		// Fallback if internal session was closed while still within SessionTimeout.
		h.serveForeignPOST(w, r, body)
		return
	case sessionForeignActive:
		// Session was created on another replica behind a non-sticky load balancer.
		h.serveForeignPOST(w, r, body)
		return
	}
}

func (h *mcpTransportHandler) serveForeignPOST(w http.ResponseWriter, r *http.Request, body []byte) {
	cloned := r.Clone(r.Context())
	cloned.Header.Del(mcpSessionIDHeader)
	cloned.Body = io.NopCloser(bytes.NewReader(body))
	h.statelessHandler.ServeHTTP(w, cloned)
}

func (h *mcpTransportHandler) serveGET(w http.ResponseWriter, r *http.Request) {
	sessionID := r.Header.Get(mcpSessionIDHeader)
	if sessionID == "" {
		h.statefulHandler.ServeHTTP(w, r)
		return
	}

	switch h.sessions.classify(sessionID, time.Now(), h.cfg.MCP.SessionTimeout) {
	case sessionInvalid, sessionTerminated:
		http.Error(w, "session not found", http.StatusNotFound)
		return
	case sessionLocalActive:
		if sess := findServerSession(h.mcpServer, sessionID); sess != nil {
			stopHeartbeat := h.startSessionHeartbeat(r.Context(), sess)
			defer stopHeartbeat()
			h.statefulHandler.ServeHTTP(w, r)
			return
		}
		h.serveForeignGET(w, r)
	case sessionForeignActive:
		h.serveForeignGET(w, r)
	}
}

func (h *mcpTransportHandler) startSessionHeartbeat(reqCtx context.Context, sess *mcp.ServerSession) func() {
	if h.heartbeatInterval <= 0 {
		return func() {}
	}
	hbCtx, cancel := context.WithCancel(reqCtx)
	go func() {
		ticker := time.NewTicker(h.heartbeatInterval)
		defer ticker.Stop()
		for {
			select {
			case <-hbCtx.Done():
				return
			case <-ticker.C:
				pingCtx, pingCancel := context.WithTimeout(hbCtx, max(h.heartbeatInterval/2, 50*time.Millisecond))
				_ = sess.Ping(pingCtx, nil)
				pingCancel()
			}
		}
	}()
	return cancel
}

func (h *mcpTransportHandler) serveForeignGET(w http.ResponseWriter, r *http.Request) {
	if !acceptsEventStream(r.Header.Values("Accept")) {
		http.Error(w, "Accept must contain 'text/event-stream' for GET requests", http.StatusBadRequest)
		return
	}
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprint(w, ": ok\n\n")
	rc := http.NewResponseController(w)
	_ = rc.Flush()

	if h.heartbeatInterval <= 0 {
		<-r.Context().Done()
		return
	}

	ticker := time.NewTicker(h.heartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
			id := h.foreignPingSeq.Add(1)
			if _, err := fmt.Fprintf(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":%d,\"method\":\"ping\"}\n\n", id); err != nil {
				return
			}
			_ = rc.Flush()
		}
	}
}

func (h *mcpTransportHandler) serveDELETE(w http.ResponseWriter, r *http.Request) {
	sessionID := r.Header.Get(mcpSessionIDHeader)
	if sessionID == "" {
		h.statefulHandler.ServeHTTP(w, r)
		return
	}

	switch h.sessions.classify(sessionID, time.Now(), h.cfg.MCP.SessionTimeout) {
	case sessionInvalid, sessionTerminated:
		http.Error(w, "session not found", http.StatusNotFound)
		return
	case sessionLocalActive:
		h.sessions.markTerminated(sessionID, time.Now())
		if findServerSession(h.mcpServer, sessionID) != nil {
			h.statefulHandler.ServeHTTP(w, r)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case sessionForeignActive:
		h.sessions.markTerminated(sessionID, time.Now())
		w.WriteHeader(http.StatusNoContent)
	}
}
