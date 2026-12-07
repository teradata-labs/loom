// Copyright 2026 Teradata
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package phoenix is a narrow REST client for Arize Phoenix.
//
// The client exposes only the endpoints Loom's Go code needs: project lookup,
// the server version, span and trace listing, and the agent-session routes
// that drive Phoenix's assistant headlessly. There is no generic request
// method, so a holder of the client cannot reach Phoenix's DELETE, user or
// API-key endpoints. The client is not read-only: it creates agent sessions
// and sends chat turns.
//
// Every operation is bounded: a per-request timeout for non-streaming
// requests, a byte budget shared by all responses of one operation (all pages
// of a listing, all chunks of a chat stream), and a page limit for listings.
//
// The API key is sent only to the configured origin. A redirect to another
// origin, including an https-to-http downgrade on the same host, is followed
// without the Authorization header.
//
// The client was written against the Phoenix 20.22.0 OpenAPI document
// ("Arize-Phoenix REST API" 1.0). Request and response types mirror that
// document; fields Loom does not use are not modelled. Other Phoenix versions
// are not checked.
package phoenix

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/teradata-labs/loom/pkg/observability"
)

const (
	// DefaultRequestTimeout bounds one non-streaming request.
	DefaultRequestTimeout = 15 * time.Second
	// DefaultMaxPages bounds how many pages a List* call follows.
	DefaultMaxPages = 20
	// DefaultMaxResponseBytes bounds the bytes one operation reads, summed
	// over all of its responses (every page, every retry, every stream chunk).
	DefaultMaxResponseBytes int64 = 8 << 20
	// DefaultRetryBackoff is the base backoff between retried GET requests.
	DefaultRetryBackoff = 200 * time.Millisecond
	// defaultRetryAttempts is the total number of attempts for a retryable GET.
	defaultRetryAttempts = 3
	// maxRedirects matches net/http's default redirect limit.
	maxRedirects = 10

	// AttrMetaAgent marks spans emitted by the client's own Phoenix traffic so
	// an exporter could keep them apart from the traces they read. No exporter
	// in Loom reads this attribute yet.
	AttrMetaAgent = "loom.meta_agent"
	// MetaAgentSentinel is the AttrMetaAgent value for Sentinel.
	MetaAgentSentinel = "sentinel"
	// AttrOperation names the client operation on its span.
	AttrOperation = "phoenix.operation"
)

// Config configures a Client.
type Config struct {
	// BaseURL is the Phoenix origin, e.g. "https://phoenix.example". It may
	// carry a path prefix. It must not contain user info, a query or a
	// fragment. Plain http is accepted only for loopback hosts (localhost,
	// 127.0.0.0/8, ::1).
	BaseURL string
	// APIKey is sent as "Authorization: Bearer <key>" to the BaseURL origin
	// only. It is never included in errors or spans. The client does not log.
	APIKey string
	// RequestTimeout bounds each non-streaming request. Zero means
	// DefaultRequestTimeout. Streaming chat requests are bounded by the
	// caller's context.
	RequestTimeout time.Duration
	// MaxPages bounds how many pages a List* call follows. Zero means
	// DefaultMaxPages.
	MaxPages int
	// MaxResponseBytes bounds the bytes one operation reads over all of its
	// responses. Zero means DefaultMaxResponseBytes. An operation over the
	// limit fails with ErrResponseTooLarge.
	MaxResponseBytes int64
	// RetryBackoff is the base backoff for retried GET requests. Zero means
	// DefaultRetryBackoff.
	RetryBackoff time.Duration
	// HTTPClient is optional. The client uses a shallow copy and wraps its
	// CheckRedirect so that the API key does not follow a redirect to another
	// origin. Its own Timeout must be zero or longer than any streaming chat
	// turn; the client applies RequestTimeout per request.
	HTTPClient *http.Client
	// Tracer is optional. When set, each call opens a "phoenix.rest.<op>" span
	// tagged AttrMetaAgent=MetaAgentSentinel. Spans carry the operation name
	// and, on failure, a status-only error; never the key, prompts or bodies.
	Tracer observability.Tracer
}

