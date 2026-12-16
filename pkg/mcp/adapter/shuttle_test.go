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
package adapter

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/teradata-labs/loom/pkg/llm"
	"github.com/teradata-labs/loom/pkg/mcp/client"
	"github.com/teradata-labs/loom/pkg/mcp/protocol"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"go.uber.org/zap/zaptest"
)

func TestMCPToolAdapter_Name(t *testing.T) {
	tool := protocol.Tool{
		Name:        "read_file",
		Description: "Read a file",
	}

	adapter := NewMCPToolAdapter(nil, tool, "filesystem")
	assert.Equal(t, "filesystem:read_file", adapter.Name())
}

func TestMCPToolAdapter_Name_DifferentServers(t *testing.T) {
	tests := []struct {
		serverName string
		toolName   string
		expected   string
	}{
		{"filesystem", "read_file", "filesystem:read_file"},
		{"github", "create_issue", "github:create_issue"},
		{"postgres", "query", "postgres:query"},
		{"custom-server", "custom-tool", "custom-server:custom-tool"},
	}

	for _, tt := range tests {
		t.Run(tt.expected, func(t *testing.T) {
			tool := protocol.Tool{Name: tt.toolName}
			adapter := NewMCPToolAdapter(nil, tool, tt.serverName)
			assert.Equal(t, tt.expected, adapter.Name())
		})
	}
}

func TestMCPToolAdapter_Description(t *testing.T) {
	tool := protocol.Tool{
		Name:        "read_file",
		Description: "Read a file from disk",
	}

	adapter := NewMCPToolAdapter(nil, tool, "filesystem")
	assert.Equal(t, "Read a file from disk", adapter.Description())
}

func TestMCPToolAdapter_Backend(t *testing.T) {
	tests := []struct {
		serverName string
		expected   string
	}{
		{"filesystem", "mcp:filesystem"},
		{"github", "mcp:github"},
		{"postgres", "mcp:postgres"},
	}

	for _, tt := range tests {
		t.Run(tt.serverName, func(t *testing.T) {
			tool := protocol.Tool{Name: "test"}
			adapter := NewMCPToolAdapter(nil, tool, tt.serverName)
			assert.Equal(t, tt.expected, adapter.Backend())
		})
	}
}

func TestMCPToolAdapter_InputSchema_Nil(t *testing.T) {
	tool := protocol.Tool{
		Name:        "test_tool",
		InputSchema: nil,
	}

	adapter := NewMCPToolAdapter(nil, tool, "test")
	schema := adapter.InputSchema()

	require.NotNil(t, schema)
	assert.Equal(t, "object", schema.Type)
}

func TestMCPToolAdapter_InputSchema_Empty(t *testing.T) {
	tool := protocol.Tool{
		Name:        "test_tool",
		InputSchema: map[string]interface{}{},
	}

	adapter := NewMCPToolAdapter(nil, tool, "test")
	schema := adapter.InputSchema()

	require.NotNil(t, schema)
	assert.Equal(t, "object", schema.Type)
}

func TestMCPToolAdapter_InputSchema_Valid(t *testing.T) {
	tool := protocol.Tool{
		Name: "test_tool",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"path": map[string]interface{}{
					"type": "string",
				},
				"count": map[string]interface{}{
					"type": "integer",
				},
			},
			"required": []interface{}{"path"},
		},
	}

	adapter := NewMCPToolAdapter(nil, tool, "test")
	schema := adapter.InputSchema()

	require.NotNil(t, schema)
	assert.Equal(t, "object", schema.Type)

	// Verify schema was converted correctly
	schemaJSON, err := json.Marshal(schema)
	require.NoError(t, err)

	var reconstructed map[string]interface{}
	err = json.Unmarshal(schemaJSON, &reconstructed)
	require.NoError(t, err)

	assert.Equal(t, "object", reconstructed["type"])
	assert.NotNil(t, reconstructed["properties"])
}

func TestMCPToolAdapter_InputSchema_Complex(t *testing.T) {
	complexSchema := map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"config": map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"enabled": map[string]interface{}{
						"type": "boolean",
					},
					"retries": map[string]interface{}{
						"type":    "integer",
						"minimum": float64(1),
						"maximum": float64(10),
					},
				},
				"required": []interface{}{"enabled"},
			},
			"tags": map[string]interface{}{
				"type": "array",
				"items": map[string]interface{}{
					"type": "string",
				},
			},
		},
		"required": []interface{}{"config"},
	}

	tool := protocol.Tool{
		Name:        "complex_tool",
		InputSchema: complexSchema,
	}

	adapter := NewMCPToolAdapter(nil, tool, "test")
	schema := adapter.InputSchema()

	require.NotNil(t, schema)
	assert.Equal(t, "object", schema.Type)
}

func TestConvertMCPContent_Empty(t *testing.T) {
	content := []protocol.Content{}
	result := convertMCPContent(content)
	assert.Nil(t, result)
}

func TestConvertMCPContent_SingleText(t *testing.T) {
	content := []protocol.Content{
		{
			Type: "text",
			Text: "Hello, world!",
		},
	}

	result := convertMCPContent(content)
	assert.Equal(t, "Hello, world!", result)
}

func TestConvertMCPContent_MultipleText(t *testing.T) {
	content := []protocol.Content{
		{
			Type: "text",
			Text: "Part 1",
		},
		{
			Type: "text",
			Text: "Part 2",
		},
	}

	result := convertMCPContent(content)
	resultSlice, ok := result.([]map[string]interface{})
	require.True(t, ok)
	require.Len(t, resultSlice, 2)

	assert.Equal(t, "text", resultSlice[0]["type"])
	assert.Equal(t, "Part 1", resultSlice[0]["text"])
	assert.Equal(t, "text", resultSlice[1]["type"])
	assert.Equal(t, "Part 2", resultSlice[1]["text"])
}

func TestConvertMCPContent_Image(t *testing.T) {
	content := []protocol.Content{
		{
			Type:     "image",
			Data:     "base64encodeddata",
			MimeType: "image/png",
		},
	}

	result := convertMCPContent(content)
	resultSlice, ok := result.([]map[string]interface{})
	require.True(t, ok)
	require.Len(t, resultSlice, 1)

	assert.Equal(t, "image", resultSlice[0]["type"])
	assert.Equal(t, "base64encodeddata", resultSlice[0]["data"])
	assert.Equal(t, "image/png", resultSlice[0]["mimeType"])
}

func TestConvertMCPContent_Resource(t *testing.T) {
	content := []protocol.Content{
		{
			Type: "resource",
			Resource: &protocol.ResourceRef{
				URI:      "file:///tmp/test.txt",
				MimeType: "text/plain",
			},
		},
	}

	result := convertMCPContent(content)
	resultSlice, ok := result.([]map[string]interface{})
	require.True(t, ok)
	require.Len(t, resultSlice, 1)

	assert.Equal(t, "resource", resultSlice[0]["type"])
	assert.Equal(t, "file:///tmp/test.txt", resultSlice[0]["uri"])
	assert.Equal(t, "text/plain", resultSlice[0]["mimeType"])
}

func TestConvertMCPContent_ResourceWithoutMimeType(t *testing.T) {
	content := []protocol.Content{
		{
			Type: "resource",
			Resource: &protocol.ResourceRef{
				URI: "file:///tmp/test.txt",
			},
		},
	}

	result := convertMCPContent(content)
	resultSlice, ok := result.([]map[string]interface{})
	require.True(t, ok)
	require.Len(t, resultSlice, 1)

	assert.Equal(t, "resource", resultSlice[0]["type"])
	assert.Equal(t, "file:///tmp/test.txt", resultSlice[0]["uri"])
}

