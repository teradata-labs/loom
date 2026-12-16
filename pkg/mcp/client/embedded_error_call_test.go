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

package client

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/teradata-labs/loom/pkg/mcp/protocol"
)

const embeddedErrSecret = "password=hunter2 SELECT * FROM payroll"

func callWithEmbeddedError(t *testing.T, detect bool) (interface{}, error, *observer.ObservedLogs) {
	t.Helper()
	core, logs := observer.New(zap.DebugLevel)
	ft := newScriptedTransport()
	ft.tools = []protocol.Tool{simpleTool("run_sql", nil)}
	payload, err := json.Marshal(map[string]any{"ok": false, "error": embeddedErrSecret})
	require.NoError(t, err)
	body, err := json.Marshal(protocol.CallToolResult{Content: []protocol.Content{{Type: "text", Text: string(payload)}}})
	require.NoError(t, err)
	ft.callResult = body
	c := connectClient(t, ft, Config{ProtocolVersion: "legacy", DetectEmbeddedErrors: detect, Logger: zap.New(core)})
	require.NoError(t, c.Connect(context.Background(), protocol.Implementation{Name: "loom"}))
	res, callErr := c.CallTool(context.Background(), "run_sql", map[string]interface{}{})
	return res, callErr, logs
}

func TestCallTool_EmbeddedErrorPromotedWithoutLoggingPayload(t *testing.T) {
	res, err, logs := callWithEmbeddedError(t, true)
	require.Error(t, err)
	assert.Nil(t, res)
	var tre *ToolResultError
	require.True(t, errors.As(err, &tre), "want *ToolResultError, got %T", err)

	entries := logs.FilterMessage("promoting embedded error in successful tool result").All()
	require.Len(t, entries, 1)
	flat := entries[0].ContextMap()
	assert.Equal(t, "run_sql", flat["tool"])
	assert.EqualValues(t, len(embeddedErrSecret), flat["error_len"])
	assert.NotEmpty(t, flat["error_fp"])
	for k, v := range flat {
		assert.NotContains(t, k, "error_text")
		if s, ok := v.(string); ok {
			assert.NotContains(t, s, "hunter2", "payload must not be logged (field %s)", k)
			assert.NotContains(t, s, "payroll", "payload must not be logged (field %s)", k)
		}
	}
}

func TestCallTool_EmbeddedErrorIgnoredWhenDetectionOff(t *testing.T) {
	res, err, logs := callWithEmbeddedError(t, false)
	require.NoError(t, err)
	require.NotNil(t, res)
	assert.Zero(t, logs.FilterMessage("promoting embedded error in successful tool result").Len())
}