// Client talks to one Phoenix deployment.
type Client struct {
	baseURL      string
	origin       string
	apiKey       string
	timeout      time.Duration
	maxPages     int
	maxBytes     int64
	retryBackoff time.Duration
	http         *http.Client
	tracer       observability.Tracer
}

// New creates a Client. BaseURL and APIKey are required.
func New(cfg Config) (*Client, error) {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		return nil, errors.New("phoenix: base URL is required")
	}
	u, err := validateBaseURL(base)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(cfg.APIKey) == "" {
		return nil, errors.New("phoenix: API key is required")
	}
	c := &Client{
		baseURL:      base,
		origin:       originOf(u),
		apiKey:       cfg.APIKey,
		timeout:      cfg.RequestTimeout,
		maxPages:     cfg.MaxPages,
		maxBytes:     cfg.MaxResponseBytes,
		retryBackoff: cfg.RetryBackoff,
		tracer:       cfg.Tracer,
	}
	if c.timeout <= 0 {
		c.timeout = DefaultRequestTimeout
	}
	if c.maxPages <= 0 {
		c.maxPages = DefaultMaxPages
	}
	if c.maxBytes <= 0 {
		c.maxBytes = DefaultMaxResponseBytes
	}
	if c.retryBackoff <= 0 {
		c.retryBackoff = DefaultRetryBackoff
	}
	c.http = c.isolatingHTTPClient(cfg.HTTPClient)
	return c, nil
}

// validateBaseURL checks the base URL. Errors never echo the URL, because a
// rejected URL may carry a password in its user info.
func validateBaseURL(base string) (*url.URL, error) {
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return nil, errors.New("phoenix: base URL is not a valid absolute URL")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, errors.New("phoenix: base URL scheme must be http or https")
	}
	if u.User != nil {
		return nil, errors.New("phoenix: base URL must not contain user info")
	}
	if u.RawQuery != "" || u.ForceQuery {
		return nil, errors.New("phoenix: base URL must not contain a query")
	}
	if u.Fragment != "" || strings.Contains(base, "#") {
		return nil, errors.New("phoenix: base URL must not contain a fragment")
	}
	if scheme == "http" && !isLoopbackHost(u.Hostname()) {
		return nil, fmt.Errorf("phoenix: base URL host %q uses cleartext http; use https (http is accepted only for loopback hosts)", u.Hostname())
	}
	return u, nil
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// originOf returns scheme://host:port with the scheme's default port filled
// in, so "https://h" and "https://h:443" compare equal.
func originOf(u *url.URL) string {
	scheme := strings.ToLower(u.Scheme)
	port := u.Port()
	if port == "" {
		switch scheme {
		case "https":
			port = "443"
		case "http":
			port = "80"
		}
	}
	return scheme + "://" + net.JoinHostPort(strings.ToLower(u.Hostname()), port)
}

// isolatingHTTPClient returns a copy of hc (or a new client) whose redirect
// policy removes the Authorization header from any redirected request whose
// origin differs from the base URL's. An https-to-http redirect on the same
// host is an origin change, so it is covered.
func (c *Client) isolatingHTTPClient(hc *http.Client) *http.Client {
	out := &http.Client{}
	if hc != nil {
		cp := *hc
		out = &cp
	}
	next := out.CheckRedirect
	out.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if originOf(req.URL) != c.origin {
			req.Header.Del("Authorization")
		}
		if next != nil {
			return next(req, via)
		}
		if len(via) >= maxRedirects {
			return fmt.Errorf("phoenix: stopped after %d redirects", maxRedirects)
		}
		return nil
	}
	return out
}

// BaseURL returns the configured Phoenix base URL.
func (c *Client) BaseURL() string { return c.baseURL }

// ErrResponseTooLarge is returned when an operation's responses exceed
// MaxResponseBytes in total.
var ErrResponseTooLarge = errors.New("phoenix: response exceeds the operation byte limit")

// APIError is a non-2xx response that is not an agent-session conflict.
// Body is truncated and never contains the request's credentials.
type APIError struct {
	StatusCode int
	Method     string
	Path       string
	Body       string
}

