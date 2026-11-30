// Package main is the entry point for the Minder MCP server.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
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
	os.Exit(run(os.Args[1:], os.Stderr))
}

func parseFlags(args []string, cfg *config.Config, stderr io.Writer) error {
	fs := flag.NewFlagSet("minder-mcp", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.BoolVar(&cfg.MCP.Stdio, "stdio", cfg.MCP.Stdio, "Run MCP server over stdio transport")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		err := fmt.Errorf("unexpected positional arguments: %s", strings.Join(fs.Args(), " "))
		_, _ = fmt.Fprintln(stderr, err)
		return err
	}
	return nil
}

const (
	stdioShutdownGracePeriod = 25 * time.Millisecond
	httpShutdownTimeout      = 10 * time.Second
	httpHandlerWriteGrace    = 2 * time.Second
)

type connContextKey struct{}

type trackedConn struct {
	serving     bool
	readingBody bool
}

type trackedBodyReader struct {
	io.ReadCloser
	onEOF func()
	once  sync.Once
}

func (b *trackedBodyReader) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if errors.Is(err, io.EOF) {
		b.once.Do(b.onEOF)
	}
	return n, err
}

// httpConnTracker tracks live HTTP server connections across all net/http
// states so signal shutdown can immediately close connections waiting outside
// request handling (StateNew, StateIdle, or StateActive mid-header reads),
// interrupt incomplete request body uploads, and let completed handlers finish
// flushing their full HTTP response via net/http's finishRequest.
type httpConnTracker struct {
	mu      sync.Mutex
	closing bool
	conns   map[net.Conn]*trackedConn
}

func newHTTPConnTracker() *httpConnTracker {
	return &httpConnTracker{
		conns: make(map[net.Conn]*trackedConn),
	}
}

func (*httpConnTracker) ConnContext(ctx context.Context, conn net.Conn) context.Context {
	return context.WithValue(ctx, connContextKey{}, conn)
}

func (t *httpConnTracker) WrapHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _ := r.Context().Value(connContextKey{}).(net.Conn)
		if conn != nil {
			hasBody := r.Body != nil && r.Body != http.NoBody && r.ContentLength != 0
			t.enterHandler(conn, hasBody)
			if hasBody {
				r.Body = &trackedBodyReader{
					ReadCloser: r.Body,
					onEOF: func() {
						t.markBodyReadComplete(conn)
					},
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (t *httpConnTracker) enterHandler(conn net.Conn, hasBody bool) {
	t.mu.Lock()
	tc := t.conns[conn]
	if tc == nil {
		tc = &trackedConn{}
		t.conns[conn] = tc
	}
	tc.serving = true
	tc.readingBody = hasBody
	closing := t.closing
	t.mu.Unlock()

	if closing {
		now := time.Now()
		if hasBody {
			_ = conn.SetReadDeadline(now)
		}
		_ = conn.SetWriteDeadline(now.Add(httpHandlerWriteGrace))
	}
}

func (t *httpConnTracker) markBodyReadComplete(conn net.Conn) {
	t.mu.Lock()
	if tc := t.conns[conn]; tc != nil {
		tc.readingBody = false
	}
	t.mu.Unlock()
}

func (t *httpConnTracker) isClosing() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.closing
}

func (t *httpConnTracker) OnConnState(conn net.Conn, state http.ConnState) {
	switch state {
	case http.StateNew, http.StateIdle:
		t.mu.Lock()
		tc := t.conns[conn]
		if tc == nil {
			tc = &trackedConn{}
			t.conns[conn] = tc
		}
		tc.serving = false
		tc.readingBody = false
		closeNow := t.closing
		if closeNow {
			delete(t.conns, conn)
		}
		t.mu.Unlock()

		if closeNow {
			_ = conn.Close()
		}
	case http.StateActive:
		t.mu.Lock()
		tc := t.conns[conn]
		if tc == nil {
			tc = &trackedConn{}
			t.conns[conn] = tc
		}
		closeNow := t.closing && !tc.serving
		if closeNow {
			delete(t.conns, conn)
		}
		t.mu.Unlock()

		if closeNow {
			_ = conn.Close()
		}
	case http.StateHijacked, http.StateClosed:
		t.mu.Lock()
		delete(t.conns, conn)
		t.mu.Unlock()
	}
}

func (t *httpConnTracker) AbortPendingForShutdown() {
	t.mu.Lock()
	t.closing = true
	var toClose []net.Conn
	var readingBody []net.Conn
	var writingResp []net.Conn
	for conn, tc := range t.conns {
		if !tc.serving {
			toClose = append(toClose, conn)
			delete(t.conns, conn)
			continue
		}
		if tc.readingBody {
			readingBody = append(readingBody, conn)
		}
		writingResp = append(writingResp, conn)
	}
	t.mu.Unlock()

	now := time.Now()
	for _, conn := range toClose {
		_ = conn.Close()
	}
	for _, conn := range readingBody {
		_ = conn.SetReadDeadline(now)
	}
	for _, conn := range writingResp {
		_ = conn.SetWriteDeadline(now.Add(httpHandlerWriteGrace))
	}
}

func shutdownHTTPServer(srv *http.Server, connTracker *httpConnTracker) error {
	if connTracker != nil {
		connTracker.AbortPendingForShutdown()
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), httpShutdownTimeout)
	defer cancel()
	err := srv.Shutdown(shutdownCtx)
	if errors.Is(err, context.DeadlineExceeded) {
		_ = srv.Close()
		return nil
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}

func runHTTP(
	ctx context.Context,
	srv *http.Server,
	connTracker *httpConnTracker,
	onListening func(),
) error {
	ln, err := net.Listen("tcp", srv.Addr)
	if err != nil {
		return err
	}
	if ctx.Err() != nil {
		_ = ln.Close()
		return nil
	}
	if onListening != nil {
		onListening()
	}
	if connTracker != nil {
		srv.RegisterOnShutdown(connTracker.AbortPendingForShutdown)
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.Serve(ln)
	}()

	select {
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		shutdownErr := shutdownHTTPServer(srv, connTracker)
		listenErr := <-errCh
		if listenErr != nil && !errors.Is(listenErr, http.ErrServerClosed) {
			return listenErr
		}
		return shutdownErr
	}
}

func runStdio(
	ctx context.Context,
	mcpServer *mcp.Server,
	transport mcp.Transport,
	tracker *middleware.InflightTracker,
) error {
	runErrCh := make(chan error, 1)
	go func() {
		runErrCh <- mcpServer.Run(ctx, transport)
	}()

	select {
	case err := <-runErrCh:
		if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, io.EOF) {
			return err
		}
		return nil
	case <-ctx.Done():
		if tracker != nil {
			tracker.CloseAndWait()
		}
		select {
		case err := <-runErrCh:
			if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, io.EOF) {
				return err
			}
		case <-time.After(stdioShutdownGracePeriod):
		}
		return nil
	}
}