func TestConvertMCPContent_Mixed(t *testing.T) {
	content := []protocol.Content{
		{
			Type: "text",
			Text: "Here's an image:",
		},
		{
			Type:     "image",
			Data:     "base64data",
			MimeType: "image/png",
		},
		{
			Type: "text",
			Text: "And a resource:",
		},
		{
			Type: "resource",
			Resource: &protocol.ResourceRef{
				URI:      "file:///tmp/test.txt",
				MimeType: "text/plain",
			},
		},
	}

	result := convertMCPContent(content)
	resultSlice, ok := result.([]map[string]interface{})
	require.True(t, ok)
	require.Len(t, resultSlice, 4)

	// Text
	assert.Equal(t, "text", resultSlice[0]["type"])
	assert.Equal(t, "Here's an image:", resultSlice[0]["text"])

	// Image
	assert.Equal(t, "image", resultSlice[1]["type"])
	assert.Equal(t, "base64data", resultSlice[1]["data"])
	assert.Equal(t, "image/png", resultSlice[1]["mimeType"])

	// Text
	assert.Equal(t, "text", resultSlice[2]["type"])
	assert.Equal(t, "And a resource:", resultSlice[2]["text"])

	// Resource
	assert.Equal(t, "resource", resultSlice[3]["type"])
	assert.Equal(t, "file:///tmp/test.txt", resultSlice[3]["uri"])
	assert.Equal(t, "text/plain", resultSlice[3]["mimeType"])
}

// TestConvertMCPContent_ResourceLink: resource_link content on a successful
// result keeps its uri/name (issue #343 uses links on errors, but servers
// also return them on success — dropping them left an empty content item).
func TestConvertMCPContent_ResourceLink(t *testing.T) {
	content := []protocol.Content{
		{
			Type: "text",
			Text: "See the linked resource:",
		},
		{
			Type:     "resource_link",
			URI:      "test://slots",
			Name:     "availability",
			MimeType: "application/json",
		},
	}

	result := convertMCPContent(content)
	resultSlice, ok := result.([]map[string]interface{})
	require.True(t, ok)
	require.Len(t, resultSlice, 2)

	assert.Equal(t, "resource_link", resultSlice[1]["type"])
	assert.Equal(t, "test://slots", resultSlice[1]["uri"])
	assert.Equal(t, "availability", resultSlice[1]["name"])
	assert.Equal(t, "application/json", resultSlice[1]["mimeType"])
}

// TestConvertMCPContent_ResourceLinkMinimal: optional fields stay absent
// instead of appearing as empty strings.
func TestConvertMCPContent_ResourceLinkMinimal(t *testing.T) {
	content := []protocol.Content{
		{Type: "text", Text: "link:"},
		{Type: "resource_link", URI: "test://slots"},
	}

	result := convertMCPContent(content)
	resultSlice, ok := result.([]map[string]interface{})
	require.True(t, ok)
	require.Len(t, resultSlice, 2)

	assert.Equal(t, "test://slots", resultSlice[1]["uri"])
	assert.NotContains(t, resultSlice[1], "name")
	assert.NotContains(t, resultSlice[1], "mimeType")
}

func TestConvertMCPContent_UnknownType(t *testing.T) {
	content := []protocol.Content{
		{
			Type: "unknown",
		},
	}

	result := convertMCPContent(content)
	resultSlice, ok := result.([]map[string]interface{})
	require.True(t, ok)
	require.Len(t, resultSlice, 1)

	assert.Equal(t, "unknown", resultSlice[0]["type"])
	// Should not have other fields
	assert.NotContains(t, resultSlice[0], "text")
	assert.NotContains(t, resultSlice[0], "data")
	assert.NotContains(t, resultSlice[0], "uri")
}

func TestNewMCPToolAdapter(t *testing.T) {
	tool := protocol.Tool{
		Name:        "test_tool",
		Description: "Test description",
		InputSchema: map[string]interface{}{
			"type": "object",
		},
	}

	adapter := NewMCPToolAdapter(nil, tool, "test-server")

	require.NotNil(t, adapter)
	assert.Equal(t, "test-server", adapter.serverName)
	assert.Equal(t, "test_tool", adapter.tool.Name)
	assert.Equal(t, "Test description", adapter.tool.Description)
	assert.Nil(t, adapter.client)
}

func TestMCPToolAdapter_AllMethods(t *testing.T) {
	// Test that all shuttle.Tool interface methods are implemented
	tool := protocol.Tool{
		Name:        "complete_tool",
		Description: "A complete tool",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"param": map[string]interface{}{
					"type": "string",
				},
			},
		},
	}

	adapter := NewMCPToolAdapter(nil, tool, "test-server")

	// Name
	name := adapter.Name()
	assert.Equal(t, "test-server:complete_tool", name)

	// Description
	desc := adapter.Description()
	assert.Equal(t, "A complete tool", desc)

	// Backend
	backend := adapter.Backend()
	assert.Equal(t, "mcp:test-server", backend)

	// InputSchema
	schema := adapter.InputSchema()
	require.NotNil(t, schema)
	assert.Equal(t, "object", schema.Type)

	// Execute would require a real client, tested in integration tests
}

func TestConvertMCPContent_NilResource(t *testing.T) {
	content := []protocol.Content{
		{
			Type:     "resource",
			Resource: nil, // Nil resource
		},
	}

	result := convertMCPContent(content)
	resultSlice, ok := result.([]map[string]interface{})
	require.True(t, ok)
	require.Len(t, resultSlice, 1)

	assert.Equal(t, "resource", resultSlice[0]["type"])
	// Should not have uri or mimeType fields
	assert.NotContains(t, resultSlice[0], "uri")
	assert.NotContains(t, resultSlice[0], "mimeType")
}

func TestMCPToolAdapter_InputSchema_InvalidJSON(t *testing.T) {
	// Create a schema that can't be properly marshaled/unmarshaled
	// This tests the error handling in InputSchema()
	tool := protocol.Tool{
		Name: "test_tool",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"valid": map[string]interface{}{
					"type": "string",
				},
			},
		},
	}

	adapter := NewMCPToolAdapter(nil, tool, "test")
	schema := adapter.InputSchema()

	// Should return a valid schema even if conversion has issues
	require.NotNil(t, schema)
	assert.Equal(t, "object", schema.Type)
}

// =============================================================================
// Tests for schema caching (#4)
// =============================================================================

func TestIsSchemaLookupTool(t *testing.T) {
	tests := []struct {
		toolName string
		expected bool
	}{
		{"teradata_get_table_schema", true},
		{"get_schema", true},
		{"describe_table", true},
		{"get_columns", true},
		{"list_columns", true},
		{"execute_sql", false},
		{"read_file", false},
		{"query", false},
	}

	for _, tt := range tests {
		t.Run(tt.toolName, func(t *testing.T) {
			tool := protocol.Tool{Name: tt.toolName}
			adapter := NewMCPToolAdapter(nil, tool, "test")
			assert.Equal(t, tt.expected, adapter.isSchemaLookupTool())
		})
	}
}

func TestBuildSchemaCacheKey(t *testing.T) {
	tool := protocol.Tool{Name: "get_table_schema"}
	adapter := NewMCPToolAdapter(nil, tool, "teradata")

	params1 := map[string]interface{}{"table": "demo.users"}
	params2 := map[string]interface{}{"table": "demo.orders"}
	params3 := map[string]interface{}{"table": "demo.users"}

	key1 := adapter.buildSchemaCacheKey(params1)
	key2 := adapter.buildSchemaCacheKey(params2)
	key3 := adapter.buildSchemaCacheKey(params3)

	// Same params should produce same key
	assert.Equal(t, key1, key3)
	// Different params should produce different key
	assert.NotEqual(t, key1, key2)
	// Key should contain server and tool name
	assert.Contains(t, key1, "teradata")
	assert.Contains(t, key1, "get_table_schema")
}

func TestSchemaCache_SetAndGet(t *testing.T) {
	// Clear cache before test
	ClearSchemaCache()

	globalSchemaCache.set("test-key", "test-result")

	result, ok := globalSchemaCache.get("test-key")
	assert.True(t, ok)
	assert.Equal(t, "test-result", result)

	// Non-existent key
	_, ok = globalSchemaCache.get("nonexistent")
	assert.False(t, ok)
}

func TestSchemaCache_Stats(t *testing.T) {
	ClearSchemaCache()

	// Empty cache
	entries, _ := GetSchemaCacheStats()
	assert.Equal(t, 0, entries)

	// Add entries
	globalSchemaCache.set("key1", "value1")
	globalSchemaCache.set("key2", "value2")

	entries, age := GetSchemaCacheStats()
	assert.Equal(t, 2, entries)
	assert.Less(t, age.Seconds(), float64(1)) // Should be very recent
}

