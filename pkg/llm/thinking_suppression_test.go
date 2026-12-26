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
package llm

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/teradata-labs/loom/pkg/types"
)

// SuppressionTurnsThinkingOff is true only when the unmarked request carries
// a form a client leaves out under the mark (the enabled+budget thinking
// field, or the reasoning object) and the marked request carries nothing.
// The clients answer types.ThinkingSuppressionReporter through it, so every
// pair of forms a builder can return is listed.
func TestSuppressionTurnsThinkingOff(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name             string
		unmarked, marked string
		want             bool
	}{
		{name: "the mark removes a budget field", unmarked: types.ThinkingFormBudget, marked: types.ThinkingFormNone, want: true},
		{name: "the mark removes a reasoning object", unmarked: types.ThinkingFormReasoning, marked: types.ThinkingFormNone, want: true},
		{name: "a budget field the mark leaves", unmarked: types.ThinkingFormBudget, marked: types.ThinkingFormBudget, want: false},
		{name: "a reasoning object the mark leaves", unmarked: types.ThinkingFormReasoning, marked: types.ThinkingFormReasoning, want: false},
		{name: "adaptive thinking stays", unmarked: types.ThinkingFormAdaptive, marked: types.ThinkingFormAdaptive, want: false},
		{name: "adaptive is not a form the mark removes", unmarked: types.ThinkingFormAdaptive, marked: types.ThinkingFormNone, want: false},
		{name: "nothing to remove", unmarked: types.ThinkingFormNone, marked: types.ThinkingFormNone, want: false},
		{name: "a form the client does not know", unmarked: types.ThinkingFormUnknown, marked: types.ThinkingFormNone, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			form := func(ctx context.Context) string {
				if ThinkingSuppressed(ctx) {
					return tt.marked
				}
				return tt.unmarked
			}
			assert.Equal(t, tt.want, SuppressionTurnsThinkingOff(form), "the answer for an unmarked %q and a marked %q request", tt.unmarked, tt.marked)
		})
	}
}
