// Package middleware provides HTTP and MCP middleware for the MCP server.
package middleware

import (
	"context"
	"log/slog"
	"net/http"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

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

// MCPAuthMiddleware returns MCP receiving middleware that resolves the authentication
// token for each incoming request from the HTTP Authorization header, existing context,
// or configured fallback token.
func MCPAuthMiddleware(fallbackToken string) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			var token, source string
			if req != nil {
				if extra := req.GetExtra(); extra != nil {
					if headerToken := ExtractBearerToken(extra.Header); headerToken != "" {
						token = headerToken
						source = "header"
					}
				}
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
