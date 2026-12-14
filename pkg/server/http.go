// Copyright © 2026 Teradata Corporation - All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package server

import (
	"bytes"
	"context"
	"crypto/subtle"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"mime"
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
	"github.com/teradata-labs/loom/pkg/shuttle"
	"github.com/teradata-labs/loom/pkg/storage/postgres"
	"github.com/teradata-labs/loom/pkg/types"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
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

// DefaultCORSConfig keeps browser requests same-origin unless explicitly configured.
func DefaultCORSConfig() CORSConfig {
	return CORSConfig{
		Enabled:          false,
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
	grpcServer          *MultiAgentServer
	httpServer          *http.Server
	logger              *zap.Logger
	grpcAddr            string
	corsConfig          CORSConfig
	appHTMLProvider     AppHTMLProvider
	hitlStore           shuttle.HumanRequestStore
	hitlOperators       map[string]string // Individually provisioned SQLite operator credentials.
	skillsImportEnabled bool              // Explicit authorization for global skills writes.
	hitlAuth            *Authenticator    // Tenant-aware JWT auth for PostgreSQL.
	trajectoriesEnabled bool
	auth                *Authenticator
	gatewayCredentials  credentials.TransportCredentials
	// defaultUserID is the identity a direct handler (the SSE weave stream)
	// uses when no authenticator established one, as the gRPC user-ID
	// interceptor does for every other route. Empty: none is applied.
	defaultUserID string
}

// SetDefaultUserID makes the handlers that bypass the gRPC interceptors use
// id when the request carries no verified identity, the same fallback the
// user-ID interceptor applies. Call it only where that interceptor does not
// require a user ID. Must be called before Start.
func (h *HTTPServer) SetDefaultUserID(id string) { h.defaultUserID = id }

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
		httpServer: &http.Server{
			Addr:         httpAddr,
			ReadTimeout:  30 * time.Second,
			WriteTimeout: 0, // No timeout for SSE
			IdleTimeout:  120 * time.Second,
		},
	}
}

// SetAppHTMLProvider sets the provider used to serve UI apps over HTTP.
// Must be called before Start(); not safe for concurrent use.
func (h *HTTPServer) SetAppHTMLProvider(p AppHTMLProvider) {
	h.appHTMLProvider = p
}

// SetTLSConfig protects the client-facing HTTP listener. The gateway's own
// connection to gRPC is configured independently. Call before Start.
func (h *HTTPServer) SetTLSConfig(config *tls.Config) {
	h.httpServer.TLSConfig = config
}

// SetGatewayTransportCredentials configures verified transport security for
// the HTTP gateway's gRPC connection. Call before Start.
func (h *HTTPServer) SetGatewayTransportCredentials(creds credentials.TransportCredentials) {
	h.gatewayCredentials = creds
}

// SetHumanRequestStore wires the shared HITL stored-request store so the
// HTTP surface can answer held requests (approvals) — the same store the
// `looms hitl` CLI and the contact_human tool share. Must be called before
// Start(); not safe for concurrent use.
func (h *HTTPServer) SetHumanRequestStore(store shuttle.HumanRequestStore) {
	h.hitlStore = store
}

// SetHumanRequestOperators enables single-tenant HTTP writes for named operators.
// Each credential grants access to all holds in that single-tenant store.
// Reject ambiguous or weak credentials; configuration is immutable after Start.
func (h *HTTPServer) SetHumanRequestOperators(operators map[string]string) error {
	h.hitlOperators = nil
	seen := make(map[string]bool)
	copyOperators := make(map[string]string)
	for name, token := range operators {
		if strings.TrimSpace(name) == "" || strings.ContainsAny(name, ":\r\n") || len(token) < 32 || seen[token] {
			return fmt.Errorf("invalid or duplicate HITL operator credential")
		}
		seen[token] = true
		copyOperators[name] = token
	}
	h.hitlOperators = copyOperators
	return nil
}

// EnableSkillsImportHTTP separately opts named local operators into global skills writes.
// This must be configured before Start; approval access alone never grants this privilege.
func (h *HTTPServer) EnableSkillsImportHTTP() { h.skillsImportEnabled = true }

func (h *HTTPServer) operatorIdentity(r *http.Request) string {
	provided := r.Header.Get("Authorization")
	var identity string
	for name, token := range h.hitlOperators {
		if subtle.ConstantTimeCompare([]byte(provided), []byte("Bearer "+token)) == 1 {
			identity = "operator:" + name
		}
	}
	return identity
}