func (e *APIError) Error() string {
	if e.Body == "" {
		return fmt.Sprintf("phoenix: %s %s returned HTTP %d", e.Method, e.Path, e.StatusCode)
	}
	return fmt.Sprintf("phoenix: %s %s returned HTTP %d: %s", e.Method, e.Path, e.StatusCode, e.Body)
}

// ConflictError is the body of every HTTP 409 from the agent-session routes.
type ConflictError struct {
	// Code is one of the agent_session_* codes, e.g. "agent_session_busy".
	Code string `json:"code"`
	// Message is Phoenix's optional elaboration.
	Message string `json:"message,omitempty"`
}

func (e *ConflictError) Error() string {
	if e.Message == "" {
		return "phoenix: conflict " + e.Code
	}
	return "phoenix: conflict " + e.Code + ": " + e.Message
}

// Conflict codes returned by the agent-session routes (Phoenix 20.22.0).
const (
	ConflictSessionBusy           = "agent_session_busy"
	ConflictModelStale            = "agent_session_model_stale"
	ConflictMessagesStale         = "agent_session_messages_stale"
	ConflictToolOutputsConflict   = "agent_session_tool_outputs_conflict"
	ConflictToolApprovalsConflict = "agent_session_tool_approvals_conflict"
)

// IsConflict reports whether err is a ConflictError with the given code.
func IsConflict(err error, code string) bool {
	var ce *ConflictError
	return errors.As(err, &ce) && ce.Code == code
}

const maxErrorBodyBytes = 2048

// budget is the byte allowance one operation has left, shared by all of its
// responses.
type budget struct {
	limit     int64
	remaining int64
}

func (c *Client) newBudget() *budget {
	return &budget{limit: c.maxBytes, remaining: c.maxBytes}
}

// read reads r within the remaining budget and fails when r is larger.
func (b *budget) read(r io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, b.remaining+1))
	if int64(len(data)) > b.remaining {
		b.remaining = 0
		return nil, b.tooLarge()
	}
	b.remaining -= int64(len(data))
	if err != nil {
		return nil, fmt.Errorf("phoenix: reading response: %w", err)
	}
	return data, nil
}

func (b *budget) tooLarge() error {
	return fmt.Errorf("%w (%d bytes)", ErrResponseTooLarge, b.limit)
}

// startSpan opens a client span when a tracer is configured. The span records
// only the operation and, on failure, spanError(err).
func (c *Client) startSpan(ctx context.Context, op string) (context.Context, func(error)) {
	if c.tracer == nil {
		return ctx, func(error) {}
	}
	ctx, span := c.tracer.StartSpan(ctx, "phoenix.rest."+op,
		observability.WithAttribute(AttrMetaAgent, MetaAgentSentinel),
		observability.WithAttribute(AttrOperation, op),
	)
	return ctx, func(err error) {
		if err != nil {
			span.RecordError(spanError(err))
		}
		c.tracer.EndSpan(span)
	}
}

// spanError reduces err to what a span may carry: status codes, conflict
// codes and error classes, never response bodies, request URLs (their queries
// may hold caller filters) or prompt text.
func spanError(err error) error {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return fmt.Errorf("phoenix: %s %s returned HTTP %d", apiErr.Method, apiErr.Path, apiErr.StatusCode)
	}
	var ce *ConflictError
	if errors.As(err, &ce) {
		return errors.New("phoenix: conflict " + ce.Code)
	}
	switch {
	case errors.Is(err, ErrResponseTooLarge):
		return ErrResponseTooLarge
	case errors.Is(err, ErrStreamIncomplete):
		return ErrStreamIncomplete
	case errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded
	case errors.Is(err, context.Canceled):
		return context.Canceled
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return fmt.Errorf("phoenix: transport error: %T", urlErr.Err)
	}
	return errors.New("phoenix: request failed")
}

// newRequest builds an authenticated request. query may be nil.
func (c *Client) newRequest(ctx context.Context, method, path string, query url.Values, body []byte) (*http.Request, error) {
	full := c.baseURL + path
	if len(query) > 0 {
		full += "?" + query.Encode()
	}
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, full, rdr)
	if err != nil {
		return nil, fmt.Errorf("phoenix: building %s %s request", method, path)
	}
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req, nil
}

