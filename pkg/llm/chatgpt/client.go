// Copyright 2026 Teradata
// SPDX-License-Identifier: Apache-2.0

package chatgpt

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/teradata-labs/loom/pkg/llm"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"github.com/teradata-labs/loom/pkg/types"
)

const ProviderName = "chatgpt"

var functionNamePattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)

func wireName(name string) string { return strings.ReplaceAll(llm.SanitizeToolName(name), ".", "_") }

// Config selects a local profile and an account-visible model slug. No API-key fallback exists.
type Config struct {
	Profile, Model string
	Timeout        time.Duration
}

type tokenSource interface {
	Token(context.Context) (string, error)
}
type Client struct {
	auth     tokenSource
	model    string
	http     *http.Client
	endpoint string
}

var _ types.StreamingLLMProvider = (*Client)(nil)

func NewClient(cfg Config) (*Client, error) {
	if cfg.Model == "" {
		return nil, errors.New("chatgpt model is required; list account models with loom chatgpt models")
	}
	a, err := NewAuth(cfg.Profile)
	if err != nil {
		return nil, err
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 5 * time.Minute
	}
	return &Client{auth: a, model: cfg.Model, endpoint: resource, http: &http.Client{Timeout: cfg.Timeout, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}
func (c *Client) Name() string  { return ProviderName }
func (c *Client) Model() string { return c.model }
func (c *Client) Chat(ctx context.Context, m []types.Message, t []shuttle.Tool) (*types.LLMResponse, error) {
	return c.ChatStream(ctx, m, t, nil)
}

type AccountModel struct {
	Slug        string `json:"slug"`
	DisplayName string `json:"display_name"`
	Visibility  string `json:"visibility"`
}

func (c *Client) Models(ctx context.Context) ([]AccountModel, error) {
	token, err := c.auth.Token(ctx)
	if err != nil {
		return nil, err
	}
	req, _ := http.NewRequestWithContext(ctx, "GET", c.endpoint+"/models", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, errors.New("ChatGPT model catalog request failed")
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("ChatGPT model catalog failed (HTTP %d)", resp.StatusCode)
	}
	var catalog struct {
		Models []AccountModel `json:"models"`
	}
	if err = json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&catalog); err != nil {
		return nil, errors.New("invalid ChatGPT model catalog")
	}
	models := []AccountModel{}
	for _, m := range catalog.Models {
		if m.Visibility == "list" {
			models = append(models, m)
		}
	}
	return models, nil
}
func (c *Client) HealthCheck(ctx context.Context) error {
	models, err := c.Models(ctx)
	if err != nil {
		return err
	}
	for _, m := range models {
		if m.Slug == c.model {
			return nil
		}
	}
	return errors.New("selected model is not visible to the ChatGPT account")
}

func buildRequest(model string, messages []types.Message, tools []shuttle.Tool) (map[string]any, map[string]string, error) {
	names := map[string]string{}
	functions := []any{}
	for _, t := range tools {
		n := wireName(t.Name())
		if !functionNamePattern.MatchString(n) {
			return nil, nil, errors.New("invalid ChatGPT tool name")
		}
		if _, ok := names[n]; ok {
			return nil, nil, errors.New("colliding ChatGPT tool names")
		}
		names[n] = t.Name()
		functions = append(functions, map[string]any{"type": "function", "name": n, "description": t.Description(), "parameters": t.InputSchema().ToToolMap(), "strict": false})
	}
	input := []any{}
	for _, m := range messages {
		switch m.Role {
		case "system", "developer", "user", "assistant":
			role := m.Role
			if role == "system" {
				role = "developer"
			}
			if role == "assistant" {
				for _, b := range m.ThinkingBlocks {
					if b.Type == "chatgpt.reasoning" {
						var item map[string]any
						if json.Unmarshal([]byte(b.Thinking), &item) != nil || item["type"] != "reasoning" {
							return nil, nil, errors.New("invalid ChatGPT reasoning replay")
						}
						input = append(input, item)
					}
				}
			}
			content := []any{}
			if len(m.ContentBlocks) > 0 {
				if role != "user" {
					return nil, nil, errors.New("ChatGPT multimodal content is currently supported only for user messages")
				}
				for _, b := range m.ContentBlocks {
					switch b.Type {
					case "text":
						content = append(content, map[string]any{"type": "input_text", "text": b.Text})
					case "image":
						if b.Image == nil {
							return nil, nil, errors.New("missing ChatGPT image")
						}
						src := b.Image.Source
						imageURL := src.URL
						if src.Type == "base64" {
							imageURL = "data:" + src.MediaType + ";base64," + src.Data
						}
						content = append(content, map[string]any{"type": "input_image", "image_url": imageURL})
					default:
						return nil, nil, fmt.Errorf("unsupported ChatGPT content block %q", b.Type)
					}
				}
			} else if m.Content != "" {
				typ := "input_text"
				if role == "assistant" {
					typ = "output_text"
				}
				content = append(content, map[string]any{"type": typ, "text": m.Content})
			}
			if len(content) > 0 {
				input = append(input, map[string]any{"type": "message", "role": role, "content": content})
			}
			for _, tc := range m.ToolCalls {
				if role != "assistant" {
					return nil, nil, errors.New("tool call outside assistant message")
				}
				args := tc.Input
				if args == nil {
					args = map[string]any{}
				}
				b, err := json.Marshal(args)
				if err != nil {
					return nil, nil, err
				}
				input = append(input, map[string]any{"type": "function_call", "call_id": tc.ID, "name": wireName(tc.Name), "namespace": "loom", "arguments": string(b)})
			}
		case "tool":
			output := m.Content
			if output == "" && m.ToolResult != nil {
				b, err := json.Marshal(m.ToolResult)
				if err != nil {
					return nil, nil, err
				}
				output = string(b)
			}
			if m.ToolUseID == "" {
				return nil, nil, errors.New("ChatGPT tool output has no call ID")
			}
			input = append(input, map[string]any{"type": "function_call_output", "call_id": m.ToolUseID, "output": output})
		default:
			return nil, nil, fmt.Errorf("unsupported ChatGPT message role %q", m.Role)
		}
	}
	req := map[string]any{"model": model, "input": input, "store": false, "stream": true, "include": []string{"reasoning.encrypted_content"}}
	if len(functions) > 0 {
		req["tools"] = []any{map[string]any{"type": "namespace", "name": "loom", "description": "Tools executed by the Loom agent runtime", "tools": functions}}
	}
	return req, names, nil
}

type responseOutput struct {
	Type      string `json:"type"`
	ID        string `json:"id"`
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	Arguments string `json:"arguments"`
	Content   []struct {
		Type    string `json:"type"`
		Text    string `json:"text"`
		Refusal string `json:"refusal"`
	} `json:"content"`
}
type wireResponse struct {
	Status string            `json:"status"`
	Output []json.RawMessage `json:"output"`
	Usage  struct {
		Input        int `json:"input_tokens"`
		Output       int `json:"output_tokens"`
		Total        int `json:"total_tokens"`
		InputDetails struct {
			Cached int `json:"cached_tokens"`
		} `json:"input_tokens_details"`
		OutputDetails struct {
			Reasoning int `json:"reasoning_tokens"`
		} `json:"output_tokens_details"`
	} `json:"usage"`
	Error struct {
		Code string `json:"code"`
	} `json:"error"`
}

// ResponseError exposes a machine-readable failure without leaking response bodies or credentials.
type ResponseError struct {
	Code       string
	HTTPStatus int
}

func (e *ResponseError) Error() string {
	switch e.Code {
	case "subscription_sharing_usage_limit_exceeded":
		return "ChatGPT plan usage limit reached; review ChatGPT Settings > Usage"
	case "subscription_sharing_usage_unavailable":
		return "ChatGPT plan usage is temporarily unavailable"
	default:
		return fmt.Sprintf("ChatGPT request failed (%s, HTTP %d)", e.Code, e.HTTPStatus)
	}
}
func parseCompleted(r wireResponse, names map[string]string) (*types.LLMResponse, error) {
	if r.Status != "completed" {
		return nil, &ResponseError{Code: "response_not_completed"}
	}
	out := &types.LLMResponse{StopReason: "end_turn", Metadata: map[string]any{"billing_source": "chatgpt_subscription", llm.MetadataCostUnpriced: true}}
	for _, raw := range r.Output {
		var item responseOutput
		if json.Unmarshal(raw, &item) != nil {
			return nil, errors.New("invalid ChatGPT output item")
		}
		switch item.Type {
		case "message":
			for _, b := range item.Content {
				if b.Type == "output_text" {
					out.Content += b.Text
				}
				if b.Type == "refusal" {
					out.Content += b.Refusal
				}
			}
		case "function_call":
			original, ok := names[item.Name]
			if !ok || item.CallID == "" || (item.Namespace != "" && item.Namespace != "loom") {
				return nil, errors.New("ChatGPT returned an unknown tool or invalid call")
			}
			var args map[string]any
			if json.Unmarshal([]byte(item.Arguments), &args) != nil || args == nil {
				return nil, errors.New("ChatGPT returned invalid tool arguments")
			}
			out.ToolCalls = append(out.ToolCalls, types.ToolCall{ID: item.CallID, Name: original, Input: args})
		case "reasoning":
			out.ThinkingBlocks = append(out.ThinkingBlocks, types.ThinkingBlock{Type: "chatgpt.reasoning", Thinking: string(raw)})
		default:
			return nil, fmt.Errorf("unsupported ChatGPT output type %q", item.Type)
		}
	}
	if len(out.ToolCalls) > 0 {
		out.StopReason = "tool_use"
	}
	cached := r.Usage.InputDetails.Cached
	if cached > r.Usage.Input {
		cached = r.Usage.Input
	}
	out.Usage = types.Usage{InputTokens: r.Usage.Input - cached, CacheReadInputTokens: cached, OutputTokens: r.Usage.Output, TotalTokens: r.Usage.Input - cached + r.Usage.Output, RateLimitTokens: r.Usage.Total, ThinkingTokens: r.Usage.OutputDetails.Reasoning}
	return out, nil
}

func (c *Client) ChatStream(ctx context.Context, messages []types.Message, tools []shuttle.Tool, callback types.TokenCallback) (*types.LLMResponse, error) {
	body, names, err := buildRequest(c.model, messages, tools)
	if err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	token, err := c.auth.Token(ctx)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", c.endpoint+"/responses", bytes.NewReader(encoded))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, errors.New("ChatGPT inference transport failed")
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != 200 {
		var payload struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&payload)
		code := payload.Error.Code
		if code == "" {
			code = http.StatusText(resp.StatusCode)
		}
		return nil, &ResponseError{Code: code, HTTPStatus: resp.StatusCode}
	}
	return readStream(resp.Body, names, callback)
}

