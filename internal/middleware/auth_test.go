package middleware

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestContextWithToken(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		token string
	}{
		{
			name:  "sets non-empty token",
			token: "my-jwt-token",
		},
		{
			name:  "sets empty token",
			token: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := ContextWithToken(context.Background(), tt.token)
			got := TokenFromContext(ctx)
			if got != tt.token {
				t.Errorf("TokenFromContext() after ContextWithToken() = %q, want %q", got, tt.token)
			}
		})
	}
}

func TestTokenFromContext(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		ctx  context.Context
		want string
	}{
		{
			name: "returns token when set via ContextWithToken",
			ctx:  ContextWithToken(context.Background(), "test-token"),
			want: "test-token",
		},
		{
			name: "returns empty string when token not in context",
			ctx:  context.Background(),
			want: "",
		},
		{
			name: "returns empty string when wrong type stored at key",
			ctx:  context.WithValue(context.Background(), authTokenKey, 12345),
			want: "",
		},
		{
			name: "returns empty string for nil context value",
			ctx:  context.WithValue(context.Background(), authTokenKey, nil),
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := TokenFromContext(tt.ctx)
			if got != tt.want {
				t.Errorf("TokenFromContext() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestContextKeyCollision(t *testing.T) {
	t.Parallel()

	// Verify that using a different key type with same string value doesn't collide
	type otherKey struct{ name string }
	otherAuthKey := &otherKey{"auth_token"}

	ctx := context.WithValue(context.Background(), otherAuthKey, "other-token")
	ctx = ContextWithToken(ctx, "real-token")

	// Our TokenFromContext should get our token, not the other one
	got := TokenFromContext(ctx)
	if got != "real-token" {
		t.Errorf("TokenFromContext() = %q, want %q", got, "real-token")
	}

	// The other key's value should still be accessible separately
	if other, ok := ctx.Value(otherAuthKey).(string); !ok || other != "other-token" {
		t.Errorf("other key value = %q, want %q", other, "other-token")
	}
}

func TestExtractBearerToken(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		header http.Header
		want   string
	}{
		{
			name:   "nil header",
			header: nil,
			want:   "",
		},
		{
			name:   "missing Authorization header",
			header: http.Header{},
			want:   "",
		},
		{
			name:   "valid Bearer token",
			header: http.Header{"Authorization": []string{"Bearer my-secret-token"}},
			want:   "my-secret-token",
		},
		{
			name:   "case-insensitive bearer prefix",
			header: http.Header{"Authorization": []string{"bearer lower-token"}},
			want:   "lower-token",
		},
		{
			name:   "non-Bearer scheme ignored",
			header: http.Header{"Authorization": []string{"Basic dXNlcjpwYXNz"}},
			want:   "",
		},
		{
			name:   "whitespace-only Bearer token",
			header: http.Header{"Authorization": []string{"Bearer    "}},
			want:   "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := ExtractBearerToken(tt.header); got != tt.want {
				t.Errorf("ExtractBearerToken() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestMCPAuthMiddleware(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		ctx           context.Context
		req           mcp.Request
		fallbackToken string
		wantToken     string
	}{
		{
			name:          "header token takes priority over context and fallback",
			ctx:           ContextWithToken(context.Background(), "ctx-token"),
			req:           &mcp.CallToolRequest{Extra: &mcp.RequestExtra{Header: http.Header{"Authorization": []string{"Bearer header-token"}}}},
			fallbackToken: "fallback-token",
			wantToken:     "header-token",
		},
		{
			name:          "context token takes priority over fallback when no header",
			ctx:           ContextWithToken(context.Background(), "ctx-token"),
			req:           &mcp.CallToolRequest{Extra: &mcp.RequestExtra{Header: http.Header{}}},
			fallbackToken: "fallback-token",
			wantToken:     "ctx-token",
		},
		{
			name:          "fallback token used when neither header nor context has token",
			ctx:           context.Background(),
			req:           &mcp.CallToolRequest{},
			fallbackToken: "fallback-token",
			wantToken:     "fallback-token",
		},
		{
			name:          "empty token when no source provides one",
			ctx:           context.Background(),
			req:           nil,
			fallbackToken: "",
			wantToken:     "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			mw := MCPAuthMiddleware(tt.fallbackToken)
			var captured string
			handler := mw(func(ctx context.Context, _ string, _ mcp.Request) (mcp.Result, error) {
				captured = TokenFromContext(ctx)
				return &mcp.CallToolResult{}, nil
			})
			_, err := handler(tt.ctx, "tools/call", tt.req)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if captured != tt.wantToken {
				t.Errorf("captured token = %q, want %q", captured, tt.wantToken)
			}
		})
	}
}

func TestMCPAuthMiddlewareWithShutdown(t *testing.T) {
	t.Parallel()

	shutdownCtx, cancel := context.WithCancel(context.Background())
	tracker := NewInflightTracker()
	mw := MCPAuthMiddlewareWithShutdown(shutdownCtx, "fallback-token", tracker)

	entered := make(chan struct{})
	handlerDone := make(chan error, 1)

	handler := mw(func(ctx context.Context, _ string, _ mcp.Request) (mcp.Result, error) {
		close(entered)
		<-ctx.Done()
		return nil, ctx.Err()
	})

	go func() {
		_, err := handler(context.Background(), "tools/call", &mcp.CallToolRequest{})
		handlerDone <- err
	}()

	<-entered
	cancel()

	waitDone := make(chan struct{})
	go func() {
		tracker.CloseAndWait()
		close(waitDone)
	}()

	select {
	case <-waitDone:
	case <-time.After(time.Second):
		t.Fatal("CloseAndWait did not unblock after shutdown context cancelled")
	}

	if err := <-handlerDone; err == nil {
		t.Fatal("expected cancelled error from in-flight handler")
	}

	// Subsequent requests after CloseAndWait must be rejected immediately
	if _, err := handler(context.Background(), "tools/call", &mcp.CallToolRequest{}); err == nil {
		t.Fatal("expected error for request after shutdown")
	}
}
