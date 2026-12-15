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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A batch command keeps up to its budget of head and of tail in memory. The
// model writes max_output_bytes, so the budget is clamped to maxCommandBudget
// for the call's number and for each command's own.
func TestABatchBudgetFromTheModelIsClamped(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		requested float64
		want      int
	}{
		{"small", 2048, 2048},
		{"at the cap", maxCommandBudget, maxCommandBudget},
		{"over the cap", 1e9, maxCommandBudget},
		{"past int range", 1e30, maxCommandBudget},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, batchBudget(tt.requested), "budget for %v", tt.requested)

			// The call's own max_output_bytes reaches parseBatchCommands as
			// the default budget; a command's own number is parsed there.
			cmds, _, batch, err := parseBatchCommands(map[string]interface{}{
				"commands": []interface{}{
					"echo default",
					map[string]interface{}{"command": "echo own", "max_output_bytes": tt.requested},
				},
			}, batchBudget(tt.requested))
			require.NoError(t, err, "parse the batch")
			require.True(t, batch, "commands is batch mode")
			require.Len(t, cmds, 2, "two commands")
			assert.Equal(t, tt.want, cmds[0].budget, "the call's budget must be clamped")
			assert.Equal(t, tt.want, cmds[1].budget, "a command's own budget must be clamped")
		})
	}
}
