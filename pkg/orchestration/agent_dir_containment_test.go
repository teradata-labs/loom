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

// The host's folders go down the tree unchanged: a child's agent_dir may be
// beneath one of them, and what its parent hands it does not add to them.
func TestAChildsAgentDirIsHeldToTheHostsFolders(t *testing.T) {
	t.Parallel()

	top := withHostDirs(WithRunVars(context.Background(), map[string]string{"ws": "/work/ws", "feature": "not-a-path"}))
	orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{DirRoots: []string{"/work", "/somewhere"}}})
	e := &StateMachineExecutor{orchestrator: orch, pattern: &loomv1.StateMachinePattern{AgentDir: "{unit_dir}"}, dir: "/work/ws/runs/r1/child"}

	// A child's context: its parent handed it different variables.
	child := withHostDirs(handDown(top, map[string]string{"unit_dir": "/somewhere/else"}))

	got, err := e.agentDir(child, map[string]string{"unit_dir": "/work/ws/units/u1"})
	require.NoError(t, err, "a folder beneath the host's is the child's to work in")
	assert.Equal(t, "/work/ws/units/u1", got)

	_, err = e.agentDir(child, map[string]string{"unit_dir": "/somewhere/else"})
	assert.Error(t, err, "a folder a parent handed down is not one the host gave")
}
