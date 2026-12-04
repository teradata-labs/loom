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
package gemini

// GenerateContentRequest represents a request to generate content.
type GenerateContentRequest struct {
	Contents         []Content        `json:"contents"`
	Tools            []Tool           `json:"tools,omitempty"`
	GenerationConfig GenerationConfig `json:"generationConfig,omitempty"`
}

// GenerateContentResponse represents a response from the API.
type GenerateContentResponse struct {
	Candidates    []Candidate   `json:"candidates,omitempty"`
	UsageMetadata UsageMetadata `json:"usageMetadata,omitempty"`
	Error         *APIError     `json:"error,omitempty"`
}

// Content represents a conversational turn (message).
type Content struct {
	Role  string `json:"role"` // "user", "model", or "function"
	Parts []Part `json:"parts"`
}

// Part represents a piece of content (text, function call, function response, or inline data).
type Part struct {
	Text             string            `json:"text,omitempty"`
	InlineData       *InlineData       `json:"inlineData,omitempty"`
	FunctionCall     *FunctionCall     `json:"functionCall,omitempty"`
	FunctionResponse *FunctionResponse `json:"functionResponse,omitempty"`
	// ThoughtSignature is an opaque encrypted token returned by Gemini 3+ models.
	// Must be echoed back verbatim in conversation history for function calling to work.
	ThoughtSignature string `json:"thoughtSignature,omitempty"`
}

// InlineData represents inline data like images.
type InlineData struct {
	MimeType string `json:"mimeType"` // "image/jpeg", "image/png", etc.
	Data     string `json:"data"`     // Base64-encoded data
}

// FunctionCall represents a function call request from the model.
type FunctionCall struct {
	// ID is the call id the API issued. The API field is optional: a response
	// can carry none, and the client then makes the id itself
	// (llm.NewToolCallID). In a request, only an id the API issued is sent.
	ID   string                 `json:"id,omitempty"`
	Name string                 `json:"name"`
	Args map[string]interface{} `json:"args"`
}

// FunctionResponse represents a function execution result.
type FunctionResponse struct {
	// ID is the id of the function call this result answers, when the API
	// issued one for that call. It is omitted for a call id the client made.
	ID       string                 `json:"id,omitempty"`
	Name     string                 `json:"name"`
	Response map[string]interface{} `json:"response"`
}

// Tool represents a set of function declarations available to the model.
type Tool struct {
	FunctionDeclarations []FunctionDeclaration `json:"functionDeclarations"`
}

// FunctionDeclaration defines a function that the model can call.
type FunctionDeclaration struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Parameters  Schema `json:"parameters,omitempty"`
}

// Schema represents a JSON schema for function parameters.
// Gemini uses uppercase type enums and protobuf JSON strings for length bounds.
type Schema struct {
	Type        string            `json:"type,omitempty"`
	Description string            `json:"description,omitempty"`
	Properties  map[string]Schema `json:"properties,omitempty"`
	Items       *Schema           `json:"items,omitempty"`
	Enum        []interface{}     `json:"enum,omitempty"`
	Required    []string          `json:"required,omitempty"`
	Default     interface{}       `json:"default,omitempty"`
	Format      string            `json:"format,omitempty"`
	Pattern     string            `json:"pattern,omitempty"`
	Minimum     *float64          `json:"minimum,omitempty"`
	Maximum     *float64          `json:"maximum,omitempty"`
	MinLength   *int              `json:"minLength,omitempty,string"`
	MaxLength   *int              `json:"maxLength,omitempty,string"`
	AnyOf       []Schema          `json:"anyOf,omitempty"`
}

// GenerationConfig controls generation behavior.
type GenerationConfig struct {
	Temperature     float64 `json:"temperature,omitempty"`
	MaxOutputTokens int     `json:"maxOutputTokens,omitempty"`
	TopP            float64 `json:"topP,omitempty"`
	TopK            int     `json:"topK,omitempty"`
}

// Candidate represents a generated response candidate.
type Candidate struct {
	Content      Content `json:"content"`
	FinishReason string  `json:"finishReason"`
	Index        int     `json:"index"`
}

// UsageMetadata contains token usage information.
type UsageMetadata struct {
	PromptTokenCount     int `json:"promptTokenCount"`
	CandidatesTokenCount int `json:"candidatesTokenCount"`
	TotalTokenCount      int `json:"totalTokenCount"`
	// CachedContentTokenCount: tokens served from Gemini's implicit cache (automatic since May 2025).
	// Note: for Gemini, cached tokens still count against rate limits (cost savings only).
	CachedContentTokenCount int `json:"cachedContentTokenCount"`
}

// UncachedPromptTokens is promptTokenCount minus the implicit-cache hits it
// includes. loom's Usage.InputTokens excludes cached tokens, matching
// Anthropic and Bedrock, so this is what InputTokens must carry.
func (u UsageMetadata) UncachedPromptTokens() int {
	return max(0, u.PromptTokenCount-u.CachedContentTokenCount)
}

// MeteredTokens is the raw totalTokenCount: Gemini counts cached tokens
// against its rate limits. Carried as Usage.RateLimitTokens.
func (u UsageMetadata) MeteredTokens() int {
	if u.TotalTokenCount > 0 {
		return u.TotalTokenCount
	}
	return u.PromptTokenCount + u.CandidatesTokenCount
}

// UncachedTotalTokens is totalTokenCount with the same cached tokens removed.
func (u UsageMetadata) UncachedTotalTokens() int {
	return max(0, u.TotalTokenCount-(u.PromptTokenCount-u.UncachedPromptTokens()))
}

// APIError represents an error from the Gemini API.
type APIError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Status  string `json:"status"`
}
