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
package ollama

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

func TestToolImagesRideTheToolMessage(t *testing.T) {
	c := NewClient(Config{Model: "qwen2.5vl"})
	for _, native := range []bool{true, false} {
		msgs := c.convertMessages(toolImageHistory(), native)
		var found bool
		for _, m := range msgs {
			if len(m.Images) > 0 {
				found = true
				assert.Equal(t, []string{"aGVsbG8="}, m.Images)
				assert.Contains(t, m.Content, "window: Notes")
			}
		}
		require.True(t, found, "native=%v", native)
	}
}
