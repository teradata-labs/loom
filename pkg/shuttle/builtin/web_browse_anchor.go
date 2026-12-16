// Copyright © 2026 Teradata Corporation - All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package builtin

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
)

// Anchor Browser provider defaults (endpoint can be overridden via LOOM_WEB_BROWSE_ANCHOR_ENDPOINT).
const (
	DefaultAnchorEndpoint = "https://api.anchorbrowser.io"

	// AnchorAPIKeyEnv is the variable Anchor's own SDKs read; looms exports
	// tools.web_browse.anchor_api_key into it.
	AnchorAPIKeyEnv = "ANCHORBROWSER_API_KEY"

	// DefaultPageActionTimeoutMs is how long click and type wait for their
	// selector to appear.
	DefaultPageActionTimeoutMs = 10000
)

// anchorBrowserProvider runs web_browse on Anchor Browser (https://anchorbrowser.io).
//
// Page reads and input both run as Playwright code through Anchor's Execute
// Code Snippet: Anchor's OS-level input endpoints fail with "No active page
// found" for the rest of a session once Execute Code has run before any input
// on the page, so the two cannot be mixed.
type anchorBrowserProvider struct {
	client   *http.Client
	endpoint string
	apiKey   string
}

func newAnchorBrowserProvider() *anchorBrowserProvider {
	return &anchorBrowserProvider{
		client:   &http.Client{Timeout: browseHTTPTimeout()},
		endpoint: getEnvOrDefault("LOOM_WEB_BROWSE_ANCHOR_ENDPOINT", DefaultAnchorEndpoint),
		apiKey:   os.Getenv(AnchorAPIKeyEnv),
	}
}

func (a *anchorBrowserProvider) Name() string { return "anchor" }

func (a *anchorBrowserProvider) MissingConfig() string {
	if a.apiKey == "" {
		return fmt.Sprintf("API key missing ('looms config set-key anchorbrowser_api_key' or %s)", AnchorAPIKeyEnv)
	}
	return ""
}

func (a *anchorBrowserProvider) sessionPath(id string) string {
	return "/v1/sessions/" + url.PathEscape(id)
}

func (a *anchorBrowserProvider) Start(ctx context.Context, opts BrowserStartOptions) (BrowserSession, error) {
	// Anchor's default session, plus only the options asked for. The tag lets a
	// session that was created without its ID reaching us be found and ended.
	tag, err := newStartTag()
	if err != nil {
		return BrowserSession{}, err
	}
	sessionCfg := map[string]interface{}{"tags": []string{tag}}
	browserCfg := map[string]interface{}{}
	if opts.URL != "" {
		sessionCfg["initial_url"] = opts.URL
	}
	if opts.ProxyCountry != "" {
		sessionCfg["proxy"] = map[string]interface{}{"active": true, "type": "anchor_proxy", "country_code": opts.ProxyCountry}
	}
	if opts.CaptchaSolver {
		browserCfg["captcha_solver"] = map[string]interface{}{"active": true}
	}
	if opts.ExtraStealth {
		browserCfg["extra_stealth"] = map[string]interface{}{"active": true}
	}
	body := map[string]interface{}{}
	if len(sessionCfg) > 0 {
		body["session"] = sessionCfg
	}
	if len(browserCfg) > 0 {
		body["browser"] = browserCfg
	}

	respBody, err := a.call(ctx, http.MethodPost, "/v1/sessions", nil, body)
	if err != nil {
		if startMayHaveCreated(err) {
			return BrowserSession{}, a.endTagged(ctx, tag, err)
		}
		return BrowserSession{}, err
	}
	var resp struct {
		Data struct {
			ID          string `json:"id"`
			LiveViewURL string `json:"live_view_url"`
		} `json:"data"`
	}
	if err := json.Unmarshal(respBody, &resp); err != nil || resp.Data.ID == "" {
		return BrowserSession{}, a.endTagged(ctx, tag, fmt.Errorf("anchor did not return a session ID"))
	}
	return BrowserSession{ID: resp.Data.ID, LiveViewURL: resp.Data.LiveViewURL}, nil
}

// newStartTag returns a per-start tag unique enough to find one session by.
func newStartTag() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("failed to generate session tag: %w", err)
	}
	return "loom-web-browse-" + hex.EncodeToString(b), nil
}

// startMayHaveCreated reports whether a failed create may still have created a
// session: a transport error or 5xx may come after Anchor allocated it, while a
// 4xx (bad options, no credits, rate limit) means it did not.
func startMayHaveCreated(err error) bool {
	var apiErr *anchorAPIError
	if errors.As(err, &apiErr) {
		return apiErr.status >= http.StatusInternalServerError
	}
	return true
}