func TestClearSchemaCache(t *testing.T) {
	globalSchemaCache.set("key1", "value1")
	globalSchemaCache.set("key2", "value2")

	entries, _ := GetSchemaCacheStats()
	assert.Equal(t, 2, entries)

	ClearSchemaCache()

	entries, _ = GetSchemaCacheStats()
	assert.Equal(t, 0, entries)
}

// =============================================================================
// Tests for MCP Apps UI metadata tracking (Phase 6)
// =============================================================================

func TestMCPToolAdapter_HasUI_NoMeta(t *testing.T) {
	tool := protocol.Tool{Name: "test_tool"}
	adapter := NewMCPToolAdapter(nil, tool, "test")

	assert.False(t, adapter.HasUI())
	assert.Empty(t, adapter.UIResourceURI())
}

func TestMCPToolAdapter_HasUI_WithUIMetadata(t *testing.T) {
	tool := protocol.Tool{
		Name: "loom_weave",
		Meta: map[string]interface{}{
			"ui": map[string]interface{}{
				"resourceUri": "ui://loom/conversation-viewer",
				"visibility":  []interface{}{"model", "app"},
			},
		},
	}
	adapter := NewMCPToolAdapter(nil, tool, "loom")

	assert.True(t, adapter.HasUI())
	assert.Equal(t, "ui://loom/conversation-viewer", adapter.UIResourceURI())
}

func TestMCPToolAdapter_HasUI_EmptyUIMetadata(t *testing.T) {
	tool := protocol.Tool{
		Name: "test_tool",
		Meta: map[string]interface{}{
			"ui": map[string]interface{}{},
		},
	}
	adapter := NewMCPToolAdapter(nil, tool, "test")

	// UI key exists but no resourceUri
	assert.False(t, adapter.HasUI())
	assert.Empty(t, adapter.UIResourceURI())
}

func TestMCPToolAdapter_HasUI_NonUIMetadata(t *testing.T) {
	tool := protocol.Tool{
		Name: "test_tool",
		Meta: map[string]interface{}{
			"other": "data",
		},
	}
	adapter := NewMCPToolAdapter(nil, tool, "test")

	assert.False(t, adapter.HasUI())
}

func TestAdaptMCPTools_PreservesUIMetadata(t *testing.T) {
	// Verify that AdaptMCPTools preserves UI metadata through the adapter
	tool := protocol.Tool{
		Name:        "loom_weave",
		Description: "Execute a weave",
		Meta: map[string]interface{}{
			"ui": map[string]interface{}{
				"resourceUri": "ui://loom/conversation-viewer",
			},
		},
	}
	adapter := NewMCPToolAdapter(nil, tool, "loom")

	assert.True(t, adapter.HasUI())
	assert.Equal(t, "ui://loom/conversation-viewer", adapter.UIResourceURI())
	assert.Equal(t, "loom:loom_weave", adapter.Name())
}

// =============================================================================
// Tests for toSnakeCase, buildParamNameMap, restoreParameterNames,
// detectAndExtractSQLResult, and Execute integration scenarios
// =============================================================================