// doJSON performs a non-streaming request (see doRaw) and decodes a non-empty
// 2xx body into out when out is non-nil.
func (c *Client) doJSON(ctx context.Context, b *budget, method, path string, query url.Values, in, out any) error {
	var body []byte
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("phoenix: encoding %s %s body: %w", method, path, err)
		}
		body = data
	}
	data, err := c.doRaw(ctx, b, method, path, query, body)
	if err != nil {
		return err
	}
	if out == nil || len(data) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("phoenix: decoding %s %s response: %w", method, path, err)
	}
	return nil
}

// doRaw performs a non-streaming request with RequestTimeout per attempt and
// returns a 2xx body; other statuses map to errors. GET requests are retried
// on 429, 502, 503, 504 and transport errors; other methods are sent once.
// Every attempt's body counts against b.
func (c *Client) doRaw(ctx context.Context, b *budget, method, path string, query url.Values, body []byte) ([]byte, error) {
	attempts := 1
	if method == http.MethodGet {
		attempts = defaultRetryAttempts
	}

	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 {
			timer := time.NewTimer(c.retryBackoff << uint(attempt-1))
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			case <-timer.C:
			}
		}
		data, retry, err := c.doOnce(ctx, b, method, path, query, body)
		if err == nil {
			return data, nil
		}
		lastErr = err
		if !retry || ctx.Err() != nil {
			return nil, err
		}
	}
	return nil, lastErr
}

// doOnce performs one attempt. The bool reports whether the failure is
// retryable.
func (c *Client) doOnce(ctx context.Context, b *budget, method, path string, query url.Values, body []byte) ([]byte, bool, error) {
	rctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	req, err := c.newRequest(rctx, method, path, query, body)
	if err != nil {
		return nil, false, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, true, fmt.Errorf("phoenix: %s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()

	data, err := b.read(resp.Body)
	if err != nil {
		return nil, false, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, retryableStatus(resp.StatusCode), c.statusError(method, path, resp.StatusCode, data)
	}
	return data, false, nil
}

func retryableStatus(code int) bool {
	switch code {
	case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

// statusError maps a non-2xx response to ConflictError or APIError.
func (c *Client) statusError(method, path string, status int, data []byte) error {
	if status == http.StatusConflict {
		var ce ConflictError
		if json.Unmarshal(data, &ce) == nil && ce.Code != "" {
			return &ce
		}
	}
	text := strings.TrimSpace(string(data))
	if len(text) > maxErrorBodyBytes {
		text = text[:maxErrorBodyBytes] + "..."
	}
	return &APIError{StatusCode: status, Method: method, Path: path, Body: text}
}

// Project is one Phoenix project.
type Project struct {
	// ID is the project's GlobalID, the value UI contexts call projectNodeId.
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// GetProject looks a project up by name or GlobalID.
func (c *Client) GetProject(ctx context.Context, identifier string) (Project, error) {
	ctx, end := c.startSpan(ctx, "get_project")
	var err error
	defer func() { end(err) }()

	if strings.TrimSpace(identifier) == "" {
		err = errors.New("phoenix: project identifier is required")
		return Project{}, err
	}
	var resp struct {
		Data Project `json:"data"`
	}
	err = c.doJSON(ctx, c.newBudget(), http.MethodGet, "/v1/projects/"+url.PathEscape(identifier), nil, nil, &resp)
	if err != nil {
		return Project{}, err
	}
	return resp.Data, nil
}

// Version returns the Phoenix server version string.
func (c *Client) Version(ctx context.Context) (string, error) {
	ctx, end := c.startSpan(ctx, "version")
	var err error
	defer func() { end(err) }()

	var data []byte
	data, err = c.doRaw(ctx, c.newBudget(), http.MethodGet, "/arize_phoenix_version", nil, nil)
	if err != nil {
		return "", err
	}
	return strings.Trim(strings.TrimSpace(string(data)), `"`), nil
}