func run(args []string, stderr io.Writer) int {
	cfg := config.Load()
	if err := parseFlags(args, cfg, stderr); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if err := cfg.Validate(); err != nil {
		_, _ = fmt.Fprintf(stderr, "Configuration error: %v\n", err)
		return 1
	}

	// Warn if insecure mode is enabled
	if cfg.Minder.Insecure {
		_, _ = fmt.Fprintln(stderr, "WARNING: Running in insecure mode - TLS is disabled")
	}

	// Setup logging
	logger := logging.Setup(cfg.LogLevel)
	slog.SetDefault(logger)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var tracker *middleware.InflightTracker
	if cfg.MCP.Stdio {
		tracker = middleware.NewInflightTracker()
	}

	// Create MCP server
	mcpServer := newMCPServerWithShutdown(ctx, cfg, logger, tracker)

	// Register tools
	t := tools.New(cfg, logger)
	defer t.Close() // Ensure cleanup of HTTP client resources
	t.Register(mcpServer)

	// Register resources (including compliance dashboard)
	resources.New(logger).Register(mcpServer)

	if cfg.MCP.Stdio {
		slog.Info("Starting Minder MCP server", "transport", "stdio")
		if err := runStdio(ctx, mcpServer, &mcp.StdioTransport{}, tracker); err != nil {
			slog.Error("Stdio server error", "error", err)
			return 1
		}
		return 0
	}

	handler := newHTTPHandler(cfg, logger, mcpServer)
	connTracker := newHTTPConnTracker()
	addr := fmt.Sprintf(":%d", cfg.MCP.Port)
	endpoint := normalizeEndpointPath(cfg.MCP.EndpointPath)

	srv := &http.Server{
		Addr:              addr,
		Handler:           connTracker.WrapHandler(handler),
		ReadHeaderTimeout: 10 * time.Second,
		ConnState:         connTracker.OnConnState,
		ConnContext:       connTracker.ConnContext,
		BaseContext: func(_ net.Listener) context.Context {
			return ctx
		},
	}

	onListening := func() {
		slog.Info("Starting Minder MCP server",
			"transport", "http",
			"addr", addr,
			"endpoint", endpoint,
		)
	}

	if err := runHTTP(ctx, srv, connTracker, onListening); err != nil {
		slog.Error("Failed to start server", "error", err)
		return 1
	}
	return 0
}

func validateDashboardSubscriptionURI(uri string) error {
	if uri != resources.DashboardURI {
		return mcp.ResourceNotFoundError(uri)
	}
	return nil
}

func newMCPServer(cfg *config.Config, logger *slog.Logger) *mcp.Server {
	return newMCPServerWithShutdown(context.Background(), cfg, logger, nil)
}

func newMCPServerWithShutdown(
	shutdownCtx context.Context,
	cfg *config.Config,
	logger *slog.Logger,
	tracker *middleware.InflightTracker,
) *mcp.Server {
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
	mcpServer.AddReceivingMiddleware(
		middleware.MCPAuthMiddlewareWithShutdown(shutdownCtx, cfg.Minder.AuthToken, tracker),
	)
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