func secureHTTP(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	return err == nil && net.ParseIP(host) != nil && net.ParseIP(host).IsLoopback()
}

// SetHumanRequestAuthenticator enables tenant-scoped HITL HTTP responses
// with verified Supabase JWT identity. The store must enforce user scoping
// (PostgreSQL RLS); never enable this on shared single-tenant SQLite.
// Must be called before Start.
func (h *HTTPServer) SetHumanRequestAuthenticator(auth *Authenticator) {
	h.hitlAuth = auth
}

// EnableTrajectories must be called before Start.
func (h *HTTPServer) EnableTrajectories() { h.trajectoriesEnabled = true }

// SetAuthenticator enables JWT verification for direct HTTP handlers, including
// streams, apps and API documentation. Call before Start.
func (h *HTTPServer) SetAuthenticator(a *Authenticator) { h.auth = a }

// Start starts the HTTP server
func (h *HTTPServer) Start(ctx context.Context) error {
	handler, err := h.newGatewayHandler(ctx)
	if err != nil {
		return err
	}
	h.httpServer.Handler = handler
	h.logger.Info("Starting HTTP server", zap.String("addr", h.httpServer.Addr))
	if h.httpServer.TLSConfig != nil {
		// The TLS manager provides certificates via GetCertificate.
		err = h.httpServer.ListenAndServeTLS("", "")
	} else {
		err = h.httpServer.ListenAndServe()
	}
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("HTTP server failed: %w", err)
	}
	return nil
}

// newGatewayHandler dials the gRPC server, registers every HTTP-annotated
// service on a grpc-gateway mux, and wraps it with the custom routes.
func (h *HTTPServer) newGatewayHandler(ctx context.Context) (http.Handler, error) {
	// grpc-gateway already forwards Authorization directly and ignores
	// arbitrary Grpc-Metadata-* headers. Keep its default matcher.
	mux := runtime.NewServeMux(
		runtime.WithForwardResponseRewriter(telemetryJSON),
		runtime.WithMarshalerOption(runtime.MIMEWildcard, &runtime.JSONPb{}),
	)

	// Connect to gRPC server
	creds := h.gatewayCredentials
	if creds == nil {
		creds = insecure.NewCredentials()
	}
	opts := []grpc.DialOption{grpc.WithTransportCredentials(creds)}
	// Wildcard listen addresses are not suitable upstream dial targets.
	grpcAddr := h.grpcAddr
	host, port, err := net.SplitHostPort(grpcAddr)
	if err == nil && (host == "" || host == "0.0.0.0" || host == "::") {
		grpcAddr = net.JoinHostPort("localhost", port)
	}
	err = loomv1.RegisterLoomServiceHandlerFromEndpoint(ctx, mux, grpcAddr, opts)
	if err != nil {
		return nil, fmt.Errorf("failed to register gateway: %w", err)
	}

	// TaskService (boards/tasks) and SkillsImportService carry
	// google.api.http annotations and are served over gRPC; register them
	// on the HTTP gateway too so HTTP-only clients (the IDE) can reach
	// them. Their gRPC servers are registered in cmd_serve.go.
	if err := loomv1.RegisterTaskServiceHandlerFromEndpoint(ctx, mux, grpcAddr, opts); err != nil {
		return nil, fmt.Errorf("failed to register task gateway: %w", err)
	}
	if err := loomv1.RegisterSkillsImportServiceHandlerFromEndpoint(ctx, mux, grpcAddr, opts); err != nil {
		return nil, fmt.Errorf("failed to register skills gateway: %w", err)
	}
	// Workspace and notes data (registered in cmd_serve.go on the SQLite
	// backend; elsewhere the gateway answers Unimplemented).
	if err := loomv1.RegisterWorkspaceServiceHandlerFromEndpoint(ctx, mux, grpcAddr, opts); err != nil {
		return nil, fmt.Errorf("failed to register workspace gateway: %w", err)
	}
	if err := loomv1.RegisterNotesServiceHandlerFromEndpoint(ctx, mux, grpcAddr, opts); err != nil {
		return nil, fmt.Errorf("failed to register notes gateway: %w", err)
	}
	if err := loomv1.RegisterTraceStoreServiceHandlerFromEndpoint(ctx, mux, grpcAddr, opts); err != nil {
		return nil, fmt.Errorf("failed to register trace store gateway: %w", err)
	}

	var trajectories http.Handler
	if h.trajectoriesEnabled {
		trajectoryMux := runtime.NewServeMux(runtime.WithMarshalerOption(runtime.MIMEWildcard, &runtime.JSONPb{MarshalOptions: protojson.MarshalOptions{EmitUnpopulated: true}}))
		trajectoryOpts := append(opts, grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(16<<20), grpc.MaxCallSendMsgSize(16<<20)))
		if err := loomv1.RegisterTrajectoryServiceHandlerFromEndpoint(ctx, trajectoryMux, grpcAddr, trajectoryOpts); err != nil {
			return nil, fmt.Errorf("register trajectory gateway: %w", err)
		}
		trajectories = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")

			trajectoryMux.ServeHTTP(w, r)
		})
	}

	// FeedService carries google.api.http annotations and is served over
	// gRPC; register it on the HTTP gateway too so HTTP-only clients (the
	// IDE) can reach it. Its gRPC server is registered in cmd_serve.go.
	if err := loomv1.RegisterFeedServiceHandlerFromEndpoint(ctx, mux, grpcAddr, opts); err != nil {
		return nil, fmt.Errorf("failed to register feed gateway: %w", err)
	}

	return h.routeHandler(mux, trajectories), nil
}

