// Copyright © 2026 Teradata Corporation - All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package builtin

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/teradata-labs/loom/pkg/artifacts"
	"github.com/teradata-labs/loom/pkg/config"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/session"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"github.com/teradata-labs/loom/pkg/types"
)

const (
	// DefaultBrowseTimeout is the HTTP timeout per provider call. It covers a
	// synchronous task call, which drives the browser for many steps.
	DefaultBrowseTimeout = 300 * time.Second

	// DefaultContentMaxChars caps the page text the content action returns
	// when the call names no max_chars.
	DefaultContentMaxChars = 8000

	// MaxContentFields caps the form fields the content action returns.
	MaxContentFields = 50

	// DefaultMaxScreenshots bounds temporary captures per conversation and owner.
	DefaultMaxScreenshots      = 20
	WebBrowseMaxScreenshotsEnv = "LOOM_WEB_BROWSE_MAX_SCREENSHOTS_PER_SESSION"

	// WebBrowseCleanupTimeout bounds ending a browser from the session-delete
	// hook, which runs on the delete path.
	WebBrowseCleanupTimeout = 10 * time.Second

	// WebBrowseProviderEnv names the provider web_browse uses (looms exports
	// tools.web_browse.provider into it). Empty selects the one provider that
	// is configured.
	WebBrowseProviderEnv = "LOOM_WEB_BROWSE_PROVIDER"

	// openSessionReminder rides on every result while a session is open, so
	// the model is reminded to end it on the turn it finishes.
	openSessionReminder = "The browser session is still open. Call web_browse action=end when finished; it bills until it ends."
)

// WebBrowseActions are the actions web_browse accepts.
var WebBrowseActions = []string{"start", "navigate", "content", "screenshot", "click", "type", "key", "scroll", "task", "end"}

// BrowserStartOptions are the session options a start call may ask for. A
// provider that cannot honor one returns an error rather than ignoring it.
type BrowserStartOptions struct {
	URL          string
	ProxyCountry string
	Flags        map[string]bool
}

// Optional start flags belong to the selected adapter, not every browser.
type browserStartFlags interface {
	StartFlags() map[string]string
}

// BrowserSession is a started provider session.
type BrowserSession struct {
	ID          string
	LiveViewURL string
}

// BrowserClick targets a click by CSS selector, or by X/Y when Selector is empty.
type BrowserClick struct {
	Selector string
	X, Y     float64
}

// BrowserTask is a plain-English goal for a provider's own browser agent.
type BrowserTask struct {
	Prompt       string
	URL          string
	OutputSchema map[string]interface{}
}

// BrowserProvider runs web_browse actions on one cloud browser service.
// Session IDs are the provider's own; web_browse keeps them from the model.
type BrowserProvider interface {
	Name() string
	// MissingConfig is empty when the provider can be used, otherwise it says
	// what to configure.
	MissingConfig() string
	Start(ctx context.Context, opts BrowserStartOptions) (BrowserSession, error)
	Navigate(ctx context.Context, sessionID, url string) error
	// Content returns the page's url, title, text (at most maxChars),
	// truncated and fields (at most maxFields; password values empty).
	Content(ctx context.Context, sessionID string, maxChars, maxFields int) (map[string]interface{}, error)
	Screenshot(ctx context.Context, sessionID string) ([]byte, error)
	Click(ctx context.Context, sessionID string, target BrowserClick) error
	// Type fills the field matched by selector, or types into the focused
	// element when selector is empty.
	Type(ctx context.Context, sessionID, selector, text string) error
	Key(ctx context.Context, sessionID string, keys []string) error
	Scroll(ctx context.Context, sessionID string, x, y, deltaY float64) error
	End(ctx context.Context, sessionID string) error
}

// BrowserTaskRunner is implemented by providers that run a browser agent on a
// session. Providers without one answer task with NOT_SUPPORTED.
type BrowserTaskRunner interface {
	Task(ctx context.Context, sessionID string, task BrowserTask) (interface{}, error)
}

// ErrBrowserSessionGone reports that the provider no longer has the session,
// for example after its idle timeout.
var ErrBrowserSessionGone = errors.New("browser session has ended")

