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

package agent

import (
	"bytes"
	"context"
	"encoding/base64"
	"image"
	"image/png"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"github.com/teradata-labs/loom/pkg/types"
)

// testPNG is a w×h PNG in standard base64.
func testPNG(t *testing.T, w, h int) string {
	t.Helper()
	var buf bytes.Buffer
	require.NoError(t, png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, w, h))))
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

// screenshotTool returns a text result and the images it was given.
type screenshotTool struct{ images []shuttle.Image }

func (s *screenshotTool) Name() string        { return "take_screenshot" }
func (s *screenshotTool) Description() string { return "Takes a screenshot" }
func (s *screenshotTool) InputSchema() *shuttle.JSONSchema {
	return &shuttle.JSONSchema{Type: "object", Properties: map[string]*shuttle.JSONSchema{}}
}
func (s *screenshotTool) Backend() string { return "" }
func (s *screenshotTool) Execute(context.Context, map[string]interface{}) (*shuttle.Result, error) {
	return &shuttle.Result{Success: true, Data: "window: Notes", Images: s.images}, nil
}

// toolThenTextLLM calls take_screenshot once, then answers, keeping the
// messages of every call.
type toolThenTextLLM struct {
	mu    sync.Mutex
	calls [][]llmtypes.Message
}

func (m *toolThenTextLLM) Chat(_ context.Context, messages []llmtypes.Message, _ []shuttle.Tool) (*llmtypes.LLMResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, append([]llmtypes.Message(nil), messages...))
	usage := llmtypes.Usage{InputTokens: 10, OutputTokens: 5}
	if len(m.calls) == 1 {
		return &llmtypes.LLMResponse{
			ToolCalls: []llmtypes.ToolCall{{ID: "call_shot", Name: "take_screenshot", Input: map[string]interface{}{}}},
			Usage:     usage,
		}, nil
	}
	return &llmtypes.LLMResponse{Content: "I see the Notes window.", Usage: usage}, nil
}
func (m *toolThenTextLLM) Name() string  { return "mock-tool-then-text" }
func (m *toolThenTextLLM) Model() string { return "mock-v1" }

func sentToolRow(messages []llmtypes.Message, id string) (llmtypes.Message, bool) {
	for _, m := range messages {
		if m.Role == "tool" && m.ToolUseID == id {
			return m, true
		}
	}
	return llmtypes.Message{}, false
}

// The core guarantee: an image a tool returns reaches the next provider call
// as an image block on the tool row, next to the result's text.
func TestToolResultImagesReachTheNextCall(t *testing.T) {
	shot := testPNG(t, 4, 3)
	llm := &toolThenTextLLM{}
	ag := contentBlocksTestAgent(llm)
	ag.RegisterTool(&screenshotTool{images: []shuttle.Image{{MediaType: "image/png", Data: shot}}})

	resp, err := ag.Chat(context.Background(), "shot_session", "What is on my screen?")
	require.NoError(t, err)
	assert.Equal(t, "I see the Notes window.", resp.Content)

	llm.mu.Lock()
	defer llm.mu.Unlock()
	require.Len(t, llm.calls, 2)
	row, ok := sentToolRow(llm.calls[1], "call_shot")
	require.True(t, ok, "the tool row reaches the second call")
	assert.Contains(t, row.Content, "window: Notes", "the text stays in Content")
	require.Len(t, row.ContentBlocks, 1, "a tool row's blocks are its images only")
	img := row.ContentBlocks[0]
	assert.Equal(t, "image", img.Type)
	require.NotNil(t, img.Image)
	assert.Equal(t, "base64", img.Image.Source.Type)
	assert.Equal(t, "image/png", img.Image.Source.MediaType)
	assert.Equal(t, shot, img.Image.Source.Data)
}

// An image that cannot be sent is left out, and the row says so.
func TestToolResultImageThatCannotBeSentIsNamed(t *testing.T) {
	llm := &toolThenTextLLM{}
	ag := contentBlocksTestAgent(llm)
	ag.RegisterTool(&screenshotTool{images: []shuttle.Image{{MediaType: "image/tiff", Data: "aGVsbG8="}}})

	_, err := ag.Chat(context.Background(), "tiff_session", "Look")
	require.NoError(t, err)

	llm.mu.Lock()
	defer llm.mu.Unlock()
	row, ok := sentToolRow(llm.calls[1], "call_shot")
	require.True(t, ok)
	assert.Empty(t, row.ContentBlocks)
	assert.Contains(t, row.Content, "image 1 not shown")
	assert.Contains(t, row.Content, "image/tiff")
}

func TestWithToolImagesLeavesRowsWithoutImagesAlone(t *testing.T) {
	m := Message{Role: "tool", Content: "42"}
	assert.Equal(t, m, withToolImages(m, nil))
	assert.Equal(t, m, withToolImages(m, &shuttle.Result{Success: true, Data: "42"}))
}

func TestImageTokensReadTheSizeFromTheHeader(t *testing.T) {
	small := &types.ImageContent{Source: types.ImageSource{Type: "base64", MediaType: "image/png", Data: testPNG(t, 150, 100)}}
	assert.Equal(t, 20, imageTokens(small), "150×100 / 750")

	big := &types.ImageContent{Source: types.ImageSource{Type: "base64", MediaType: "image/png", Data: testPNG(t, 2000, 2000)}}
	assert.Equal(t, imageTokenCeiling, imageTokens(big), "large images are scaled down by the provider")

	unreadable := &types.ImageContent{Source: types.ImageSource{Type: "base64", MediaType: "image/webp", Data: "aGVsbG8="}}
	assert.Equal(t, imageTokenCeiling, imageTokens(unreadable))

	url := &types.ImageContent{Source: types.ImageSource{Type: "url", URL: "https://example.com/a.png"}}
	assert.Equal(t, imageTokenCeiling, imageTokens(url))
	assert.Zero(t, imageTokens(nil))
}

// The context estimate counts an image by its size, never its base64 as text.
func TestEstimateCountsToolImagesBySize(t *testing.T) {
	sm := &SegmentedMemory{}
	tc := GetTokenCounter()
	data := testPNG(t, 2000, 2000)
	plain := Message{Role: "tool", Content: "window: Notes"}
	withImage := plain
	withImage.ContentBlocks = []ContentBlock{{Type: "image", Image: &types.ImageContent{Source: types.ImageSource{Type: "base64", MediaType: "image/png", Data: data}}}}
	got := sm.msgTokensLocked(tc, &withImage) - sm.msgTokensLocked(tc, &plain)
	assert.Equal(t, imageTokenCeiling, got)
	assert.Less(t, got, tc.CountTokens(data), "far below the base64 counted as text")
	assert.False(t, strings.Contains(withImage.Content, data))
}
