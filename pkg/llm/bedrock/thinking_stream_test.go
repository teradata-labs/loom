// Copyright © 2026 Teradata Corporation - All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package bedrock

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	anthropic "github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
)

// TestSDKClient_ChatStream_ThinkingDeltasNotifyThinking pins that thinking_delta
// text reaches the thinking hook as it arrives and never the token callback.
func TestSDKClient_ChatStream_ThinkingDeltasNotifyThinking(t *testing.T) {
	ssePayload := `event: message_start
data: {"type":"message_start","message":{"id":"msg_test","type":"message","role":"assistant","model":"test-model","content":[],"stop_reason":null,"usage":{"input_tokens":10,"output_tokens":0}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"Three slides, "}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"one topic each."}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: content_block_start
data: {"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"Done."}}

event: content_block_stop
data: {"type":"content_block_stop","index":1}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":20}}

event: message_stop
data: {"type":"message_stop"}

`
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(ssePayload))
	}))
	defer ts.Close()

	c := &SDKClient{
		client: anthropic.NewClient(
			option.WithBaseURL(ts.URL),
			option.WithAPIKey("test-key"),
		),
		modelID:     "us.anthropic.claude-sonnet-4-5-20250929-v1:0",
		maxTokens:   1024,
		temperature: 1.0,
	}

	var thinking, tokens []string
	ctx := llmtypes.WithThinkingDelta(context.Background(), func(d string) { thinking = append(thinking, d) })

	resp, err := c.ChatStream(ctx, []llmtypes.Message{{Role: "user", Content: "go"}}, nil,
		func(tok string) { tokens = append(tokens, tok) })
	require.NoError(t, err)

	assert.Equal(t, []string{"Three slides, ", "one topic each."}, thinking)
	assert.Equal(t, []string{"Done."}, tokens)
	assert.Equal(t, "Three slides, one topic each.", resp.Thinking)
}