// PageActionError is a page action the browser ran that failed, such as a
// selector that matched nothing.
type PageActionError struct{ Msg string }

func (e *PageActionError) Error() string { return e.Msg }

// webBrowseProviders are the providers web_browse can use, by name.
var webBrowseProviders = map[string]func() BrowserProvider{
	"anchor": func() BrowserProvider { return newAnchorBrowserProvider() },
}

// WebBrowseProviders are the provider names web_browse accepts.
var WebBrowseProviders = []string{"anchor"}

// IsWebBrowseProvider reports whether name (trimmed, any case) is one of
// WebBrowseProviders.
func IsWebBrowseProvider(name string) bool {
	_, ok := webBrowseProviders[strings.ToLower(strings.TrimSpace(name))]
	return ok
}

// browseHTTPTimeout is the per-call HTTP timeout providers use.
func browseHTTPTimeout() time.Duration {
	if s := os.Getenv("LOOM_WEB_BROWSE_TIMEOUT_SECONDS"); s != "" {
		if n, err := strconv.Atoi(s); err == nil && n > 0 {
			return time.Duration(n) * time.Second
		}
	}
	return DefaultBrowseTimeout
}

// browseSession is the provider session a Loom session owns.
type browseSession struct {
	owner    string
	provider string
	id       string
}

// browseSessions maps a Loom session ID to its provider session. It is
// package-level because builtin tools are constructed per agent, while the
// session cleanup hook is registered once per server.
var browseSessions = struct {
	sync.Mutex
	m map[string]browseSession
}{m: make(map[string]browseSession)}

func lookupBrowseSession(loomSessionID string) (browseSession, bool) {
	browseSessions.Lock()
	defer browseSessions.Unlock()
	s, ok := browseSessions.m[loomSessionID]
	return s, ok
}

func storeBrowseSession(loomSessionID string, s browseSession) {
	browseSessions.Lock()
	defer browseSessions.Unlock()
	browseSessions.m[loomSessionID] = s
}

func forgetBrowseSession(loomSessionID string) (browseSession, bool) {
	browseSessions.Lock()
	defer browseSessions.Unlock()
	s, ok := browseSessions.m[loomSessionID]
	delete(browseSessions.m, loomSessionID)
	return s, ok
}

// NewWebBrowseCleanupHook returns a session cleanup hook (agent.SessionCleanupHook)
// that ends the cloud browser a deleted Loom session left open, since it bills
// until it ends. Each call is traced, logged on failure, and bounded by
// WebBrowseCleanupTimeout.
func NewWebBrowseCleanupHook(logger *zap.Logger, tracer observability.Tracer) func(ctx context.Context, loomSessionID string) {
	return newWebBrowseCleanupHook(logger, tracer, webBrowseProviders, WebBrowseCleanupTimeout)
}

func newWebBrowseCleanupHook(logger *zap.Logger, tracer observability.Tracer, providers map[string]func() BrowserProvider, timeout time.Duration) func(ctx context.Context, loomSessionID string) {
	if logger == nil {
		logger = zap.NewNop()
	}
	if tracer == nil {
		tracer = observability.NewNoOpTracer()
	}
	return func(ctx context.Context, loomSessionID string) {
		s, ok := forgetBrowseSession(loomSessionID)
		// Explicit end releases the browser, not the conversation's captures.
		if err := removeBrowseScreenshots(loomSessionID); err != nil {
			logger.Warn("web_browse: screenshot cleanup failed", zap.Error(err))
		}
		if !ok {
			return
		}
		ctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		ctx, span := tracer.StartSpan(ctx, "web_browse.cleanup",
			observability.WithAttribute("web_browse.provider", s.provider),
			observability.WithAttribute("session.id", loomSessionID))
		defer tracer.EndSpan(span)

		newProvider, known := providers[s.provider]
		if !known {
			err := fmt.Errorf("unknown web_browse provider %q", s.provider)
			span.RecordError(err)
			logger.Warn("web_browse: could not end the browser of a deleted session", zap.String("session_id", loomSessionID), zap.Error(err))
			return
		}
		if err := newProvider().End(ctx, s.id); err != nil && !errors.Is(err, ErrBrowserSessionGone) {
			span.RecordError(err)
			logger.Warn("web_browse: could not end the browser of a deleted session; the provider's idle timeout will end it",
				zap.String("session_id", loomSessionID),
				zap.String("provider", s.provider),
				zap.String("provider_session_id", s.id),
				zap.Error(err))
		}
	}
}

