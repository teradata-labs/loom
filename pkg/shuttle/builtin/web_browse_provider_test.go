// Copyright © 2026 Teradata Corporation - All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package builtin

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/teradata-labs/loom/pkg/session"
	"github.com/teradata-labs/loom/pkg/shuttle"
)

// fakeBrowserProvider is an in-memory BrowserProvider without a task agent.
type fakeBrowserProvider struct {
	name    string
	missing string

	mu     sync.Mutex
	endErr error         // returned by End
	block  bool          // End waits for ctx to be done
	ends   []string      // session IDs End was called with
	gotCtx chan struct{} // closed when a blocking End starts
}

func (f *fakeBrowserProvider) Name() string          { return f.name }
func (f *fakeBrowserProvider) MissingConfig() string { return f.missing }
func (f *fakeBrowserProvider) Start(context.Context, BrowserStartOptions) (BrowserSession, error) {
	return BrowserSession{ID: f.name + "-1", LiveViewURL: "https://live.example/" + f.name}, nil
}
func (f *fakeBrowserProvider) Navigate(context.Context, string, string) error { return nil }
func (f *fakeBrowserProvider) Content(context.Context, string, int, int) (map[string]interface{}, error) {
	return map[string]interface{}{"url": "https://example.com/", "title": "Example", "text": "Example"}, nil
}
func (f *fakeBrowserProvider) Screenshot(context.Context, string) ([]byte, error) { return nil, nil }
func (f *fakeBrowserProvider) Click(context.Context, string, BrowserClick) error  { return nil }
func (f *fakeBrowserProvider) Type(context.Context, string, string, string) error { return nil }
func (f *fakeBrowserProvider) Key(context.Context, string, []string) error        { return nil }
func (f *fakeBrowserProvider) Scroll(context.Context, string, float64, float64, float64) error {
	return nil
}
func (f *fakeBrowserProvider) End(ctx context.Context, sessionID string) error {
	f.mu.Lock()
	f.ends = append(f.ends, sessionID)
	err, block := f.endErr, f.block
	f.mu.Unlock()
	if block {
		close(f.gotCtx)
		<-ctx.Done()
		return ctx.Err()
	}
	return err
}

func toolWith(providers ...*fakeBrowserProvider) *WebBrowseTool {
	m := map[string]func() BrowserProvider{}
	for _, p := range providers {
		p := p
		m[p.name] = func() BrowserProvider { return p }
	}
	return &WebBrowseTool{providers: m}
}

func sessionCtx(t *testing.T) (context.Context, string) {
	id := "sess-" + t.Name()
	t.Cleanup(func() { forgetBrowseSession(id) })
	return session.WithSessionID(context.Background(), id), id
}

func TestWebBrowseStartFlagsFollowProvider(t *testing.T) {
	t.Setenv(AnchorAPIKeyEnv, "fake")
	anchor := NewWebBrowseTool().InputSchema()
	other := toolWith(&fakeBrowserProvider{name: "other"}).InputSchema()
	for _, name := range []string{"captcha_solver", "extra_stealth"} {
		require.Contains(t, anchor.Properties, name)
		require.NotContains(t, other.Properties, name)
	}
}

func TestWebBrowseTool_Traits(t *testing.T) {
	tool := NewWebBrowseTool()
	wrapped := shuttle.NewPromptAwareTool(tool, stubRegistry{}, "tools.web_browse")
	for _, tl := range []shuttle.Tool{tool, wrapped} {
		assert.True(t, shuttle.IsExplicitOnly(tl), "kept out of dynamic registration")
		assert.True(t, shuttle.IsApprovalRequired(tl), "indexed as requiring approval")
		assert.False(t, shuttle.IsConcurrencySafe(tl))
	}
}

func TestWebBrowseTool_StartWithoutSessionID(t *testing.T) {
	p := &fakeBrowserProvider{name: "fake"}
	result, err := toolWith(p).Execute(context.Background(), map[string]interface{}{"action": "start"})
	require.NoError(t, err)
	assert.False(t, result.Success)
	assert.Equal(t, "NO_SESSION_CONTEXT", result.Error.Code)
	_, open := lookupBrowseSession("")
	assert.False(t, open, "sessionless callers never share a browser")
}

func TestWebBrowseTool_ProviderSelection(t *testing.T) {
	t.Run("only configured provider is used", func(t *testing.T) {
		ctx, _ := sessionCtx(t)
		tool := toolWith(&fakeBrowserProvider{name: "a", missing: "no key"}, &fakeBrowserProvider{name: "b"})
		result, err := tool.Execute(ctx, map[string]interface{}{"action": "start"})
		require.NoError(t, err)
		require.True(t, result.Success, "%+v", result.Error)
		assert.Equal(t, "b", result.Metadata["provider"])
	})
	t.Run("none configured", func(t *testing.T) {
		ctx, _ := sessionCtx(t)
		result, err := toolWith(&fakeBrowserProvider{name: "a", missing: "no key"}).Execute(ctx, map[string]interface{}{"action": "start"})
		require.NoError(t, err)
		assert.Equal(t, "NO_PROVIDER", result.Error.Code)
		assert.Contains(t, result.Error.Message, "a: no key")
	})
	t.Run("several configured needs a choice", func(t *testing.T) {
		ctx, _ := sessionCtx(t)
		result, err := toolWith(&fakeBrowserProvider{name: "a"}, &fakeBrowserProvider{name: "b"}).Execute(ctx, map[string]interface{}{"action": "start"})
		require.NoError(t, err)
		assert.Equal(t, "INVALID_PROVIDER", result.Error.Code)
	})
	t.Run("setting picks the provider", func(t *testing.T) {
		ctx, _ := sessionCtx(t)
		t.Setenv(WebBrowseProviderEnv, "A")
		result, err := toolWith(&fakeBrowserProvider{name: "a"}, &fakeBrowserProvider{name: "b"}).Execute(ctx, map[string]interface{}{"action": "start"})
		require.NoError(t, err)
		require.True(t, result.Success, "%+v", result.Error)
		assert.Equal(t, "a", result.Metadata["provider"])
	})
	t.Run("unknown setting", func(t *testing.T) {
		ctx, _ := sessionCtx(t)
		t.Setenv(WebBrowseProviderEnv, "nope")
		result, err := toolWith(&fakeBrowserProvider{name: "a"}).Execute(ctx, map[string]interface{}{"action": "start"})
		require.NoError(t, err)
		assert.Equal(t, "INVALID_PROVIDER", result.Error.Code)
	})
}

