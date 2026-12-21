// Copyright © 2026 Teradata Corporation - All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// CORSConfig holds CORS configuration
type CORSConfig struct {
	Enabled          bool
	AllowedOrigins   []string
	AllowedMethods   []string
	AllowedHeaders   []string
	ExposedHeaders   []string
	AllowCredentials bool
	MaxAge           int
}

// DefaultCORSConfig returns a permissive CORS configuration
func DefaultCORSConfig() CORSConfig {
	return CORSConfig{
		Enabled:          true,
		AllowedOrigins:   []string{"*"},
		AllowedMethods:   []string{"GET", "POST", "PUT", "DELETE", "OPTIONS", "PATCH"},
		AllowedHeaders:   []string{"*"},
		ExposedHeaders:   []string{"Content-Length", "Content-Type"},
		AllowCredentials: false,
		MaxAge:           86400, // 24 hours
	}
}

// AppHTMLProvider provides HTML content for UI apps.
// Used by the HTTP server to serve apps in the browser.
type AppHTMLProvider interface {
	AppNames() []string
	AppHTML(name string) ([]byte, error)
}

// HTTPServer wraps gRPC server with HTTP/REST+SSE endpoints
type HTTPServer struct {
	grpcServer      *MultiAgentServer
	httpServer      *http.Server
	logger          *zap.Logger
	grpcAddr        string
	corsConfig      CORSConfig
	appHTMLProvider AppHTMLProvider

	// gatewayMux serves the grpc-gateway routes. The SSE handler also uses it
	// to map HTTP headers to gRPC metadata, so both paths see a request the
	// same way.
	gatewayMux *runtime.ServeMux

	// streamInterceptor is the gRPC server's stream-interceptor chain
	// (authentication, user identity). The SSE handler calls StreamWeave
	// in-process rather than over gRPC, so it runs the chain itself. Nil
	// means no interceptors (embedders and tests that configure none).
	streamInterceptor grpc.StreamServerInterceptor

	// unaryInterceptor is the gRPC server's unary-interceptor chain. The
	// /apps routes read the app registry in-process rather than over gRPC,
	// so they run the chain themselves before serving anything. Nil means
	// no interceptors.
	unaryInterceptor grpc.UnaryServerInterceptor
}

// NewHTTPServer creates an HTTP server that proxies to gRPC
func NewHTTPServer(grpcServer *MultiAgentServer, httpAddr, grpcAddr string, logger *zap.Logger) *HTTPServer {
	return NewHTTPServerWithCORS(grpcServer, httpAddr, grpcAddr, logger, DefaultCORSConfig())
}

// NewHTTPServerWithCORS creates an HTTP server with custom CORS configuration
func NewHTTPServerWithCORS(grpcServer *MultiAgentServer, httpAddr, grpcAddr string, logger *zap.Logger, corsConfig CORSConfig) *HTTPServer {
	if logger == nil {
		logger = zap.NewNop()
	}

	return &HTTPServer{
		grpcServer: grpcServer,
		logger:     logger,
		grpcAddr:   grpcAddr,
		corsConfig: corsConfig,
		gatewayMux: newGatewayMux(),
		httpServer: &http.Server{
			Addr:         httpAddr,
			ReadTimeout:  30 * time.Second,
			WriteTimeout: 0, // No timeout for SSE
			IdleTimeout:  120 * time.Second,
		},
	}
}

// newGatewayMux builds the grpc-gateway mux for the HTTP server.
//
// It keeps the gateway's legacy incoming-header rule: an HTTP header named
// Grpc-Metadata-<key> reaches the gRPC server as metadata <key>. grpc-gateway
// v2.33.0 stopped doing this by default, which dropped every key the server
// reads from HTTP callers: x-user-id (UserIDHeader), the idempotency key
// (types.IdempotencyKeyMetadataKey) and the slot origin
// (SlotOriginMetadataKey). Without it an HTTP caller that sends
// Grpc-Metadata-X-User-Id runs as the default user, or is refused when
// require_user_id is set. The trust model is unchanged: these keys are
// client-asserted on gRPC too, so a fronting proxy that authenticates users
// must strip Grpc-Metadata-* headers a client sends, exactly as it strips
// x-user-id (docs/reference/security-model.md).
func newGatewayMux() *runtime.ServeMux {
	return runtime.NewServeMux(
		runtime.WithMarshalerOption(runtime.MIMEWildcard, &runtime.JSONPb{}),
		runtime.WithLegacyHeaderMatching(),
	)
}