// endTagged ends any session carrying tag after a failed start and returns
// startErr annotated with the outcome. It runs on a fresh context bounded by
// WebBrowseCleanupTimeout, since the start call's context may have expired.
func (a *anchorBrowserProvider) endTagged(ctx context.Context, tag string, startErr error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), WebBrowseCleanupTimeout)
	defer cancel()

	respBody, err := a.call(ctx, http.MethodGet, "/v1/sessions/all/status", url.Values{"tags": {tag}}, nil)
	if err != nil {
		return fmt.Errorf("%w; could not check for a session created anyway (Anchor's idle timeout ends it): %v", startErr, err)
	}
	var list struct {
		Data struct {
			Items []struct {
				SessionID string   `json:"session_id"`
				Tags      []string `json:"tags"`
			} `json:"items"`
		} `json:"data"`
	}
	if err := json.Unmarshal(respBody, &list); err != nil {
		return fmt.Errorf("%w; could not read Anchor's session list: %v", startErr, err)
	}
	ended := 0
	for _, item := range list.Data.Items {
		// Never rely on the server-side filter alone to authorize a deletion.
		if item.SessionID == "" || !slices.Contains(item.Tags, tag) {
			continue
		}
		if err := a.End(ctx, item.SessionID); err != nil && !errors.Is(err, ErrBrowserSessionGone) {
			return fmt.Errorf("%w; could not end session %s created anyway (Anchor's idle timeout ends it): %v", startErr, item.SessionID, err)
		}
		ended++
	}
	if ended > 0 {
		return fmt.Errorf("%w; ended %d session(s) Anchor created anyway", startErr, ended)
	}
	return startErr
}

func (a *anchorBrowserProvider) Navigate(ctx context.Context, sessionID, target string) error {
	_, err := a.call(ctx, http.MethodPost, a.sessionPath(sessionID)+"/goto", nil, map[string]interface{}{"url": target})
	return err
}

func (a *anchorBrowserProvider) Content(ctx context.Context, sessionID string, maxChars, maxFields int) (map[string]interface{}, error) {
	// Field values are not part of the page text, so they come back
	// separately; password values are left out.
	code := fmt.Sprintf(`const text = await page.innerText("body");
const fields = await page.$$eval("input, select, textarea", (els, max) => els.slice(0, max).map(e => ({
  tag: e.tagName.toLowerCase(), type: e.type || "", name: e.name || "", id: e.id || "",
  value: e.type === "password" ? "" : (e.value || ""), checked: e.checked === true,
})), %d);
return { url: page.url(), title: await page.title(), text: text.slice(0, %d), truncated: text.length > %d, fields };`, maxFields, maxChars, maxChars)

	output, err := a.runOnPage(ctx, sessionID, code)
	if err != nil {
		return nil, err
	}
	page := map[string]interface{}{}
	if err := json.Unmarshal([]byte(output), &page); err != nil {
		return nil, fmt.Errorf("anchor returned page content that is not JSON")
	}
	return page, nil
}

func (a *anchorBrowserProvider) Screenshot(ctx context.Context, sessionID string) ([]byte, error) {
	return a.call(ctx, http.MethodGet, a.sessionPath(sessionID)+"/screenshot", nil, nil)
}

func (a *anchorBrowserProvider) Click(ctx context.Context, sessionID string, target BrowserClick) error {
	script := fmt.Sprintf("await page.mouse.click(%g, %g);", target.X, target.Y)
	if target.Selector != "" {
		script = fmt.Sprintf("await page.click(%s, { timeout: %d });", jsString(target.Selector), DefaultPageActionTimeoutMs)
	}
	_, err := a.runOnPage(ctx, sessionID, script+" return true;")
	return err
}

func (a *anchorBrowserProvider) Type(ctx context.Context, sessionID, selector, text string) error {
	script := fmt.Sprintf("await page.keyboard.type(%s);", jsString(text))
	if selector != "" {
		script = fmt.Sprintf("await page.fill(%s, %s, { timeout: %d });", jsString(selector), jsString(text), DefaultPageActionTimeoutMs)
	}
	_, err := a.runOnPage(ctx, sessionID, script+" return true;")
	return err
}

func (a *anchorBrowserProvider) Key(ctx context.Context, sessionID string, keys []string) error {
	_, err := a.runOnPage(ctx, sessionID, fmt.Sprintf("await page.keyboard.press(%s); return true;", jsString(keyCombo(keys))))
	return err
}

