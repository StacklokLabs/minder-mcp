// Package middleware provides HTTP and MCP middleware for the MCP server.
package middleware

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// InternalRequestIDHeader is an internal-only header stripped from external
// requests and populated by the HTTP transport wrapper so MCP middleware can
// bind tool execution lifetime to the originating HTTP request context.
const InternalRequestIDHeader = "X-Minder-Internal-Request-Id"

// InternalCallMetaKey is an internal-only _meta key stripped from external
// payloads and injected per JSON-RPC call by the HTTP transport wrapper so each
// call in a batch has an isolated cancellation context.
const InternalCallMetaKey = "io.stacklok.minder.internal/call-id"

var inflightRequestContexts sync.Map // string -> context.Context

// RegisterRequestContext registers an in-flight HTTP request context and returns
// a random correlation token. Call UnregisterRequestContext when the HTTP request finishes.
func RegisterRequestContext(ctx context.Context) string {
	var buf [16]byte
	_, _ = rand.Read(buf[:])
	id := hex.EncodeToString(buf[:])
	inflightRequestContexts.Store(id, ctx)
	return id
}

// UnregisterRequestContext removes a previously registered HTTP request context.
func UnregisterRequestContext(id string) {
	if id != "" {
		inflightRequestContexts.Delete(id)
	}
}

func lookupRequestContext(id string) (context.Context, bool) {
	v, ok := inflightRequestContexts.Load(id)
	if !ok {
		return nil, false
	}
	ctx, ok := v.(context.Context)
	return ctx, ok
}

func mergeCancelContext(parent, httpCtx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(parent)
	stop := context.AfterFunc(httpCtx, func() {
		cancel(context.Cause(httpCtx))
	})
	return ctx, func() {
		stop()
		cancel(nil)
	}
}

// contextKey is an unexported type for context keys to prevent collisions.
// Using a struct with a name field aids debugging.
type contextKey struct{ name string }

// authTokenKey is the unexported context key for the authentication token.
var authTokenKey = &contextKey{"auth_token"}

// ContextWithToken returns a new context with the authentication token set.
func ContextWithToken(ctx context.Context, token string) context.Context {
	return context.WithValue(ctx, authTokenKey, token)
}

// TokenFromContext extracts the authentication token from the context.
func TokenFromContext(ctx context.Context) string {
	if token, ok := ctx.Value(authTokenKey).(string); ok {
		return token
	}
	return ""
}

// ExtractBearerToken extracts a Bearer token from HTTP headers.
// Returns an empty string if no valid Bearer Authorization header is present.
func ExtractBearerToken(header http.Header) string {
	if header == nil {
		return ""
	}
	auth := header.Get("Authorization")
	const prefix = "Bearer "
	if len(auth) > len(prefix) && strings.EqualFold(auth[:len(prefix)], prefix) {
		return strings.TrimSpace(auth[len(prefix):])
	}
	return ""
}

func extractPerCallContext(req mcp.Request) context.Context {
	if req == nil {
		return nil
	}
	params := req.GetParams()
	if params == nil || reflect.ValueOf(params).IsNil() {
		return nil
	}
	meta := params.GetMeta()
	if meta == nil {
		return nil
	}
	callToken, ok := meta[InternalCallMetaKey].(string)
	if !ok {
		return nil
	}
	delete(meta, InternalCallMetaKey)
	if len(meta) == 0 {
		params.SetMeta(nil)
	}
	if itemCtx, found := lookupRequestContext(callToken); found {
		return itemCtx
	}
	return nil
}

// InflightTracker tracks active MCP requests and coordinates clean shutdown draining.
type InflightTracker struct {
	mu      sync.Mutex
	active  int
	closing bool
	drained chan struct{}
}

// NewInflightTracker creates a new InflightTracker.
func NewInflightTracker() *InflightTracker {
	ch := make(chan struct{})
	close(ch)
	return &InflightTracker{drained: ch}
}

// Acquire records a newly started request unless shutdown has begun.
func (t *InflightTracker) Acquire() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closing {
		return false
	}
	if t.active == 0 {
		t.drained = make(chan struct{})
	}
	t.active++
	return true
}

// Release records completion of an active request.
func (t *InflightTracker) Release() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.active--
	if t.active == 0 {
		close(t.drained)
	}
}

// CloseAndWait prevents new requests from starting and blocks until all active requests finish.
func (t *InflightTracker) CloseAndWait() {
	t.mu.Lock()
	t.closing = true
	ch := t.drained
	t.mu.Unlock()
	<-ch
}

func bindHTTPRequestContext(ctx context.Context, req mcp.Request) (context.Context, context.CancelFunc) {
	targetCtx := extractPerCallContext(req)
	if targetCtx == nil && req != nil {
		if extra := req.GetExtra(); extra != nil {
			if reqID := extra.Header.Get(InternalRequestIDHeader); reqID != "" {
				if httpCtx, ok := lookupRequestContext(reqID); ok {
					targetCtx = httpCtx
				}
			}
		}
	}
	if targetCtx != nil {
		return mergeCancelContext(ctx, targetCtx)
	}
	return ctx, func() {}
}

func resolveRequestToken(ctx context.Context, req mcp.Request, fallbackToken string) (string, string) {
	if req != nil {
		if extra := req.GetExtra(); extra != nil {
			if headerToken := ExtractBearerToken(extra.Header); headerToken != "" {
				return headerToken, "header"
			}
		}
	}
	if existing := TokenFromContext(ctx); existing != "" {
		return existing, "context"
	}
	return fallbackToken, "config"
}

// MCPAuthMiddleware returns MCP receiving middleware that resolves the authentication
// token for each incoming request from the HTTP Authorization header, existing context,
// or configured fallback token, and propagates per-call or HTTP disconnect cancellation.
func MCPAuthMiddleware(fallbackToken string) mcp.Middleware {
	return MCPAuthMiddlewareWithShutdown(context.Background(), fallbackToken, nil)
}

// MCPAuthMiddlewareWithShutdown behaves like MCPAuthMiddleware while also propagating
// cancellation from shutdownCtx into every incoming request context and tracking
// in-flight requests in tracker (if non-nil).
func MCPAuthMiddlewareWithShutdown(
	shutdownCtx context.Context,
	fallbackToken string,
	tracker *InflightTracker,
) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if shutdownCtx != nil {
				if err := shutdownCtx.Err(); err != nil {
					return nil, err
				}
			}
			if tracker != nil {
				if !tracker.Acquire() {
					return nil, context.Canceled
				}
				defer tracker.Release()
			}
			if shutdownCtx != nil {
				var cancelShutdown context.CancelFunc
				ctx, cancelShutdown = mergeCancelContext(ctx, shutdownCtx)
				defer cancelShutdown()
			}

			var cancelHTTP context.CancelFunc
			ctx, cancelHTTP = bindHTTPRequestContext(ctx, req)
			defer cancelHTTP()

			token, source := resolveRequestToken(ctx, req, fallbackToken)
			//nolint:gosec // G706 - source is a string literal, not user input
			slog.DebugContext(ctx, "auth context", "has_token", token != "", "source", source)
			return next(ContextWithToken(ctx, token), method, req)
		}
	}
}