// SetStreamInterceptors installs the gRPC server's stream interceptors, in the
// order the gRPC server chains them, so SSE StreamWeave requests are
// authenticated and attributed to a user exactly like gRPC and gateway
// requests. Must be called before Start(); not safe for concurrent use.
func (h *HTTPServer) SetStreamInterceptors(interceptors ...grpc.StreamServerInterceptor) {
	h.streamInterceptor = chainStreamInterceptors(interceptors)
}

// chainStreamInterceptors composes interceptors so the first is outermost,
// matching grpc.ChainStreamInterceptor. Returns nil for an empty list.
func chainStreamInterceptors(interceptors []grpc.StreamServerInterceptor) grpc.StreamServerInterceptor {
	if len(interceptors) == 0 {
		return nil
	}
	return func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		next := handler
		for i := len(interceptors) - 1; i >= 0; i-- {
			interceptor, inner := interceptors[i], next
			next = func(srv any, ss grpc.ServerStream) error {
				return interceptor(srv, ss, info, inner)
			}
		}
		return next(srv, ss)
	}
}

// SetUnaryInterceptors installs the gRPC server's unary interceptors, in the
// order the gRPC server chains them, so the /apps routes are authenticated
// exactly like the ListUIApps and GetUIApp RPCs they stand in for. Must be
// called before Start(); not safe for concurrent use.
func (h *HTTPServer) SetUnaryInterceptors(interceptors ...grpc.UnaryServerInterceptor) {
	h.unaryInterceptor = chainUnaryInterceptors(interceptors)
}

// chainUnaryInterceptors composes interceptors so the first is outermost,
// matching grpc.ChainUnaryInterceptor. Returns nil for an empty list.
func chainUnaryInterceptors(interceptors []grpc.UnaryServerInterceptor) grpc.UnaryServerInterceptor {
	if len(interceptors) == 0 {
		return nil
	}
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		next := handler
		for i := len(interceptors) - 1; i >= 0; i-- {
			interceptor, inner := interceptors[i], next
			next = func(ctx context.Context, req any) (any, error) {
				return interceptor(ctx, req, info, inner)
			}
		}
		return next(ctx, req)
	}
}

// SetAppHTMLProvider sets the provider used to serve UI apps over HTTP.
// Must be called before Start(); not safe for concurrent use.
func (h *HTTPServer) SetAppHTMLProvider(p AppHTMLProvider) {
	h.appHTMLProvider = p
}

