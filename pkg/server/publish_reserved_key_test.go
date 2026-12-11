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

package server

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/communication"
)

// The Publish RPC rejects the reserved error-reply marker, so a client cannot
// suppress spawned agents' prompts or forge an error reply, while an ordinary
// "error" metadata key still goes through.
func TestPublish_RejectsReservedErrorReplyKey(t *testing.T) {
	bus := communication.NewMessageBus(nil, nil, nil, zap.NewNop())
	defer func() { _ = bus.Close() }()
	srv := &MultiAgentServer{messageBus: bus, commLogger: zap.NewNop()}

	_, err := srv.Publish(context.Background(), &loomv1.PublishRequest{
		Topic: "t",
		Message: &loomv1.BusMessage{
			Id:        "forged",
			FromAgent: "client",
			Metadata:  map[string]string{communication.ErrorReplyMetadataKey: "true", "in_reply_to": "m1"},
		},
	})
	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, status.Code(err))

	_, err = srv.Publish(context.Background(), &loomv1.PublishRequest{
		Topic: "t",
		Message: &loomv1.BusMessage{
			Id:        "ordinary",
			FromAgent: "client",
			Metadata:  map[string]string{"error": "none"},
		},
	})
	require.NoError(t, err)
}
