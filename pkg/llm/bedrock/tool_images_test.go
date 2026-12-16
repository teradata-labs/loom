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
package bedrock

import (
	"encoding/json"
	"testing"

	bedrocktypes "github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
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

func TestInvokeToolResultCarriesImages(t *testing.T) {
	_, msgs := (&Client{}).convertMessages(toolImageHistory())
	var result map[string]interface{}
	for _, m := range msgs {
		for _, b := range m["content"].([]map[string]interface{}) {
			if b["type"] == "tool_result" {
				result = b
			}
		}
	}
	require.NotNil(t, result)
	parts := result["content"].([]map[string]interface{})
	require.Len(t, parts, 2)
	assert.Equal(t, "window: Notes", parts[0]["text"])
	assert.Equal(t, "image", parts[1]["type"])
	assert.Equal(t, "aGVsbG8=", parts[1]["source"].(map[string]interface{})["data"])
}

func TestSDKToolResultCarriesImages(t *testing.T) {
	c := &SDKClient{modelID: "us.anthropic.claude-sonnet-4-5-20250929-v1:0", maxTokens: 1024}
	_, msgs := c.convertMessagesToSDK(toolImageHistory())
	raw, err := json.Marshal(msgs)
	require.NoError(t, err)
	var wire []map[string]interface{}
	require.NoError(t, json.Unmarshal(raw, &wire))
	result := wire[2]["content"].([]interface{})[0].(map[string]interface{})
	parts := result["content"].([]interface{})
	require.Len(t, parts, 2)
	assert.Equal(t, "window: Notes", parts[0].(map[string]interface{})["text"])
	img := parts[1].(map[string]interface{})
	assert.Equal(t, "image", img["type"])
	assert.Equal(t, "aGVsbG8=", img["source"].(map[string]interface{})["data"])
}

// Converse takes raw bytes and a bare format, for tool results and user turns.
func TestConverseImagesAreRawBytesWithABareFormat(t *testing.T) {
	h := toolImageHistory()
	h[3].ContentBlocks = []loomtypes.ContentBlock{{Type: "text", Text: "And now?"}, h[2].ContentBlocks[0]}
	_, msgs := (&Client{}).convertMessagesToConverse(h, map[string]string{})

	var toolImg, userImg *bedrocktypes.ImageBlock
	for _, m := range msgs {
		for _, b := range m.Content {
			switch v := b.(type) {
			case *bedrocktypes.ContentBlockMemberToolResult:
				for _, c := range v.Value.Content {
					if img, ok := c.(*bedrocktypes.ToolResultContentBlockMemberImage); ok {
						toolImg = &img.Value
					}
				}
			case *bedrocktypes.ContentBlockMemberImage:
				userImg = &v.Value
			}
		}
	}
	for name, img := range map[string]*bedrocktypes.ImageBlock{"tool": toolImg, "user": userImg} {
		require.NotNil(t, img, name)
		assert.Equal(t, bedrocktypes.ImageFormatPng, img.Format, name)
		assert.Equal(t, []byte("hello"), img.Source.(*bedrocktypes.ImageSourceMemberBytes).Value, name)
	}
}