// Start starts the HTTP server
func (h *HTTPServer) Start(ctx context.Context) error {
	// gRPC-gateway mux (built in the constructor; shared with the SSE handler)
	mux := h.gatewayMux

	// Connect to gRPC server
	opts := []grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}
	err := loomv1.RegisterLoomServiceHandlerFromEndpoint(ctx, mux, h.grpcAddr, opts)
	if err != nil {
		return fmt.Errorf("failed to register gateway: %w", err)
	}

	// Create root mux with custom handlers. A handler registered here does
	// not pass through the gRPC server, so no interceptor runs for it: one
	// that reads or runs anything a caller must be allowed to reach has to
	// run the interceptor chain itself, as the SSE and /apps handlers do.
	// /health, /swagger-ui and /openapi.json serve fixed content and are
	// open by design.
	rootMux := http.NewServeMux()

	// Health check
	rootMux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"healthy"}`))
	})

	// Swagger UI endpoint
	rootMux.HandleFunc("/swagger-ui", h.handleSwaggerUI)
	rootMux.HandleFunc("/swagger-ui/", h.handleSwaggerUI)
	rootMux.HandleFunc("/openapi.json", h.handleOpenAPISpec)

	// SSE endpoint for streaming (custom handler)
	rootMux.HandleFunc("/v1/weave:stream", h.handleStreamWeaveSSE)

	// UI Apps browser endpoint
	if h.appHTMLProvider != nil {
		rootMux.HandleFunc("/apps/", h.handleApps)
		rootMux.HandleFunc("/apps", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/apps/", http.StatusMovedPermanently)
		})
	}

	// All other endpoints use grpc-gateway
	rootMux.Handle("/", mux)

	// Wrap with CORS middleware if enabled
	var handler http.Handler = rootMux
	if h.corsConfig.Enabled {
		handler = h.corsMiddleware(rootMux)
	}

	h.httpServer.Handler = handler

	// Start server
	h.logger.Info("Starting HTTP server", zap.String("addr", h.httpServer.Addr))
	if err := h.httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		return fmt.Errorf("HTTP server failed: %w", err)
	}

	return nil
}

// Stop gracefully stops the HTTP server
func (h *HTTPServer) Stop(ctx context.Context) error {
	h.logger.Info("Stopping HTTP server")
	return h.httpServer.Shutdown(ctx)
}

// corsMiddleware adds CORS headers to HTTP responses
func (h *HTTPServer) corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")

		// Check if origin is allowed
		allowedOrigin := h.getAllowedOrigin(origin)
		if allowedOrigin != "" {
			w.Header().Set("Access-Control-Allow-Origin", allowedOrigin)
		}

		// Set other CORS headers
		if h.corsConfig.AllowCredentials {
			w.Header().Set("Access-Control-Allow-Credentials", "true")
		}

		if len(h.corsConfig.AllowedMethods) > 0 {
			methods := ""
			for i, method := range h.corsConfig.AllowedMethods {
				if i > 0 {
					methods += ", "
				}
				methods += method
			}
			w.Header().Set("Access-Control-Allow-Methods", methods)
		}

		if len(h.corsConfig.AllowedHeaders) > 0 {
			headers := ""
			for i, header := range h.corsConfig.AllowedHeaders {
				if i > 0 {
					headers += ", "
				}
				headers += header
			}
			w.Header().Set("Access-Control-Allow-Headers", headers)
		}

		if len(h.corsConfig.ExposedHeaders) > 0 {
			headers := ""
			for i, header := range h.corsConfig.ExposedHeaders {
				if i > 0 {
					headers += ", "
				}
				headers += header
			}
			w.Header().Set("Access-Control-Expose-Headers", headers)
		}

		if h.corsConfig.MaxAge > 0 {
			w.Header().Set("Access-Control-Max-Age", fmt.Sprintf("%d", h.corsConfig.MaxAge))
		}

		// Handle preflight OPTIONS requests
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}

		// Call next handler
		next.ServeHTTP(w, r)
	})
}

// getAllowedOrigin checks if the origin is allowed and returns it, or empty string if not
func (h *HTTPServer) getAllowedOrigin(origin string) string {
	if origin == "" {
		return ""
	}

	// Check if wildcard is allowed
	for _, allowed := range h.corsConfig.AllowedOrigins {
		if allowed == "*" {
			return "*"
		}
		if allowed == origin {
			return origin
		}
	}

	return ""
}

// handleSwaggerUI serves the Swagger UI interface
func (h *HTTPServer) handleSwaggerUI(w http.ResponseWriter, r *http.Request) {
	html := `<!DOCTYPE html>
<html lang="en">
<head>
    <meta charset="UTF-8">
    <title>Loom API Documentation</title>
    <link rel="stylesheet" type="text/css" href="https://cdn.jsdelivr.net/npm/swagger-ui-dist@5/swagger-ui.css" />
    <style>
        html { box-sizing: border-box; overflow: -moz-scrollbars-vertical; overflow-y: scroll; }
        *, *:before, *:after { box-sizing: inherit; }
        body { margin: 0; padding: 0; }
    </style>
</head>
<body>
    <div id="swagger-ui"></div>
    <script src="https://cdn.jsdelivr.net/npm/swagger-ui-dist@5/swagger-ui-bundle.js"></script>
    <script src="https://cdn.jsdelivr.net/npm/swagger-ui-dist@5/swagger-ui-standalone-preset.js"></script>
    <script>
        window.onload = function() {
            const ui = SwaggerUIBundle({
                url: "/openapi.json",
                dom_id: '#swagger-ui',
                deepLinking: true,
                presets: [
                    SwaggerUIBundle.presets.apis,
                    SwaggerUIStandalonePreset
                ],
                plugins: [
                    SwaggerUIBundle.plugins.DownloadUrl
                ],
                layout: "StandaloneLayout"
            });
            window.ui = ui;
        };
    </script>