func TestToSnakeCase(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{"camelCase basic", "databaseName", "database_name"},
		{"PascalCase", "TableName", "table_name"},
		{"all lowercase", "alreadylowercase", "alreadylowercase"},
		{"all uppercase short", "ABC", "a_b_c"},
		{"empty string", "", ""},
		{"camelCase two words", "noChange", "no_change"},
		{"consecutive uppercase", "HTTPServer", "h_t_t_p_server"},
		{"single char lowercase", "x", "x"},
		{"single char uppercase", "X", "x"},
		{"trailing uppercase", "getID", "get_i_d"},
		{"leading lowercase then upper", "getName", "get_name"},
		{"mixed case multiple", "getHTTPSUrl", "get_h_t_t_p_s_url"},
		{"numbers not affected", "column1Name", "column1_name"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := toSnakeCase(tt.input)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestBuildParamNameMap(t *testing.T) {
	tests := []struct {
		name     string
		schema   map[string]interface{}
		expected map[string]string
	}{
		{
			name:     "nil schema",
			schema:   nil,
			expected: nil,
		},
		{
			name:     "no properties key",
			schema:   map[string]interface{}{"type": "object"},
			expected: nil,
		},
		{
			name: "snake_case schema is identity (nil map)",
			schema: map[string]interface{}{
				"properties": map[string]interface{}{
					"table_name": map[string]interface{}{"type": "string"},
					"database":   map[string]interface{}{"type": "string"},
				},
			},
			expected: nil,
		},
		{
			name: "camelCase schema maps back to original names",
			schema: map[string]interface{}{
				"properties": map[string]interface{}{
					"databaseName": map[string]interface{}{"type": "string"},
					"maxRows":      map[string]interface{}{"type": "integer"},
					"sql":          map[string]interface{}{"type": "string"},
				},
			},
			expected: map[string]string{
				"database_name": "databaseName",
				"max_rows":      "maxRows",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := buildParamNameMap(tt.schema)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestRestoreParameterNames(t *testing.T) {
	camelTool := protocol.Tool{Name: "t", InputSchema: map[string]interface{}{
		"properties": map[string]interface{}{
			"databaseName": map[string]interface{}{"type": "string"},
			"sql":          map[string]interface{}{"type": "string"},
		},
	}}
	snakeTool := protocol.Tool{Name: "t", InputSchema: map[string]interface{}{
		"properties": map[string]interface{}{
			"table_name":     map[string]interface{}{"type": "string"},
			"session_handle": map[string]interface{}{"type": "string"},
		},
	}}

	t.Run("camelCase server gets original names restored", func(t *testing.T) {
		a := NewMCPToolAdapter(nil, camelTool, "s")
		out := a.restoreParameterNames(map[string]interface{}{
			"database_name": "demo",
			"sql":           "SELECT 1",
		})
		assert.Equal(t, map[string]interface{}{"databaseName": "demo", "sql": "SELECT 1"}, out)
	})

	t.Run("colliding property names are never guessed", func(t *testing.T) {
		// tableName and table_name both present as table_name; renaming would
		// be a nondeterministic guess between two real schema properties, so
		// the ambiguous name must pass through unchanged — deterministically.
		collidingTool := protocol.Tool{Name: "t", InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"tableName":  map[string]interface{}{"type": "string"},
				"table_name": map[string]interface{}{"type": "string"},
				"rowCount":   map[string]interface{}{"type": "integer"},
			},
		}}
		a := NewMCPToolAdapter(nil, collidingTool, "s")
		out := a.restoreParameterNames(map[string]interface{}{
			"table_name": "t1",
			"row_count":  3,
		})
		assert.Equal(t, "t1", out["table_name"], "ambiguous name must not be renamed")
		assert.NotContains(t, out, "tableName")
		assert.Equal(t, 3, out["rowCount"], "unambiguous sibling still restores")
	})

	t.Run("snake_case server params pass through untouched (issue #339)", func(t *testing.T) {
		a := NewMCPToolAdapter(nil, snakeTool, "s")
		params := map[string]interface{}{
			"table_name":     "titanic",
			"session_handle": "tdsh_abc",
		}
		out := a.restoreParameterNames(params)
		assert.Equal(t, params, out)
	})

	t.Run("unknown keys pass through unchanged", func(t *testing.T) {
		a := NewMCPToolAdapter(nil, camelTool, "s")
		out := a.restoreParameterNames(map[string]interface{}{"not_in_schema": 1})
		assert.Equal(t, map[string]interface{}{"not_in_schema": 1}, out)
	})

	t.Run("nil params stay nil", func(t *testing.T) {
		a := NewMCPToolAdapter(nil, camelTool, "s")
		assert.Nil(t, a.restoreParameterNames(nil))
	})
}

// =============================================================================
// Schema cache integration tests
// =============================================================================

func TestSchemaCache_HitMiss_Integration(t *testing.T) {
	ClearSchemaCache()

	// Create a schema-lookup tool adapter
	tool := protocol.Tool{Name: "get_table_schema"}
	adapter := NewMCPToolAdapter(nil, tool, "teradata")

	params := map[string]interface{}{
		"databaseName": "demo",
		"tableName":    "users",
	}

	// Build cache key (same as Execute would)
	cacheKey := adapter.buildSchemaCacheKey(params)

	// Cache miss initially
	_, ok := globalSchemaCache.get(cacheKey)
	assert.False(t, ok, "cache should miss on first access")

	// Simulate what Execute does after a successful call: cache the result
	globalSchemaCache.set(cacheKey, "CREATE TABLE users (id INT, name VARCHAR(100))")

	// Cache hit
	cached, ok := globalSchemaCache.get(cacheKey)
	assert.True(t, ok, "cache should hit after set")
	assert.Equal(t, "CREATE TABLE users (id INT, name VARCHAR(100))", cached)

	// Different params should miss
	differentParams := map[string]interface{}{
		"databaseName": "demo",
		"tableName":    "orders",
	}
	differentKey := adapter.buildSchemaCacheKey(differentParams)
	_, ok = globalSchemaCache.get(differentKey)
	assert.False(t, ok, "different params should cache miss")
}

func TestSchemaCache_NonSchemaToolSkipsCache(t *testing.T) {
	ClearSchemaCache()

	// Non-schema tools should not be identified as schema lookups
	tool := protocol.Tool{Name: "execute_sql"}
	adapter := NewMCPToolAdapter(nil, tool, "teradata")

	assert.False(t, adapter.isSchemaLookupTool(), "execute_sql should not be a schema lookup tool")
}

func TestSchemaCache_AllSchemaPatterns(t *testing.T) {
	schemaTools := []string{
		"get_table_schema",
		"get_schema",
		"describe_table",
		"table_schema",
		"get_columns",
		"list_columns",
		"column_info",
		"td_get_table_schema_v2",
		"my_describe_table_details",
	}

	for _, toolName := range schemaTools {
		t.Run(toolName, func(t *testing.T) {
			tool := protocol.Tool{Name: toolName}
			adapter := NewMCPToolAdapter(nil, tool, "test")
			assert.True(t, adapter.isSchemaLookupTool(), "%s should be detected as schema lookup tool", toolName)
		})
	}
}

func TestSchemaCache_ConcurrentAccess(t *testing.T) {
	ClearSchemaCache()

	// Verify thread safety by running concurrent reads and writes
	done := make(chan struct{})
	const goroutines = 20
	const iterations = 100

	for i := 0; i < goroutines; i++ {
		go func(id int) {
			defer func() { done <- struct{}{} }()
			for j := 0; j < iterations; j++ {
				key := fmt.Sprintf("key-%d-%d", id, j%5) // some key overlap
				if j%2 == 0 {
					globalSchemaCache.set(key, fmt.Sprintf("value-%d-%d", id, j))
				} else {
					globalSchemaCache.get(key)
				}
			}
		}(i)
	}

	for i := 0; i < goroutines; i++ {
		<-done
	}

	// If we get here without data races (with -race flag), the test passes
	entries, _ := GetSchemaCacheStats()
	assert.Greater(t, entries, 0, "cache should have entries after concurrent writes")
}

// =============================================================================
// InputSchema snake_case conversion round-trip tests
// =============================================================================

func TestInputSchema_CamelCaseToSnakeCase_Conversion(t *testing.T) {
	// Verify that InputSchema converts camelCase property names to snake_case
	tool := protocol.Tool{
		Name: "test_tool",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"databaseName": map[string]interface{}{
					"type":        "string",
					"description": "Name of the database",
				},
				"tableName": map[string]interface{}{
					"type":        "string",
					"description": "Name of the table",
				},
				"maxRows": map[string]interface{}{
					"type":        "integer",
					"description": "Maximum number of rows",
				},
			},
			"required": []interface{}{"databaseName", "tableName"},
		},
	}

	adapter := NewMCPToolAdapter(nil, tool, "test")
	schema := adapter.InputSchema()

	require.NotNil(t, schema)
	require.NotNil(t, schema.Properties)

	// Properties should be snake_case
	assert.Contains(t, schema.Properties, "database_name")
	assert.Contains(t, schema.Properties, "table_name")
	assert.Contains(t, schema.Properties, "max_rows")

	// Original camelCase keys should not be present
	assert.NotContains(t, schema.Properties, "databaseName")
	assert.NotContains(t, schema.Properties, "tableName")
	assert.NotContains(t, schema.Properties, "maxRows")

	// Required fields should also be snake_case
	assert.Contains(t, schema.Required, "database_name")
	assert.Contains(t, schema.Required, "table_name")
}

func TestInputSchema_CompositeParameterNames(t *testing.T) {
	const input = `{"type":"object","properties":{"userId":{"type":"string"}},"allOf":[
		{"properties":{"userId":{"minLength":3}},"required":["userId"]},
		{"properties":{"teamId":{"type":"integer"}},"required":["teamId"]}
	]}`
	var original map[string]interface{}
	require.NoError(t, json.Unmarshal([]byte(input), &original))
	adapter := NewMCPToolAdapter(nil, protocol.Tool{Name: "composite", InputSchema: original}, "test")
	schema := adapter.InputSchema()
	assert.Contains(t, schema.AllOf[0].Properties, "user_id")
	assert.NotContains(t, schema.AllOf[0].Properties, "userId")
	assert.Equal(t, []string{"user_id"}, schema.AllOf[0].Required)
	assert.Contains(t, schema.AllOf[1].Properties, "team_id")
	adapted, err := llm.NormalizeObjectToolSchema(schema)
	require.NoError(t, err)
	properties := adapted["properties"].(map[string]interface{})
	assert.Len(t, properties, 2)
	assert.Contains(t, properties, "user_id")
	assert.Contains(t, properties, "team_id")
	assert.NotContains(t, properties, "userId")
	assert.ElementsMatch(t, []string{"user_id", "team_id"}, adapted["required"])
	assert.Equal(t, map[string]interface{}{"userId": "alice", "teamId": 3}, adapter.restoreParameterNames(map[string]interface{}{"user_id": "alice", "team_id": 3}))
	for attempt := 0; attempt < 20; attempt++ {
		assert.Equal(t, map[string]interface{}{"userId": "original"}, adapter.restoreParameterNames(map[string]interface{}{"userId": "original", "user_id": "alias"}))
	}
	assert.Contains(t, original["properties"], "userId")
	assert.NotContains(t, original["properties"], "user_id")
	for _, keyword := range []string{"anyOf", "oneOf", "not"} {
		branch := map[string]interface{}{"required": []interface{}{"branchOnly"}}
		root := map[string]interface{}{keyword: []interface{}{branch}}
		if keyword == "not" {
			root[keyword] = branch
		}
		adapter := NewMCPToolAdapter(nil, protocol.Tool{Name: "branch", InputSchema: root}, "test")
		schema := adapter.InputSchema()
		var branches []*shuttle.JSONSchema
		switch keyword {
		case "anyOf":
			branches = schema.AnyOf
		case "oneOf":
			branches = schema.OneOf
		default:
			branches = []*shuttle.JSONSchema{schema.Not}
		}
		require.Len(t, branches, 1)
		assert.Equal(t, []string{"branch_only"}, branches[0].Required)
		assert.Equal(t, map[string]interface{}{"branchOnly": true}, adapter.restoreParameterNames(map[string]interface{}{"branch_only": true}))
	}
}

func TestParamNameRoundTrip(t *testing.T) {
	// Round-trip for a camelCase server: schema names -> snake_case
	// (InputSchema) -> LLM params -> original names (restoreParameterNames).
	tool := protocol.Tool{Name: "t", InputSchema: map[string]interface{}{
		"properties": map[string]interface{}{
			"databaseName": map[string]interface{}{"type": "string"},
			"tableName":    map[string]interface{}{"type": "string"},
			"maxRows":      map[string]interface{}{"type": "integer"},
		},
	}}
	a := NewMCPToolAdapter(nil, tool, "s")

	// The LLM sees snake_case and sends snake_case.
	params := map[string]interface{}{
		"database_name": "mydb",
		"table_name":    "users",
		"max_rows":      100,
	}

	restored := a.restoreParameterNames(params)
	assert.Equal(t, "mydb", restored["databaseName"])
	assert.Equal(t, "users", restored["tableName"])
	assert.Equal(t, 100, restored["maxRows"])
}

// =============================================================================
// Execute method tests (behaviors testable without a real MCP client)
// =============================================================================

func TestExecute_NilClient_Panics(t *testing.T) {
	// When client is nil, calling Execute will attempt to call a.client.CallTool
	// which will dereference a nil pointer. This tests that the adapter with nil
	// client cannot execute (a known limitation -- the adapter requires a real client).
	tool := protocol.Tool{Name: "test_tool"}
	adapter := NewMCPToolAdapter(nil, tool, "test")

	assert.Panics(t, func() {
		_, _ = adapter.Execute(context.Background(), map[string]interface{}{"key": "value"})
	}, "Execute with nil client should panic on nil pointer dereference")
}

func TestExecute_SchemaToolCacheHit_ReturnsEarly(t *testing.T) {
	ClearSchemaCache()

	// Set up a schema tool
	tool := protocol.Tool{Name: "get_table_schema"}
	adapter := NewMCPToolAdapter(nil, tool, "teradata")

	params := map[string]interface{}{
		"database_name": "demo",
		"table_name":    "users",
	}

	// Pre-populate the cache with what Execute would store: the key is
	// built from the restored (server-name) parameters.
	cacheKey := adapter.buildSchemaCacheKey(adapter.restoreParameterNames(params))
	globalSchemaCache.set(cacheKey, "CREATE TABLE users (id INT)")

	// Execute should return cached result without calling the client
	// (client is nil, so if it tried to call it would panic)
	result, err := adapter.Execute(context.Background(), params)

	require.NoError(t, err)
	require.NotNil(t, result)
	assert.True(t, result.Success)
	assert.Contains(t, result.Data, "(cached)")
	assert.Contains(t, result.Data, "CREATE TABLE users (id INT)")
	assert.Equal(t, int64(0), result.ExecutionTimeMs)

	// Verify metadata
	assert.Equal(t, "teradata", result.Metadata["mcp_server"])
	assert.Equal(t, "get_table_schema", result.Metadata["tool_name"])
	assert.Equal(t, true, result.Metadata["cache_hit"])
	assert.Equal(t, cacheKey, result.Metadata["cache_key"])
}

func TestExecute_NonSchemaToolSkipsCache(t *testing.T) {
	ClearSchemaCache()

	// Non-schema tool -- even if cache is populated, it should not hit cache
	tool := protocol.Tool{Name: "execute_sql"}
	adapter := NewMCPToolAdapter(nil, tool, "teradata")

	// Pre-populate some cache entry
	globalSchemaCache.set("teradata:execute_sql:somehash", "cached data")

	// Execute with nil client will panic because it tries to call the client
	// This proves it did NOT return early from cache
	assert.Panics(t, func() {
		_, _ = adapter.Execute(context.Background(), map[string]interface{}{"query": "SELECT 1"})
	}, "non-schema tool should not hit cache and should proceed to call client")
}

func TestIsEmptySchemaResult(t *testing.T) {
	tests := []struct {
		name    string
		payload string
		want    bool
	}{
		{"empty columns object", `{"columns":[]}`, true},
		{"cached-style prefix is not JSON", `(cached) {"columns":[]}`, false},
		{"empty array", `[]`, true},
		{"empty with scalar siblings", `{"columns":[],"row_count":0}`, true},
		{"several arrays all empty", `{"tables":[],"views":[]}`, true},
		{"one populated array", `{"tables":[],"databases":[{"database_name":"x"}]}`, false},
		{"populated columns", `{"columns":[{"column_name":"a","column_type":"I"}]}`, false},
		{"object without arrays", `{"row_count":0}`, false},
		{"plain text", `no such table`, false},
		{"whitespace-padded empty", "  {\"columns\": [ ]}  ", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isEmptySchemaResult(tt.payload))
		})
	}
}

