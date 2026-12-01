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

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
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

// parseCanonicalRequestID decodes a raw JSON-RPC request ID using json.Number +
// jsonrpc.MakeID (matching go-sdk v1.9.0's jsonrpc.DecodeMessage and canceller)
// so integer IDs above 2^53 stay exact and equivalent numeric encodings (e.g.
// 1, 1.0, 1e0, or -0, 0, 0.0) normalize to identical jsonrpc.ID values.
func parseCanonicalRequestID(raw json.RawMessage) (jsonrpc.ID, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return jsonrpc.ID{}, false
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil || dec.More() {
		return jsonrpc.ID{}, false
	}
	id, err := jsonrpc.MakeID(v)
	if err != nil || !id.IsValid() {
		return jsonrpc.ID{}, false
	}
	return id, true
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

type legacyMethodSpec struct {
	notification    bool
	missingParamsOK bool
}

var legacyServerMethods = map[string]legacyMethodSpec{
	"completion/complete":              {notification: false, missingParamsOK: false},
	"initialize":                       {notification: false, missingParamsOK: false},
	"ping":                             {notification: false, missingParamsOK: true},
	"prompts/list":                     {notification: false, missingParamsOK: true},
	"prompts/get":                      {notification: false, missingParamsOK: false},
	"tools/list":                       {notification: false, missingParamsOK: true},
	"tools/call":                       {notification: false, missingParamsOK: false},
	"resources/list":                   {notification: false, missingParamsOK: true},
	"resources/templates/list":         {notification: false, missingParamsOK: true},
	"resources/read":                   {notification: false, missingParamsOK: false},
	"logging/setLevel":                 {notification: false, missingParamsOK: false},
	"resources/subscribe":              {notification: false, missingParamsOK: false},
	"resources/unsubscribe":            {notification: false, missingParamsOK: false},
	"notifications/cancelled":          {notification: true, missingParamsOK: true},
	"notifications/initialized":        {notification: true, missingParamsOK: true},
	"notifications/roots/list_changed": {notification: true, missingParamsOK: true},
	"notifications/progress":           {notification: true, missingParamsOK: false},
}

func methodAllowsMissingParams(method string) bool {
	spec, ok := legacyServerMethods[method]
	return ok && !spec.notification && spec.missingParamsOK
}

// isValidLegacyDecodedMessage mirrors go-sdk's checkRequest on decoded legacy
// JSON-RPC messages so a malformed sibling in a batch prevents any side effects.
func isValidLegacyDecodedMessage(msg jsonrpc.Message) bool {
	jreq, ok := msg.(*jsonrpc.Request)
	if !ok {
		_, isResp := msg.(*jsonrpc.Response)
		return isResp
	}
	spec, known := legacyServerMethods[jreq.Method]
	if !known {
		return false
	}
	if spec.notification && jreq.IsCall() {
		return false
	}
	if !spec.notification && !jreq.IsCall() {
		return false
	}
	if !spec.missingParamsOK && len(bytes.TrimSpace(jreq.Params)) == 0 {
		return false
	}
	return true
}

func validateCancelParamsFields(rawParams map[string]json.RawMessage) (jsonrpc.ID, bool) {
	rawReqID, ok := rawParams["requestId"]
	if !ok {
		return jsonrpc.ID{}, false
	}
	targetID, ok := parseCanonicalRequestID(rawReqID)
	if !ok {
		return jsonrpc.ID{}, false
	}
	if rawReason, hasReason := rawParams["reason"]; hasReason {
		tr := bytes.TrimSpace(rawReason)
		if len(tr) > 0 && !bytes.Equal(tr, []byte("null")) {
			var reason string
			if json.Unmarshal(tr, &reason) != nil {
				return jsonrpc.ID{}, false
			}
		}
	}
	if rawMeta, hasMeta := rawParams["_meta"]; hasMeta {
		tm := bytes.TrimSpace(rawMeta)
		if len(tm) > 0 && !bytes.Equal(tm, []byte("null")) {
			var meta map[string]any
			if tm[0] != '{' || json.Unmarshal(tm, &meta) != nil {
				return jsonrpc.ID{}, false
			}
		}
	}
	return targetID, true
}

// parseValidCancelNotification strictly validates a notifications/cancelled JSON
// object against JSON-RPC 2.0 notification rules and go-sdk's mcp.CancelledParams
// (no "id"/"result"/"error" members, object params with valid string/number
// requestId, optional string reason, and optional object _meta).
func parseValidCancelNotification(
	jreq *jsonrpc.Request,
	obj map[string]json.RawMessage,
) (jsonrpc.ID, bool) {
	if jreq.IsCall() || jreq.Method != "notifications/cancelled" {
		return jsonrpc.ID{}, false
	}
	for _, forbidden := range []string{"id", "result", "error"} {
		if _, exists := obj[forbidden]; exists {
			return jsonrpc.ID{}, false
		}
	}
	trimmedParams := bytes.TrimSpace(jreq.Params)
	if len(trimmedParams) == 0 || trimmedParams[0] != '{' {
		return jsonrpc.ID{}, false
	}
	var rawParams map[string]json.RawMessage
	if json.Unmarshal(trimmedParams, &rawParams) != nil {
		return jsonrpc.ID{}, false
	}
	return validateCancelParamsFields(rawParams)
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
		// Leave non-object params untouched so go-sdk returns -32602 InvalidParams.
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
	id        jsonrpc.ID
	metaToken string
	cancel    context.CancelFunc
}

func validateAndInstrumentItem(
	parentCtx context.Context,
	rawItem []byte,
	obj map[string]json.RawMessage,
) (call preparedLegacyCall, hasCall bool, cancelID jsonrpc.ID, hasCancel bool, valid bool) {
	msg, err := jsonrpc.DecodeMessage(rawItem)
	if err != nil || !isValidLegacyDecodedMessage(msg) {
		return preparedLegacyCall{}, false, jsonrpc.ID{}, false, false
	}
	jreq, ok := msg.(*jsonrpc.Request)
	if !ok {
		// Valid JSON-RPC response object (e.g. client pong)
		return preparedLegacyCall{}, false, jsonrpc.ID{}, false, true
	}
	if !jreq.IsCall() {
		if cid, ok := parseValidCancelNotification(jreq, obj); ok {
			return preparedLegacyCall{}, false, cid, true, true
		}
		return preparedLegacyCall{}, false, jsonrpc.ID{}, false, true
	}

	itemCtx, itemCancel := context.WithCancel(parentCtx)
	itemToken := middleware.RegisterRequestContext(itemCtx)
	if !injectInternalCallMeta(jreq.Method, obj, itemToken) {
		middleware.UnregisterRequestContext(itemToken)
		itemToken = ""
	}
	return preparedLegacyCall{
		id:        jreq.ID,
		metaToken: itemToken,
		cancel:    itemCancel,
	}, true, jsonrpc.ID{}, false, true
}

func cleanupPreparedCalls(calls []preparedLegacyCall) {
	for _, c := range calls {
		if c.metaToken != "" {
			middleware.UnregisterRequestContext(c.metaToken)
		}
		if c.cancel != nil {
			c.cancel()
		}
	}
}

func prepareSingleLegacyPayload(
	parentCtx context.Context,
	body, trimmed []byte,
) ([]byte, []preparedLegacyCall, []jsonrpc.ID, bool) {
	var obj map[string]json.RawMessage
	if json.Unmarshal(trimmed, &obj) != nil {
		return body, nil, nil, false
	}
	call, hasCall, cancelID, hasCancel, valid := validateAndInstrumentItem(parentCtx, trimmed, obj)
	if !valid {
		return body, nil, nil, false
	}
	var calls []preparedLegacyCall
	var cancelIDs []jsonrpc.ID
	if hasCancel {
		cancelIDs = append(cancelIDs, cancelID)
	}
	if hasCall {
		calls = append(calls, call)
		if call.metaToken != "" {
			if out, err := json.Marshal(obj); err == nil {
				return out, calls, cancelIDs, true
			}
		}
	}
	return body, calls, cancelIDs, true
}

func prepareBatchLegacyPayload(
	parentCtx context.Context,
	protocolVersion string,
	body, trimmed []byte,
) ([]byte, []preparedLegacyCall, []jsonrpc.ID, bool) {
	effectiveVersion := protocolVersion
	if effectiveVersion == "" {
		effectiveVersion = "2025-03-26"
	}
	// JSON-RPC batching was removed in MCP 2025-06-18.
	if effectiveVersion >= "2025-06-18" {
		return body, nil, nil, false
	}
	var rawItems []json.RawMessage
	if json.Unmarshal(trimmed, &rawItems) != nil || len(rawItems) == 0 {
		return body, nil, nil, false
	}
	objs := make([]map[string]json.RawMessage, len(rawItems))
	var calls []preparedLegacyCall
	var cancelIDs []jsonrpc.ID
	instrumentedAny := false

	for i, rawItem := range rawItems {
		itemTrimmed := bytes.TrimSpace(rawItem)
		if len(itemTrimmed) == 0 || itemTrimmed[0] != '{' || json.Unmarshal(itemTrimmed, &objs[i]) != nil {
			cleanupPreparedCalls(calls)
			return body, nil, nil, false
		}
		call, hasCall, cancelID, hasCancel, valid := validateAndInstrumentItem(parentCtx, itemTrimmed, objs[i])
		if !valid {
			cleanupPreparedCalls(calls)
			return body, nil, nil, false
		}
		if hasCancel {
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
		if out, err := json.Marshal(objs); err == nil {
			return out, calls, cancelIDs, true
		}
	}
	return body, calls, cancelIDs, true
}

func prepareLegacySessionPayload(
	parentCtx context.Context,
	protocolVersion string,
	body []byte,
) (rewritten []byte, calls []preparedLegacyCall, cancelIDs []jsonrpc.ID, valid bool) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return body, nil, nil, false
	}
	switch trimmed[0] {
	case '{':
		return prepareSingleLegacyPayload(parentCtx, body, trimmed)
	case '[':
		return prepareBatchLegacyPayload(parentCtx, protocolVersion, body, trimmed)
	default:
		return body, nil, nil, false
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
	requestID  jsonrpc.ID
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
// and the offending jsonrpc.ID is returned.
func (h *mcpTransportHandler) tryRegisterActiveCalls(
	sessionKey string,
	calls []preparedLegacyCall,
) (jsonrpc.ID, bool) {
	h.callsMu.Lock()
	defer h.callsMu.Unlock()

	seenInBatch := make(map[jsonrpc.ID]struct{}, len(calls))
	for _, c := range calls {
		if _, dupBatch := seenInBatch[c.id]; dupBatch {
			return c.id, false
		}
		seenInBatch[c.id] = struct{}{}

		key := activeCallKey{sessionKey: sessionKey, requestID: c.id}
		if _, exists := h.activeCalls[key]; exists {
			return c.id, false
		}
	}

	for _, c := range calls {
		key := activeCallKey{sessionKey: sessionKey, requestID: c.id}
		h.activeCalls[key] = c.cancel
	}
	return jsonrpc.ID{}, true
}

func (h *mcpTransportHandler) unregisterActiveCalls(sessionKey string, calls []preparedLegacyCall) {
	h.callsMu.Lock()
	defer h.callsMu.Unlock()
	for _, c := range calls {
		delete(h.activeCalls, activeCallKey{sessionKey: sessionKey, requestID: c.id})
	}
}

func (h *mcpTransportHandler) cancelActiveCalls(sessionKey string, cancelIDs []jsonrpc.ID) {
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

func writeDuplicateRequestIDError(w http.ResponseWriter, dupID jsonrpc.ID) {
	resp := &jsonrpc.Response{
		ID: dupID,
		Error: &jsonrpc.Error{
			Code:    jsonrpc.CodeInvalidRequest,
			Message: fmt.Sprintf("duplicate in-flight request ID %v", dupID.Raw()),
		},
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	if payload, err := jsonrpc.EncodeMessage(resp); err == nil {
		_, _ = w.Write(payload)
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

func bindHTTPDisconnectContext(r *http.Request) func() {
	r.Header.Del(middleware.InternalRequestIDHeader)
	internalReqID := middleware.RegisterRequestContext(r.Context())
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

	protocolVersion := r.Header.Get(mcpProtocolVersionHeader)
	rewritten, calls, cancelIDs, valid := prepareLegacySessionPayload(r.Context(), protocolVersion, body)
	if !valid {
		// Malformed JSON-RPC payload or invalid batch item: delegate to go-sdk to
		// produce its exact 400 response without registering calls or firing cancellations.
		r.Body = io.NopCloser(bytes.NewReader(body))
		h.statelessHandler.ServeHTTP(w, r)
		return
	}
	defer cleanupPreparedCalls(calls)

	// Pure notification or response POST (e.g. notifications/cancelled): let go-sdk
	// serve 202 first and apply only strictly validated cancellation IDs.
	if len(calls) == 0 {
		cleanupHTTP := bindHTTPDisconnectContext(r)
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
	if dupID, ok := h.tryRegisterActiveCalls(sessionID, calls); !ok {
		writeDuplicateRequestIDError(w, dupID)
		return
	}
	defer h.unregisterActiveCalls(sessionID, calls)

	// Whole batch and each notifications/cancelled item are now verified valid.
	if len(cancelIDs) > 0 {
		h.cancelActiveCalls(sessionID, cancelIDs)
	}

	cleanupHTTP := bindHTTPDisconnectContext(r)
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
		cleanupHTTP := bindHTTPDisconnectContext(r)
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
		cleanupHTTP := bindHTTPDisconnectContext(r)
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