// WebBrowseTool drives a cloud browser session one step per call, so the agent
// loop orchestrates the browsing. The browser comes from a BrowserProvider.
// Each Loom session owns at most one browser session; the model never sees or
// passes provider session IDs.
type WebBrowseTool struct {
	providers map[string]func() BrowserProvider
}

// NewWebBrowseTool creates a new web browse tool.
func NewWebBrowseTool() *WebBrowseTool {
	return &WebBrowseTool{providers: webBrowseProviders}
}

func (t *WebBrowseTool) Name() string {
	return "web_browse"
}

// Description returns the tool description.
// Deprecated: Description loaded from PromptRegistry (prompts/tools/web_browse.yaml).
// This fallback is used only when prompts are not configured.
func (t *WebBrowseTool) Description() string {
	return `Control a cloud browser, one step per call. Call start first; it returns a live_view_url a person can open to watch or take over. Read the page with content (URL, title, visible text, form fields). Act with navigate, click (CSS selector or x/y), type (selector optional), key and scroll. task hands a plain-English goal to the provider's browser agent, where supported. Call end when finished: a session bills until it ends.`
}

func (t *WebBrowseTool) InputSchema() *shuttle.JSONSchema {
	actions := make([]interface{}, len(WebBrowseActions))
	for i, a := range WebBrowseActions {
		actions[i] = a
	}
	schema := shuttle.NewObjectSchema(
		"Parameters for web browsing",
		map[string]*shuttle.JSONSchema{
			"action":        shuttle.NewStringSchema("Step to perform. start opens the browser and end closes it; read pages with content").WithEnum(actions...),
			"url":           shuttle.NewStringSchema("navigate: page to open. start, task: optional start page"),
			"selector":      shuttle.NewStringSchema("click, type: CSS selector of the target, e.g. input[name='email']. Preferred over x/y"),
			"x":             shuttle.NewNumberSchema("click, scroll: X pixel coordinate on the page"),
			"y":             shuttle.NewNumberSchema("click, scroll: Y pixel coordinate on the page"),
			"text":          shuttle.NewStringSchema("type: text to enter; with selector, fills that field (replacing its value)"),
			"keys":          shuttle.NewArraySchema("key: keys pressed together, e.g. [\"Enter\"] or [\"Ctrl\",\"L\"]", shuttle.NewStringSchema("Key")),
			"delta_y":       shuttle.NewNumberSchema("scroll: pixels to scroll; positive is down"),
			"max_chars":     shuttle.NewNumberSchema(fmt.Sprintf("content: most characters of page text to return (default %d)", DefaultContentMaxChars)),
			"prompt":        shuttle.NewStringSchema("task: goal for the provider's browser agent, what to return and where to stop"),
			"output_schema": {Type: "object", Description: `task: JSON Schema for the result, e.g. {"type":"object","properties":{...}}`},
			"proxy_country": shuttle.NewStringSchema("start: ISO-2 country for the provider's proxy; only after a plain session is blocked"),
		},
		[]string{"action"},
	)
	p, _ := t.resolveProvider()
	if flags, ok := p.(browserStartFlags); ok {
		for name, desc := range flags.StartFlags() {
			schema.Properties[name] = shuttle.NewBooleanSchema(desc)
		}
	}
	return schema
}

func (t *WebBrowseTool) Backend() string {
	return "" // Backend-agnostic
}

// ExplicitOnly keeps web_browse out of dynamic registration: it drives a
// metered cloud browser that can submit forms, so it runs only for agents
// that list it.
func (t *WebBrowseTool) ExplicitOnly() bool { return true }

// RequiresApproval marks web_browse's calls as having effects outside Loom.
func (t *WebBrowseTool) RequiresApproval() bool { return true }