// TestExecute_SchemaToolEmptyResultNotCached guards the az512 failure: a
// describe_table that answered {"columns":[]} was cached and then served to
// every later caller with the same arguments. An empty schema answer must miss
// the cache so the next caller reaches the server again.
func TestExecute_SchemaToolEmptyResultNotCached(t *testing.T) {
	ClearSchemaCache()
	t.Cleanup(ClearSchemaCache)

	describeTool := protocol.Tool{
		Name:        "describe_table",
		Description: "Describe a table",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"table_name": map[string]interface{}{"type": "string"},
			},
		},
	}
	calls := 0
	payloads := []string{`{"columns":[]}`, `{"columns":[{"column_name":"SK_ID_CURR","column_type":"I"}]}`}
	handler := func(method string, params json.RawMessage) (interface{}, *protocol.Error) {
		switch method {
		case "tools/list":
			return protocol.ToolListResult{Tools: []protocol.Tool{describeTool}}, nil
		case "tools/call":
			p := payloads[calls]
			calls++
			return protocol.CallToolResult{Content: []protocol.Content{{Type: "text", Text: p}}}, nil
		default:
			return nil, protocol.NewError(protocol.MethodNotFound, "unknown method: "+method, nil)
		}
	}
	mcpClient, _ := newMockClientWithHandler(t, handler)
	adapter := NewMCPToolAdapter(mcpClient, describeTool, "teradata")
	args := map[string]interface{}{"table_name": "DEMO_CreditCard.Credit_Card"}

	first, err := adapter.Execute(context.Background(), args)
	require.NoError(t, err)
	assert.True(t, first.Success)
	assert.Equal(t, `{"columns":[]}`, first.Data, "the empty answer is still returned to this caller")
	_, cached := globalSchemaCache.get(adapter.buildSchemaCacheKey(args))
	assert.False(t, cached, "an empty schema answer must not enter the cache")

	second, err := adapter.Execute(context.Background(), args)
	require.NoError(t, err)
	assert.Equal(t, 2, calls, "the second caller must reach the server, not the cache")
	assert.Equal(t, payloads[1], second.Data)
	_, cached = globalSchemaCache.get(adapter.buildSchemaCacheKey(args))
	assert.True(t, cached, "a populated schema answer is cached as before")
}

func TestExecute_ParameterNormalization(t *testing.T) {
	// Verify that the parameter normalization happens before cache key building
	ClearSchemaCache()

	tool := protocol.Tool{Name: "get_table_schema"}
	adapter := NewMCPToolAdapter(nil, tool, "test")

	// snake_case params from LLM
	snakeParams := map[string]interface{}{
		"database_name": "mydb",
		"table_name":    "users",
	}

	// Build the cache key from the restored parameter names (what Execute
	// internally does; identity here — the tool declares no schema)
	cacheKey := adapter.buildSchemaCacheKey(adapter.restoreParameterNames(snakeParams))

	// Pre-populate cache
	globalSchemaCache.set(cacheKey, "schema result")

	// Execute with snake_case params should find the cache hit
	result, err := adapter.Execute(context.Background(), snakeParams)
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.True(t, result.Success)
	assert.Contains(t, result.Data, "(cached)")
	assert.Contains(t, result.Data, "schema result")
}

func TestSchemaCache_ConcurrentWriteRead(t *testing.T) {
	ClearSchemaCache()

	var wg sync.WaitGroup
	// Concurrent writes
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			key := fmt.Sprintf("key-%d", i%10)
			globalSchemaCache.set(key, fmt.Sprintf("value-%d", i))
		}(i)
	}
	// Concurrent reads
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			key := fmt.Sprintf("key-%d", i%10)
			globalSchemaCache.get(key)
			GetSchemaCacheStats()
		}(i)
	}
	wg.Wait()

	// Should not panic or race
	entries, _ := GetSchemaCacheStats()
	assert.LessOrEqual(t, entries, 10)
}

// =============================================================================
// Mock transport and helpers for end-to-end Execute tests
// =============================================================================

// mockTransport implements transport.Transport for testing.
// It captures sent messages and allows feeding responses back.
type mockTransport struct {
	sendCh chan []byte // captures sent messages
	recvCh chan []byte // provides messages to receive
	mu     sync.Mutex
	closed bool
}

func newMockTransport() *mockTransport {
	return &mockTransport{
		sendCh: make(chan []byte, 10),
		recvCh: make(chan []byte, 10),
	}
}

