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
package anthropic

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
	loomtypes "github.com/teradata-labs/loom/pkg/types"
)

func toolImageHistory() []llmtypes.Message {
	img := &loomtypes.ImageContent{Type: "image", Source: loomtypes.ImageSource{Type: "base64", MediaType: "image/png", Data: "aGVsbG8="}}
	return []llmtypes.Message{
		{Role: "user", Content: "What is on my screen?"},
		{Role: "assistant", ToolCalls: []llmtypes.ToolCall{{ID: "t1", Name: "take_screenshot", Input: map[string]interface{}{}}}},
		{Role: "tool", ToolUseID: "t1", Content: "window: Notes", ContentBlocks: []loomtypes.ContentBlock{{Type: "image", Image: img}}},
		{Role: "user", Content: "And now?"},
	}
}

// A tool row's images go inside its tool_result, after the text.
func TestToolResultCarriesImages(t *testing.T) {
	_, msgs := (&Client{}).convertMessages(toolImageHistory())
	raw, err := json.Marshal(msgs)
	require.NoError(t, err)
	var wire []map[string]interface{}
	require.NoError(t, json.Unmarshal(raw, &wire))
	require.Len(t, wire, 3)
	result := wire[2]["content"].([]interface{})[0].(map[string]interface{})
	assert.Equal(t, "tool_result", result["type"])
	parts := result["content"].([]interface{})
	require.Len(t, parts, 2)
	assert.Equal(t, map[string]interface{}{"type": "text", "text": "window: Notes"}, parts[0])
	img := parts[1].(map[string]interface{})
	assert.Equal(t, "image", img["type"])
	assert.Equal(t, map[string]interface{}{"type": "base64", "media_type": "image/png", "data": "aGVsbG8="}, img["source"])
}

// Without images a tool result stays a plain string.
func TestToolResultWithoutImagesIsAString(t *testing.T) {
	h := toolImageHistory()
	h[2].ContentBlocks = nil
	_, msgs := (&Client{}).convertMessages(h)
	raw, err := json.Marshal(msgs[2].Content[0])
	require.NoError(t, err)
	assert.JSONEq(t, `{"type":"tool_result","tool_use_id":"t1","content":"window: Notes"}`, string(raw))
}
