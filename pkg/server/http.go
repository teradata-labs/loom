// Copyright © 2026 Teradata Corporation - All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package server

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"net"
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

	// tlsConfig, when set, makes the server serve HTTPS (SetTLSConfig).
	tlsConfig *tls.Config

	// inProcessGRPC, when set, is how the gateway reaches the service
	// (UseInProcessGateway); otherwise it dials grpcAddr without transport
	// security.
	inProcessGRPC *InProcessGRPC

	// gatewayCancel ends the context Serve gave the gateway, which closes
	// the gateway's connection to the gRPC server. Stop calls it once the
	// HTTP server has shut down; Serve calls it when it fails. gatewayMu
	// guards it, because Stop runs on another goroutine than Serve. stopped
	// records that Stop has run, for a Serve that starts after it.
	gatewayMu     sync.Mutex
	gatewayCancel context.CancelFunc
	stopped       bool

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
			ErrorLog:     httpErrorLog(logger),
		},
	}
}

// httpErrorLog routes what net/http itself reports (a failed TLS handshake,
// a panic in a handler, an accept error) into the server's logger at Warn.
// Without it those lines go to the process's standard logger, outside the
// structured log. The one an operator needs after enabling TLS is
// "http: TLS handshake error from <address>: client sent an HTTP request to
// an HTTPS server": a client that still uses http://. The lines carry the
// peer address and the error text, never a header or a body.
func httpErrorLog(logger *zap.Logger) *log.Logger {
	errorLog, err := zap.NewStdLogAt(logger.Named("net/http"), zap.WarnLevel)
	if err != nil {
		// Only an unknown level is an error; Warn is known.
		return zap.NewStdLog(logger)
	}
	return errorLog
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

// SetTLSConfig makes the server serve HTTPS with cfg instead of plain HTTP.
// Pass the configuration the gRPC server uses, so both ports present the
// same certificate and nothing on either port travels in the clear. The
// server keeps its own copy of cfg (net/http adds its protocol list to the
// configuration it serves with); a nil cfg serves plain HTTP. Must be called
// before Start(); not safe for concurrent use.
func (h *HTTPServer) SetTLSConfig(cfg *tls.Config) {
	h.tlsConfig = cfg.Clone()
}

// UseInProcessGateway makes the gateway routes reach the service through g,
// an in-memory gRPC server, instead of dialing the gRPC address. The default
// dial uses no transport security, so it cannot reach a gRPC server that
// requires TLS: every gateway route then answers 503. Start g with the same
// interceptor chain as the network gRPC server. The HTTP server stops g when
// it stops. Must be called before Start(); not safe for concurrent use.
func (h *HTTPServer) UseInProcessGateway(g *InProcessGRPC) {
	h.inProcessGRPC = g
}

// SetAppHTMLProvider sets the provider used to serve UI apps over HTTP.
// Must be called before Start(); not safe for concurrent use.
func (h *HTTPServer) SetAppHTMLProvider(p AppHTMLProvider) {
	h.appHTMLProvider = p
}

// grpcMaxReceiveBytes is the size of one message the gRPC server accepts:
// grpc-go's default receive limit, which looms serve does not raise.
const grpcMaxReceiveBytes = 4 << 20

// maxRequestBodyBytes bounds the body of every HTTP request: four times the
// size of a message the gRPC server accepts. A JSON body is larger than the
// message it encodes, by a factor that depends on the client's encoder: a
// bytes field (an uploaded artifact) is base64, four thirds of its size, and
// non-ASCII text written as \u escapes (the default of Python's json module)
// is up to three times its UTF-8 size. Four times covers both, so the HTTP
// door takes those requests whenever the gRPC door does. It is not a ceiling
// for every encoding: a body can still exceed it while its message fits the
// gRPC limit, for example when most of it is \u-escaped ASCII or control
// characters (six bytes each), whitespace, or many small fields whose JSON
// names outweigh their values. The gRPC server still refuses a gateway request
// whose message is over its own limit. The bound applies before any handler
// runs: no more than this is read from a body, with or without credentials.
const maxRequestBodyBytes = 4 * grpcMaxReceiveBytes

// Handler builds the handler the server serves: the in-process routes, the
// grpc-gateway routes behind them, CORS, and the request-body limit. Start
// calls it; a test or an embedder that serves the routes itself calls it
// instead of Start. It registers the gateway routes on the server's gateway
// mux, so call it once per server. ctx bounds the gateway's connection to the
// gRPC server.
func (h *HTTPServer) Handler(ctx context.Context) (http.Handler, error) {
	// gRPC-gateway mux (built in the constructor; shared with the SSE handler)
	mux := h.gatewayMux

	// Connect to the gRPC server: in memory when one was given, otherwise
	// over the network without transport security.
	endpoint := h.grpcAddr
	opts := []grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}
	if h.inProcessGRPC != nil {
		endpoint = h.inProcessGRPC.Target()
		opts = h.inProcessGRPC.DialOptions()
	}
	err := loomv1.RegisterLoomServiceHandlerFromEndpoint(ctx, mux, endpoint, opts)
	if err != nil {
		return nil, fmt.Errorf("failed to register gateway: %w", err)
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

	return http.MaxBytesHandler(handler, maxRequestBodyBytes), nil
}

// Start starts the HTTP server on its address: HTTPS when a TLS
// configuration was set, plain HTTP otherwise. It is Listen followed by
// Serve.
func (h *HTTPServer) Start(ctx context.Context) error {
	ln, err := h.Listen()
	if err != nil {
		return err
	}
	return h.Serve(ctx, ln)
}

// Listen opens the TCP listener for the server's address, for Serve. A
// caller that needs to know the port is bound before it goes on (to report
// the endpoints, or to stop when the port is taken) calls Listen itself and
// then Serve in a goroutine; Start does both in one call.
func (h *HTTPServer) Listen() (net.Listener, error) {
	ln, err := net.Listen("tcp", h.listenAddr())
	if err != nil {
		return nil, fmt.Errorf("HTTP server failed: %w", err)
	}
	return ln, nil
}

// listenAddr is the address Listen binds: the server's own, or, when it has
// none, the default port of the scheme it serves, as net/http does.
func (h *HTTPServer) listenAddr() string {
	if h.httpServer.Addr != "" {
		return h.httpServer.Addr
	}
	if h.tlsConfig != nil {
		return ":https"
	}
	return ":http"
}

// Serve serves on ln until Stop: HTTPS when a TLS configuration was set,
// plain HTTP otherwise. It closes ln on every return. Start is Serve on the
// server's own address; use Serve to choose the listener (a test's ephemeral
// port, a socket handed over by a supervisor).
//
// A TLS configuration that names no certificate (no Certificates, no
// GetCertificate, no GetConfigForClient) is an error, returned before
// anything is served.
func (h *HTTPServer) Serve(ctx context.Context, ln net.Listener) error {
	// net/http closes the listener once it serves on it, but not when it
	// returns before that; closing it again is harmless.
	defer func() { _ = ln.Close() }()

	if h.tlsConfig != nil && !hasCertificateSource(h.tlsConfig) {
		return errors.New("HTTP server failed: the TLS configuration names no certificate (Certificates, GetCertificate or GetConfigForClient)")
	}
	// The gateway's connection to the gRPC server lives as long as its
	// context. Stop ends it after the HTTP server has shut down, so a
	// request still in flight keeps its connection; a failed Serve ends it
	// here. A Serve that starts after Stop has nobody left to end it, so it
	// opens no gateway and returns as a stopped server does.
	gatewayCtx, cancel := context.WithCancel(ctx)
	h.gatewayMu.Lock()
	if h.stopped {
		h.gatewayMu.Unlock()
		cancel()
		return nil
	}
	h.gatewayCancel = cancel
	h.gatewayMu.Unlock()

	handler, err := h.Handler(gatewayCtx)
	if err != nil {
		h.closeGateway()
		return err
	}
	h.httpServer.Handler = handler

	h.logger.Info("Starting HTTP server",
		zap.String("addr", ln.Addr().String()),
		zap.Bool("tls", h.tlsConfig != nil))
	if h.tlsConfig != nil {
		// The certificate comes from the configuration (GetCertificate), so
		// no certificate or key file is named here.
		h.httpServer.TLSConfig = h.tlsConfig
		err = h.httpServer.ServeTLS(ln, "", "")
	} else {
		err = h.httpServer.Serve(ln)
	}
	if err != nil && err != http.ErrServerClosed {
		h.closeGateway()
		return fmt.Errorf("HTTP server failed: %w", err)
	}
	return nil
}

// closeGateway closes the gateway's connection to the gRPC server, if Serve
// opened one. Calling it again does nothing.
func (h *HTTPServer) closeGateway() {
	h.gatewayMu.Lock()
	cancel := h.gatewayCancel
	h.gatewayCancel = nil
	h.gatewayMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// hasCertificateSource reports whether a server can obtain a certificate
// from cfg.
func hasCertificateSource(cfg *tls.Config) bool {
	return len(cfg.Certificates) > 0 || cfg.GetCertificate != nil || cfg.GetConfigForClient != nil
}

// Stop gracefully stops the HTTP server, then closes the gateway's
// connection to the gRPC server, then stops the in-memory gRPC server the
// gateway used, if any.
func (h *HTTPServer) Stop(ctx context.Context) error {
	h.logger.Info("Stopping HTTP server")
	err := h.httpServer.Shutdown(ctx)
	h.gatewayMu.Lock()
	h.stopped = true
	h.gatewayMu.Unlock()
	h.closeGateway()
	if h.inProcessGRPC != nil {
		h.inProcessGRPC.Stop()
	}
	return err
}

// corsAllowHeaders renders the Access-Control-Allow-Headers value for the
// configured list. In the Fetch standard "*" does not cover Authorization (a
// "CORS non-wildcard request-header name"): a browser that follows it sends
// a cross-origin bearer token only when the header is named. Chrome 159
// accepts the token under "*" alone; the standard does not. A list that
// allows every header therefore names Authorization too, so the default
// configuration does not depend on which browser the client runs in.
func corsAllowHeaders(allowed []string) string {
	wildcard, authorization := false, false
	for _, header := range allowed {
		switch {
		case header == "*":
			wildcard = true
		case strings.EqualFold(header, "Authorization"):
			authorization = true
		}
	}
	headers := strings.Join(allowed, ", ")
	if wildcard && !authorization {
		headers += ", Authorization"
	}
	return headers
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

		if headers := corsAllowHeaders(h.corsConfig.AllowedHeaders); headers != "" {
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

// handleStreamWeaveSSE handles SSE streaming for /v1/weave:stream.
//
// It serves StreamWeave in-process, in the shape of the gRPC handler that
// protoc generates for the RPC: the interceptor chain runs first, the request
// message is then read from the stream (RecvMsg), and the service is called
// with the stream the chain handed over. An interceptor therefore sees the
// same call on this door as on the gRPC door: the same method name and
// metadata, the request through RecvMsg, every event through SendMsg. The
// body is not read, and nothing is written, until the chain admits the call.
func (h *HTTPServer) handleStreamWeaveSSE(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// Map HTTP headers to incoming gRPC metadata the way the gateway does
	// (Authorization, Grpc-Metadata-* headers, Grpc-Timeout as the call's
	// deadline), so the interceptors below resolve identity from the same
	// inputs as every other HTTP route.
	ctx, err := runtime.AnnotateIncomingContext(r.Context(), h.gatewayMux, r, streamWeaveFullMethod,
		runtime.WithHTTPPathPattern("/v1/weave:stream"))
	if err != nil {
		// A header the gateway's rules cannot map (a malformed Grpc-Timeout):
		// 400, as on a gateway route.
		h.refuse(w, r, streamWeaveFullMethod, err, 0)
		return
	}

	// The context carries the client-asserted slot origin
	// (X-Loom-Slot-Origin) as incoming gRPC metadata so interactive HTTP
	// turns bypass door admission exactly like interactive gRPC turns.
	flusher, ok := w.(http.Flusher)
	if !ok {
		// SSE needs to flush each event. Every net/http response writer can;
		// a middleware that wraps the writer without Flush cannot.
		h.logger.Error("SSE is not possible: the response writer cannot flush", zap.String("path", r.URL.Path))
		http.Error(w, "Streaming is not supported", http.StatusInternalServerError)
		return
	}
	stream := &sseStreamWrapper{
		ctx:     withHTTPSlotOrigin(ctx, r),
		body:    r.Body,
		writer:  w,
		flusher: flusher,
		logger:  h.logger,
	}

	// SSE headers are written only once the interceptors admit the call and
	// the request decodes, so a refusal is a plain HTTP error status, not a
	// stream.
	started := false
	run := func(_ any, ss grpc.ServerStream) error {
		req := new(loomv1.WeaveRequest)
		if err := ss.RecvMsg(req); err != nil {
			return err
		}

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
		callCtx := ss.Context()
		heartbeatDone := make(chan struct{})
		var heartbeatWg sync.WaitGroup
		heartbeatWg.Add(1)
		go func() {
			defer heartbeatWg.Done()
			ticker := time.NewTicker(15 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-callCtx.Done():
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

		// ss is the stream as the interceptors left it: its context carries
		// the identity they resolved, and its SendMsg is theirs.
		return h.grpcServer.StreamWeave(req,
			&grpc.GenericServerStream[loomv1.WeaveRequest, loomv1.WeaveProgress]{ServerStream: ss})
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
		httpStatus := 0
		if stream.bodyTooLarge {
			httpStatus = http.StatusRequestEntityTooLarge
		}
		h.refuse(w, r, streamWeaveFullMethod, err, httpStatus)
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

// refuse answers a request that an in-process route turned away before it
// served anything: a header did not map to gRPC metadata, the interceptor
// chain did not admit it, or its body did not decode. The response is a plain HTTP error with the gateway's status
// for the gRPC code (httpStatus overrides it when non-zero). The refusal is
// logged with the route and the caller's address, never with a credential,
// so a refused request on these routes can be traced.
func (h *HTTPServer) refuse(w http.ResponseWriter, r *http.Request, fullMethod string, err error, httpStatus int) {
	st, _ := status.FromError(err)
	if httpStatus == 0 {
		httpStatus = runtime.HTTPStatusFromCode(st.Code())
	}
	h.logger.Info("HTTP request refused",
		zap.String("grpc_method", fullMethod),
		zap.String("path", r.URL.Path),
		zap.String("grpc_code", st.Code().String()),
		zap.Int("http_status", httpStatus),
		zap.String("remote_addr", r.RemoteAddr),
	)
	http.Error(w, st.Message(), httpStatus)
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
	ctx context.Context

	// body is the HTTP request body. RecvMsg decodes the call's one request
	// message from it; bodyTooLarge records that it exceeded the server's
	// request-body limit.
	body         io.Reader
	received     bool
	bodyTooLarge bool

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

// SendMsg writes one StreamWeave event as an SSE event. It is what the
// service's Send reaches through any interceptor that wraps the stream.
func (s *sseStreamWrapper) SendMsg(m interface{}) error {
	progress, ok := m.(*loomv1.WeaveProgress)
	if !ok {
		return status.Errorf(codes.Internal, "SSE stream cannot send %T", m)
	}
	return s.Send(progress)
}

// RecvMsg decodes the call's request message from the HTTP body, once; a
// server-streaming call has one request, so a second read is io.EOF. The
// body is JSON with the snake_case field names of the SSE wire format.
func (s *sseStreamWrapper) RecvMsg(m interface{}) error {
	if s.received {
		return io.EOF
	}
	s.received = true
	if err := json.NewDecoder(s.body).Decode(m); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			s.bodyTooLarge = true
			return status.Errorf(codes.ResourceExhausted, "request body is larger than %d bytes", tooLarge.Limit)
		}
		return status.Errorf(codes.InvalidArgument, "Invalid request: %v", err)
	}
	return nil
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
		if h.admitUnary(w, r, listUIAppsFullMethod, &loomv1.ListUIAppsRequest{}) {
			h.handleAppsIndex(w, r)
		}
		return
	}

	// Admission comes before the name check, so a caller who is not admitted
	// learns nothing from the difference between 400 and 404.
	if !h.admitUnary(w, r, getUIAppFullMethod, &loomv1.GetUIAppRequest{Name: name}) {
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
// gateway's rules. req is the request message of the RPC the route stands in
// for, so an interceptor sees what it would see on the gRPC door. It reports
// whether the request was admitted; when it was not, it has written the HTTP
// error (401 for a missing or invalid bearer token when the server requires
// one) and the caller must write nothing more. With no interceptors
// installed every request is admitted.
func (h *HTTPServer) admitUnary(w http.ResponseWriter, r *http.Request, fullMethod string, req any) bool {
	if h.unaryInterceptor == nil {
		return true
	}
	ctx, err := runtime.AnnotateIncomingContext(r.Context(), h.gatewayMux, r, fullMethod)
	if err != nil {
		h.refuse(w, r, fullMethod, err, 0)
		return false
	}
	_, err = h.unaryInterceptor(ctx, req, &grpc.UnaryServerInfo{Server: h.grpcServer, FullMethod: fullMethod},
		func(context.Context, any) (any, error) { return nil, nil })
	if err != nil {
		h.refuse(w, r, fullMethod, err, 0)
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