</body>
</html>`

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(html))
}

// handleOpenAPISpec serves the OpenAPI specification
func (h *HTTPServer) handleOpenAPISpec(w http.ResponseWriter, r *http.Request) {
	// Serve the main loom.swagger.json file
	// In a production setup, this could be embedded or read from disk
	specPath := "gen/openapiv2/loom/v1/loom.swagger.json"

	// Try to read the spec file
	spec, err := os.ReadFile(specPath)
	if err != nil {
		h.logger.Error("Failed to read OpenAPI spec", zap.Error(err))
		http.Error(w, "OpenAPI spec not found", http.StatusNotFound)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(spec)
}

// streamWeaveFullMethod is StreamWeave's gRPC method name, as interceptors and
// the gateway see it.
const streamWeaveFullMethod = "/loom.v1.LoomService/StreamWeave"

// handleStreamWeaveSSE handles SSE streaming for /v1/weave:stream
func (h *HTTPServer) handleStreamWeaveSSE(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// Parse request body
	var req loomv1.WeaveRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, fmt.Sprintf("Invalid request: %v", err), http.StatusBadRequest)
		return
	}

	// Map HTTP headers to incoming gRPC metadata the way the gateway does
	// (Authorization, Grpc-Metadata-* headers), so the interceptors below
	// resolve identity from the same inputs as every other HTTP route.
	ctx, err := runtime.AnnotateIncomingContext(r.Context(), h.gatewayMux, r, streamWeaveFullMethod,
		runtime.WithHTTPPathPattern("/v1/weave:stream"))
	if err != nil {
		http.Error(w, fmt.Sprintf("Invalid request: %v", err), http.StatusBadRequest)
		return
	}

	// The context carries the client-asserted slot origin
	// (X-Loom-Slot-Origin) as incoming gRPC metadata so interactive HTTP
	// turns bypass door admission exactly like interactive gRPC turns.
	stream := &sseStreamWrapper{
		ctx:     withHTTPSlotOrigin(ctx, r),
		writer:  w,
		flusher: w.(http.Flusher),
		logger:  h.logger,
	}

	// SSE headers are written only once the interceptors admit the call, so
	// an authentication failure is a plain HTTP error status, not a stream.
	started := false
	run := func(_ any, ss grpc.ServerStream) error {
		stream.ctx = ss.Context()
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.Header().Set("X-Accel-Buffering", "no") // Disable nginx buffering
		stream.flusher.Flush()
		started = true

		// Emit periodic SSE heartbeats while StreamWeave runs. Some stages (e.g.
		// pattern-selection / skill-decompose LLM calls) can run for tens of
		// seconds without producing a single WeaveProgress event. Upstream
		// proxies/load balancers with an idle-connection timeout (a common default
		// is 60s) may kill an SSE connection that has been silent that long, which
		// surfaces to the browser as a client-cancelled request and an empty
		// response even though the agent was still working. A ~15s heartbeat
		// keeps bytes flowing so those idle timeouts don't trigger.
		heartbeatDone := make(chan struct{})
		var heartbeatWg sync.WaitGroup
		heartbeatWg.Add(1)
		go func() {
			defer heartbeatWg.Done()
			ticker := time.NewTicker(15 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-stream.ctx.Done():
					return
				case <-heartbeatDone:
					return
				case <-ticker.C:
					if err := stream.writeHeartbeat(); err != nil {
						return
					}
				}
			}
		}()
		// Close the done channel to signal the goroutine, then wait for it to
		// finish before returning so it cannot write to the ResponseWriter after
		// ServeHTTP exits (which net/http forbids).
		defer func() {
			close(heartbeatDone)
			heartbeatWg.Wait()
		}()

		return h.grpcServer.StreamWeave(&req, stream)
	}

	if h.streamInterceptor != nil {
		err = h.streamInterceptor(h.grpcServer, stream, &grpc.StreamServerInfo{
			FullMethod:     streamWeaveFullMethod,
			IsServerStream: true,
		}, run)
	} else {
		err = run(h.grpcServer, stream)
	}
	if err == nil {
		return
	}
	if !started {
		st, _ := status.FromError(err)
		http.Error(w, st.Message(), runtime.HTTPStatusFromCode(st.Code()))
		return
	}
	if isClientCanceled(err) {
		// The client disconnected or cancelled the request (e.g. closed the
		// tab/EventSource, navigated away, or hit a client-side timeout).
		// This is routine SSE lifecycle, not a server failure, so it is
		// logged at Info rather than Error to avoid false-positive alerts.
		h.logger.Info("StreamWeave stopped: client disconnected", zap.Error(err))
	} else {
		h.logger.Error("StreamWeave failed", zap.Error(err))
	}
	// Send error as SSE event
	stream.writeError(err)
}

// isClientCanceled reports whether err represents a client-initiated stream
// cancellation (context canceled or gRPC codes.Canceled) rather than a
// genuine server-side failure.
func isClientCanceled(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return true
	}
	if st, ok := status.FromError(err); ok {
		return st.Code() == codes.Canceled
	}
	return false
}

// sseStreamWrapper implements loomv1.LoomService_StreamWeaveServer for SSE
type sseStreamWrapper struct {
	ctx     context.Context
	writer  http.ResponseWriter
	flusher http.Flusher
	logger  *zap.Logger

	// mu serializes writes to writer/flusher between Send (from the StreamWeave
	// goroutine) and writeHeartbeat (from the heartbeat ticker goroutine).
	mu sync.Mutex
}

func (s *sseStreamWrapper) Send(progress *loomv1.WeaveProgress) error {
	// Use encoding/json so the SSE wire format matches the snake_case field names
	// and numeric enum values that existing SSE clients (and docs/reference/streaming.md)
	// expect. Do not switch to protojson — that would change the wire format and break clients.
	data, err := json.Marshal(progress)
	if err != nil {
		return fmt.Errorf("failed to marshal progress: %w", err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	// Write SSE event
	if _, err := fmt.Fprintf(s.writer, "data: %s\n\n", data); err != nil {
		return err
	}

	// Flush immediately
	s.flusher.Flush()

	return nil
}

// writeHeartbeat writes an SSE comment line (ignored by spec-compliant SSE
// clients since it doesn't start with "data:") purely to keep the
// connection's byte stream active for idle-timeout proxies/load balancers.
func (s *sseStreamWrapper) writeHeartbeat() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, err := fmt.Fprint(s.writer, ": heartbeat\n\n"); err != nil {
		return err
	}
	s.flusher.Flush()
	return nil
}

func (s *sseStreamWrapper) writeError(err error) {
	errorEvent := map[string]interface{}{
		"error":    err.Error(),
		"stage":    "EXECUTION_STAGE_FAILED",
		"progress": 0,
	}
	data, marshalErr := json.Marshal(errorEvent)
	if marshalErr != nil {
		s.logger.Error("failed to marshal SSE error", zap.Error(marshalErr))
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if _, writeErr := fmt.Fprintf(s.writer, "data: %s\n\n", data); writeErr != nil {
		if isClientCanceled(writeErr) || errors.Is(writeErr, syscall.EPIPE) || errors.Is(writeErr, syscall.ECONNRESET) {
			s.logger.Debug("client disconnected before SSE error could be written", zap.Error(writeErr))
		} else {
			s.logger.Error("failed to write SSE error", zap.Error(writeErr))
		}
		return
	}
	s.flusher.Flush()
}

func (s *sseStreamWrapper) SetHeader(md metadata.MD) error {
	// SSE doesn't support setting headers after response started
	return nil
}

func (s *sseStreamWrapper) SendHeader(md metadata.MD) error {
	// SSE doesn't support setting headers after response started
	return nil
}

func (s *sseStreamWrapper) SetTrailer(md metadata.MD) {
	// SSE doesn't support trailers
}

func (s *sseStreamWrapper) Context() context.Context {
	return s.ctx
}

func (s *sseStreamWrapper) SendMsg(m interface{}) error {
	return fmt.Errorf("SendMsg not implemented for SSE")
}

func (s *sseStreamWrapper) RecvMsg(m interface{}) error {
	return fmt.Errorf("RecvMsg not implemented for SSE")
}

// handleApps dispatches to either the app index or individual app HTML.
func (h *HTTPServer) handleApps(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// "/apps/" -> index, "/apps/data-chart" -> individual app
	name := strings.TrimPrefix(r.URL.Path, "/apps/")
	if name == "" {
		if h.admitUnary(w, r, listUIAppsFullMethod) {
			h.handleAppsIndex(w, r)
		}
		return
	}

	// Admission comes before the name check, so a caller who is not admitted
	// learns nothing from the difference between 400 and 404.
	if !h.admitUnary(w, r, getUIAppFullMethod) {
		return
	}

	// Reject path traversal or invalid characters in app name.
	if !isValidAppName(name) {
		http.Error(w, "Invalid app name", http.StatusBadRequest)
		return
	}
	h.handleAppHTML(w, r, name)
}

// The /apps routes serve what these RPCs serve, so interceptors see them
// under the RPCs' names.
const (
	listUIAppsFullMethod = "/loom.v1.LoomService/ListUIApps"
	getUIAppFullMethod   = "/loom.v1.LoomService/GetUIApp"
)

// admitUnary runs the unary interceptor chain for a request that a custom
// handler serves in-process, with HTTP headers mapped to gRPC metadata by the
// gateway's rules. It reports whether the request was admitted; when it was
// not, it has written the HTTP error (401 for a missing or invalid bearer
// token when auth is enabled) and the caller must write nothing more. With
// no interceptors installed every request is admitted.
func (h *HTTPServer) admitUnary(w http.ResponseWriter, r *http.Request, fullMethod string) bool {
	if h.unaryInterceptor == nil {
		return true
	}
	ctx, err := runtime.AnnotateIncomingContext(r.Context(), h.gatewayMux, r, fullMethod)
	if err != nil {
		http.Error(w, fmt.Sprintf("Invalid request: %v", err), http.StatusBadRequest)
		return false
	}
	_, err = h.unaryInterceptor(ctx, nil, &grpc.UnaryServerInfo{Server: h.grpcServer, FullMethod: fullMethod},
		func(context.Context, any) (any, error) { return nil, nil })
	if err != nil {
		st, _ := status.FromError(err)
		http.Error(w, st.Message(), runtime.HTTPStatusFromCode(st.Code()))
		return false
	}
	return true
}

// isValidAppName returns true if the name contains only safe characters
// (alphanumeric, hyphens, underscores). Rejects path traversal attempts.
func isValidAppName(name string) bool {
	for _, c := range name {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '-' && c != '_' {
			return false
		}
	}
	return len(name) > 0
}

// handleAppsIndex serves an HTML index page listing all available apps.
func (h *HTTPServer) handleAppsIndex(w http.ResponseWriter, _ *http.Request) {
	names := h.appHTMLProvider.AppNames()

	// Build a simple HTML page with links
	var sb strings.Builder
	sb.WriteString(`<!DOCTYPE html><html lang="en"><head><meta charset="UTF-8">`)
	sb.WriteString(`<title>Loom Apps</title>`)
	sb.WriteString(`<style>body{font-family:system-ui,sans-serif;max-width:600px;margin:40px auto;padding:0 20px}`)
	sb.WriteString(`a{display:block;padding:12px 16px;margin:8px 0;background:#f5f5f5;border-radius:8px;`)
	sb.WriteString(`text-decoration:none;color:#333}a:hover{background:#e8e8e8}</style></head><body>`)
	sb.WriteString(`<h1>Loom Apps</h1>`)
	if len(names) == 0 {
		sb.WriteString(`<p>No apps available.</p>`)
	}
	for _, name := range names {
		fmt.Fprintf(&sb, `<a href="/apps/%s">%s</a>`, url.PathEscape(name), html.EscapeString(name))
	}
	sb.WriteString(`</body></html>`)

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "SAMEORIGIN")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(sb.String()))
}

// handleAppHTML serves the raw HTML for a specific app with security headers.
func (h *HTTPServer) handleAppHTML(w http.ResponseWriter, _ *http.Request, name string) {
	content, err := h.appHTMLProvider.AppHTML(name)
	if err != nil {
		http.Error(w, "App not found", http.StatusNotFound)
		return
	}

	// Security headers
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "SAMEORIGIN")
	w.Header().Set("Content-Security-Policy",
		"default-src 'self'; script-src 'self' 'unsafe-inline' https://cdn.jsdelivr.net; "+
			"style-src 'self' 'unsafe-inline'; img-src 'self' data:; "+
			"connect-src 'self'; frame-ancestors 'self'")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(content) // #nosec -- trusted internal app HTML served with strict CSP headers
}
