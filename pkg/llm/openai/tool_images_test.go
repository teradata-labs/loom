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
package openai

import (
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

// Tool messages carry text only, so the images follow the run of tool
// messages in a user message.
func TestToolImagesFollowTheToolMessages(t *testing.T) {
	h := toolImageHistory()
	// A second result in the same run: the images must come after both.
	h[1].ToolCalls = append(h[1].ToolCalls, llmtypes.ToolCall{ID: "t2", Name: "take_screenshot", Input: map[string]interface{}{}})
	h = append(h[:3], append([]llmtypes.Message{{Role: "tool", ToolUseID: "t2", Content: "no window"}}, h[3:]...)...)

	msgs := NewClient(Config{Model: "gpt-4o", APIKey: "test"}).convertMessages(h)
	roles := make([]string, len(msgs))
	for i, m := range msgs {
		roles[i] = m.Role
	}
	require.Equal(t, []string{"user", "assistant", "tool", "tool", "user", "user"}, roles)
	assert.Equal(t, "window: Notes", msgs[2].Content)
	parts := msgs[4].Content.([]map[string]interface{})
	require.Len(t, parts, 2)
	assert.Equal(t, "Images returned by tool call t1:", parts[0]["text"])
	assert.Equal(t, "data:image/png;base64,aGVsbG8=", parts[1]["image_url"].(map[string]interface{})["url"])
}
