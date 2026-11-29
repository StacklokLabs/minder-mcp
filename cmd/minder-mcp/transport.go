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
	"mime"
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
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Result  json.RawMessage `json:"result"`
	Error   json.RawMessage `json:"error"`
	Params  struct {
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

func stripInternalMetaFromObj(obj map[string]json.RawMessage) bool {
	rawParams, ok := obj["params"]
	if !ok {
		return false
	}
	var paramsMap map[string]json.RawMessage
	if json.Unmarshal(rawParams, &paramsMap) != nil {
		return false
	}
	rawMeta, ok := paramsMap["_meta"]
	if !ok {
		return false
	}
	var metaMap map[string]json.RawMessage
	if json.Unmarshal(rawMeta, &metaMap) != nil {
		return false
	}
	if _, exists := metaMap[middleware.InternalCallMetaKey]; !exists {
		return false
	}
	delete(metaMap, middleware.InternalCallMetaKey)
	if len(metaMap) == 0 {
		delete(paramsMap, "_meta")
	} else if b, err := json.Marshal(metaMap); err == nil {
		paramsMap["_meta"] = b
	}
	if b, err := json.Marshal(paramsMap); err == nil {
		obj["params"] = b
	}
	return true
}

func sanitizeClientInternalMeta(body []byte) []byte {
	if !bytes.Contains(body, []byte(middleware.InternalCallMetaKey)) {
		return body
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return body
	}
	if trimmed[0] == '{' {
		var obj map[string]json.RawMessage
		if json.Unmarshal(trimmed, &obj) == nil && stripInternalMetaFromObj(obj) {
			if out, err := json.Marshal(obj); err == nil {
				return out
			}
		}
		return body
	}
	if trimmed[0] == '[' {
		var batch []map[string]json.RawMessage
		if json.Unmarshal(trimmed, &batch) == nil {
			changed := false
			for _, obj := range batch {
				if stripInternalMetaFromObj(obj) {
					changed = true
				}
			}
			if changed {
				if out, err := json.Marshal(batch); err == nil {
					return out
				}
			}
		}
	}
	return body
}

func methodAllowsMissingParams(method string) bool {
	switch method {
	case "ping", "prompts/list", "tools/list", "resources/list", "resources/templates/list":
		return true
	default:
		return false
	}
}

func injectInternalCallMeta(method string, obj map[string]json.RawMessage, callToken string) bool {
	tokenJSON, err := json.Marshal(callToken)
	if err != nil {
		return false
	}
	rawParams, hasParams := obj["params"]
	trimmedParams := bytes.TrimSpace(rawParams)
	var paramsMap map[string]json.RawMessage
	if !hasParams || len(trimmedParams) == 0 || bytes.Equal(trimmedParams, []byte("null")) {
		if !methodAllowsMissingParams(method) {
			return false
		}
		paramsMap = make(map[string]json.RawMessage)
	} else if trimmedParams[0] == '{' {
		if json.Unmarshal(trimmedParams, &paramsMap) != nil {
			return false
		}
	} else {
		// Leave invalid non-object params untouched so go-sdk rejects them.
		return false
	}

	metaMap := make(map[string]json.RawMessage)
	if rawMeta, hasMeta := paramsMap["_meta"]; hasMeta {
		trimmedMeta := bytes.TrimSpace(rawMeta)
		if len(trimmedMeta) > 0 && !bytes.Equal(trimmedMeta, []byte("null")) {
			if json.Unmarshal(trimmedMeta, &metaMap) != nil {
				return false
			}
		}
	}
	metaMap[middleware.InternalCallMetaKey] = tokenJSON
	metaBytes, err := json.Marshal(metaMap)
	if err != nil {
		return false
	}
	paramsMap["_meta"] = metaBytes
	paramsBytes, err := json.Marshal(paramsMap)
	if err != nil {
		return false
	}
	obj["params"] = paramsBytes
	return true
}

type preparedLegacyCall struct {
	canonicalID string
	rawID       json.RawMessage
	metaToken   string
	cancel      context.CancelFunc
}

func instrumentCallObject(parentCtx context.Context, obj map[string]json.RawMessage) (preparedLegacyCall, string, bool) {
	var env rpcEnvelope
	rawObj, err := json.Marshal(obj)
	if err != nil || json.Unmarshal(rawObj, &env) != nil || env.JSONRPC != "2.0" {
		return preparedLegacyCall{}, "", false
	}
	if env.Method == "notifications/cancelled" && len(bytes.TrimSpace(env.ID)) == 0 {
		if cid, ok := canonicalizeRequestID(env.Params.RequestID); ok {
			return preparedLegacyCall{}, cid, false
		}
		return preparedLegacyCall{}, "", false
	}
	if env.Method == "" {
		return preparedLegacyCall{}, "", false
	}
	cid, ok := canonicalizeRequestID(env.ID)
	if !ok {
		return preparedLegacyCall{}, "", false
	}
	itemCtx, itemCancel := context.WithCancel(parentCtx)
	itemToken := middleware.RegisterRequestContext(itemCtx)
	// Even if params cannot carry _meta (e.g. invalid missing params), still return
	// canonicalID/rawID so duplicate in-flight ID detection works; go-sdk will validate params.
	if !injectInternalCallMeta(env.Method, obj, itemToken) {
		middleware.UnregisterRequestContext(itemToken)
		itemToken = ""
	}
	return preparedLegacyCall{
		canonicalID: cid,
		rawID:       bytes.TrimSpace(env.ID),
		metaToken:   itemToken,
		cancel:      itemCancel,
	}, "", true
}

func prepareSingleLegacyPayload(
	parentCtx context.Context,
	body, trimmed []byte,
) ([]byte, []preparedLegacyCall, []string) {
	var obj map[string]json.RawMessage
	if json.Unmarshal(trimmed, &obj) != nil {
		return body, nil, nil
	}
	var calls []preparedLegacyCall
	var cancelIDs []string
	call, cancelID, hasCall := instrumentCallObject(parentCtx, obj)
	if cancelID != "" {
		cancelIDs = append(cancelIDs, cancelID)
	}
	if hasCall {
		calls = append(calls, call)
		if call.metaToken != "" {
			if out, err := json.Marshal(obj); err == nil {
				return out, calls, cancelIDs
			}
		}
	}
	return body, calls, cancelIDs
}

func prepareBatchLegacyPayload(
	parentCtx context.Context,
	body, trimmed []byte,
) ([]byte, []preparedLegacyCall, []string) {
	var batch []map[string]json.RawMessage
	if json.Unmarshal(trimmed, &batch) != nil || len(batch) == 0 {
		return body, nil, nil
	}
	var calls []preparedLegacyCall
	var cancelIDs []string
	instrumentedAny := false
	for _, obj := range batch {
		call, cancelID, hasCall := instrumentCallObject(parentCtx, obj)
		if cancelID != "" {
			cancelIDs = append(cancelIDs, cancelID)
		}
		if hasCall {
			calls = append(calls, call)
			if call.metaToken != "" {
				instrumentedAny = true
			}
		}
	}
	if instrumentedAny {
		if out, err := json.Marshal(batch); err == nil {
			return out, calls, cancelIDs
		}
	}
	return body, calls, cancelIDs
}

func prepareLegacySessionPayload(
	parentCtx context.Context,
	body []byte,
) (rewritten []byte, calls []preparedLegacyCall, cancelIDs []string) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return body, nil, nil
	}
	switch trimmed[0] {
	case '{':
		return prepareSingleLegacyPayload(parentCtx, body, trimmed)
	case '[':
		return prepareBatchLegacyPayload(parentCtx, body, trimmed)
	default:
		return body, nil, nil
	}
}

