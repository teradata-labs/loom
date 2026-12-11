// Copyright 2026 Teradata
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"github.com/stretchr/testify/require"
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
)

func TestProjectStreamHTTPUnavailableBeforeSSE(t *testing.T) {
	server := &HTTPServer{}
	request := httptest.NewRequest(http.MethodPost, "/v1/project-sessions/root:streamWeave", strings.NewReader("{}"))
	response := httptest.NewRecorder()
	server.handleStreamProjectWeaveSSE(response, request)
	require.Equal(t, http.StatusNotImplemented, response.Code)
	require.NotContains(t, response.Header().Get("Content-Type"), "text/event-stream")
}

func TestProjectGatewayRejectsMismatchedBodyPath(t *testing.T) {
	tests := []struct {
		action string
		body   string
		valid  bool
	}{
		{":weave", `{"sessionId":"root","pathSessionId":"root","request":{"sessionId":"root"}}`, true},
		{":weave", `{"session_id":"root","path_session_id":"other","request":{"session_id":"root"}}`, false},
		{":resume", `{"scope":{"sessionId":"root","pathSessionId":"root"},"request":{"sessionId":"root"}}`, true},
		{":resume", `{"scope":{"session_id":"root","path_session_id":"other"},"request":{"session_id":"root"}}`, false},
		{":resolveExecutionGap", `{"scope":{"sessionId":"root","pathSessionId":"other"},"request":{"sessionId":"root"}}`, false},
		{":resolveExecutionGap", `{"scope":{"sessionId":"root"},"request":{"sessionId":"root"}}`, true},
		{":weave", `{"pathSessionId":"root","path_session_id":"other"}`, false},
	}
	for _, tt := range tests {
		t.Run(tt.action+tt.body, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "/v1/project-sessions/root"+tt.action, strings.NewReader(tt.body))
			err := validateProjectGatewayBody(request)
			if !tt.valid {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			body, err := io.ReadAll(request.Body)
			require.NoError(t, err)
			require.Equal(t, tt.body, string(body))
		})
	}
}

func TestProjectRecoveryHTTPUnavailable(t *testing.T) {
	mux := runtime.NewServeMux()
	require.NoError(t, loomv1.RegisterLoomServiceHandlerServer(context.Background(), mux, &Server{}))
	for _, action := range []string{"resume", "resolveExecutionGap"} {
		t.Run(action, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "/v1/project-sessions/root:"+action,
				strings.NewReader(`{"scope":{"sessionId":"root","projectId":"project"},"request":{"sessionId":"root"}}`))
			response := httptest.NewRecorder()
			mux.ServeHTTP(response, request)
			require.Equal(t, http.StatusNotImplemented, response.Code)
		})
	}
}
