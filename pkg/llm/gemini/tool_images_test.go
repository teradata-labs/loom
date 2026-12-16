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

func TestToolImagesFollowTheFunctionResponses(t *testing.T) {
	contents := convertMessages(toolImageHistory(), map[string]string{"take_screenshot": "take_screenshot"})
	roles := make([]string, len(contents))
	for i, c := range contents {
		roles[i] = c.Role
	}
	require.Equal(t, []string{"user", "model", "function", "user", "user"}, roles)
	parts := contents[3].Parts
	require.Len(t, parts, 2)
	assert.Equal(t, "Images returned by tool call t1:", parts[0].Text)
	require.NotNil(t, parts[1].InlineData)
	assert.Equal(t, "image/png", parts[1].InlineData.MimeType)
	assert.Equal(t, "aGVsbG8=", parts[1].InlineData.Data)
}
