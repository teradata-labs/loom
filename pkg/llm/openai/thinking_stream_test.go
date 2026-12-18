// Copyright © 2026 Teradata Corporation - All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package openai

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/types"
)

func serveChunks(t *testing.T, chunks []string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, chunk := range chunks {
			_, _ = fmt.Fprintf(w, "data: %s\n\n", chunk)
		}
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
}

// TestClient_ChatStream_ReasoningDeltasNotifyThinking pins that reasoning
// deltas (both field spellings) reach the thinking hook as they arrive, never
// the token callback, and still make up the response's Thinking.
func TestClient_ChatStream_ReasoningDeltasNotifyThinking(t *testing.T) {
	server := serveChunks(t, []string{
		`{"choices":[{"delta":{"reasoning_content":"The user wants "}}]}`,
		`{"choices":[{"delta":{"reasoning":"three slides."}}]}`,
		`{"choices":[{"delta":{"content":"Here they are."}}]}`,
		`{"choices":[{"delta":{},"finish_reason":"stop"}]}`,
	})
	defer server.Close()

	client := NewClient(Config{APIKey: "test-key", Endpoint: server.URL})
	var thinking, tokens []string
	ctx := types.WithThinkingDelta(context.Background(), func(d string) { thinking = append(thinking, d) })

	resp, err := client.ChatStream(ctx, []types.Message{{Role: "user", Content: "go"}}, nil, func(tok string) { tokens = append(tokens, tok) })
	require.NoError(t, err)

	assert.Equal(t, []string{"The user wants ", "three slides."}, thinking)
	assert.Equal(t, []string{"Here they are."}, tokens, "thinking never reaches the token callback")
	assert.Equal(t, "The user wants three slides.", resp.Thinking)
}

// TestClient_ChatStream_ThinkingBlockDeltasNotifyThinkingOnce pins that a proxy
// sending the text in both reasoning_content and thinking_blocks shows it once.
func TestClient_ChatStream_ThinkingBlockDeltasNotifyThinkingOnce(t *testing.T) {
	server := serveChunks(t, []string{
		`{"choices":[{"delta":{"thinking_blocks":[{"type":"thinking","thinking":"block only"}]}}]}`,
		`{"choices":[{"delta":{"reasoning_content":" both","thinking_blocks":[{"type":"thinking","thinking":" both"}]}}]}`,
		`{"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}]}`,
	})
	defer server.Close()

	client := NewClient(Config{APIKey: "test-key", Endpoint: server.URL})
	var thinking []string
	ctx := types.WithThinkingDelta(context.Background(), func(d string) { thinking = append(thinking, d) })

	_, err := client.ChatStream(ctx, []types.Message{{Role: "user", Content: "go"}}, nil, nil)
	require.NoError(t, err)

	assert.Equal(t, []string{"block only", " both"}, thinking)
}
