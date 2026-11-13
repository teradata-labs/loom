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

package orchestration

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
)

// A delegating state names the parent's variables its children are handed.
// A child receives those as the parent holds them, and nothing else the
// parent set.
func TestADelegateStateNamesTheVariablesItsChildrenInherit(t *testing.T) {
	t.Parallel()

	set := map[string]string{"place": "/w/u1", "other": "kept-by-the-parent"}
	seen := seenByChild(t, "e14-inherit", set,
		passesDown(&loomv1.DelegateState{Inherit: []string{"place", "absent"}}, "{place}|{other}|{absent}"))
	assert.Equal(t, "/w/u1|{other}|{absent}", seen,
		"a child is handed the variables its delegating state lists, and no others")
}

// inheritedRunVars hands down what the run was started with, and the listed
// names as the parent now holds them. The engine's own notes stay with the
// parent whether listed or not.
func TestInheritedRunVars(t *testing.T) {
	t.Parallel()

	started := map[string]string{"ws": "/w", "place": "/w/start", "__list:FAN": "a,b"}
	parent := map[string]string{"ws": "/w", "place": "/w/u1", "cursor": "3", "__budget:RUN": "1.5", "empty": ""}

	tests := []struct {
		name     string
		declared []string
		want     map[string]string
	}{
		{
			name: "nothing listed hands down what the run was started with",
			want: map[string]string{"ws": "/w", "place": "/w/start"},
		},
		{
			name:     "a listed name is taken as the parent holds it now",
			declared: []string{"place", "cursor"},
			want:     map[string]string{"ws": "/w", "place": "/w/u1", "cursor": "3"},
		},
		{
			name:     "a listed name the parent does not hold, or holds empty, is skipped",
			declared: []string{"absent", "empty"},
			want:     map[string]string{"ws": "/w", "place": "/w/start"},
		},
		{
			name:     "the engine's own notes are never handed down",
			declared: []string{"__budget:RUN", "__list:FAN"},
			want:     map[string]string{"ws": "/w", "place": "/w/start"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := WithRunVars(context.Background(), started)
			assert.Equal(t, tt.want, inheritedRunVars(ctx, parent, tt.declared), "the variables handed to a child")
		})
	}
}

// The list is read from YAML, and a value that is not a list is refused.
func TestInheritIsReadFromTheSpec(t *testing.T) {
	t.Parallel()

	spec := func(inherit string) []byte {
		return []byte(`apiVersion: loom/v1
kind: Workflow
metadata:
  name: outer
spec:
  type: state-machine
  entry_state: A
  states:
    A:
      delegate:
        inherit: ` + inherit + `
        workflow:
          type: state-machine
          entry_state: B
          states:
            B:
              terminal: true
      route:
        B: Z
    Z:
      terminal: true
`)
	}

	p, err := LoadWorkflowFromYAMLBytes(spec(`["ws", " unit_dir "]`))
	require.NoError(t, err)
	assert.Equal(t, []string{"ws", "unit_dir"}, p.GetStateMachine().GetStates()["A"].GetDelegate().GetInherit(),
		"the names a delegating state lists")

	_, err = LoadWorkflowFromYAMLBytes(spec(`"ws"`))
	require.ErrorIs(t, err, ErrInvalidWorkflow, "inherit that is not a list must be refused")
}
