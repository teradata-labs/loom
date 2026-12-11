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
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// SessionHasUserTurnWithPrefix is embedder API: it reports whether a
// session's live history holds a user message that starts with the prefix.
// With storage, storage answers, so another agent object over the same store
// answers the same as the one that wrote the turn. Without storage, the
// in-memory session answers.
func TestSessionHasUserTurnWithPrefix_ReadsTheLiveHistory(t *testing.T) {
	store := turnStore(t)
	a, _, b, _ := twoObjects(t, store, &recordingEventLog{})
	ctx := context.Background()
	_, err := a.Chat(ctx, "s1", "[req-1] look at the logs")
	require.NoError(t, err, "a turn with a tagged message")

	for name, ag := range map[string]*Agent{"the object that wrote it": a, "another object over the store": b} {
		has, err := ag.SessionHasUserTurnWithPrefix(ctx, "s1", "[req-1]")
		require.NoError(t, err, "%s: the read", name)
		assert.True(t, has, "%s: the tagged turn is in the live history", name)
		has, err = ag.SessionHasUserTurnWithPrefix(ctx, "s1", "[req-2]")
		require.NoError(t, err, "%s: the read", name)
		assert.False(t, has, "%s: no turn has the other prefix", name)
	}
	has, err := a.SessionHasUserTurnWithPrefix(ctx, "no-such-session", "[req-1]")
	require.NoError(t, err, "a session that does not exist is not an error")
	assert.False(t, has, "a session that does not exist holds no turn")

	mem := NewAgent(nil, &gatedLLM{}, WithName("manager"))
	_, err = mem.Chat(ctx, "m1", "[req-3] hello")
	require.NoError(t, err, "a turn with no storage")
	has, err = mem.SessionHasUserTurnWithPrefix(ctx, "m1", "[req-3]")
	require.NoError(t, err, "the in-memory read")
	assert.True(t, has, "without storage the in-memory session answers")
}