func acceptsStreamablePOST(values []string) bool {
	var jsonOK, streamOK bool
	for _, val := range values {
		for _, part := range strings.Split(val, ",") {
			media, _, _ := strings.Cut(strings.TrimSpace(part), ";")
			switch strings.ToLower(strings.TrimSpace(media)) {
			case "application/json", "application/*":
				jsonOK = true
			case "text/event-stream", "text/*":
				streamOK = true
			case "*/*":
				jsonOK = true
				streamOK = true
			}
		}
	}
	return jsonOK && streamOK
}

func hasValidStreamablePOSTHeaders(header http.Header) bool {
	mt, _, err := mime.ParseMediaType(header.Get("Content-Type"))
	if err != nil || mt != "application/json" {
		return false
	}
	if !acceptsStreamablePOST(header.Values("Accept")) {
		return false
	}
	if len(header.Values("Last-Event-ID")) > 0 {
		return false
	}
	pv := header.Get(mcpProtocolVersionHeader)
	return pv == "" || slices.Contains(mcp.SupportedProtocolVersions(), pv)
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

type statusCapturingWriter struct {
	http.ResponseWriter
	statusCode  int
	wroteHeader bool
}

func (w *statusCapturingWriter) WriteHeader(statusCode int) {
	if !w.wroteHeader {
		w.wroteHeader = true
		w.statusCode = statusCode
	}
	w.ResponseWriter.WriteHeader(statusCode)
}

func (w *statusCapturingWriter) Write(b []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(b)
}

func (w *statusCapturingWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *statusCapturingWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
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
	activeCalls map[activeCallKey]context.CancelFunc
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
			Stateless:                  true,
			JSONResponse:               true,
			Logger:                     logger,
			DisableLocalhostProtection: cfg.MCP.DisableLocalhostProtection,
			// mcpTransportHandler strictly enforces mcp.DefaultMaxRequestBodyBytes (4 MiB)
			// on the raw client POST body in readBoundedBody before injecting internal
			// per-call _meta tokens, so disable a second 4 MiB check on the rewritten body.
			MaxRequestBodyBytes:          -1,
			PropagateRequestCancellation: true,
		},
	)

	return &mcpTransportHandler{
		cfg:               cfg,
		statelessHandler:  stateless,
		heartbeatInterval: heartbeatInterval,
		openStreams:       make(map[string]map[uint64]context.CancelFunc),
		activeCalls:       make(map[activeCallKey]context.CancelFunc),
	}
}