// readStream requires a terminal completed event. Partial text never authorizes tool execution.
func readStream(reader io.Reader, names map[string]string, callback types.TokenCallback) (*types.LLMResponse, error) {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 4096), 16<<20)
	var data []string
	eventBytes := 0
	consume := func() (*types.LLMResponse, error) {
		if len(data) == 0 {
			return nil, nil
		}
		payload := strings.Join(data, "\n")
		data = nil
		eventBytes = 0
		if payload == "[DONE]" {
			return nil, errors.New("ChatGPT stream ended without response.completed")
		}
		var e struct {
			Type     string       `json:"type"`
			Delta    string       `json:"delta"`
			Code     string       `json:"code"`
			Response wireResponse `json:"response"`
		}
		if json.Unmarshal([]byte(payload), &e) != nil {
			return nil, errors.New("invalid ChatGPT stream event")
		}
		switch e.Type {
		case "response.output_text.delta":
			if callback != nil {
				callback(e.Delta)
			}
		case "response.completed":
			return parseCompleted(e.Response, names)
		case "response.failed", "response.incomplete", "error":
			code := e.Response.Error.Code
			if code == "" {
				code = e.Code
			}
			if code == "" {
				code = e.Type
			}
			return nil, &ResponseError{Code: code}
		}
		return nil, nil
	}
	for scanner.Scan() {
		line := strings.TrimSuffix(scanner.Text(), "\r")
		if line == "" {
			out, err := consume()
			if out != nil || err != nil {
				return out, err
			}
			continue
		}
		if strings.HasPrefix(line, "data:") {
			s := strings.TrimPrefix(line, "data:")
			s = strings.TrimPrefix(s, " ")
			eventBytes += len(s)
			if eventBytes > 16<<20 {
				return nil, errors.New("ChatGPT stream event exceeds size limit")
			}
			data = append(data, s)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, errors.New("ChatGPT stream interrupted")
	}
	if len(data) > 0 {
		out, err := consume()
		if out != nil || err != nil {
			return out, err
		}
	}
	return nil, errors.New("ChatGPT stream ended without response.completed")
}