func (m *mockTransport) Send(_ context.Context, data []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return fmt.Errorf("transport closed")
	}
	m.sendCh <- data
	return nil
}

func (m *mockTransport) Receive(ctx context.Context) ([]byte, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case data, ok := <-m.recvCh:
		if !ok {
			return nil, fmt.Errorf("transport closed")
		}
		return data, nil
	}
}

func (m *mockTransport) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.closed {
		m.closed = true
		close(m.recvCh)
	}
	return nil
}

// requestHandler is called for each JSON-RPC request the mock receives.
// It returns the result to embed in the response, or an error to embed as a JSON-RPC error.
type requestHandler func(method string, params json.RawMessage) (interface{}, *protocol.Error)

// newMockClientWithHandler creates a client.Client backed by a mockTransport.
// The provided handler is called for every JSON-RPC request sent through the transport.
// The auto-respond goroutine matches request IDs so the client's sendRequest gets unblocked.
func newMockClientWithHandler(t *testing.T, handler requestHandler) (*client.Client, *mockTransport) {
	t.Helper()
	mt := newMockTransport()
	c := client.NewClient(client.Config{
		Transport:      mt,
		Logger:         zaptest.NewLogger(t),
		RequestTimeout: 5 * time.Second,
	})

	// Auto-respond goroutine: reads from sendCh, calls handler, writes response to recvCh.
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		_ = c.Close()
	})

	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case msg, ok := <-mt.sendCh:
				if !ok {
					return
				}
				// Parse the request
				var req protocol.Request
				if err := json.Unmarshal(msg, &req); err != nil {
					continue
				}
				// Skip notifications (no ID)
				if req.ID == nil {
					continue
				}

				result, rpcErr := handler(req.Method, req.Params)

				var resp protocol.Response
				resp.JSONRPC = protocol.JSONRPCVersion
				resp.ID = req.ID

				if rpcErr != nil {
					resp.Error = rpcErr
				} else {
					resultJSON, err := json.Marshal(result)
					if err != nil {
						resp.Error = protocol.NewError(protocol.InternalError, err.Error(), nil)
					} else {
						resp.Result = resultJSON
					}
				}

				respJSON, err := json.Marshal(resp)
				if err != nil {
					continue
				}

				// Feed the response back -- but check if transport is closed first
				mt.mu.Lock()
				closed := mt.closed
				mt.mu.Unlock()
				if closed {
					return
				}

				select {
				case mt.recvCh <- respJSON:
				case <-ctx.Done():
					return
				}
			}
		}
	}()

	return c, mt
}

// =============================================================================
// End-to-end Execute tests with mock transport
// =============================================================================

func TestExecute_Success_WithMockTransport(t *testing.T) {
	// Test that Execute correctly calls tools/call and returns a successful result.
	testTool := protocol.Tool{
		Name:        "read_file",
		Description: "Read a file from disk",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"path": map[string]interface{}{
					"type": "string",
				},
			},
			"required": []interface{}{"path"},
		},
	}

	handler := func(method string, params json.RawMessage) (interface{}, *protocol.Error) {
		switch method {
		case "tools/list":
			return protocol.ToolListResult{
				Tools: []protocol.Tool{testTool},
			}, nil
		case "tools/call":
			return protocol.CallToolResult{
				Content: []protocol.Content{
					{Type: "text", Text: "file contents here"},
				},
			}, nil
		default:
			return nil, protocol.NewError(protocol.MethodNotFound, "unknown method: "+method, nil)
		}
	}

	mcpClient, _ := newMockClientWithHandler(t, handler)
	adapter := NewMCPToolAdapter(mcpClient, testTool, "filesystem")

	result, err := adapter.Execute(context.Background(), map[string]interface{}{
		"path": "/tmp/test.txt",
	})

	require.NoError(t, err, "Execute should not return a Go error")
	require.NotNil(t, result)
	assert.True(t, result.Success)
	assert.Equal(t, "file contents here", result.Data)
	assert.Greater(t, result.ExecutionTimeMs, int64(-1), "ExecutionTimeMs should be >= 0")

	// Verify metadata
	require.NotNil(t, result.Metadata)
	assert.Equal(t, "filesystem", result.Metadata["mcp_server"])
	assert.Equal(t, "read_file", result.Metadata["tool_name"])
}

func TestExecute_ClientError_ReturnedInResult(t *testing.T) {
	// When the MCP server returns a JSON-RPC error, Execute should wrap it in
	// Result.Error with code "MCP_CALL_FAILED" and return nil Go error.
	testTool := protocol.Tool{
		Name:        "broken_tool",
		Description: "A tool that always fails",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"input": map[string]interface{}{
					"type": "string",
				},
			},
		},
	}

	handler := func(method string, params json.RawMessage) (interface{}, *protocol.Error) {
		switch method {
		case "tools/list":
			return protocol.ToolListResult{
				Tools: []protocol.Tool{testTool},
			}, nil
		case "tools/call":
			return nil, protocol.NewError(protocol.InternalError, "database connection failed", nil)
		default:
			return nil, protocol.NewError(protocol.MethodNotFound, "unknown method", nil)
		}
	}

	mcpClient, _ := newMockClientWithHandler(t, handler)
	adapter := NewMCPToolAdapter(mcpClient, testTool, "test-server")

	result, err := adapter.Execute(context.Background(), map[string]interface{}{
		"input": "anything",
	})

	// Execute wraps MCP errors into shuttle.Result, so Go error should be nil
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.False(t, result.Success)
	require.NotNil(t, result.Error)
	assert.Equal(t, "MCP_CALL_FAILED", result.Error.Code)
	assert.Contains(t, result.Error.Message, "database connection failed")
	assert.True(t, result.Error.Retryable)
}

func TestExecute_ToolError_IsError_ReturnedInResult(t *testing.T) {
	// When the MCP tool returns IsError=true with error content, the client.CallTool
	// converts it to a Go error, which Execute wraps in Result.Error.
	testTool := protocol.Tool{
		Name:        "failing_tool",
		Description: "Tool that returns isError",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"query": map[string]interface{}{
					"type": "string",
				},
			},
		},
	}

	handler := func(method string, params json.RawMessage) (interface{}, *protocol.Error) {
		switch method {
		case "tools/list":
			return protocol.ToolListResult{
				Tools: []protocol.Tool{testTool},
			}, nil
		case "tools/call":
			return protocol.CallToolResult{
				IsError: true,
				Content: []protocol.Content{
					{Type: "text", Text: "syntax error near SELECT"},
				},
			}, nil
		default:
			return nil, protocol.NewError(protocol.MethodNotFound, "unknown", nil)
		}
	}

	mcpClient, _ := newMockClientWithHandler(t, handler)
	adapter := NewMCPToolAdapter(mcpClient, testTool, "test-server")

	result, err := adapter.Execute(context.Background(), map[string]interface{}{
		"query": "SELECCT * FROM users",
	})

	require.NoError(t, err)
	require.NotNil(t, result)
	assert.False(t, result.Success)
	require.NotNil(t, result.Error)
	assert.Equal(t, "MCP_CALL_FAILED", result.Error.Code)
	assert.Contains(t, result.Error.Message, "syntax error near SELECT")
}