func (a *anchorBrowserProvider) Scroll(ctx context.Context, sessionID string, x, y, deltaY float64) error {
	_, err := a.runOnPage(ctx, sessionID, fmt.Sprintf("await page.mouse.move(%g, %g); await page.mouse.wheel(0, %g); return true;", x, y, deltaY))
	return err
}

// Task runs Anchor's Perform Web Task on the session.
func (a *anchorBrowserProvider) Task(ctx context.Context, sessionID string, task BrowserTask) (interface{}, error) {
	body := map[string]interface{}{"prompt": task.Prompt}
	if task.URL != "" {
		body["url"] = task.URL
	}
	if task.OutputSchema != nil {
		body["output_schema"] = task.OutputSchema
	}
	respBody, err := a.call(ctx, http.MethodPost, "/v1/tools/perform-web-task", url.Values{"sessionId": {sessionID}}, body)
	if err != nil {
		return nil, err
	}
	return decodeAnchorData(respBody), nil
}

func (a *anchorBrowserProvider) End(ctx context.Context, sessionID string) error {
	_, err := a.call(ctx, http.MethodDelete, a.sessionPath(sessionID), nil, nil)
	return err
}

// runOnPage runs a Playwright snippet (an async function body with page in
// scope) on the session's current page and returns its JSON output.
func (a *anchorBrowserProvider) runOnPage(ctx context.Context, sessionID, code string) (string, error) {
	respBody, err := a.call(ctx, http.MethodPost, "/v1/tools/execute-code", url.Values{"sessionId": {sessionID}}, map[string]interface{}{"code": code})
	if err != nil {
		return "", err
	}
	var resp struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
		Output  string `json:"output"`
		Error   string `json:"error"`
	}
	if raw, err := json.Marshal(decodeAnchorData(respBody)); err == nil {
		_ = json.Unmarshal(raw, &resp)
	}
	if !resp.Success {
		msg := resp.Error
		if msg == "" {
			msg = resp.Message
		}
		return "", &PageActionError{Msg: msg}
	}
	return resp.Output, nil
}

// jsString renders s as a JavaScript string literal.
func jsString(s string) string {
	b, _ := json.Marshal(s) // a JSON string is a valid JS literal; Go escapes U+2028/U+2029
	return string(b)
}

// playwrightKeys maps the key names models commonly use to Playwright's.
var playwrightKeys = map[string]string{
	"ctrl": "Control", "control": "Control", "cmd": "Meta", "command": "Meta", "meta": "Meta",
	"win": "Meta", "windows": "Meta", "alt": "Alt", "option": "Alt", "shift": "Shift",
	"esc": "Escape", "escape": "Escape", "return": "Enter", "enter": "Enter",
	"del": "Delete", "delete": "Delete", "ins": "Insert", "insert": "Insert",
	"up": "ArrowUp", "down": "ArrowDown", "left": "ArrowLeft", "right": "ArrowRight",
	"space": "Space", "tab": "Tab", "backspace": "Backspace",
	"pageup": "PageUp", "pagedown": "PageDown", "home": "Home", "end": "End",
}

// keyCombo joins keys pressed together into a Playwright combination, e.g.
// ["Ctrl","L"] -> "Control+L".
func keyCombo(keys []string) string {
	parts := make([]string, 0, len(keys))
	for _, name := range keys {
		if mapped, ok := playwrightKeys[strings.ToLower(name)]; ok {
			name = mapped
		}
		parts = append(parts, name)
	}
	return strings.Join(parts, "+")
}

// anchorAPIError is a non-2xx response from the Anchor API.
type anchorAPIError struct {
	status int
	body   string
}

func (e *anchorAPIError) Error() string {
	return fmt.Sprintf("Anchor API error (status %d): %s", e.status, e.body)
}

func (a *anchorBrowserProvider) call(ctx context.Context, method, path string, query url.Values, body map[string]interface{}) ([]byte, error) {
	target := a.endpoint + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}

	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal request: %w", err)
		}
		reader = bytes.NewReader(b)
	}

	req, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("anchor-api-key", a.apiKey)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := a.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response: %w", err)
	}
	if resp.StatusCode == http.StatusNotFound && path != "/v1/sessions" {
		return nil, fmt.Errorf("%w (Anchor API status 404)", ErrBrowserSessionGone)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &anchorAPIError{status: resp.StatusCode, body: string(respBody)}
	}
	return respBody, nil
}

// decodeAnchorData returns the "data" field of an Anchor JSON response, or
// the whole document when there is none.
func decodeAnchorData(b []byte) interface{} {
	var doc map[string]interface{}
	if len(b) == 0 || json.Unmarshal(b, &doc) != nil {
		return nil
	}
	if data, ok := doc["data"]; ok {
		return data
	}
	return doc
}
