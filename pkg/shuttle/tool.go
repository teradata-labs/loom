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
package shuttle

import (
	"context"
	"encoding/json"
	"slices"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
)

// Tool defines the interface for executable tools (shuttles) in the agent framework.
// Tools are the primary mechanism for agents to interact with backends and perform
// domain-specific operations. Each tool encapsulates a single capability.
//
// Why "shuttle"? Tools "shuttle" data and execution between the LLM and the backend,
// like a shuttle in weaving carries thread back and forth across the loom.
type Tool interface {
	// Name returns the tool's unique identifier
	Name() string

	// Description returns a human-readable description for LLM context
	Description() string

	// InputSchema returns the JSON Schema for tool parameters
	InputSchema() *JSONSchema

	// Execute runs the tool with given parameters
	Execute(ctx context.Context, params map[string]interface{}) (*Result, error)

	// Backend returns the backend type this tool requires (e.g., "teradata", "postgres", "api")
	// Empty string means the tool is backend-agnostic
	Backend() string
}

// ConcurrencySafe is an optional trait. A tool that returns true declares it
// is safe to run concurrently with other tool calls from the same model
// response: a pure read with no writes to disk or shared state. It is opt-in
// and fails closed: a tool that does not implement it is not concurrency-safe.
type ConcurrencySafe interface {
	ConcurrencySafe() bool
}

// IsConcurrencySafe reports whether t declares itself concurrency-safe.
// False for an untyped nil Tool and for any tool that does not implement
// ConcurrencySafe. A typed-nil pointer is the implementer's responsibility.
func IsConcurrencySafe(t Tool) bool {
	cs, ok := t.(ConcurrencySafe)
	return ok && cs.ConcurrencySafe()
}

// ExplicitOnly is an optional trait. A tool that returns true runs only for an
// agent that lists it (or a skill that requires it): dynamic registration never
// adds it on a model's request. For tools with costs or effects outside Loom.
type ExplicitOnly interface {
	ExplicitOnly() bool
}

// IsExplicitOnly reports whether t declares itself explicit-only.
func IsExplicitOnly(t Tool) bool {
	eo, ok := t.(ExplicitOnly)
	return ok && eo.ExplicitOnly()
}

// ApprovalRequired is an optional trait. A tool that returns true is indexed
// with requires_approval, so tool search tells the model and operators that its
// calls have effects outside Loom.
type ApprovalRequired interface {
	RequiresApproval() bool
}

// IsApprovalRequired reports whether t declares that its calls need approval.
func IsApprovalRequired(t Tool) bool {
	ar, ok := t.(ApprovalRequired)
	return ok && ar.RequiresApproval()
}

// Result represents the outcome of tool execution.
type Result struct {
	// Success indicates if the tool executed successfully
	Success bool

	// Data contains the result data (format varies by tool)
	// For small results, data is stored here directly
	// For large results, use DataReference instead
	Data interface{}

	// Error contains error information if execution failed
	Error *Error

	// Metadata contains tool-specific metadata
	Metadata map[string]interface{}

	// ExecutionTime in milliseconds
	ExecutionTimeMs int64

	// CacheHit indicates if this result came from cache
	CacheHit bool

	// DataReference points to large result data in shared memory
	// When set, Data field should contain only a brief summary
	DataReference *loomv1.DataReference

	// AwaitResource, on a SUCCESSFUL result, asks the agent to park the turn
	// until the named resource reaches a terminal state instead of handing
	// this result to the model — the long-running-job pattern, where the tool
	// returns immediately and the real outcome arrives later as the resource's
	// content. Honored only when the agent has a ResourceAwaitHandler wired
	// (agent.WithResourceAwait); otherwise the result passes through as-is.
	AwaitResource *AwaitResource
}

// AwaitResource names the resource whose next terminal update carries the
// real outcome of the call that returned it.
type AwaitResource struct {
	// URI of the resource to await (e.g. "gdp://jobs/123").
	URI string
}

// Error represents a tool execution error with structured information.
type Error struct {
	// Code is a machine-readable error code
	Code string

	// Message is a human-readable error message
	Message string

	// Details provides additional error context
	Details map[string]interface{}

	// Retryable indicates if the operation can be retried
	Retryable bool

	// Suggestion provides a suggestion for fixing the error
	Suggestion string
}

// JSONSchema represents a JSON Schema for tool parameters.
// This follows the JSON Schema spec for type definitions.
type JSONSchema struct {
	Type        string                 `json:"type"`
	Description string                 `json:"description,omitempty"`
	Properties  map[string]*JSONSchema `json:"properties,omitempty"`
	Required    []string               `json:"required,omitempty"`
	Items       *JSONSchema            `json:"items,omitempty"`
	Enum        []interface{}          `json:"enum,omitempty"`
	Default     interface{}            `json:"default,omitempty"`
	Format      string                 `json:"format,omitempty"`
	Pattern     string                 `json:"pattern,omitempty"`
	Minimum     *float64               `json:"minimum,omitempty"`
	Maximum     *float64               `json:"maximum,omitempty"`
	MinLength   *int                   `json:"minLength,omitempty"`
	MaxLength   *int                   `json:"maxLength,omitempty"`
	// Composite schema keywords (JSON Schema §10.2.1)
	// Required for MCP tools that use nullable types like anyOf: [{type: "string"}, {type: "null"}]
	AnyOf []*JSONSchema `json:"anyOf,omitempty"`
	OneOf []*JSONSchema `json:"oneOf,omitempty"`
	AllOf []*JSONSchema `json:"allOf,omitempty"`
	Not   *JSONSchema   `json:"not,omitempty"`
}

