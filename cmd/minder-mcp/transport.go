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
	"slices"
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

type rpcEnvelope struct {
	Method string `json:"method"`
	Params struct {
		Meta map[string]any `json:"_meta"`
	} `json:"params"`
}

func anyEnvelopeMatches(body []byte, pred func(rpcEnvelope) bool) bool {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return false
	}
	if trimmed[0] == '{' {
		var env rpcEnvelope
		if json.Unmarshal(trimmed, &env) == nil {
			return pred(env)
		}
		return false
	}
	if trimmed[0] == '[' {
		var batch []rpcEnvelope
		if json.Unmarshal(trimmed, &batch) == nil {
			for _, env := range batch {
				if pred(env) {
					return true
				}
			}
		}
	}
	return false
}

func isModernOrDiscoverPayload(header http.Header, body []byte) bool {
	if header.Get(mcpProtocolVersionHeader) >= protocolVersionModern {
		return true
	}
	return anyEnvelopeMatches(body, func(env rpcEnvelope) bool {
		if env.Method == "server/discover" || env.Method == "subscriptions/listen" {
			return true
		}
		if env.Params.Meta != nil {
			if v, ok := env.Params.Meta[mcp.MetaKeyProtocolVersion].(string); ok && v != "" {
				return true
			}
		}
		return false
	})
}