// tryRegisterActiveCalls atomically checks that none of calls collide with an
// already-in-flight request ID in sessionKey (or with another item in the same
// batch) and registers all of them if valid. On collision, nothing is registered
// and the offending raw JSON-RPC id is returned.
func (h *mcpTransportHandler) tryRegisterActiveCalls(
	sessionKey string,
	calls []preparedLegacyCall,
) (json.RawMessage, bool) {
	h.callsMu.Lock()
	defer h.callsMu.Unlock()

	seenInBatch := make(map[string]struct{}, len(calls))
	for _, c := range calls {
		if _, dupBatch := seenInBatch[c.canonicalID]; dupBatch {
			return c.rawID, false
		}
		seenInBatch[c.canonicalID] = struct{}{}

		key := activeCallKey{sessionKey: sessionKey, requestID: c.canonicalID}
		if _, exists := h.activeCalls[key]; exists {
			return c.rawID, false
		}
	}

	for _, c := range calls {
		key := activeCallKey{sessionKey: sessionKey, requestID: c.canonicalID}
		h.activeCalls[key] = c.cancel
	}
	return nil, true
}

func (h *mcpTransportHandler) unregisterActiveCalls(sessionKey string, calls []preparedLegacyCall) {
	h.callsMu.Lock()
	defer h.callsMu.Unlock()
	for _, c := range calls {
		delete(h.activeCalls, activeCallKey{sessionKey: sessionKey, requestID: c.canonicalID})
	}
}

func (h *mcpTransportHandler) cancelActiveCalls(sessionKey string, cancelIDs []string) {
	var toCancel []context.CancelFunc
	h.callsMu.Lock()
	for _, cid := range cancelIDs {
		key := activeCallKey{sessionKey: sessionKey, requestID: cid}
		if fn, ok := h.activeCalls[key]; ok && fn != nil {
			toCancel = append(toCancel, fn)
		}
	}
	h.callsMu.Unlock()

	for _, fn := range toCancel {
		fn()
	}
}

