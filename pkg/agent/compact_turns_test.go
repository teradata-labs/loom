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
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A manual compaction (CompactSession) holds the session lease and changes
// the session's history, as a rewind does. It must therefore start from a
// current copy of the session, and a compaction that folds must count one
// turn, so that every other agent object drops its copy before its next turn
// (session_turns.go).
//
// Object a holds a copy from before b's turn. a compacts with KeepTurns 1.
// a must fold b's turn too, because the newest turn is b's. Object b then
// takes a turn: it must see the folded history, not its own copy.
func TestCompactSession_StartsFromACurrentCopyAndCountsATurn(t *testing.T) {
	store := turnStore(t)
	a, _, b, llmB := twoObjects(t, store)
	ctx := context.Background()

	for _, words := range []string{"one", "two", "three"} {
		_, err := a.Chat(ctx, "s1", words)
		require.NoError(t, err, "turn %q on a", words)
	}
	_, err := b.Chat(ctx, "s1", "four")
	require.NoError(t, err, "turn four on b")
	before, err := store.TurnCount(ctx, "s1")
	require.NoError(t, err, "read the turn count")

	// A compressor on a's memory reaches every copy a holds or loads.
	a.memory.SetCompressor(&recordingCompressor{})

	res, err := a.CompactSession(ctx, "s1", CompactOptions{KeepTurns: 1})
	require.NoError(t, err, "the compaction")
	require.True(t, res.Compacted, "the compaction must fold the older turns")

	fresh := a.memory.GetOrCreateSessionWithAgent(ctx, "s1", a.config.Name, "")
	var keptFour, keptThree bool
	for _, m := range fresh.GetMessages() {
		if m.Role == "user" && containsWords(m.Content, "four") {
			keptFour = true
		}
		if m.Role == "user" && containsWords(m.Content, "three") {
			keptThree = true
		}
	}
	assert.True(t, keptFour, "the compaction must keep b's turn, the newest, verbatim")
	assert.False(t, keptThree, "the compaction ran on a's copy from before b's turn: turn three stayed verbatim")

	after, err := store.TurnCount(ctx, "s1")
	require.NoError(t, err, "read the turn count")
	assert.Equal(t, before+1, after, "a compaction that folds must count one turn")

	_, err = b.Chat(ctx, "s1", "five")
	require.NoError(t, err, "turn five on b")
	assert.NotContains(t, llmB.lastCall(), "reply to one", "b kept its copy from before the compaction")
}

// A compaction with nothing older than KeepTurns changes nothing, so it does
// not count a turn: other agent objects keep their copy.
func TestCompactSession_ANoOpCountsNoTurn(t *testing.T) {
	store := turnStore(t)
	a, _, _, _ := twoObjects(t, store)
	ctx := context.Background()

	_, err := a.Chat(ctx, "s1", "one")
	require.NoError(t, err, "turn one on a")
	before, err := store.TurnCount(ctx, "s1")
	require.NoError(t, err, "read the turn count")

	res, err := a.CompactSession(ctx, "s1", CompactOptions{KeepTurns: 2})
	require.NoError(t, err, "a compaction with nothing to fold is not an error")
	assert.False(t, res.Compacted, "nothing is older than KeepTurns")

	after, err := store.TurnCount(ctx, "s1")
	require.NoError(t, err, "read the turn count")
	assert.Equal(t, before, after, "a compaction that folds nothing must not count a turn")
}

// containsWords reports whether content is words, or ends with a space and
// words (the agent puts the arrival time in front of a user message).
func containsWords(content, words string) bool {
	return content == words || strings.HasSuffix(content, " "+words)
}