func (h *HTTPServer) gatewayHandler(mux http.Handler) http.Handler {
	return h.routeHandler(mux, nil)
}

// directHandler authenticates handlers that bypass the gRPC interceptors.
// PostgreSQL streaming also needs a verified tenant when JWTs are optional.
func (h *HTTPServer) directHandler(next http.HandlerFunc, stream bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		auth := h.auth
		requireTenant := stream && h.hitlAuth != nil
		if requireTenant {
			auth = h.hitlAuth
		}
		if auth != nil {
			ctx, err := auth.authenticateHeaders(r.Context(), r.Header.Values("Authorization"))
			if err != nil || (requireTenant && postgres.UserIDFromContext(ctx) == "") {
				if status.Code(err) == codes.InvalidArgument {
					http.Error(w, status.Convert(err).Message(), http.StatusBadRequest)
				} else {
					w.Header().Set("WWW-Authenticate", "Bearer")
					http.Error(w, "Unauthorized", http.StatusUnauthorized)
				}
				return
			}
			r = r.WithContext(ctx)
		}
		if h.defaultUserID != "" && postgres.UserIDFromContext(r.Context()) == "" {
			r = r.WithContext(postgres.ContextWithUserID(r.Context(), h.defaultUserID))
		}
		next(w, r)
	}
}