func isLegacyInitializePayload(body []byte) bool {
	return anyEnvelopeMatches(body, func(env rpcEnvelope) bool {
		return env.Method == "initialize"
	})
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

type initializeSessionHeaderWriter struct {
	http.ResponseWriter
	sessionID   string
	wroteHeader bool
}

func (w *initializeSessionHeaderWriter) WriteHeader(statusCode int) {
	if !w.wroteHeader {
		w.wroteHeader = true
		if statusCode >= 200 && statusCode < 300 && w.Header().Get(mcpSessionIDHeader) == "" {
			w.Header().Set(mcpSessionIDHeader, w.sessionID)
		}
	}
	w.ResponseWriter.WriteHeader(statusCode)
}

func (w *initializeSessionHeaderWriter) Write(b []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(b)
}

func (w *initializeSessionHeaderWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *initializeSessionHeaderWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// mcpTransportHandler serves both modern sessionless MCP (2026-07-28+) and legacy
// Mcp-Session-Id clients statelessly across replicas with zero retained idle-session
// state, 30s GET SSE heartbeats, and immediate gRPC cancellation on HTTP disconnect.
type mcpTransportHandler struct {
	cfg               *config.Config
	statelessHandler  *mcp.StreamableHTTPHandler
	heartbeatInterval time.Duration

	streamsMu   sync.Mutex
	openStreams map[string]map[uint64]context.CancelFunc
	nextStream  uint64
	pingSeq     atomic.Int64
}

func newMCPTransportHandler(
	cfg *config.Config,
	logger *slog.Logger,
	mcpServer *mcp.Server,
	heartbeatInterval time.Duration,
) *mcpTransportHandler {
	stateless := mcp.NewStreamableHTTPHandler(
		func(_ *http.Request) *mcp.Server {
			return mcpServer
		},
		&mcp.StreamableHTTPOptions{
			Stateless:                    true,
			JSONResponse:                 true,
			Logger:                       logger,
			DisableLocalhostProtection:   cfg.MCP.DisableLocalhostProtection,
			PropagateRequestCancellation: true,
		},
	)

	return &mcpTransportHandler{
		cfg:               cfg,
		statelessHandler:  stateless,
		heartbeatInterval: heartbeatInterval,
		openStreams:       make(map[string]map[uint64]context.CancelFunc),
	}
}

func (h *mcpTransportHandler) registerOpenStream(sessionID string, cancel context.CancelFunc) uint64 {
	h.streamsMu.Lock()
	defer h.streamsMu.Unlock()
	h.nextStream++
	id := h.nextStream
	bySession := h.openStreams[sessionID]
	if bySession == nil {
		bySession = make(map[uint64]context.CancelFunc)
		h.openStreams[sessionID] = bySession
	}
	bySession[id] = cancel
	return id
}

func (h *mcpTransportHandler) unregisterOpenStream(sessionID string, streamID uint64) {
	h.streamsMu.Lock()
	defer h.streamsMu.Unlock()
	bySession, ok := h.openStreams[sessionID]
	if !ok {
		return
	}
	delete(bySession, streamID)
	if len(bySession) == 0 {
		delete(h.openStreams, sessionID)
	}
}

func (h *mcpTransportHandler) closeOpenStreams(sessionID string) {
	h.streamsMu.Lock()
	bySession := h.openStreams[sessionID]
	delete(h.openStreams, sessionID)
	h.streamsMu.Unlock()

	for _, cancel := range bySession {
		cancel()
	}
}

func (h *mcpTransportHandler) openStreamSessionCount() int {
	h.streamsMu.Lock()
	defer h.streamsMu.Unlock()
	return len(h.openStreams)
}

func (h *mcpTransportHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !h.cfg.MCP.DisableLocalhostProtection && rejectLocalhostRebinding(w, r) {
		return
	}

	// Modern protocol (>= 2026-07-28) has no GET/DELETE session endpoints;
	// delegate non-POST requests directly to statelessHandler (405 + Allow: POST),
	// and also let statelessHandler reject unsupported legacy protocol headers (400).
	if r.Method != http.MethodPost {
		pv := r.Header.Get(mcpProtocolVersionHeader)
		if pv >= protocolVersionModern || (pv != "" && !slices.Contains(mcp.SupportedProtocolVersions(), pv)) {
			h.statelessHandler.ServeHTTP(w, r)
			return
		}
	}

	switch r.Method {
	case http.MethodPost:
		h.servePOST(w, r)
	case http.MethodGet:
		h.serveGET(w, r)
	case http.MethodDelete:
		h.serveDELETE(w, r)
	default:
		w.Header().Set("Allow", "GET, POST, DELETE")
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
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

	// Modern >= 2026-07-28 requests and server/discover run directly via statelessHandler.
	if isModernOrDiscoverPayload(r.Header, body) {
		h.statelessHandler.ServeHTTP(w, r)
		return
	}

	sessionID := r.Header.Get(mcpSessionIDHeader)
	if sessionID != "" {
		if !isValidSessionIDFormat(sessionID) {
			http.Error(w, "session not found", http.StatusNotFound)
			return
		}
		r.Header.Del(mcpSessionIDHeader)
		h.statelessHandler.ServeHTTP(w, r)
		return
	}

	if isLegacyInitializePayload(body) {
		iw := &initializeSessionHeaderWriter{
			ResponseWriter: w,
			sessionID:      generateSessionID(),
		}
		h.statelessHandler.ServeHTTP(iw, r)
		return
	}

	h.statelessHandler.ServeHTTP(w, r)
}

func (h *mcpTransportHandler) serveGET(w http.ResponseWriter, r *http.Request) {
	if !acceptsEventStream(r.Header.Values("Accept")) {
		http.Error(w, "Accept must contain 'text/event-stream' for GET requests", http.StatusBadRequest)
		return
	}

	sessionID := r.Header.Get(mcpSessionIDHeader)
	if sessionID == "" {
		http.Error(w, "Bad Request: GET requires an Mcp-Session-Id header", http.StatusBadRequest)
		return
	}
	if !isValidSessionIDFormat(sessionID) {
		http.Error(w, "session not found", http.StatusNotFound)
		return
	}

	streamCtx, cancelStream := context.WithCancel(r.Context())
	streamID := h.registerOpenStream(sessionID, cancelStream)
	defer func() {
		h.unregisterOpenStream(sessionID, streamID)
		cancelStream()
	}()

	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprint(w, ": ok\n\n")
	rc := http.NewResponseController(w)
	_ = rc.Flush()

	if h.heartbeatInterval <= 0 {
		<-streamCtx.Done()
		return
	}

	ticker := time.NewTicker(h.heartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-streamCtx.Done():
			return
		case <-ticker.C:
			id := h.pingSeq.Add(1)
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
		http.Error(w, "Bad Request: DELETE requires an Mcp-Session-Id header", http.StatusBadRequest)
		return
	}
	if !isValidSessionIDFormat(sessionID) {
		http.Error(w, "session not found", http.StatusNotFound)
		return
	}

	h.closeOpenStreams(sessionID)
	w.WriteHeader(http.StatusNoContent)
}
