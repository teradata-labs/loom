// Copyright © 2026 Teradata Corporation - All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package builtin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newMockedKeenableTool returns a tool whose Keenable and Tavily endpoints are
// local servers. Tavily always answers with one result.
func newMockedKeenableTool(t *testing.T, keenable http.HandlerFunc) *WebSearchTool {
	t.Helper()
	keenableServer := httptest.NewServer(keenable)
	t.Cleanup(keenableServer.Close)
	tavilyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"results":[{"title":"Tavily","url":"https://example.com/tavily"}]}`))
	}))
	t.Cleanup(tavilyServer.Close)
	tool := NewWebSearchTool()
	tool.keenableEndpoint = keenableServer.URL
	tool.tavilyEndpoint = tavilyServer.URL
	return tool
}

func TestWebSearchKeenable_ExplicitProvider(t *testing.T) {
	t.Setenv("KEENABLE_API_KEY", "kn-test")
	var body map[string]interface{}
	tool := newMockedKeenableTool(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
		assert.Equal(t, "kn-test", r.Header.Get("X-API-Key"))
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Equal(t, "realtime", body["mode"])
		assert.Equal(t, float64(1000), body["snippet_max_length"])
		assert.Equal(t, true, body["disable_cards"])
		_, _ = w.Write([]byte(`{"results":[
			{"title":"One","url":"https://example.com/1","snippet":"first","published_at":"2026-12-01T00:00:00Z"},
			{"title":"Two","url":"https://example.com/2"}]}`))
	})

	res, err := tool.Execute(context.Background(), map[string]interface{}{
		"query": "go release", "provider": "keenable", "max_results": float64(80),
	})

	require.NoError(t, err)
	require.True(t, res.Success, "%+v", res.Error)
	assert.Equal(t, "go release", body["query"])
	assert.Equal(t, float64(50), body["max_results"], "clamped to the API's maximum")
	data := res.Data.(map[string]interface{})
	assert.Equal(t, "keenable", data["provider"])
	assert.Equal(t, []SearchResult{
		{Title: "One", URL: "https://example.com/1", Snippet: "first", PublishedAt: "2026-12-01T00:00:00Z"},
		{Title: "Two", URL: "https://example.com/2"},
	}, data["results"])
}

// With both keys set, an explicit Keenable choice must not be rewritten to Tavily.
func TestWebSearchKeenable_BothKeysExplicitProvider(t *testing.T) {
	t.Setenv("KEENABLE_API_KEY", "kn-test")
	t.Setenv("TAVILY_API_KEY", "tvly-test")
	tavilyCalled := false
	tavilyServer := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		tavilyCalled = true
	}))
	t.Cleanup(tavilyServer.Close)
	tool := newMockedKeenableTool(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "kn-test", r.Header.Get("X-API-Key"))
		_, _ = w.Write([]byte(`{"results":[{"title":"Keenable","url":"https://example.com/k"}]}`))
	})
	tool.tavilyEndpoint = tavilyServer.URL

	res, err := tool.Execute(context.Background(), map[string]interface{}{
		"query": "go", "provider": "keenable",
	})
	require.NoError(t, err)
	require.True(t, res.Success, "%+v", res.Error)
	assert.False(t, tavilyCalled, "Tavily must not run when the model chose Keenable")
	assert.Equal(t, "keenable", res.Data.(map[string]interface{})["provider"])
}

func TestWebSearchKeenable_KeyDoesNotOverrideModelProvider(t *testing.T) {
	t.Setenv("KEENABLE_API_KEY", "kn-test")
	t.Setenv("TAVILY_API_KEY", "tvly-test")
	tool := newMockedKeenableTool(t, func(http.ResponseWriter, *http.Request) {
		t.Error("Keenable must not be called when the model chose another provider")
	})
	res, err := tool.Execute(context.Background(), map[string]interface{}{
		"query": "go", "provider": "tavily",
	})
	require.NoError(t, err)
	require.True(t, res.Success, "%+v", res.Error)
	assert.Equal(t, "tavily", res.Data.(map[string]interface{})["provider"])
}

func TestWebSearchKeenable_OnlyProvider(t *testing.T) {
	t.Setenv("KEENABLE_API_KEY", "kn-test")
	t.Setenv("TAVILY_API_KEY", "tvly-test")
	t.Setenv(WebSearchOnlyProviderEnv, "keenable")
	tool := newMockedKeenableTool(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "kn-test", r.Header.Get("X-API-Key"), "model api_key is ignored under only_provider")
		_, _ = w.Write([]byte(`{"results":[{"title":"Pinned","url":"https://example.com/k"}]}`))
	})
	res, err := tool.Execute(context.Background(), map[string]interface{}{
		"query": "go", "provider": "brave", "api_key": "brave-key",
	})
	require.NoError(t, err)
	require.True(t, res.Success, "%+v", res.Error)
	assert.Equal(t, "keenable", res.Data.(map[string]interface{})["provider"])
}

func TestWebSearchKeenable_TavilyStaysDefaultWithoutKeenable(t *testing.T) {
	t.Setenv("TAVILY_API_KEY", "tvly-test")
	tool := newMockedKeenableTool(t, func(http.ResponseWriter, *http.Request) {
		t.Error("Keenable must not be called")
	})
	res, err := tool.Execute(context.Background(), map[string]interface{}{"query": "go"})
	require.NoError(t, err)
	require.True(t, res.Success, "%+v", res.Error)
	assert.Equal(t, "tavily", res.Data.(map[string]interface{})["provider"])
}

func TestWebSearchDefaultProvider_FromEnv(t *testing.T) {
	t.Setenv(WebSearchDefaultProviderEnv, "keenable")
	t.Setenv("KEENABLE_API_KEY", "kn-test")
	tool := newMockedKeenableTool(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"results":[{"title":"Default","url":"https://example.com/d"}]}`))
	})
	res, err := tool.Execute(context.Background(), map[string]interface{}{"query": "go"})
	require.NoError(t, err)
	require.True(t, res.Success, "%+v", res.Error)
	assert.Equal(t, "keenable", res.Data.(map[string]interface{})["provider"])
}

func TestWebSearchKeenable_Failures(t *testing.T) {
	for name, tt := range map[string]struct {
		status int
		body   string
		want   string
	}{
		"error status":     {http.StatusPaymentRequired, `{"code":"insufficient_credits"}`, "status 402"},
		"no results array": {http.StatusOK, `{}`, "no results array"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("KEENABLE_API_KEY", "kn-test")
			tool := newMockedKeenableTool(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			})
			res, err := tool.Execute(context.Background(), map[string]interface{}{"query": "go", "provider": "keenable"})
			require.NoError(t, err)
			require.False(t, res.Success)
			assert.Equal(t, "SEARCH_FAILED", res.Error.Code)
			assert.Contains(t, res.Error.Message, tt.want)
		})
	}
}

func TestWebSearchKeenable_MissingKey(t *testing.T) {
	res, err := NewWebSearchTool().Execute(context.Background(), map[string]interface{}{"query": "go", "provider": "keenable"})
	require.NoError(t, err)
	require.False(t, res.Success)
	assert.Equal(t, "MISSING_API_KEY", res.Error.Code)
	assert.Contains(t, res.Error.Suggestion, "KEENABLE_API_KEY")
}
