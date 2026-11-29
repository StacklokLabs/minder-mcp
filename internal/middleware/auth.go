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

type registeredRequestEntry struct {
	ctx         context.Context
	onValidated func()
}

var inflightRequestContexts sync.Map // string -> *registeredRequestEntry

// RegisterRequestContext registers an in-flight HTTP request context and returns
// a random correlation token. Call UnregisterRequestContext when the HTTP request finishes.
func RegisterRequestContext(ctx context.Context) string {
	return RegisterRequestContextWithHook(ctx, nil)
}

// RegisterRequestContextWithHook registers an in-flight HTTP request context along with
// an optional callback invoked once when the SDK validates and dispatches the request
// into MCPAuthMiddleware.
func RegisterRequestContextWithHook(ctx context.Context, onValidated func()) string {
	var buf [16]byte
	_, _ = rand.Read(buf[:])
	id := hex.EncodeToString(buf[:])
	var onceHook func()
	if onValidated != nil {
		onceHook = sync.OnceFunc(onValidated)
	}
	inflightRequestContexts.Store(id, &registeredRequestEntry{
		ctx:         ctx,
		onValidated: onceHook,
	})
	return id
}

// UnregisterRequestContext removes a previously registered HTTP request context.
func UnregisterRequestContext(id string) {
	if id != "" {
		inflightRequestContexts.Delete(id)
	}
}

func lookupRequestEntry(id string) (*registeredRequestEntry, bool) {
	v, ok := inflightRequestContexts.Load(id)
	if !ok {
		return nil, false
	}
	entry, ok := v.(*registeredRequestEntry)
	return entry, ok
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
	if entry, found := lookupRequestEntry(callToken); found {
		return entry.ctx
	}
	return nil
}

// MCPAuthMiddleware returns MCP receiving middleware that resolves the authentication
// token for each incoming request from the HTTP Authorization header, existing context,
// or configured fallback token, and propagates per-call or HTTP disconnect cancellation.
func MCPAuthMiddleware(fallbackToken string) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			var token, source string
			targetCtx := extractPerCallContext(req)
			if req != nil {
				if extra := req.GetExtra(); extra != nil {
					if reqID := extra.Header.Get(InternalRequestIDHeader); reqID != "" {
						if entry, ok := lookupRequestEntry(reqID); ok {
							if entry.onValidated != nil {
								entry.onValidated()
							}
							if targetCtx == nil {
								targetCtx = entry.ctx
							}
						}
					}
					if headerToken := ExtractBearerToken(extra.Header); headerToken != "" {
						token = headerToken
						source = "header"
					}
				}
			}
			if targetCtx != nil {
				var cancel context.CancelFunc
				ctx, cancel = mergeCancelContext(ctx, targetCtx)
				defer cancel()
			}
			if token == "" {
				if existing := TokenFromContext(ctx); existing != "" {
					token = existing
					source = "context"
				}
			}
			if token == "" {
				token = fallbackToken
				source = "config"
			}
			//nolint:gosec // G706 - source is a string literal, not user input
			slog.DebugContext(ctx, "auth context", "has_token", token != "", "source", source)
			return next(ContextWithToken(ctx, token), method, req)
		}
	}
}
