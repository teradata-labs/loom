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
	"testing"

	"github.com/stretchr/testify/assert"
)

// Two things remove the thinking blocks of a turn in flight. A committed fold
// removes them and records the turn (dropThinkingLocked), so the sends that
// follow in that turn go out with thinking off for the provider form that
// needs it (FoldedThisTurn, Agent.foldedTurnCtx). A provider's refusal of a
// replayed block removes them too (DropThinking), and must not record the
// turn: the llm.thinking_suppressed event gives "fold" as its reason, and a
// refusal is not a fold.
func TestDropThinking_OnlyAFoldMarksTheTurn(t *testing.T) {
	for _, tc := range []struct {
		name       string
		drop       func(sm *SegmentedMemory)
		wantFolded bool
	}{
		{
			name:       "a provider's refusal of a replayed block",
			drop:       func(sm *SegmentedMemory) { sm.DropThinking() },
			wantFolded: false,
		},
		{
			name: "a committed fold",
			drop: func(sm *SegmentedMemory) {
				sm.mu.Lock()
				defer sm.mu.Unlock()
				sm.dropThinkingLocked()
			},
			wantFolded: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sm := midTurnMemory(t)
			assert.False(t, sm.FoldedThisTurn(), "a turn nothing has rewritten is not marked")

			tc.drop(sm)

			assert.Zero(t, thinkingCount(sm.GetMessagesForLLM()), "the blocks must be gone from the context")
			assert.Equal(t, tc.wantFolded, sm.FoldedThisTurn(), "only a fold marks the turn in flight")
		})
	}
}
