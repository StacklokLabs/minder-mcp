// Package main is the entry point for the Minder MCP server.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/rs/cors"

	"github.com/stacklok/minder-mcp/internal/config"
	"github.com/stacklok/minder-mcp/internal/logging"
	"github.com/stacklok/minder-mcp/internal/middleware"
	"github.com/stacklok/minder-mcp/internal/resources"
	"github.com/stacklok/minder-mcp/internal/tools"
)

func main() {
	cfg := config.Load()
	if err := cfg.Validate(); err != nil {
		fmt.Fprintf(os.Stderr, "Configuration error: %v\n", err)
		os.Exit(1)
	}

	// Warn if insecure mode is enabled
	if cfg.Minder.Insecure {
		fmt.Fprintln(os.Stderr, "WARNING: Running in insecure mode - TLS is disabled")
	}

	// Setup logging
	logger := logging.Setup(cfg.LogLevel)
	slog.SetDefault(logger)

	// Create MCP server
	mcpServer := newMCPServer(cfg, logger)

	// Register tools
	t := tools.New(cfg, logger)
	defer t.Close() // Ensure cleanup of HTTP client resources
	t.Register(mcpServer)

	// Register resources (including compliance dashboard)
	resources.New(logger).Register(mcpServer)

	handler := newHTTPHandler(cfg, logger, mcpServer)

	addr := fmt.Sprintf(":%d", cfg.MCP.Port)
	slog.Info("Starting Minder MCP server", "addr", addr, "endpoint", normalizeEndpointPath(cfg.MCP.EndpointPath))

	srv := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}

	if err := srv.ListenAndServe(); err != nil {
		slog.Error("Failed to start server", "error", err)
		os.Exit(1)
	}
}

func validateDashboardSubscriptionURI(uri string) error {
	if uri != resources.DashboardURI {
		return mcp.ResourceNotFoundError(uri)
	}
	return nil
}

func newMCPServer(cfg *config.Config, logger *slog.Logger) *mcp.Server {
	mcpServer := mcp.NewServer(
		&mcp.Implementation{
			Name:    "minder-mcp",
			Version: "0.1.0",
		},
		&mcp.ServerOptions{
			Logger:       logger,
			Capabilities: &mcp.ServerCapabilities{},
			SubscribeHandler: func(_ context.Context, req *mcp.SubscribeRequest) error {
				if req == nil || req.Params == nil {
					return mcp.ResourceNotFoundError("")
				}
				return validateDashboardSubscriptionURI(req.Params.URI)
			},
			UnsubscribeHandler: func(_ context.Context, req *mcp.UnsubscribeRequest) error {
				if req == nil || req.Params == nil {
					return mcp.ResourceNotFoundError("")
				}
				return validateDashboardSubscriptionURI(req.Params.URI)
			},
		},
	)
	mcpServer.AddReceivingMiddleware(middleware.MCPAuthMiddleware(cfg.Minder.AuthToken))
	return mcpServer
}

func normalizeEndpointPath(endpointPath string) string {
	trimmed := strings.Trim(endpointPath, "/")
	if trimmed == "" {
		return "/"
	}
	return "/" + trimmed
}

func newHTTPHandler(cfg *config.Config, logger *slog.Logger, mcpServer *mcp.Server) http.Handler {
	return newHTTPHandlerWithHeartbeat(cfg, logger, mcpServer, defaultHeartbeatInterval)
}

func newHTTPHandlerWithHeartbeat(
	cfg *config.Config,
	logger *slog.Logger,
	mcpServer *mcp.Server,
	heartbeatInterval time.Duration,
) http.Handler {
	mcpHandler := newMCPTransportHandler(cfg, logger, mcpServer, heartbeatInterval)

	endpointPath := normalizeEndpointPath(cfg.MCP.EndpointPath)
	mux := http.NewServeMux()
	if endpointPath == "/" {
		mux.Handle("/{$}", mcpHandler)
	} else {
		mux.Handle(endpointPath, mcpHandler)
		mux.HandleFunc(endpointPath+"/", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == endpointPath+"/" {
				mcpHandler.ServeHTTP(w, r)
				return
			}
			http.NotFound(w, r)
		})
	}

	// Wrap with CORS middleware for MCP Apps support
	return cors.New(cors.Options{
		AllowedOrigins:   []string{"*"},
		AllowedMethods:   []string{"GET", "POST", "DELETE", "OPTIONS"},
		AllowedHeaders:   []string{"*"},
		ExposedHeaders:   []string{"Mcp-Session-Id"}, // Required for MCP session management
		AllowCredentials: true,
	}).Handler(mux)
}
