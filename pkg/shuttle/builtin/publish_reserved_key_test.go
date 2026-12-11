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

package builtin

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/teradata-labs/loom/pkg/communication"
)

// A caller must not be able to set the reserved error-reply marker through the
// publish tool: it would make spawned agents skip the message, or forge an
// error reply.
func TestPublishTool_RejectsReservedErrorReplyKey(t *testing.T) {
	bus := communication.NewMessageBus(nil, nil, nil, zap.NewNop())
	defer func() { _ = bus.Close() }()
	tool := NewPublishTool(bus, "agent-a")

	res, err := tool.Execute(context.Background(), map[string]interface{}{
		"topic":   "t",
		"message": "hello",
		"metadata": map[string]interface{}{
			communication.ErrorReplyMetadataKey: "true",
			"in_reply_to":                       "m1",
		},
	})
	require.NoError(t, err)
	require.False(t, res.Success)
	require.NotNil(t, res.Error)
	assert.Equal(t, "RESERVED_METADATA_KEY", res.Error.Code)

	// An ordinary "error" key is not reserved.
	res, err = tool.Execute(context.Background(), map[string]interface{}{
		"topic":    "t",
		"message":  "hello",
		"metadata": map[string]interface{}{"error": "none"},
	})
	require.NoError(t, err)
	assert.True(t, res.Success)
}