// resolveProvider picks the provider for a new session: the one named by
// WebBrowseProviderEnv, or else the only configured one.
func (t *WebBrowseTool) resolveProvider() (BrowserProvider, *shuttle.Error) {
	names := make([]string, 0, len(t.providers))
	for name := range t.providers {
		names = append(names, name)
	}
	sort.Strings(names)
	if name := strings.ToLower(strings.TrimSpace(os.Getenv(WebBrowseProviderEnv))); name != "" {
		newProvider, ok := t.providers[name]
		if !ok {
			return nil, &shuttle.Error{
				Code:       "INVALID_PROVIDER",
				Message:    fmt.Sprintf("Unknown browser provider: %s", name),
				Suggestion: "The server's tools.web_browse.provider setting names an unknown provider; the operator needs to correct it",
			}
		}
		p := newProvider()
		if missing := p.MissingConfig(); missing != "" {
			return nil, &shuttle.Error{Code: "MISSING_CONFIG", Message: fmt.Sprintf("Browser provider %s is not configured: %s", name, missing),
				Suggestion: "Say you can't use a browser right now."}
		}
		return p, nil
	}

	var configured []BrowserProvider
	var missing []string
	for _, name := range names {
		p := t.providers[name]()
		if m := p.MissingConfig(); m != "" {
			missing = append(missing, fmt.Sprintf("%s: %s", name, m))
			continue
		}
		configured = append(configured, p)
	}
	switch len(configured) {
	case 1:
		return configured[0], nil
	case 0:
		return nil, &shuttle.Error{Code: "NO_PROVIDER", Message: "No browser provider is configured (" + strings.Join(missing, "; ") + ")",
			Suggestion: "Say you can't use a browser right now."}
	default:
		return nil, &shuttle.Error{Code: "INVALID_PROVIDER", Message: "More than one browser provider is configured",
			Suggestion: "The operator needs to choose one with tools.web_browse.provider"}
	}
}

// browseFail builds a failed result.
func browseFail(start time.Time, code, message, suggestion string) *shuttle.Result {
	return &shuttle.Result{
		Success:         false,
		Error:           &shuttle.Error{Code: code, Message: message, Suggestion: suggestion},
		ExecutionTimeMs: time.Since(start).Milliseconds(),
	}
}

// browseOK builds a successful result; open marks the session as still open.
func browseOK(start time.Time, s browseSession, data map[string]interface{}, open bool) *shuttle.Result {
	if open {
		data["session_open"] = true
		data["reminder"] = openSessionReminder
	}
	return &shuttle.Result{
		Success:         true,
		Data:            data,
		Metadata:        map[string]interface{}{"action": data["action"], "provider": s.provider, "provider_session_id": s.id},
		ExecutionTimeMs: time.Since(start).Milliseconds(),
	}
}