// routeHandler builds the custom HTTP routes around the grpc-gateway mux.
// trajectories is nil unless trajectory routes are enabled.
func (h *HTTPServer) routeHandler(mux, trajectories http.Handler) http.Handler {
	rootMux := http.NewServeMux()
	if trajectories != nil {
		handler := trajectories
		rootMux.HandleFunc("POST /v1/projects/{project}/trajectories:append", h.handleRetiredTrajectoryAppend)
		rootMux.Handle("GET /v1/projects/{project}/trajectories", handler)
		rootMux.Handle("GET /v1/projects/{project}/trajectories/{trace}", handler)
		rootMux.Handle("GET /v1/projects/{project}/trajectories/{trace}/events", handler)
	}

	// Health check
	rootMux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"healthy"}`))
	})

	// Swagger UI endpoint
	rootMux.HandleFunc("/swagger-ui", h.directHandler(h.handleSwaggerUI, false))
	rootMux.HandleFunc("/swagger-ui/", h.directHandler(h.handleSwaggerUI, false))
	rootMux.HandleFunc("/openapi.json", h.directHandler(h.handleOpenAPISpec, false))
	rootMux.HandleFunc("/openapi/feed.json", h.directHandler(h.handleFeedOpenAPISpec, false))

	// SSE endpoint for streaming (custom handler)
	rootMux.HandleFunc("/v1/weave:stream", h.directHandler(h.handleStreamWeaveSSE, true))
	projectStream := h.directHandler(h.handleStreamProjectWeaveSSE, true)
	rootMux.HandleFunc("/v1/project-sessions/", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ":streamWeave") {
			projectStream(w, r)
			return
		}
		if r.Method == http.MethodPost && projectSessionsUnavailable() == nil {
			if err := validateProjectGatewayBody(r); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
		}
		mux.ServeHTTP(w, r)
	})

	// Stored HITL requests (approval holds): the answer interface, sharing
	// the `looms hitl respond` semantics. The legacy clarification map is a
	// different store and must not receive these (QC-07).
	rootMux.HandleFunc("/v1/human-requests/", h.handleHumanRequestRespond)

	// UI Apps browser endpoint
	if h.appHTMLProvider != nil {
		rootMux.HandleFunc("/apps/", h.directHandler(h.handleApps, false))
		rootMux.HandleFunc("/apps", h.directHandler(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/apps/", http.StatusMovedPermanently)
		}, false))
	}

	// Skills imports mutate server-global filesystem state. Only individually
	// provisioned single-tenant operators may reach the HTTP import RPCs.
	skillsGuard := func(w http.ResponseWriter, r *http.Request) {
		if !h.skillsImportEnabled || h.hitlAuth != nil || !secureHTTP(r) || h.operatorIdentity(r) == "" {
			http.Error(w, "Skills import requires an authorized local operator", http.StatusForbidden)
			return
		}
		mux.ServeHTTP(w, r)
	}
	rootMux.HandleFunc("/v1/skills", skillsGuard)
	rootMux.HandleFunc("/v1/skills:bulkImport", skillsGuard)
	rootMux.HandleFunc("/v1/skills/", skillsGuard)
	// All other endpoints use grpc-gateway
	rootMux.Handle("/", mux)

	// Wrap with CORS middleware if enabled
	if h.corsConfig.Enabled {
		return h.corsMiddleware(rootMux)
	}
	// A cross-origin simple POST can reach the service without a preflight.
	return http.NewCrossOriginProtection().Handler(rootMux)
}

// validateProjectGatewayBody checks a supplied body path before the gateway
// replaces that field with the URL path.
func validateProjectGatewayBody(r *http.Request) error {
	var action string
	for _, candidate := range []string{":weave", ":resume", ":resolveExecutionGap"} {
		if strings.HasSuffix(r.URL.Path, candidate) {
			action = candidate
			break
		}
	}
	if action == "" {
		return nil
	}
	pathID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/project-sessions/"), action)
	if pathID == "" || strings.Contains(pathID, "/") {
		return fmt.Errorf("invalid project session path")
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return fmt.Errorf("read project request: %w", err)
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	var bodyPath string
	switch action {
	case ":weave":
		var req loomv1.ProjectWeaveRequest
		if err := protojson.Unmarshal(body, &req); err != nil {
			return fmt.Errorf("invalid project request: %w", err)
		}
		bodyPath = req.GetPathSessionId()
	case ":resume":
		var req loomv1.ProjectResumeSessionRequest
		if err := protojson.Unmarshal(body, &req); err != nil {
			return fmt.Errorf("invalid project request: %w", err)
		}
		bodyPath = req.GetScope().GetPathSessionId()
	case ":resolveExecutionGap":
		var req loomv1.ProjectResolveExecutionGapRequest
		if err := protojson.Unmarshal(body, &req); err != nil {
			return fmt.Errorf("invalid project request: %w", err)
		}
		bodyPath = req.GetScope().GetPathSessionId()
	}
	if bodyPath != "" && bodyPath != pathID {
		return fmt.Errorf("project session path does not match request body")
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
	protection := http.NewCrossOriginProtection()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")

		// Omitting a CORS response header alone cannot prevent a simple
		// cross-origin POST from reaching a state-changing handler.
		w.Header().Add("Vary", "Origin")
		allowedOrigin := h.getAllowedOrigin(origin)
		if allowedOrigin == "" && protection.Check(r) != nil {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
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

// handleOpenAPISpec serves the main contract with FeedService operations
// merged in. Separate feed discovery is also available at /openapi/feed.json.
func (h *HTTPServer) handleOpenAPISpec(w http.ResponseWriter, r *http.Request) {
	spec, err := os.ReadFile("gen/openapiv2/loom/v1/loom.swagger.json")
	if err != nil {
		h.logger.Error("Failed to read OpenAPI spec", zap.Error(err))
		http.Error(w, "OpenAPI spec not found", 404)
		return
	}
	feedSpec, err := os.ReadFile("gen/openapiv2/loom/v1/feed.swagger.json")
	if err != nil {
		h.logger.Error("Failed to read Feed OpenAPI spec", zap.Error(err))
		http.Error(w, "Feed OpenAPI spec unavailable", 500)
		return
	}
	merged, err := mergeFeedOpenAPI(spec, feedSpec)
	if err != nil {
		h.logger.Error("Failed to merge OpenAPI spec", zap.Error(err))
		http.Error(w, "OpenAPI spec unavailable", 500)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(merged)
}
func mergeFeedOpenAPI(main, feedSpec []byte) ([]byte, error) {
	var base, extra map[string]json.RawMessage
	if err := json.Unmarshal(main, &base); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(feedSpec, &extra); err != nil {
		return nil, err
	}
	for _, section := range []string{"paths", "definitions"} {
		var left, right map[string]json.RawMessage
		if err := json.Unmarshal(base[section], &left); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(extra[section], &right); err != nil {
			return nil, err
		}
		for k, v := range right {
			if _, exists := left[k]; !exists {
				left[k] = v
			}
		}
		var err error
		base[section], err = json.Marshal(left)
		if err != nil {
			return nil, err
		}
	}
	return json.Marshal(base)
}
func (h *HTTPServer) handleFeedOpenAPISpec(w http.ResponseWriter, r *http.Request) {
	spec, err := os.ReadFile("gen/openapiv2/loom/v1/feed.swagger.json")
	if err != nil {
		http.Error(w, "Feed OpenAPI spec not found", 404)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(spec)
}

func (h *HTTPServer) hitlStorageError(w http.ResponseWriter, err error) {
	if h.logger != nil {
		h.logger.Error("HITL storage operation failed", zap.Error(err))
	}
	http.Error(w, "Unable to access HITL request store", http.StatusInternalServerError)
}

// handleHumanRequestRespond answers a stored HITL hold. Unlike the regular
// grpc-gateway paths this handler accesses the store directly, so it MUST
// authenticate independently. Fail closed when the dedicated secret is unset.
// SQLite uses a dedicated operator token; Postgres uses JWT + tenant RLS.
func (h *HTTPServer) handleHumanRequestRespond(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if len(h.hitlOperators) == 0 && h.hitlAuth == nil {
		http.Error(w, "HITL HTTP responses are disabled", http.StatusServiceUnavailable)
		return
	}
	// A dedicated bearer token must not traverse an unencrypted remote HTTP
	// connection. Loopback is allowed for the local IDE and a same-host TLS proxy.
	if !secureHTTP(r) {
		http.Error(w, "HITL HTTP responses require TLS or a loopback connection", http.StatusForbidden)
		return
	}
	ctx := r.Context()
	actor := ""
	if h.hitlAuth != nil {
		// Match the configured gRPC JWT validator and carry the verified user
		// into the Postgres store context; without this the RLS query cannot
		// locate the held request. Optional JWT mode is still strict here.
		var err error
		ctx, err = h.hitlAuth.authenticateHeaders(ctx, r.Header.Values("Authorization"))
		if err != nil || postgres.UserIDFromContext(ctx) == "" {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		actor = "user:" + postgres.UserIDFromContext(ctx)
	} else {
		actor = h.operatorIdentity(r)
		if actor == "" {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
	}
	if h.hitlStore == nil {
		http.Error(w, "The HITL request store is not available on this server.", http.StatusNotImplemented)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/v1/human-requests/")
	requestID, ok := strings.CutSuffix(path, ":respond")
	if !ok || requestID == "" || len(requestID) > 256 || strings.Contains(requestID, "/") {
		http.Error(w, "Expected /v1/human-requests/{request_id}:respond", http.StatusBadRequest)
		return
	}
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		http.Error(w, "Content-Type must be application/json", http.StatusUnsupportedMediaType)
		return
	}
	const maxBodyBytes = 16 << 10
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	decoder.DisallowUnknownFields()
	var body struct {
		Status   string `json:"status"`
		Response string `json:"response"`
	}
	if err := decoder.Decode(&body); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			http.Error(w, "Request body too large", http.StatusRequestEntityTooLarge)
		} else {
			http.Error(w, "Invalid JSON request", http.StatusBadRequest)
		}
		return
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		http.Error(w, "Expected exactly one JSON object", http.StatusBadRequest)
		return
	}
	switch body.Status {
	case "approved", "rejected", "responded":
	default:
		http.Error(w, "invalid status (must be approved, rejected, or responded)", http.StatusBadRequest)
		return
	}
	before, err := h.hitlStore.Get(ctx, requestID)
	if err != nil || before == nil {
		if err == nil || errors.Is(err, shuttle.ErrHumanRequestNotFound) {
			http.Error(w, "Request not found", http.StatusNotFound)
		} else {
			h.hitlStorageError(w, err)
		}
		return
	}
	if before.RequestType == "parked" {
		http.Error(w, "parked turns must be decided through ResumeChat", http.StatusConflict)
		return
	}
	decisions, ok := h.hitlStore.(shuttle.HumanDecisionStore)
	if !ok {
		h.hitlStorageError(w, errors.New("store does not support explicit decision outcomes"))
		return
	}
	outcome, err := decisions.DecideRequest(ctx, requestID, body.Status, body.Response, actor, nil)
	if err != nil {
		if errors.Is(err, shuttle.ErrHumanRequestNotFound) {
			http.Error(w, "Request not found", http.StatusNotFound)
		} else {
			h.hitlStorageError(w, err)
		}
		return
	}
	switch outcome {
	case shuttle.DecisionApplied:
	case shuttle.DecisionAlreadyDecided, shuttle.DecisionExpired:
		http.Error(w, string(outcome), http.StatusConflict)
		return
	default:
		h.hitlStorageError(w, errors.New("unexpected decision outcome"))
		return
	}
	// The atomic write itself proved that this request was applied. Do not
	// risk turning a committed decision into an apparent failure on readback.
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"requestId":   requestID,
		"status":      body.Status,
		"respondedBy": actor,
	})
}

// handleStreamWeaveSSE handles SSE streaming for /v1/weave:stream
func (h *HTTPServer) handleStreamWeaveSSE(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	ctx := withHTTPSlotOrigin(r.Context(), r)

	// Parse request body
	var req loomv1.WeaveRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, fmt.Sprintf("Invalid request: %v", err), http.StatusBadRequest)
		return
	}
	h.serveWeaveSSE(ctx, w, r, func(stream *sseStreamWrapper) error {
		return h.grpcServer.StreamWeave(&req, stream)
	})
}

func (h *HTTPServer) handleStreamProjectWeaveSSE(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if err := projectSessionsUnavailable(); err != nil {
		http.Error(w, err.Error(), http.StatusNotImplemented)
		return
	}
	id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/project-sessions/"), ":streamWeave")
	if id == "" || strings.Contains(id, "/") {
		http.Error(w, "Invalid session ID", http.StatusBadRequest)
		return
	}
	var req loomv1.ProjectWeaveRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, fmt.Sprintf("Invalid request: %v", err), http.StatusBadRequest)
		return
	}
	if req.PathSessionId != "" && req.PathSessionId != id {
		http.Error(w, "Session IDs do not match", http.StatusBadRequest)
		return
	}
	req.PathSessionId = id
	h.serveWeaveSSE(withHTTPSlotOrigin(r.Context(), r), w, r, func(stream *sseStreamWrapper) error {
		return h.grpcServer.StreamProjectWeave(&req, stream)
	})
}

func (h *HTTPServer) serveWeaveSSE(ctx context.Context, w http.ResponseWriter, r *http.Request, run func(*sseStreamWrapper) error) {
	if key := r.Header.Get("X-Loom-Idempotency-Key"); key != "" {
		md, _ := metadata.FromIncomingContext(ctx)
		md = md.Copy()
		md.Set(types.IdempotencyKeyMetadataKey, key)
		ctx = metadata.NewIncomingContext(ctx, md)
	}
	// Set SSE headers
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no") // Disable nginx buffering

	// Flush headers immediately
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}

	// Create gRPC stream
	stream := &sseStreamWrapper{
		ctx:     ctx,
		writer:  w,
		flusher: w.(http.Flusher),
		logger:  h.logger,
	}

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
			case <-ctx.Done():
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

	// Execute StreamWeave
	if err := run(stream); err != nil {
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
		h.handleAppsIndex(w, r)
		return
	}

	// Reject path traversal or invalid characters in app name.
	if !isValidAppName(name) {
		http.Error(w, "Invalid app name", http.StatusBadRequest)
		return
	}
	h.handleAppHTML(w, r, name)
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

// handleRetiredTrajectoryAppend authenticates and refuses the retired write
// route without reading its body. Gateway decoding otherwise precedes service
// authorization and can buffer arbitrarily expensive attacker-controlled input.
func (h *HTTPServer) handleRetiredTrajectoryAppend(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if h.auth == nil || r.Header.Get("Authorization") == "" {
		http.Error(w, "bearer token required", http.StatusUnauthorized)
		return
	}
	if _, err := h.auth.authenticateHeaders(r.Context(), r.Header.Values("Authorization")); err != nil {
		code := http.StatusUnauthorized
		if status.Code(err) == codes.InvalidArgument {
			code = http.StatusBadRequest
		}
		http.Error(w, status.Convert(err).Message(), code)
		return
	}
	// The same result for every project; this route discloses no existence or binding.
	http.Error(w, "trajectory archive is read-only", http.StatusForbidden)
}
