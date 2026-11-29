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
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Result json.RawMessage `json:"result"`
	Error  json.RawMessage `json:"error"`
	Params struct {
		RequestID json.RawMessage `json:"requestId"`
		Meta      map[string]any  `json:"_meta"`
	} `json:"params"`
}

func parseEnvelopes(body []byte) ([]rpcEnvelope, bool) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, false
	}
	if trimmed[0] == '{' {
		var env rpcEnvelope
		if json.Unmarshal(trimmed, &env) != nil {
			return nil, false
		}
		return []rpcEnvelope{env}, true
	}
	if trimmed[0] == '[' {
		var batch []rpcEnvelope
		if json.Unmarshal(trimmed, &batch) != nil || len(batch) == 0 {
			return nil, false
		}
		return batch, true
	}
	return nil, false
}

func anyEnvelopeMatches(body []byte, pred func(rpcEnvelope) bool) bool {
	envs, ok := parseEnvelopes(body)
	if !ok {
		return false
	}
	for _, env := range envs {
		if pred(env) {
			return true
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

func isJSONRPCResponseOnly(body []byte) bool {
	envs, ok := parseEnvelopes(body)
	if !ok {
		return false
	}
	for _, env := range envs {
		if env.Method != "" || len(bytes.TrimSpace(env.ID)) == 0 {
			return false
		}
		if len(bytes.TrimSpace(env.Result)) == 0 && len(bytes.TrimSpace(env.Error)) == 0 {
			return false
		}
	}
	return true
}

func canonicalizeRequestID(raw json.RawMessage) (string, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", false
	}
	if trimmed[0] == '"' {
		var s string
		if json.Unmarshal(trimmed, &s) != nil {
			return "", false
		}
		return "s:" + s, true
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var tok any
	if err := dec.Decode(&tok); err != nil {
		return "", false
	}
	num, ok := tok.(json.Number)
	if !ok {
		return "", false
	}
	if i, err := num.Int64(); err == nil {
		return fmt.Sprintf("n:%d", i), true
	}
	return "n:" + num.String(), true
}

func extractCallAndCancelIDs(body []byte) (callIDs, cancelIDs []string) {
	envs, ok := parseEnvelopes(body)
	if !ok {
		return nil, nil
	}
	for _, env := range envs {
		if env.Method == "notifications/cancelled" && len(bytes.TrimSpace(env.ID)) == 0 {
			if cid, ok := canonicalizeRequestID(env.Params.RequestID); ok {
				cancelIDs = append(cancelIDs, cid)
			}
			continue
		}
		if env.Method != "" {
			if cid, ok := canonicalizeRequestID(env.ID); ok {
				callIDs = append(callIDs, cid)
			}
		}
	}
	return callIDs, cancelIDs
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

type activeCallKey struct {
	sessionKey string
	requestID  string
}

// mcpTransportHandler serves both modern sessionless MCP (2026-07-28+) and legacy
// Mcp-Session-Id clients statelessly across replicas with zero retained idle-session
// state, 30s GET SSE heartbeats, and immediate gRPC cancellation on HTTP disconnect
// or explicit notifications/cancelled messages.
type mcpTransportHandler struct {
	cfg               *config.Config
	statelessHandler  *mcp.StreamableHTTPHandler
	heartbeatInterval time.Duration

	streamsMu   sync.Mutex
	openStreams map[string]map[uint64]context.CancelFunc
	nextStream  uint64
	pingSeq     atomic.Int64

	callsMu     sync.Mutex
	activeCalls map[activeCallKey]map[uint64]context.CancelFunc
	nextCall    uint64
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
		activeCalls:       make(map[activeCallKey]map[uint64]context.CancelFunc),
	}
}

func (h *mcpTransportHandler) registerActiveCalls(
	sessionKey string,
	callIDs []string,
	cancel context.CancelFunc,
) uint64 {
	h.callsMu.Lock()
	defer h.callsMu.Unlock()
	h.nextCall++
	token := h.nextCall
	for _, cid := range callIDs {
		key := activeCallKey{sessionKey: sessionKey, requestID: cid}
		byToken := h.activeCalls[key]
		if byToken == nil {
			byToken = make(map[uint64]context.CancelFunc)
			h.activeCalls[key] = byToken
		}
		byToken[token] = cancel
	}
	return token
}

func (h *mcpTransportHandler) unregisterActiveCalls(sessionKey string, callIDs []string, token uint64) {
	h.callsMu.Lock()
	defer h.callsMu.Unlock()
	for _, cid := range callIDs {
		key := activeCallKey{sessionKey: sessionKey, requestID: cid}
		byToken, ok := h.activeCalls[key]
		if !ok {
			continue
		}
		delete(byToken, token)
		if len(byToken) == 0 {
			delete(h.activeCalls, key)
		}
	}
}

func (h *mcpTransportHandler) cancelActiveCalls(sessionKey string, cancelIDs []string) {
	var toCancel []context.CancelFunc
	h.callsMu.Lock()
	for _, cid := range cancelIDs {
		key := activeCallKey{sessionKey: sessionKey, requestID: cid}
		for _, fn := range h.activeCalls[key] {
			toCancel = append(toCancel, fn)
		}
	}
	h.callsMu.Unlock()

	for _, fn := range toCancel {
		fn()
	}
}

func (h *mcpTransportHandler) activeCallCount() int {
	h.callsMu.Lock()
	defer h.callsMu.Unlock()
	return len(h.activeCalls)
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

func readBoundedBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	if r.Body == nil {
		return nil, true
	}
	limited := http.MaxBytesReader(w, r.Body, mcp.DefaultMaxRequestBodyBytes)
	body, err := io.ReadAll(limited)
	_ = r.Body.Close()
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			http.Error(w, fmt.Sprintf("request body exceeds %d bytes", mbe.Limit), http.StatusRequestEntityTooLarge)
			return nil, false
		}
		http.Error(w, "failed to read body", http.StatusBadRequest)
		return nil, false
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	return body, true
}

func (h *mcpTransportHandler) dispatchPOSTWithTracking(
	w http.ResponseWriter,
	r *http.Request,
	sessionKey string,
	body []byte,
) {
	callCtx, cancelCall := context.WithCancel(r.Context())
	defer cancelCall()

	r.Header.Del(middleware.InternalRequestIDHeader)
	internalReqID := middleware.RegisterRequestContext(callCtx)
	defer middleware.UnregisterRequestContext(internalReqID)
	r.Header.Set(middleware.InternalRequestIDHeader, internalReqID)

	callIDs, cancelIDs := extractCallAndCancelIDs(body)
	if len(cancelIDs) > 0 {
		h.cancelActiveCalls(sessionKey, cancelIDs)
	}
	if len(callIDs) > 0 {
		token := h.registerActiveCalls(sessionKey, callIDs, cancelCall)
		defer h.unregisterActiveCalls(sessionKey, callIDs, token)
	}

	h.statelessHandler.ServeHTTP(w, r)
}

func (h *mcpTransportHandler) servePOST(w http.ResponseWriter, r *http.Request) {
	r = r.Clone(r.Context())
	body, ok := readBoundedBody(w, r)
	if !ok {
		return
	}

	// Modern >= 2026-07-28 requests and server/discover run directly via statelessHandler.
	if isModernOrDiscoverPayload(r.Header, body) {
		h.dispatchPOSTWithTracking(w, r, "", body)
		return
	}

	sessionID := r.Header.Get(mcpSessionIDHeader)
	if sessionID != "" {
		if !isValidSessionIDFormat(sessionID) {
			http.Error(w, "session not found", http.StatusNotFound)
			return
		}
		r.Header.Del(mcpSessionIDHeader)
		h.dispatchPOSTWithTracking(w, r, sessionID, body)
		return
	}

	if isLegacyInitializePayload(body) {
		mintedSessionID := generateSessionID()
		iw := &initializeSessionHeaderWriter{
			ResponseWriter: w,
			sessionID:      mintedSessionID,
		}
		h.dispatchPOSTWithTracking(iw, r, mintedSessionID, body)
		return
	}

	if isJSONRPCResponseOnly(body) {
		h.statelessHandler.ServeHTTP(w, r)
		return
	}

	// Legacy non-initialize POST without Mcp-Session-Id returns 404 (matching main).
	http.Error(w, "session not found", http.StatusNotFound)
}

func (h *mcpTransportHandler) serveGET(w http.ResponseWriter, r *http.Request) {
	if !acceptsEventStream(r.Header.Values("Accept")) {
		http.Error(w, "Accept must contain 'text/event-stream' for GET requests", http.StatusBadRequest)
		return
	}

	sessionID := r.Header.Get(mcpSessionIDHeader)
	if sessionID == "" {
		// Standalone GET without Mcp-Session-Id opens an ephemeral SSE stream (matching main).
		sessionID = generateSessionID()
	} else if !isValidSessionIDFormat(sessionID) {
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