func (t *WebBrowseTool) Execute(ctx context.Context, params map[string]interface{}) (*shuttle.Result, error) {
	start := time.Now()

	action, _ := params["action"].(string)
	if action == "" {
		return browseFail(start, "INVALID_PARAMS", "action is required", "Use one of: "+strings.Join(WebBrowseActions, ", ")), nil
	}

	loomSessionID := session.SessionIDFromContext(ctx)
	if action == "start" {
		return t.startSession(ctx, start, loomSessionID, params), nil
	}

	s, ok := lookupBrowseSession(loomSessionID)
	if ok && s.owner != types.UserIDFromContext(ctx) {
		return browseFail(start, "NO_SESSION", "No browser is available to this caller", "Use the original conversation and account"), nil
	}
	if !ok || loomSessionID == "" {
		if action == "end" {
			return &shuttle.Result{
				Success:         true,
				Data:            map[string]interface{}{"action": "end", "ended": false, "message": "No browser session was open"},
				ExecutionTimeMs: time.Since(start).Milliseconds(),
			}, nil
		}
		return browseFail(start, "NO_SESSION", "No browser session is open for this conversation", "Call web_browse with action=start first"), nil
	}
	newProvider, known := t.providers[s.provider]
	if !known {
		return browseFail(start, "INVALID_PROVIDER", fmt.Sprintf("Unknown browser provider: %s", s.provider), "Call action=start to open a new session"), nil
	}
	p := newProvider()

	switch action {
	case "navigate":
		u, _ := params["url"].(string)
		if u == "" {
			return browseFail(start, "INVALID_PARAMS", "url is required for navigate", "Provide the full URL, e.g. https://example.com"), nil
		}
		if err := p.Navigate(ctx, s.id, u); err != nil {
			return browseError(start, loomSessionID, action, err), nil
		}
		return browseOK(start, s, map[string]interface{}{"action": action}, true), nil

	case "content":
		maxChars := DefaultContentMaxChars
		if m, ok := params["max_chars"].(float64); ok && m >= 1 {
			maxChars = int(m)
		}
		page, err := p.Content(ctx, s.id, maxChars, MaxContentFields)
		if err != nil {
			return browseError(start, loomSessionID, action, err), nil
		}
		page["action"] = action
		return browseOK(start, s, page, true), nil

	case "screenshot":
		return t.screenshot(ctx, start, p, s, loomSessionID), nil

	case "click":
		target := BrowserClick{}
		if sel, _ := params["selector"].(string); sel != "" {
			target.Selector = sel
		} else {
			x, xok := params["x"].(float64)
			y, yok := params["y"].(float64)
			if !xok || !yok {
				return browseFail(start, "INVALID_PARAMS", "click needs selector, or x and y", "Read the page with content and pass a CSS selector"), nil
			}
			target.X, target.Y = x, y
		}
		if err := p.Click(ctx, s.id, target); err != nil {
			return browseError(start, loomSessionID, action, err), nil
		}
		return browseOK(start, s, map[string]interface{}{"action": action}, true), nil

	case "type":
		text, _ := params["text"].(string)
		if text == "" {
			return browseFail(start, "INVALID_PARAMS", "text is required for type", "Pass the text, and selector for the field to fill"), nil
		}
		sel, _ := params["selector"].(string)
		if err := p.Type(ctx, s.id, sel, text); err != nil {
			return browseError(start, loomSessionID, action, err), nil
		}
		return browseOK(start, s, map[string]interface{}{"action": action}, true), nil

	case "key":
		raw, _ := params["keys"].([]interface{})
		keys := make([]string, 0, len(raw))
		for _, k := range raw {
			if name, ok := k.(string); ok && name != "" {
				keys = append(keys, name)
			}
		}
		if len(keys) == 0 {
			return browseFail(start, "INVALID_PARAMS", "keys is required for key", "Pass keys pressed together, e.g. [\"Enter\"] or [\"Ctrl\",\"L\"]"), nil
		}
		if err := p.Key(ctx, s.id, keys); err != nil {
			return browseError(start, loomSessionID, action, err), nil
		}
		return browseOK(start, s, map[string]interface{}{"action": action}, true), nil

	case "scroll":
		x, xok := params["x"].(float64)
		y, yok := params["y"].(float64)
		dy, dyok := params["delta_y"].(float64)
		if !xok || !yok || !dyok {
			return browseFail(start, "INVALID_PARAMS", "scroll needs x, y and delta_y", "Use a point inside the area to scroll; positive delta_y scrolls down"), nil
		}
		if err := p.Scroll(ctx, s.id, x, y, dy); err != nil {
			return browseError(start, loomSessionID, action, err), nil
		}
		return browseOK(start, s, map[string]interface{}{"action": action}, true), nil

	case "task":
		runner, ok := p.(BrowserTaskRunner)
		if !ok {
			return browseFail(start, "NOT_SUPPORTED", fmt.Sprintf("Browser provider %s has no task agent", s.provider), "Use the step actions instead"), nil
		}
		prompt, _ := params["prompt"].(string)
		if prompt == "" {
			return browseFail(start, "INVALID_PARAMS", "prompt is required for task", "State the goal, the data to return and where to stop"), nil
		}
		task := BrowserTask{Prompt: prompt}
		task.URL, _ = params["url"].(string)
		task.OutputSchema, _ = params["output_schema"].(map[string]interface{})
		out, err := runner.Task(ctx, s.id, task)
		if err != nil {
			return browseError(start, loomSessionID, action, err), nil
		}
		data := map[string]interface{}{"action": action}
		if out != nil {
			data["response"] = out
		}
		return browseOK(start, s, data, true), nil

	case "end":
		// Forget the session only once the provider has ended it, so a failed
		// end can be retried and the cleanup hook can still find it.
		if err := p.End(ctx, s.id); err != nil && !errors.Is(err, ErrBrowserSessionGone) {
			return &shuttle.Result{
				Success: false,
				Error: &shuttle.Error{
					Code:       "END_FAILED",
					Message:    fmt.Sprintf("end failed: %v", err),
					Retryable:  true,
					Suggestion: "The browser may still be open and billing; retry action=end",
				},
				ExecutionTimeMs: time.Since(start).Milliseconds(),
			}, nil
		}
		forgetBrowseSession(loomSessionID)
		return browseOK(start, s, map[string]interface{}{"action": action, "ended": true}, false), nil

	default:
		return browseFail(start, "INVALID_ACTION", fmt.Sprintf("Unknown action: %s", action),
			"Use one of: "+strings.Join(WebBrowseActions, ", ")), nil
	}
}