func writeDuplicateRequestIDError(w http.ResponseWriter, rawID json.RawMessage) {
	var idVal any
	_ = json.Unmarshal(rawID, &idVal)
	payload, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      idVal,
		"error": map[string]any{
			"code":    -32600,
			"message": fmt.Sprintf("duplicate in-flight request ID %v", idVal),
		},
	})
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	_, _ = w.Write(payload)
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
			if r.Body != nil {
				_ = r.Body.Close()
			}
			r = r.Clone(r.Context())
			r.Body = http.NoBody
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

func bindHTTPDisconnectContext(r *http.Request, onValidated func()) func() {
	r.Header.Del(middleware.InternalRequestIDHeader)
	internalReqID := middleware.RegisterRequestContextWithHook(r.Context(), onValidated)
	r.Header.Set(middleware.InternalRequestIDHeader, internalReqID)
	return func() {
		middleware.UnregisterRequestContext(internalReqID)
	}
}

func (h *mcpTransportHandler) serveLegacySessionPOST(
	w http.ResponseWriter,
	r *http.Request,
	sessionID string,
	body []byte,
) {
	// Let go-sdk reject invalid HTTP POST headers (415 / 400) before any call or
	// cancellation state is touched.
	if !hasValidStreamablePOSTHeaders(r.Header) {
		r.Body = io.NopCloser(bytes.NewReader(body))
		h.statelessHandler.ServeHTTP(w, r)
		return
	}

	rewritten, calls, cancelIDs := prepareLegacySessionPayload(r.Context(), body)
	defer func() {
		for _, c := range calls {
			if c.metaToken != "" {
				middleware.UnregisterRequestContext(c.metaToken)
			}
			c.cancel()
		}
	}()

	// Pure notification or response POST (e.g. notifications/cancelled): let go-sdk
	// validate headers, protocol version, and every batch item first before cancelling.
	if len(calls) == 0 {
		cleanupHTTP := bindHTTPDisconnectContext(r, nil)
		defer cleanupHTTP()
		r.Body = io.NopCloser(bytes.NewReader(body))
		sw := &statusCapturingWriter{ResponseWriter: w}
		h.statelessHandler.ServeHTTP(sw, r)
		if len(cancelIDs) > 0 && sw.statusCode >= 200 && sw.statusCode < 300 {
			h.cancelActiveCalls(sessionID, cancelIDs)
		}
		return
	}

	// Atomically reject duplicate request IDs (intra-batch or already in flight on
	// this session) before registering anything or firing cancellations.
	if dupRawID, ok := h.tryRegisterActiveCalls(sessionID, calls); !ok {
		writeDuplicateRequestIDError(w, dupRawID)
		return
	}
	defer h.unregisterActiveCalls(sessionID, calls)

	// Defer mixed-batch cancellation until go-sdk validates the ENTIRE batch and
	// dispatches its first message into MCPAuthMiddleware.
	var onValidated func()
	if len(cancelIDs) > 0 {
		onValidated = func() {
			h.cancelActiveCalls(sessionID, cancelIDs)
		}
	}
	cleanupHTTP := bindHTTPDisconnectContext(r, onValidated)
	defer cleanupHTTP()

	r.Body = io.NopCloser(bytes.NewReader(rewritten))
	h.statelessHandler.ServeHTTP(w, r)
}

func (h *mcpTransportHandler) servePOST(w http.ResponseWriter, r *http.Request) {
	r = r.Clone(r.Context())
	body, ok := readBoundedBody(w, r)
	if !ok {
		return
	}
	body = sanitizeClientInternalMeta(body)
	r.Body = io.NopCloser(bytes.NewReader(body))

	// Modern >= 2026-07-28 requests and server/discover use stream disconnect for
	// cancellation and never share an activeCalls namespace across sessionless clients.
	if isModernOrDiscoverPayload(r.Header, body) {
		cleanupHTTP := bindHTTPDisconnectContext(r, nil)
		defer cleanupHTTP()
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
		h.serveLegacySessionPOST(w, r, sessionID, body)
		return
	}

	if isLegacyInitializePayload(body) {
		cleanupHTTP := bindHTTPDisconnectContext(r, nil)
		defer cleanupHTTP()
		iw := &initializeSessionHeaderWriter{
			ResponseWriter: w,
			sessionID:      generateSessionID(),
		}
		h.statelessHandler.ServeHTTP(iw, r)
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
