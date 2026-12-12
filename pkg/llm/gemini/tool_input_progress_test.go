// Copyright © 2026 Teradata Corporation - All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package gemini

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

// TestClient_ChatStream_FunctionCallsReportProgress pins that each complete
// function call Gemini delivers in a part reports the call's index, id, name
// and full argument size, alongside the existing stream-activity pulse.
func TestClient_ChatStream_FunctionCallsReportProgress(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		chunks := []string{
			`{"candidates":[{"content":{"role":"model","parts":[{"text":"Reading it."}]}}]}`,
			`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"files","args":{"path":"a.ipynb"}}}]}}]}`,
			`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"read_notebook","args":{"id":42}}}]}}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}}`,
		}
		for _, chunk := range chunks {
			_, _ = fmt.Fprintf(w, "data: %s\n\n", chunk)
		}
	}))
	defer server.Close()

	client := NewClient(Config{APIKey: "test-key", Model: "gemini-3-flash-preview"})
	client.httpClient.Transport = &mockTransport{baseURL: server.URL}

	var got []types.ToolInputProgress
	ctx := types.WithToolInputProgress(context.Background(), func(p types.ToolInputProgress) { got = append(got, p) })

	resp, err := client.ChatStream(ctx, []types.Message{{Role: "user", Content: "go"}}, nil, nil)
	require.NoError(t, err)

	// json.Marshal of the args map: {"path":"a.ipynb"} = 18 bytes,
	// {"id":42} = 9 bytes. The API gave no call id, so the client made one for
	// each call; the event carries the id of its call.
	require.Len(t, resp.ToolCalls, 2)
	assert.Equal(t, []types.ToolInputProgress{
		{Index: 0, ToolCallID: resp.ToolCalls[0].ID, ToolName: "files", Bytes: 18},
		{Index: 1, ToolCallID: resp.ToolCalls[1].ID, ToolName: "read_notebook", Bytes: 9},
	}, got)
	assert.NotEqual(t, "files", resp.ToolCalls[0].ID, "the call id is not the tool name")
	assert.NotEqual(t, resp.ToolCalls[0].ID, resp.ToolCalls[1].ID, "each call has its own id")

	assert.Equal(t, "a.ipynb", resp.ToolCalls[0].Input["path"])
}

// TestClient_ChatStream_ParallelCallsToSameToolGetDistinctIndices pins that
// two parallel calls to the same tool carry distinct indices (0 and 1) and
// distinct call ids on their progress events, so clients can tell the calls
// apart by either. The API gives no call id here; the client makes one for
// each call.
func TestClient_ChatStream_ParallelCallsToSameToolGetDistinctIndices(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		chunks := []string{
			`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"files","args":{"path":"a.ipynb"}}}]}}]}`,
			`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"files","args":{"path":"b.ipynb"}}}]}}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}}`,
		}
		for _, chunk := range chunks {
			_, _ = fmt.Fprintf(w, "data: %s\n\n", chunk)
		}
	}))
	defer server.Close()

	client := NewClient(Config{APIKey: "test-key", Model: "gemini-3-flash-preview"})
	client.httpClient.Transport = &mockTransport{baseURL: server.URL}

	var got []types.ToolInputProgress
	ctx := types.WithToolInputProgress(context.Background(), func(p types.ToolInputProgress) { got = append(got, p) })

	resp, err := client.ChatStream(ctx, []types.Message{{Role: "user", Content: "go"}}, nil, nil)
	require.NoError(t, err)

	// json.Marshal of the args map: {"path":"a.ipynb"} = 18 bytes,
	// {"path":"b.ipynb"} = 18 bytes.
	require.Len(t, got, 2)
	assert.Equal(t, 0, got[0].Index)
	assert.Equal(t, 1, got[1].Index)
	assert.Equal(t, "files", got[0].ToolName)
	assert.Equal(t, "files", got[1].ToolName)
	assert.NotEqual(t, "files", got[0].ToolCallID, "the call ID is not the function name")
	assert.NotEqual(t, got[0].ToolCallID, got[1].ToolCallID, "each call has its own ID")
	assert.Equal(t, 18, got[0].Bytes)
	assert.Equal(t, 18, got[1].Bytes)

	// The final tool-call list preserves the delivery order, so index N
	// corresponds to resp.ToolCalls[N] on Gemini, and the event carries the
	// ID of that call.
	require.Len(t, resp.ToolCalls, 2)
	assert.Equal(t, resp.ToolCalls[0].ID, got[0].ToolCallID)
	assert.Equal(t, resp.ToolCalls[1].ID, got[1].ToolCallID)
	assert.Equal(t, "a.ipynb", resp.ToolCalls[0].Input["path"])
	assert.Equal(t, "b.ipynb", resp.ToolCalls[1].Input["path"])
}
