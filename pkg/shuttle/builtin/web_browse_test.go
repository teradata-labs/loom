// Copyright © 2026 Teradata Corporation - All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/session"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"github.com/teradata-labs/loom/pkg/types"
)

// anchorCall is one request the fake Anchor server received.
type anchorCall struct {
	Method string
	Path   string
	Query  string
	APIKey string
	Body   map[string]interface{}
}

// fakeAnchor records requests and answers like the Anchor REST API.
type fakeAnchor struct {
	mu         sync.Mutex
	calls      []anchorCall
	statusOf   map[string]int // path -> forced status
	createBody string         // overrides the create response body when set
	listBody   string         // simulate an empty or unfiltered status response
	createdTag string         // tag sent with the last create call
}

// startTag returns the session tag a create call sent.
func startTag(body map[string]interface{}) string {
	sess, _ := body["session"].(map[string]interface{})
	tags, _ := sess["tags"].([]interface{})
	if len(tags) != 1 {
		return ""
	}
	tag, _ := tags[0].(string)
	return tag
}

func (f *fakeAnchor) handler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		call := anchorCall{Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery, APIKey: r.Header.Get("anchor-api-key")}
		if len(raw) > 0 {
			require.NoError(t, json.Unmarshal(raw, &call.Body))
		}
		f.mu.Lock()
		f.calls = append(f.calls, call)
		status := f.statusOf[r.URL.Path]
		if r.Method == http.MethodPost && r.URL.Path == "/v1/sessions" {
			// Anchor allocates the session even when the reply then fails.
			f.createdTag = startTag(call.Body)
		}
		createBody, createdTag, listBody := f.createBody, f.createdTag, f.listBody
		f.mu.Unlock()

		if status != 0 {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"error":{"code":404,"message":"Session not found"}}`))
			return
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/sessions":
			if createBody != "" {
				_, _ = w.Write([]byte(createBody))
				return
			}
			_, _ = w.Write([]byte(`{"data":{"id":"anchor-123","cdp_url":"wss://cdp","live_view_url":"https://live.example/anchor-123"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/sessions/all/status":
			if listBody != "" {
				_, _ = w.Write([]byte(listBody))
				return
			}
			items := "[]"
			if tag := r.URL.Query().Get("tags"); tag != "" && tag == createdTag {
				items = fmt.Sprintf(`[{"session_id":"orphan-1","status":"running","tags":[%q],"created_at":"2026-12-16T00:00:00Z"}]`, tag)
			}
			_, _ = w.Write([]byte(`{"data":{"count":1,"items":` + items + `}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/sessions/anchor-123/screenshot":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write([]byte("\x89PNG fake"))
		case r.URL.Path == "/v1/tools/execute-code":
			if strings.Contains(r.URL.RawQuery, "not-ready") {
				_, _ = w.Write([]byte(`{"success":false,"message":"failed","error":"page is not ready"}`))
				return
			}
			_, _ = w.Write([]byte(`{"success":true,"message":"ok","output":"{\"url\":\"https://example.com/\",\"title\":\"Example Domain\",\"text\":\"Example Domain\",\"truncated\":false}"}`))
		case r.URL.Path == "/v1/tools/perform-web-task":
			_, _ = w.Write([]byte(`{"data":{"result":{"title":"Example Domain"}}}`))
		default:
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		}
	}
}

func (f *fakeAnchor) last() anchorCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[len(f.calls)-1]
}

func (f *fakeAnchor) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

// setupWebBrowse points the tool at a fake Anchor server and gives the test
// its own Loom session ID, so tests never share browseSessions entries.
func setupWebBrowse(t *testing.T) (*WebBrowseTool, *fakeAnchor, context.Context) {
	fake := &fakeAnchor{statusOf: map[string]int{}}
	server := httptest.NewServer(fake.handler(t))
	t.Cleanup(server.Close)

	t.Setenv(AnchorAPIKeyEnv, "test-key")
	t.Setenv("LOOM_WEB_BROWSE_ANCHOR_ENDPOINT", server.URL)
	t.Setenv("LOOM_DATA_DIR", t.TempDir())

	loomSessionID := "sess-" + t.Name()
	t.Cleanup(func() { forgetBrowseSession(loomSessionID) })
	return NewWebBrowseTool(), fake, session.WithSessionID(context.Background(), loomSessionID)
}

func TestWebBrowseTool_NameAndSchema(t *testing.T) {
	tool := NewWebBrowseTool()
	assert.Equal(t, "web_browse", tool.Name())

	schema := tool.InputSchema()
	assert.Equal(t, []string{"action"}, schema.Required)
	for _, a := range WebBrowseActions {
		assert.Contains(t, schema.Properties["action"].Enum, a)
	}
	assert.False(t, shuttle.IsConcurrencySafe(tool), "steps on one browser depend on order")
}

func TestWebBrowseTool_MissingAPIKey(t *testing.T) {
	ctx, _ := sessionCtx(t)
	result, err := NewWebBrowseTool().Execute(ctx, map[string]interface{}{"action": "start"})
	require.NoError(t, err)
	assert.False(t, result.Success)
	assert.Equal(t, "NO_PROVIDER", result.Error.Code)
	assert.Contains(t, result.Error.Message, "anchorbrowser_api_key")
}

func TestWebBrowseTool_NoSession(t *testing.T) {
	tool, fake, ctx := setupWebBrowse(t)

	result, err := tool.Execute(ctx, map[string]interface{}{"action": "navigate", "url": "https://example.com"})
	require.NoError(t, err)
	assert.False(t, result.Success)
	assert.Equal(t, "NO_SESSION", result.Error.Code)

	result, err = tool.Execute(ctx, map[string]interface{}{"action": "end"})
	require.NoError(t, err)
	assert.True(t, result.Success, "end without a session is a no-op")
	assert.Equal(t, 0, fake.count())
}

func TestWebBrowseTool_SessionFlow(t *testing.T) {
	tool, fake, ctx := setupWebBrowse(t)

	result, err := tool.Execute(ctx, map[string]interface{}{"action": "start"})
	require.NoError(t, err)
	require.True(t, result.Success, "%+v", result.Error)
	assert.Equal(t, "https://live.example/anchor-123", result.Data.(map[string]interface{})["live_view_url"])
	start := fake.last()
	assert.Equal(t, "/v1/sessions", start.Path)
	assert.Equal(t, "test-key", start.APIKey)
	assert.Regexp(t, `^loom-web-browse-[0-9a-f]{16}$`, startTag(start.Body))
	assert.Equal(t, map[string]interface{}{"session": map[string]interface{}{"tags": []interface{}{startTag(start.Body)}}}, start.Body,
		"default session sends only the start tag")

	steps := []struct {
		params   map[string]interface{}
		method   string
		path     string
		query    string
		wantBody map[string]interface{}
		code     string // page actions: expected Playwright code, sent to execute-code
	}{
		{
			params:   map[string]interface{}{"action": "navigate", "url": "https://example.com"},
			method:   http.MethodPost,
			path:     "/v1/sessions/anchor-123/goto",
			wantBody: map[string]interface{}{"url": "https://example.com"},
		},
		{
			params: map[string]interface{}{"action": "click", "x": 100.0, "y": 200.0},
			code:   "await page.mouse.click(100, 200); return true;",
		},
		{
			params: map[string]interface{}{"action": "click", "selector": "#submit"},
			code:   `await page.click("#submit", { timeout: 10000 }); return true;`,
		},
		{
			params: map[string]interface{}{"action": "type", "text": "hello"},
			code:   `await page.keyboard.type("hello"); return true;`,
		},
		{
			params: map[string]interface{}{"action": "type", "selector": "input[name='custtel']", "text": "555-0100"},
			code:   `await page.fill("input[name='custtel']", "555-0100", { timeout: 10000 }); return true;`,
		},
		{
			params: map[string]interface{}{"action": "key", "keys": []interface{}{"Ctrl", "L"}},
			code:   `await page.keyboard.press("Control+L"); return true;`,
		},
		{
			params: map[string]interface{}{"action": "scroll", "x": 640.0, "y": 400.0, "delta_y": 300.0},
			code:   "await page.mouse.move(640, 400); await page.mouse.wheel(0, 300); return true;",
		},
		{
			params:   map[string]interface{}{"action": "task", "prompt": "Return the page title", "url": "https://example.com"},
			method:   http.MethodPost,
			path:     "/v1/tools/perform-web-task",
			query:    "sessionId=anchor-123",
			wantBody: map[string]interface{}{"prompt": "Return the page title", "url": "https://example.com"},
		},
		{
			params: map[string]interface{}{"action": "end"},
			method: http.MethodDelete,
			path:   "/v1/sessions/anchor-123",
		},
	}
	for _, step := range steps {
		action := step.params["action"].(string)
		result, err := tool.Execute(ctx, step.params)
		require.NoError(t, err, action)
		require.True(t, result.Success, "%s: %+v", action, result.Error)

		if action != "end" {
			assert.Equal(t, true, result.Data.(map[string]interface{})["session_open"], action)
		}

		got := fake.last()
		if step.code != "" {
			assert.Equal(t, "/v1/tools/execute-code", got.Path, action)
			assert.Equal(t, "sessionId=anchor-123", got.Query, action)
			assert.Equal(t, map[string]interface{}{"code": step.code}, got.Body, action)
			continue
		}
		assert.Equal(t, step.method, got.Method, action)
		assert.Equal(t, step.path, got.Path, action)
		assert.Equal(t, step.query, got.Query, action)
		assert.Equal(t, step.wantBody, got.Body, action)
	}

	result, err = tool.Execute(ctx, map[string]interface{}{"action": "navigate", "url": "https://example.com"})
	require.NoError(t, err)
	assert.Equal(t, "NO_SESSION", result.Error.Code, "end forgets the session")
}

func TestWebBrowseTool_TaskReturnsResult(t *testing.T) {
	tool, _, ctx := setupWebBrowse(t)
	_, err := tool.Execute(ctx, map[string]interface{}{"action": "start"})
	require.NoError(t, err)

	result, err := tool.Execute(ctx, map[string]interface{}{"action": "task", "prompt": "Return the page title"})
	require.NoError(t, err)
	require.True(t, result.Success)
	resp := result.Data.(map[string]interface{})["response"].(map[string]interface{})
	assert.Equal(t, map[string]interface{}{"title": "Example Domain"}, resp["result"])
}

func TestWebBrowseTool_StartOptions(t *testing.T) {
	tool, fake, ctx := setupWebBrowse(t)

	result, err := tool.Execute(ctx, map[string]interface{}{
		"action":         "start",
		"url":            "https://example.com",
		"proxy_country":  "de",
		"captcha_solver": true,
		"extra_stealth":  true,
	})
	require.NoError(t, err)
	require.True(t, result.Success)

	body := fake.last().Body
	assert.Equal(t, map[string]interface{}{
		"session": map[string]interface{}{
			"initial_url": "https://example.com",
			"proxy":       map[string]interface{}{"active": true, "type": "anchor_proxy", "country_code": "de"},
			"tags":        []interface{}{startTag(body)},
		},
		"browser": map[string]interface{}{
			"captcha_solver": map[string]interface{}{"active": true},
			"extra_stealth":  map[string]interface{}{"active": true},
		},
	}, body)
}

func TestWebBrowseTool_StartTwice(t *testing.T) {
	tool, fake, ctx := setupWebBrowse(t)

	_, err := tool.Execute(ctx, map[string]interface{}{"action": "start"})
	require.NoError(t, err)
	result, err := tool.Execute(ctx, map[string]interface{}{"action": "start"})
	require.NoError(t, err)
	assert.False(t, result.Success)
	assert.Equal(t, "SESSION_EXISTS", result.Error.Code)
	assert.Equal(t, 1, fake.count(), "second start does not open another billed session")
}

func TestWebBrowseTool_Screenshot(t *testing.T) {
	tool, _, ctx := setupWebBrowse(t)
	_, err := tool.Execute(ctx, map[string]interface{}{"action": "start"})
	require.NoError(t, err)

	result, err := tool.Execute(ctx, map[string]interface{}{"action": "screenshot"})
	require.NoError(t, err)
	require.True(t, result.Success, "%+v", result.Error)

	path := result.Data.(map[string]interface{})["path"].(string)
	assert.Equal(t, filepath.Join(os.Getenv("LOOM_DATA_DIR"), "artifacts", "sessions",
		session.SessionIDFromContext(ctx), "scratchpad", "web-browse"), filepath.Dir(filepath.Dir(path)))
	png, err := os.ReadFile(path) // #nosec G304 -- path written by the tool under a test temp dir
	require.NoError(t, err)
	assert.Equal(t, []byte("\x89PNG fake"), png)
}

func TestWebBrowseTool_SessionEndedRemotely(t *testing.T) {
	tool, fake, ctx := setupWebBrowse(t)
	_, err := tool.Execute(ctx, map[string]interface{}{"action": "start"})
	require.NoError(t, err)

	fake.mu.Lock()
	fake.statusOf["/v1/sessions/anchor-123/goto"] = http.StatusNotFound
	fake.mu.Unlock()

	result, err := tool.Execute(ctx, map[string]interface{}{"action": "navigate", "url": "https://example.com"})
	require.NoError(t, err)
	assert.Equal(t, "SESSION_ENDED", result.Error.Code)
	_, open := lookupBrowseSession(session.SessionIDFromContext(ctx))
	assert.False(t, open)
}

func TestWebBrowseTool_InvalidParams(t *testing.T) {
	tool, _, ctx := setupWebBrowse(t)
	_, err := tool.Execute(ctx, map[string]interface{}{"action": "start"})
	require.NoError(t, err)

	for _, params := range []map[string]interface{}{
		{},
		{"action": "navigate"},
		{"action": "click"},
		{"action": "type"},
		{"action": "key"},
		{"action": "scroll", "x": 1.0, "y": 1.0},
		{"action": "task"},
	} {
		result, err := tool.Execute(ctx, params)
		require.NoError(t, err)
		assert.Equal(t, "INVALID_PARAMS", result.Error.Code, "%v", params)
	}

	result, err := tool.Execute(ctx, map[string]interface{}{"action": "fly"})
	require.NoError(t, err)
	assert.Equal(t, "INVALID_ACTION", result.Error.Code)
}

func TestWebBrowseCleanupHook_EndsBrowser(t *testing.T) {
	tool, fake, ctx := setupWebBrowse(t)
	loomSessionID := session.SessionIDFromContext(ctx)
	hook := NewWebBrowseCleanupHook(nil, nil)

	hook(context.Background(), loomSessionID)
	assert.Equal(t, 0, fake.count(), "no browser, no request")

	_, err := tool.Execute(ctx, map[string]interface{}{"action": "start"})
	require.NoError(t, err)
	hook(context.Background(), loomSessionID)

	got := fake.last()
	assert.Equal(t, http.MethodDelete, got.Method)
	assert.Equal(t, "/v1/sessions/anchor-123", got.Path)
	_, open := lookupBrowseSession(loomSessionID)
	assert.False(t, open)
}

func TestWebBrowseTool_ConcurrentSessions(t *testing.T) {
	tool, _, _ := setupWebBrowse(t)

	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := fmt.Sprintf("concurrent-%d", i)
			defer forgetBrowseSession(id)
			ctx := session.WithSessionID(context.Background(), id)
			result, err := tool.Execute(ctx, map[string]interface{}{"action": "start"})
			assert.NoError(t, err)
			assert.True(t, result.Success)
			result, err = tool.Execute(ctx, map[string]interface{}{"action": "navigate", "url": "https://example.com"})
			assert.NoError(t, err)
			assert.True(t, result.Success)
		}(i)
	}
	wg.Wait()
}

func TestWebBrowseTool_Content(t *testing.T) {
	tool, fake, ctx := setupWebBrowse(t)
	_, err := tool.Execute(ctx, map[string]interface{}{"action": "start"})
	require.NoError(t, err)

	result, err := tool.Execute(ctx, map[string]interface{}{"action": "content", "max_chars": 500.0})
	require.NoError(t, err)
	require.True(t, result.Success, "%+v", result.Error)

	data := result.Data.(map[string]interface{})
	assert.Equal(t, "https://example.com/", data["url"])
	assert.Equal(t, "Example Domain", data["title"])
	assert.Equal(t, "Example Domain", data["text"])
	assert.Equal(t, false, data["truncated"])
	assert.Equal(t, true, data["session_open"])

	got := fake.last()
	assert.Equal(t, "/v1/tools/execute-code", got.Path)
	assert.Equal(t, "sessionId=anchor-123", got.Query)
	assert.Contains(t, got.Body["code"], "text.slice(0, 500)")
	assert.Contains(t, got.Body["code"], fmt.Sprintf("}, %d);", MaxContentFields))
}

func TestWebBrowseContentFieldFiltering(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("Node is needed to execute the browser snippet")
	}
	tool, fake, ctx := setupWebBrowse(t)
	for _, action := range []string{"start", "content"} {
		res, err := tool.Execute(ctx, map[string]interface{}{"action": action})
		require.NoError(t, err)
		require.True(t, res.Success)
	}
	// Execute the exact outgoing snippet with synthetic DOM controls.
	const fixture = `
const getComputedStyle = () => ({visibility:"visible"});
const controls = [
  {type:"hidden", name:"csrf"}, {hidden:true}, {type:"password"},
  {name:"card_number"}, {id:"security-code"}, {autocomplete:"billing cc-exp"},
  {name:"expiry_month"}, {placeholder:"CVV"}, {labels:[{textContent:"Card number"}]},
  {name:"api_key"}, {autocomplete:"one-time-code"}, {name:"authToken"},
  {name:"customer", value:"Alex"}, {type:"checkbox", checked:true, value:"yes"}
].map(e => ({tagName:"INPUT", type:"text", value:"SENSITIVE", getClientRects:()=>[1],
  getAttribute:()=>null, ...e}));
const page = {innerText:()=>"", title:()=>"", url:()=>"", $$eval:(_,fn,max)=>fn(controls,max)};
(async () => {
`
	cmd := exec.CommandContext(t.Context(), "node", "-")
	cmd.Stdin = strings.NewReader(fixture + fake.last().Body["code"].(string) +
		"\n})().then(p => console.log(JSON.stringify(p.fields)));")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
	require.NotContains(t, string(out), "SENSITIVE")
	require.NotContains(t, string(out), "csrf")
	var fields []struct {
		Value   string
		Checked bool
	}
	require.NoError(t, json.Unmarshal(out, &fields))
	require.Len(t, fields, 12)
	assert.Equal(t, "Alex", fields[len(fields)-2].Value)
	assert.True(t, fields[len(fields)-1].Checked)
}

func TestWebBrowseOwnerMismatchCannotEnd(t *testing.T) {
	tool, fake, ctx := setupWebBrowse(t)
	owner := types.ContextWithUserID(ctx, "alice")
	res, err := tool.Execute(owner, map[string]any{"action": "start"})
	require.NoError(t, err)
	require.True(t, res.Success)
	for _, caller := range []context.Context{ctx, types.ContextWithUserID(ctx, "bob")} {
		res, err = tool.Execute(caller, map[string]any{"action": "end"})
		require.NoError(t, err)
		require.False(t, res.Success)
		require.Equal(t, "NO_SESSION", res.Error.Code)
	}
	require.Equal(t, 1, fake.count())
	res, err = tool.Execute(owner, map[string]any{"action": "end"})
	require.NoError(t, err)
	require.True(t, res.Success)
	require.Equal(t, http.MethodDelete, fake.last().Method)
}

func TestWebBrowseScreenshotRetention(t *testing.T) {
	tool, _, ctx := setupWebBrowse(t)
	t.Setenv(WebBrowseMaxScreenshotsEnv, "2")
	run := func(action string) map[string]any {
		res, err := tool.Execute(ctx, map[string]any{"action": action})
		require.NoError(t, err)
		require.True(t, res.Success, "%+v", res.Error)
		return res.Data.(map[string]any)
	}
	run("start")
	first := run("screenshot")["path"].(string)
	note := filepath.Join(filepath.Dir(first), "capture-note.png")
	require.NoError(t, os.WriteFile(note, []byte("keep"), 0o600))
	second := run("screenshot")["path"].(string)
	run("end")
	run("start")
	third := run("screenshot")["path"].(string)
	require.NoFileExists(t, first)
	require.FileExists(t, second)
	require.FileExists(t, third)
	require.FileExists(t, note)
}

func TestWebBrowseConcurrentCaptureDeletion(t *testing.T) {
	tool, _, ctx := setupWebBrowse(t)
	id := session.SessionIDFromContext(ctx)
	other := session.WithSessionID(ctx, id+"-other")
	defer forgetBrowseSession(id + "-other")
	for _, c := range []context.Context{ctx, other} {
		res, err := tool.Execute(c, map[string]any{"action": "start"})
		require.NoError(t, err)
		require.True(t, res.Success)
	}
	unlock := lockCaptures(id)
	var once sync.Once
	defer once.Do(unlock)
	capture := func(c context.Context) <-chan *shuttle.Result {
		done := make(chan *shuttle.Result, 1)
		go func() {
			res, _ := tool.Execute(c, map[string]any{"action": "screenshot"})
			done <- res
		}()
		return done
	}
	pending := capture(ctx)
	select {
	case res := <-capture(other):
		require.True(t, res.Success)
	case <-time.After(5 * time.Second):
		t.Fatal("another session blocked behind a capture")
	}
	done := make(chan struct{})
	go func() {
		NewWebBrowseCleanupHook(nil, nil)(ctx, id)
		close(done)
	}()
	require.Eventually(t, func() bool {
		_, ok := lookupBrowseSession(id)
		return !ok
	}, 5*time.Second, time.Millisecond)
	once.Do(unlock)
	<-done
	require.False(t, (<-pending).Success)
	dir, err := browseScreenshotDir(id)
	require.NoError(t, err)
	require.NoDirExists(t, filepath.Join(os.Getenv("LOOM_DATA_DIR"), dir))
}

func TestWebBrowseScreenshotLifecycle(t *testing.T) {
	tool, _, ctx := setupWebBrowse(t)
	id := session.SessionIDFromContext(ctx)
	other := session.WithSessionID(ctx, id+"-other")
	t.Cleanup(func() { forgetBrowseSession(id + "-other") })
	capture := func(c context.Context) string {
		c = types.ContextWithUserID(c, "alice")
		var path string
		for _, action := range []string{"start", "screenshot", "end"} {
			if action == "screenshot" {
				res, err := tool.Execute(types.ContextWithUserID(c, "bob"), map[string]interface{}{"action": action})
				require.NoError(t, err)
				require.False(t, res.Success)
			}
			res, err := tool.Execute(c, map[string]interface{}{"action": action})
			require.NoError(t, err)
			require.True(t, res.Success, "%+v", res.Error)
			if action == "screenshot" {
				path = res.Data.(map[string]interface{})["path"].(string)
			}
		}
		return path
	}
	first, second := capture(ctx), capture(other)
	require.NotEqual(t, filepath.Dir(first), filepath.Dir(second))
	require.FileExists(t, first)
	note := filepath.Join(filepath.Dir(filepath.Dir(filepath.Dir(first))), "note.txt")
	require.NoError(t, os.WriteFile(note, []byte("keep"), 0o600))
	hook := NewWebBrowseCleanupHook(nil, nil)
	hook(ctx, id)
	assert.NoFileExists(t, first)
	assert.FileExists(t, note)
	assert.FileExists(t, second)
	hook(other, id+"-other")
	assert.NoFileExists(t, second)
}

func TestWebBrowseRecoveryListShapes(t *testing.T) {
	for _, tc := range []struct {
		body  string
		valid bool
	}{
		{`{"data":{"items":[]}}`, true},
		{`{"data":{"items":null}}`, true},
		{`{"data":{"count":0}}`, true},
		{`{"data":{"count":1,"items":null}}`, false},
		{`{"data":{"items":"invalid"}}`, false},
		{`{"error":"unexpected"}`, false},
		{`{`, false},
	} {
		t.Run(tc.body, func(t *testing.T) {
			_, fake, ctx := setupWebBrowse(t)
			fake.mu.Lock()
			fake.listBody = tc.body
			fake.mu.Unlock()
			found, ended, err := newAnchorBrowserProvider().closeTaggedSessions(ctx, "test")
			if tc.valid {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
			require.Zero(t, found)
			require.Zero(t, ended)
			require.Equal(t, 1, fake.count())
		})
	}
}

func TestWebBrowseRecoveryTelemetry(t *testing.T) {
	for _, tc := range []struct {
		outcome, failPath string
		found, ended      int
	}{
		{"recovered", "", 1, 1},
		{"no_match", "", 0, 0},
		{"failed", "/v1/sessions/all/status", 0, 0},
		{"failed", "/v1/sessions/orphan-1", 1, 0},
	} {
		t.Run(tc.outcome, func(t *testing.T) {
			tool, fake, ctx := setupWebBrowse(t)
			core, logs := observer.New(zap.InfoLevel)
			t.Cleanup(zap.ReplaceGlobals(zap.New(core)))
			tracer := observability.NewMockTracer()
			ctx = observability.ContextWithTracer(ctx, tracer)
			fake.mu.Lock()
			fake.statusOf["/v1/sessions"] = 502
			if tc.failPath != "" {
				fake.statusOf[tc.failPath] = 500
			}
			if tc.outcome == "no_match" {
				fake.listBody = `{"data":{"items":[]}}`
			}
			fake.mu.Unlock()
			res, err := tool.Execute(ctx, map[string]interface{}{"action": "start"})
			require.NoError(t, err)
			require.False(t, res.Success)
			span := tracer.GetSpanByName("web_browse.recovery")
			require.NotNil(t, span)
			require.False(t, span.EndTime.IsZero())
			entries := logs.FilterMessage("web_browse.recovery").All()
			require.Len(t, entries, 1)
			for key, expected := range map[string]interface{}{
				"tag": fake.createdTag, "outcome": tc.outcome, "found": tc.found, "ended": tc.ended,
			} {
				assert.EqualValues(t, expected, entries[0].ContextMap()[key])
				assert.EqualValues(t, expected, span.Attributes[key])
			}
			if tc.failPath != "" {
				assert.Equal(t, zap.WarnLevel, entries[0].Level)
				assert.Equal(t, observability.StatusError, span.Status.Code)
				assert.Contains(t, entries[0].ContextMap()["error"], "HTTP 500")
				assert.NotContains(t, fmt.Sprint(span.Attributes, entries), "Session not found")
			} else {
				assert.Equal(t, zap.InfoLevel, entries[0].Level)
				assert.Equal(t, observability.StatusOK, span.Status.Code)
			}
		})
	}
}

func TestWebBrowseTool_ContentDefaultsAndFailure(t *testing.T) {
	tool, fake, ctx := setupWebBrowse(t)
	_, err := tool.Execute(ctx, map[string]interface{}{"action": "start"})
	require.NoError(t, err)

	_, err = tool.Execute(ctx, map[string]interface{}{"action": "content"})
	require.NoError(t, err)
	assert.Contains(t, fake.last().Body["code"], fmt.Sprintf("text.slice(0, %d)", DefaultContentMaxChars))

	storeBrowseSession(session.SessionIDFromContext(ctx), browseSession{provider: "anchor", id: "not-ready"})
	result, err := tool.Execute(ctx, map[string]interface{}{"action": "content"})
	require.NoError(t, err)
	assert.False(t, result.Success)
	assert.Equal(t, "PAGE_ACTION_FAILED", result.Error.Code)
	assert.Contains(t, result.Error.Message, "page is not ready")
}

func TestWebBrowseTool_PageActionFailure(t *testing.T) {
	tool, _, ctx := setupWebBrowse(t)
	storeBrowseSession(session.SessionIDFromContext(ctx), browseSession{provider: "anchor", id: "not-ready"})

	result, err := tool.Execute(ctx, map[string]interface{}{"action": "click", "selector": "#missing"})
	require.NoError(t, err)
	assert.False(t, result.Success)
	assert.Equal(t, "PAGE_ACTION_FAILED", result.Error.Code)
	assert.Contains(t, result.Error.Message, "page is not ready")
}

func TestJSStringEscapesInput(t *testing.T) {
	assert.Equal(t, `"a\"); alert(1); (\""`, jsString(`a"); alert(1); ("`))
	assert.Equal(t, `"line\nbreak \u2028"`, jsString("line\nbreak \u2028"))
}

func TestKeyCombo(t *testing.T) {
	for _, tc := range []struct {
		keys []string
		want string
	}{
		{[]string{"Enter"}, "Enter"},
		{[]string{"Ctrl", "L"}, "Control+L"},
		{[]string{"cmd", "shift", "T"}, "Meta+Shift+T"},
		{[]string{"Esc"}, "Escape"},
		{[]string{"Down"}, "ArrowDown"},
	} {
		assert.Equal(t, tc.want, keyCombo(tc.keys), "%v", tc.keys)
	}
}

// A start whose create call fails after Anchor allocated the session ends that
// session by its tag, so it does not bill until the idle timeout.
func TestWebBrowseTool_FailedStartEndsSessionCreatedAnyway(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(f *fakeAnchor)
	}{
		{"server error", func(f *fakeAnchor) { f.statusOf["/v1/sessions"] = http.StatusBadGateway }},
		{"reply without an ID", func(f *fakeAnchor) { f.createBody = `{"data":{}}` }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tool, fake, ctx := setupWebBrowse(t)
			fake.mu.Lock()
			tc.setup(fake)
			fake.mu.Unlock()

			result, err := tool.Execute(ctx, map[string]interface{}{"action": "start"})
			require.NoError(t, err)
			assert.False(t, result.Success)
			assert.Contains(t, result.Error.Message, "ended 1 session(s) Anchor created anyway")

			fake.mu.Lock()
			calls := append([]anchorCall(nil), fake.calls...)
			fake.mu.Unlock()
			require.Len(t, calls, 3, "create, list by tag, end")
			assert.Equal(t, "/v1/sessions/all/status", calls[1].Path)
			assert.Equal(t, "tags="+startTag(calls[0].Body), calls[1].Query)
			assert.Equal(t, http.MethodDelete, calls[2].Method)
			assert.Equal(t, "/v1/sessions/orphan-1", calls[2].Path)
			_, open := lookupBrowseSession(session.SessionIDFromContext(ctx))
			assert.False(t, open)
		})
	}
}

func TestWebBrowseTool_RecoveryRequiresExactTag(t *testing.T) {
	const tag = "loom-web-browse-1234567890abcdef"
	for _, tc := range []struct {
		name, items string
		wantDelete  bool
	}{
		{"empty", `[]`, false},
		{"no match", `[{"session_id":"other","tags":["other"]},{"session_id":"untagged"}]`, false},
		{"mixed", `[{"session_id":"prefix","tags":["` + tag + `-extra"]},
			{"session_id":"ours","tags":["other","` + tag + `"]},
			{"session_id":"untagged"},{"session_id":"","tags":["` + tag + `"]}]`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, fake, ctx := setupWebBrowse(t)
			fake.mu.Lock()
			fake.listBody = `{"data":{"items":` + tc.items + `}}`
			fake.mu.Unlock()

			ctx, cancel := context.WithCancel(ctx)
			cancel()
			err := newAnchorBrowserProvider().endTagged(ctx, tag, context.DeadlineExceeded)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			fake.mu.Lock()
			defer fake.mu.Unlock()
			require.NotEmpty(t, fake.calls)
			require.Equal(t, http.MethodGet, fake.calls[0].Method)
			require.Equal(t, "tags="+tag, fake.calls[0].Query)
			if !tc.wantDelete {
				require.Len(t, fake.calls, 1)
				return
			}
			require.Len(t, fake.calls, 2)
			require.Equal(t, http.MethodDelete, fake.calls[1].Method)
			require.Equal(t, "/v1/sessions/ours", fake.calls[1].Path)
		})
	}
}

// A 4xx on create means Anchor allocated nothing, so there is nothing to look up.
func TestWebBrowseTool_RejectedStartDoesNotLookUp(t *testing.T) {
	tool, fake, ctx := setupWebBrowse(t)
	fake.mu.Lock()
	fake.statusOf["/v1/sessions"] = http.StatusPaymentRequired
	fake.mu.Unlock()

	result, err := tool.Execute(ctx, map[string]interface{}{"action": "start"})
	require.NoError(t, err)
	assert.False(t, result.Success)
	assert.Equal(t, 1, fake.count(), "only the create call")
}