func (t *WebBrowseTool) startSession(ctx context.Context, start time.Time, loomSessionID string, params map[string]interface{}) *shuttle.Result {
	if loomSessionID == "" {
		// Sessionless callers would all share one browser under the empty key.
		return browseFail(start, "NO_SESSION_CONTEXT", "web_browse needs a conversation session to own the browser",
			"Call web_browse from an agent conversation")
	}
	if _, exists := lookupBrowseSession(loomSessionID); exists {
		return browseFail(start, "SESSION_EXISTS", "A browser session is already open for this conversation",
			"Keep using it, or call action=end first to start one with different settings")
	}
	p, perr := t.resolveProvider()
	if perr != nil {
		return &shuttle.Result{Success: false, Error: perr, ExecutionTimeMs: time.Since(start).Milliseconds()}
	}

	opts := BrowserStartOptions{}
	opts.URL, _ = params["url"].(string)
	opts.ProxyCountry, _ = params["proxy_country"].(string)
	if flags, ok := p.(browserStartFlags); ok {
		opts.Flags = make(map[string]bool)
		for name := range flags.StartFlags() {
			opts.Flags[name], _ = params[name].(bool)
		}
	}

	bs, err := p.Start(ctx, opts)
	if err != nil {
		return browseError(start, loomSessionID, "start", err)
	}
	s := browseSession{provider: p.Name(), id: bs.ID, owner: types.UserIDFromContext(ctx)}
	storeBrowseSession(loomSessionID, s)
	return browseOK(start, s, map[string]interface{}{"action": "start", "started": true, "live_view_url": bs.LiveViewURL}, true)
}

// Only serialize file operations for the same conversation. A browser may
// already be closed when the session deletion hook runs, so key by Loom ID.
type captureLock struct {
	sync.Mutex
	users int
}

var captureLocks = struct {
	sync.Mutex
	byID map[string]*captureLock
}{byID: make(map[string]*captureLock)}

func lockCaptures(id string) func() {
	captureLocks.Lock()
	l := captureLocks.byID[id]
	if l == nil {
		l = &captureLock{}
		captureLocks.byID[id] = l
	}
	l.users++
	captureLocks.Unlock()
	l.Lock()
	return func() {
		l.Unlock()
		captureLocks.Lock()
		l.users--
		if l.users == 0 {
			delete(captureLocks.byID, id)
		}
		captureLocks.Unlock()
	}
}

// Use a dedicated subtree so deleting a session never removes other scratch files.
func browseScreenshotDir(id string) (string, error) {
	dir, err := artifacts.GetScratchpadDir(id)
	if err != nil {
		return "", err
	}
	return filepath.Rel(config.GetLoomDataDir(), filepath.Join(dir, "web-browse"))
}

func removeBrowseScreenshots(id string) error {
	unlock := lockCaptures(id)
	defer unlock()
	dir, err := browseScreenshotDir(id)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(config.GetLoomDataDir())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	return root.RemoveAll(dir)
}