func TestExecute_ParameterNormalization_EndToEnd(t *testing.T) {
	// Verify that snake_case parameters from the LLM are converted to camelCase
	// before being sent to the MCP server via tools/call.
	testTool := protocol.Tool{
		Name:        "query_table",
		Description: "Query a table",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"databaseName": map[string]interface{}{
					"type": "string",
				},
				"tableName": map[string]interface{}{
					"type": "string",
				},
				"maxRows": map[string]interface{}{
					"type": "integer",
				},
			},
			"required": []interface{}{"databaseName", "tableName"},
		},
	}

	var capturedParams protocol.CallToolParams

	handler := func(method string, params json.RawMessage) (interface{}, *protocol.Error) {
		switch method {
		case "tools/list":
			return protocol.ToolListResult{
				Tools: []protocol.Tool{testTool},
			}, nil
		case "tools/call":
			if err := json.Unmarshal(params, &capturedParams); err != nil {
				return nil, protocol.NewError(protocol.InternalError, err.Error(), nil)
			}
			return protocol.CallToolResult{
				Content: []protocol.Content{
					{Type: "text", Text: "query executed"},
				},
			}, nil
		default:
			return nil, protocol.NewError(protocol.MethodNotFound, "unknown", nil)
		}
	}

	mcpClient, _ := newMockClientWithHandler(t, handler)
	adapter := NewMCPToolAdapter(mcpClient, testTool, "test-server")

	// Pass snake_case parameters (as LLM would produce from the converted schema)
	result, err := adapter.Execute(context.Background(), map[string]interface{}{
		"database_name": "demo",
		"table_name":    "users",
		"max_rows":      float64(100),
	})

	require.NoError(t, err)
	require.NotNil(t, result)
	assert.True(t, result.Success)

	// Verify the MCP server received camelCase parameter keys
	assert.Equal(t, "demo", capturedParams.Arguments["databaseName"])
	assert.Equal(t, "users", capturedParams.Arguments["tableName"])
	assert.Equal(t, float64(100), capturedParams.Arguments["maxRows"])

	// Verify snake_case keys were NOT sent to the server
	_, hasSnake := capturedParams.Arguments["database_name"]
	assert.False(t, hasSnake, "snake_case key should not be sent to MCP server")
}

func TestExecute_LargeResultRidesWhole(t *testing.T) {
	// A large MCP result must reach the agent WHOLE — arrival appends whole
	// (ContextCompilation HLD §4); the compile-time offload and persist-time
	// row bound are the only size logic. No adapter-level cut may starve
	// query_tool_result of the payload it exists to serve.
	testTool := protocol.Tool{
		Name:        "read_all",
		Description: "Read all data",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"path": map[string]interface{}{
					"type": "string",
				},
			},
		},
	}

	var largeContent strings.Builder
	for i := 0; i < 2000; i++ {
		fmt.Fprintf(&largeContent, "Row %d: data data data data\n", i)
	}
	largeText := largeContent.String()
	require.Greater(t, len(largeText), 40000, "test data must exceed every old adapter bound")

	handler := func(method string, params json.RawMessage) (interface{}, *protocol.Error) {
		switch method {
		case "tools/list":
			return protocol.ToolListResult{
				Tools: []protocol.Tool{testTool},
			}, nil
		case "tools/call":
			return protocol.CallToolResult{
				Content: []protocol.Content{
					{Type: "text", Text: largeText},
				},
			}, nil
		default:
			return nil, protocol.NewError(protocol.MethodNotFound, "unknown", nil)
		}
	}

	mcpClient, _ := newMockClientWithHandler(t, handler)
	adapter := NewMCPToolAdapter(mcpClient, testTool, "test-server")

	result, err := adapter.Execute(context.Background(), map[string]interface{}{
		"path": "/var/log/full.log",
	})

	require.NoError(t, err)
	require.NotNil(t, result)
	assert.True(t, result.Success)

	assert.Equal(t, largeText, result.Data, "the payload arrives byte-identical, never cut")
	assert.Nil(t, result.Metadata["truncated"], "no truncation metadata exists")
}

func TestExecute_SchemaCaching_EndToEnd(t *testing.T) {
	// Call Execute twice on a get_table_schema tool.
	// First call should go to the server; second should hit cache.
	ClearSchemaCache()

	testTool := protocol.Tool{
		Name:        "get_table_schema",
		Description: "Get table schema",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"databaseName": map[string]interface{}{
					"type": "string",
				},
				"tableName": map[string]interface{}{
					"type": "string",
				},
			},
			"required": []interface{}{"databaseName", "tableName"},
		},
	}

	var callCount int64
	var mu sync.Mutex

	handler := func(method string, params json.RawMessage) (interface{}, *protocol.Error) {
		switch method {
		case "tools/list":
			return protocol.ToolListResult{
				Tools: []protocol.Tool{testTool},
			}, nil
		case "tools/call":
			mu.Lock()
			callCount++
			mu.Unlock()
			return protocol.CallToolResult{
				Content: []protocol.Content{
					{Type: "text", Text: "CREATE TABLE users (id INT, name VARCHAR(100))"},
				},
			}, nil
		default:
			return nil, protocol.NewError(protocol.MethodNotFound, "unknown", nil)
		}
	}

	mcpClient, _ := newMockClientWithHandler(t, handler)
	adapter := NewMCPToolAdapter(mcpClient, testTool, "teradata")

	params := map[string]interface{}{
		"database_name": "demo",
		"table_name":    "users",
	}

	// First call - should go to server
	result1, err := adapter.Execute(context.Background(), params)
	require.NoError(t, err)
	require.NotNil(t, result1)
	assert.True(t, result1.Success)
	assert.Contains(t, result1.Data, "CREATE TABLE users")

	mu.Lock()
	firstCallCount := callCount
	mu.Unlock()
	assert.Equal(t, int64(1), firstCallCount, "first call should reach the server")

	// Second call - same params should hit cache
	result2, err := adapter.Execute(context.Background(), params)
	require.NoError(t, err)
	require.NotNil(t, result2)
	assert.True(t, result2.Success)
	assert.Contains(t, result2.Data, "(cached)")
	assert.Contains(t, result2.Data, "CREATE TABLE users")
	assert.Equal(t, int64(0), result2.ExecutionTimeMs, "cached result should have 0 execution time")
	assert.Equal(t, true, result2.Metadata["cache_hit"])

	mu.Lock()
	secondCallCount := callCount
	mu.Unlock()
	assert.Equal(t, int64(1), secondCallCount, "second call should NOT reach the server (cache hit)")

	// Different params should miss cache and go to server
	differentParams := map[string]interface{}{
		"database_name": "demo",
		"table_name":    "orders",
	}
	result3, err := adapter.Execute(context.Background(), differentParams)
	require.NoError(t, err)
	require.NotNil(t, result3)
	assert.True(t, result3.Success)

	mu.Lock()
	thirdCallCount := callCount
	mu.Unlock()
	assert.Equal(t, int64(2), thirdCallCount, "different params should miss cache and reach server")
}

func TestExecute_MultipleContentItems(t *testing.T) {
	// Verify Execute handles tools that return multiple content items.
	testTool := protocol.Tool{
		Name:        "analyze",
		Description: "Analyze data",
		InputSchema: map[string]interface{}{
			"type":       "object",
			"properties": map[string]interface{}{},
		},
	}

	handler := func(method string, params json.RawMessage) (interface{}, *protocol.Error) {
		switch method {
		case "tools/list":
			return protocol.ToolListResult{
				Tools: []protocol.Tool{testTool},
			}, nil
		case "tools/call":
			return protocol.CallToolResult{
				Content: []protocol.Content{
					{Type: "text", Text: "Analysis complete"},
					{Type: "text", Text: "Found 42 issues"},
				},
			}, nil
		default:
			return nil, protocol.NewError(protocol.MethodNotFound, "unknown", nil)
		}
	}

	mcpClient, _ := newMockClientWithHandler(t, handler)
	adapter := NewMCPToolAdapter(mcpClient, testTool, "analyzer")

	result, err := adapter.Execute(context.Background(), map[string]interface{}{})

	require.NoError(t, err)
	require.NotNil(t, result)
	assert.True(t, result.Success)

	// Multiple content items come back as []map[string]interface{}
	resultSlice, ok := result.Data.([]map[string]interface{})
	require.True(t, ok, "multiple content items should be a slice of maps")
	require.Len(t, resultSlice, 2)
	assert.Equal(t, "Analysis complete", resultSlice[0]["text"])
	assert.Equal(t, "Found 42 issues", resultSlice[1]["text"])
}