// ToMap recursively serializes every supported JSON Schema keyword.
// Missing types remain unspecified; ToToolMap supplies only the tool-root fallback.
func (s *JSONSchema) ToMap() map[string]interface{} {
	return s.toMap(true)
}

func (s *JSONSchema) toMap(providerFacing bool) map[string]interface{} {
	if s == nil {
		return nil
	}

	result := make(map[string]interface{})
	schemaType := s.Type
	if schemaType != "" || !providerFacing {
		result["type"] = schemaType
	}
	if s.Description != "" {
		result["description"] = s.Description
	}
	if len(s.Properties) > 0 || schemaType == "object" || providerFacing && s.Properties != nil {
		properties := make(map[string]interface{}, len(s.Properties))
		for name, property := range s.Properties {
			properties[name] = property.toMap(providerFacing)
		}
		result["properties"] = properties
	}
	if len(s.Required) > 0 {
		result["required"] = slices.Clone(s.Required)
	}
	if s.Items != nil {
		result["items"] = s.Items.toMap(providerFacing)
	}
	if len(s.Enum) > 0 {
		result["enum"] = slices.Clone(s.Enum)
	}
	if s.Default != nil {
		result["default"] = s.Default
	}
	if s.Format != "" {
		result["format"] = s.Format
	}
	if s.Pattern != "" {
		result["pattern"] = s.Pattern
	}
	if s.Minimum != nil {
		result["minimum"] = *s.Minimum
	}
	if s.Maximum != nil {
		result["maximum"] = *s.Maximum
	}
	if s.MinLength != nil {
		result["minLength"] = *s.MinLength
	}
	if s.MaxLength != nil {
		result["maxLength"] = *s.MaxLength
	}
	if len(s.AnyOf) > 0 {
		result["anyOf"] = schemaAlternativesToMaps(s.AnyOf, providerFacing)
	}
	if len(s.OneOf) > 0 {
		result["oneOf"] = schemaAlternativesToMaps(s.OneOf, providerFacing)
	}
	if len(s.AllOf) > 0 {
		result["allOf"] = schemaAlternativesToMaps(s.AllOf, providerFacing)
	}
	if s.Not != nil {
		result["not"] = s.Not.toMap(providerFacing)
	}
	return result
}

func schemaAlternativesToMaps(schemas []*JSONSchema, providerFacing bool) []map[string]interface{} {
	alternatives := make([]map[string]interface{}, len(schemas))
	for index, schema := range schemas {
		alternatives[index] = schema.toMap(providerFacing)
	}
	return alternatives
}

// ToToolMap serializes tool parameters, defaulting an untyped root to an object.
func (s *JSONSchema) ToToolMap() map[string]interface{} {
	if s == nil {
		return nil
	}
	root := *s
	if root.Type == "" {
		root.Type = "object"
	}
	return root.ToMap()
}

// MarshalJSON preserves declared types and emits empty object properties for Bedrock.
func (s *JSONSchema) MarshalJSON() ([]byte, error) {
	return json.Marshal(s.toMap(false))
}

// ToJSON converts the schema to JSON bytes.
func (s *JSONSchema) ToJSON() ([]byte, error) {
	return json.Marshal(s)
}

// FromJSON creates a JSONSchema from JSON bytes.
func FromJSON(data []byte) (*JSONSchema, error) {
	var schema JSONSchema
	err := json.Unmarshal(data, &schema)
	if err != nil {
		return nil, err
	}
	return &schema, nil
}

// NewObjectSchema creates a new object schema with the given properties.
func NewObjectSchema(description string, properties map[string]*JSONSchema, required []string) *JSONSchema {
	return &JSONSchema{
		Type:        "object",
		Description: description,
		Properties:  properties,
		Required:    required,
	}
}

// NewStringSchema creates a new string schema.
func NewStringSchema(description string) *JSONSchema {
	return &JSONSchema{
		Type:        "string",
		Description: description,
	}
}

// NewNumberSchema creates a new number schema.
func NewNumberSchema(description string) *JSONSchema {
	return &JSONSchema{
		Type:        "number",
		Description: description,
	}
}

// NewBooleanSchema creates a new boolean schema.
func NewBooleanSchema(description string) *JSONSchema {
	return &JSONSchema{
		Type:        "boolean",
		Description: description,
	}
}

// NewArraySchema creates a new array schema.
func NewArraySchema(description string, items *JSONSchema) *JSONSchema {
	return &JSONSchema{
		Type:        "array",
		Description: description,
		Items:       items,
	}
}

// WithEnum adds enum values to the schema.
func (s *JSONSchema) WithEnum(values ...interface{}) *JSONSchema {
	s.Enum = values
	return s
}

// WithDefault adds a default value to the schema.
func (s *JSONSchema) WithDefault(value interface{}) *JSONSchema {
	s.Default = value
	return s
}

// WithFormat adds a format constraint to the schema.
func (s *JSONSchema) WithFormat(format string) *JSONSchema {
	s.Format = format
	return s
}

// WithPattern adds a pattern constraint to the schema.
func (s *JSONSchema) WithPattern(pattern string) *JSONSchema {
	s.Pattern = pattern
	return s
}

// WithRange adds min/max constraints to the schema.
func (s *JSONSchema) WithRange(min, max *float64) *JSONSchema {
	s.Minimum = min
	s.Maximum = max
	return s
}

// WithLength adds length constraints to the schema.
func (s *JSONSchema) WithLength(minLen, maxLen *int) *JSONSchema {
	s.MinLength = minLen
	s.MaxLength = maxLen
	return s
}