func TestWebBrowseTool_TaskNotSupported(t *testing.T) {
	ctx, _ := sessionCtx(t)
	tool := toolWith(&fakeBrowserProvider{name: "fake"})
	_, err := tool.Execute(ctx, map[string]interface{}{"action": "start"})
	require.NoError(t, err)

	result, err := tool.Execute(ctx, map[string]interface{}{"action": "task", "prompt": "do it"})
	require.NoError(t, err)
	assert.Equal(t, "NOT_SUPPORTED", result.Error.Code)
}

// A failed end keeps the session so it can be ended again; it bills until then.
func TestWebBrowseTool_EndFailureKeepsSession(t *testing.T) {
	tool, fake, ctx := setupWebBrowse(t)
	loomSessionID := session.SessionIDFromContext(ctx)
	_, err := tool.Execute(ctx, map[string]interface{}{"action": "start"})
	require.NoError(t, err)

	fake.mu.Lock()
	fake.statusOf["/v1/sessions/anchor-123"] = http.StatusInternalServerError
	fake.mu.Unlock()

	result, err := tool.Execute(ctx, map[string]interface{}{"action": "end"})
	require.NoError(t, err)
	assert.False(t, result.Success)
	assert.Equal(t, "END_FAILED", result.Error.Code)
	assert.True(t, result.Error.Retryable)
	_, open := lookupBrowseSession(loomSessionID)
	assert.True(t, open, "the session stays endable")

	fake.mu.Lock()
	delete(fake.statusOf, "/v1/sessions/anchor-123")
	fake.mu.Unlock()

	result, err = tool.Execute(ctx, map[string]interface{}{"action": "end"})
	require.NoError(t, err)
	require.True(t, result.Success, "%+v", result.Error)
	assert.Equal(t, true, result.Data.(map[string]interface{})["ended"])
	got := fake.last()
	assert.Equal(t, http.MethodDelete, got.Method)
	assert.Equal(t, "/v1/sessions/anchor-123", got.Path)
	_, open = lookupBrowseSession(loomSessionID)
	assert.False(t, open)
}

// A session the provider already ended counts as ended.
func TestWebBrowseTool_EndAfterProviderEnded(t *testing.T) {
	tool, fake, ctx := setupWebBrowse(t)
	_, err := tool.Execute(ctx, map[string]interface{}{"action": "start"})
	require.NoError(t, err)
	fake.mu.Lock()
	fake.statusOf["/v1/sessions/anchor-123"] = http.StatusNotFound
	fake.mu.Unlock()

	result, err := tool.Execute(ctx, map[string]interface{}{"action": "end"})
	require.NoError(t, err)
	require.True(t, result.Success, "%+v", result.Error)
	_, open := lookupBrowseSession(session.SessionIDFromContext(ctx))
	assert.False(t, open)
}

func TestWebBrowseCleanupHook_LogsFailure(t *testing.T) {
	core, logs := observer.New(zapcore.WarnLevel)
	p := &fakeBrowserProvider{name: "fake", endErr: errors.New("status 500")}
	ctx, loomSessionID := sessionCtx(t)
	tool := toolWith(p)
	_, err := tool.Execute(ctx, map[string]interface{}{"action": "start"})
	require.NoError(t, err)

	hook := newWebBrowseCleanupHook(zap.New(core), nil, tool.providers, time.Second)
	hook(context.Background(), loomSessionID)

	require.Equal(t, 1, logs.Len())
	entry := logs.All()[0]
	assert.Contains(t, entry.Message, "could not end the browser")
	assert.Equal(t, "fake-1", entry.ContextMap()["provider_session_id"])
	assert.Equal(t, []string{"fake-1"}, p.ends)
}

func TestWebBrowseCleanupHook_BoundedByTimeout(t *testing.T) {
	core, logs := observer.New(zapcore.WarnLevel)
	p := &fakeBrowserProvider{name: "fake", block: true, gotCtx: make(chan struct{})}
	ctx, loomSessionID := sessionCtx(t)
	tool := toolWith(p)
	_, err := tool.Execute(ctx, map[string]interface{}{"action": "start"})
	require.NoError(t, err)

	hook := newWebBrowseCleanupHook(zap.New(core), nil, tool.providers, 100*time.Millisecond)
	done := make(chan struct{})
	start := time.Now()
	go func() {
		hook(context.Background(), loomSessionID)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("cleanup hook did not return within its bound")
	}
	assert.Less(t, time.Since(start), 2*time.Second)
	assert.Equal(t, 1, logs.Len(), "a timed-out cleanup is logged")
}