func TestExecute_EmptyContent(t *testing.T) {
	// Verify Execute handles an empty content array from the server.
	testTool := protocol.Tool{
		Name:        "noop",
		Description: "Does nothing",
		InputSchema: map[string]interface{}{
			"type":       "object",
			"properties": map[string]interface{}{},
		},
	}

	handler := func(method string, params json.RawMessage) (interface{}, *protocol.Error) {
		switch method {
		case "tools/list":
			return protocol.ToolListResult{
				Tools: []protocol.Tool{testTool},
			}, nil
		case "tools/call":
			return protocol.CallToolResult{
				Content: []protocol.Content{},
			}, nil
		default:
			return nil, protocol.NewError(protocol.MethodNotFound, "unknown", nil)
		}
	}

	mcpClient, _ := newMockClientWithHandler(t, handler)
	adapter := NewMCPToolAdapter(mcpClient, testTool, "test-server")

	result, err := adapter.Execute(context.Background(), map[string]interface{}{})

	require.NoError(t, err)
	require.NotNil(t, result)
	assert.True(t, result.Success)
	// Empty content → convertMCPContent returns nil, and the result rides
	// as-is — nothing reshapes it on the way to the agent.
	assert.Nil(t, result.Data, "empty content arrives as nil, untransformed")
}

func TestExecute_ContextCancellation(t *testing.T) {
	// Verify Execute respects context cancellation.
	testTool := protocol.Tool{
		Name:        "slow_tool",
		Description: "A slow tool",
		InputSchema: map[string]interface{}{
			"type":       "object",
			"properties": map[string]interface{}{},
		},
	}

	handler := func(method string, params json.RawMessage) (interface{}, *protocol.Error) {
		switch method {
		case "tools/list":
			return protocol.ToolListResult{
				Tools: []protocol.Tool{testTool},
			}, nil
		case "tools/call":
			// Simulate a slow response by sleeping
			time.Sleep(5 * time.Second)
			return protocol.CallToolResult{
				Content: []protocol.Content{
					{Type: "text", Text: "should not see this"},
				},
			}, nil
		default:
			return nil, protocol.NewError(protocol.MethodNotFound, "unknown", nil)
		}
	}

	mcpClient, _ := newMockClientWithHandler(t, handler)
	adapter := NewMCPToolAdapter(mcpClient, testTool, "test-server")

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	result, err := adapter.Execute(ctx, map[string]interface{}{})

	// The client.CallTool should propagate context cancellation as an error
	// which Execute wraps in Result.Error
	require.NoError(t, err, "Go error should be nil -- error is wrapped in Result")
	require.NotNil(t, result)
	assert.False(t, result.Success)
	require.NotNil(t, result.Error)
	assert.Equal(t, "MCP_CALL_FAILED", result.Error.Code)
}

func TestExecute_ConcurrentCalls(t *testing.T) {
	// Verify that multiple concurrent Execute calls work safely.
	testTool := protocol.Tool{
		Name:        "concurrent_tool",
		Description: "Tool used by many goroutines",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"id": map[string]interface{}{
					"type": "integer",
				},
			},
		},
	}

	handler := func(method string, params json.RawMessage) (interface{}, *protocol.Error) {
		switch method {
		case "tools/list":
			return protocol.ToolListResult{
				Tools: []protocol.Tool{testTool},
			}, nil
		case "tools/call":
			var p protocol.CallToolParams
			if err := json.Unmarshal(params, &p); err != nil {
				return nil, protocol.NewError(protocol.InternalError, err.Error(), nil)
			}
			idVal := p.Arguments["id"]
			return protocol.CallToolResult{
				Content: []protocol.Content{
					{Type: "text", Text: fmt.Sprintf("result for id=%v", idVal)},
				},
			}, nil
		default:
			return nil, protocol.NewError(protocol.MethodNotFound, "unknown", nil)
		}
	}

	mcpClient, _ := newMockClientWithHandler(t, handler)
	adapter := NewMCPToolAdapter(mcpClient, testTool, "test-server")

	const goroutines = 10
	var wg sync.WaitGroup
	errors := make([]error, goroutines)
	results := make([]*shuttle.Result, goroutines)

	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			r, err := adapter.Execute(context.Background(), map[string]interface{}{
				"id": float64(id),
			})
			errors[id] = err
			results[id] = r
		}(i)
	}

	wg.Wait()

	for i := 0; i < goroutines; i++ {
		assert.NoError(t, errors[i], "goroutine %d should not return error", i)
		require.NotNil(t, results[i], "goroutine %d should have a result", i)
		assert.True(t, results[i].Success, "goroutine %d should succeed", i)
		resultStr, ok := results[i].Data.(string)
		require.True(t, ok, "goroutine %d result should be a string", i)
		assert.Contains(t, resultStr, "result for id=", "goroutine %d should have correct result", i)
	}
}

func TestExecute_AwaitResourceMetaStampsResult(t *testing.T) {
	// A SUCCESSFUL result whose _meta carries protocol.MetaAwaitResource is
	// stamped onto the generic contract (shuttle.Result.AwaitResource) so the
	// agent loop can park the turn without knowing MCP.
	testTool := protocol.Tool{
		Name:        "start_job",
		Description: "Start a background job",
		InputSchema: map[string]interface{}{"type": "object"},
	}

	handler := func(method string, params json.RawMessage) (interface{}, *protocol.Error) {
		switch method {
		case "tools/list":
			return protocol.ToolListResult{Tools: []protocol.Tool{testTool}}, nil
		case "tools/call":
			return protocol.CallToolResult{
				Content: []protocol.Content{
					{Type: "text", Text: `{"job_id":"j-1","status":"working"}`},
					{Type: "resource_link", URI: "gdp://jobs/j-1", Name: "gdp-job-j-1"},
				},
				Meta: map[string]interface{}{
					protocol.MetaAwaitResource: map[string]interface{}{"uri": "gdp://jobs/j-1"},
				},
			}, nil
		default:
			return nil, protocol.NewError(protocol.MethodNotFound, "unknown method: "+method, nil)
		}
	}

	mcpClient, _ := newMockClientWithHandler(t, handler)
	adapter := NewMCPToolAdapter(mcpClient, testTool, "gdp")

	result, err := adapter.Execute(context.Background(), map[string]interface{}{})
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.True(t, result.Success)
	require.NotNil(t, result.AwaitResource, "the _meta marker must stamp AwaitResource")
	assert.Equal(t, "gdp://jobs/j-1", result.AwaitResource.URI)
}

func TestExecute_NoAwaitMetaLeavesResultUnstamped(t *testing.T) {
	testTool := protocol.Tool{
		Name:        "read_file",
		Description: "Read a file",
		InputSchema: map[string]interface{}{"type": "object"},
	}

	handler := func(method string, params json.RawMessage) (interface{}, *protocol.Error) {
		switch method {
		case "tools/list":
			return protocol.ToolListResult{Tools: []protocol.Tool{testTool}}, nil
		case "tools/call":
			return protocol.CallToolResult{
				Content: []protocol.Content{{Type: "text", Text: "plain"}},
				// A malformed marker (wrong value shape) must not stamp either.
				Meta: map[string]interface{}{protocol.MetaAwaitResource: "gdp://jobs/j-1"},
			}, nil
		default:
			return nil, protocol.NewError(protocol.MethodNotFound, "unknown method: "+method, nil)
		}
	}

	mcpClient, _ := newMockClientWithHandler(t, handler)
	adapter := NewMCPToolAdapter(mcpClient, testTool, "fs")

	result, err := adapter.Execute(context.Background(), map[string]interface{}{})
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.True(t, result.Success)
	assert.Nil(t, result.AwaitResource)
}

// Image items move onto the result as images: the text keeps the item's type
// and mimeType, without its base64.
func TestAttachMCPImages(t *testing.T) {
	content := []protocol.Content{
		{Type: "text", Text: "Here is the chart"},
		{Type: "image", Data: "aGVsbG8=", MimeType: "image/png"},
		{Type: "image", Data: "aGVsbG8=", MimeType: "image/tiff"},
	}
	data := convertMCPContent(content)
	images := attachMCPImages(data, content)

	require.Len(t, images, 1)
	assert.Equal(t, shuttle.Image{MediaType: "image/png", Data: "aGVsbG8="}, images[0])
	items := data.([]map[string]interface{})
	assert.Equal(t, map[string]interface{}{"type": "image", "mimeType": "image/png", "attached": true}, items[1])
	assert.Equal(t, "aGVsbG8=", items[2]["data"], "an image that cannot be sent stays as it was")

	assert.Nil(t, attachMCPImages("just text", []protocol.Content{{Type: "text", Text: "just text"}}))
}