func saveBrowseScreenshot(id string, s browseSession, png []byte) (string, error) {
	dir, err := browseScreenshotDir(id)
	if err != nil {
		return "", err
	}
	root, err := os.OpenRoot(config.GetLoomDataDir())
	if err != nil {
		return "", err
	}
	defer func() { _ = root.Close() }()
	dir = filepath.Join(dir, fmt.Sprintf("%x", sha256.Sum256([]byte(s.owner))))
	if err := root.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	name := filepath.Join(dir, fmt.Sprintf("capture-%019d.png", time.Now().UnixNano()))
	file, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	_, writeErr := file.Write(png)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		_ = root.Remove(name)
		return "", err
	}
	if err := pruneBrowseScreenshots(root, dir); err != nil {
		zap.L().Warn("web_browse: could not prune old captures", zap.Error(err))
	}
	return filepath.Join(root.Name(), name), nil
}

func pruneBrowseScreenshots(root *os.Root, dir string) error {
	limit, err := strconv.Atoi(os.Getenv(WebBrowseMaxScreenshotsEnv))
	if err != nil || limit < 1 {
		limit = DefaultMaxScreenshots
	}
	// ReadDir returns names in lexical order. Fixed-width timestamps sort oldest first.
	entries, err := fs.ReadDir(root.FS(), filepath.ToSlash(dir))
	if err != nil {
		return err
	}
	var captures []string
	for _, entry := range entries {
		base := entry.Name()
		if !entry.Type().IsRegular() || !strings.HasPrefix(base, "capture-") || !strings.HasSuffix(base, ".png") {
			continue
		}
		stamp := strings.TrimSuffix(strings.TrimPrefix(base, "capture-"), ".png")
		if _, err := strconv.ParseUint(stamp, 10, 64); len(stamp) == 19 && err == nil {
			captures = append(captures, filepath.Join(dir, base))
		}
	}
	for len(captures) > limit {
		if err := root.Remove(captures[0]); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		captures = captures[1:]
	}
	return nil
}

// screenshot saves the current page as a PNG in the Loom data directory and
// returns its path, for a person to look at.
func (t *WebBrowseTool) screenshot(ctx context.Context, start time.Time, p BrowserProvider, s browseSession, loomSessionID string) *shuttle.Result {
	png, err := p.Screenshot(ctx, s.id)
	if err != nil {
		return browseError(start, loomSessionID, "screenshot", err)
	}

	unlock := lockCaptures(loomSessionID)
	defer unlock()
	if current, ok := lookupBrowseSession(loomSessionID); !ok || current != s {
		return browseFail(start, "SESSION_ENDED", "Browser ended during capture", "Start a new browser")
	}
	path, err := saveBrowseScreenshot(loomSessionID, s, png)
	if err != nil {
		return browseFail(start, "SCREENSHOT_FAILED", fmt.Sprintf("Cannot write screenshot: %v", err), "Check permissions on the Loom data directory")
	}
	return browseOK(start, s, map[string]interface{}{"action": "screenshot", "path": path, "bytes": len(png)}, true)
}

// browseError maps a provider error to a failed result.
func browseError(start time.Time, loomSessionID, action string, err error) *shuttle.Result {
	var pageErr *PageActionError
	if errors.As(err, &pageErr) {
		return browseFail(start, "PAGE_ACTION_FAILED", fmt.Sprintf("%s failed on the page: %s", action, pageErr.Msg),
			"Read the page with content to check the selector or page state")
	}
	if errors.Is(err, ErrBrowserSessionGone) && action != "start" {
		forgetBrowseSession(loomSessionID)
		return browseFail(start, "SESSION_ENDED", "The browser session has ended", "Call action=start to open a new one")
	}
	return &shuttle.Result{
		Success: false,
		Error: &shuttle.Error{
			Code:       "BROWSE_FAILED",
			Message:    fmt.Sprintf("%s failed: %v", action, err),
			Retryable:  action != "task",
			Suggestion: "Check the page with content before retrying anything that writes",
		},
		ExecutionTimeMs: time.Since(start).Milliseconds(),
	}
}
