// Copyright 2026 Teradata
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

//go:build fts5

package agent

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/skills"
)

// This test lives behind the fts5 tag because it uses newTestGraphStore, the
// SQLite graph store whose schema needs FTS5. The rest of the hygiene tests
// are in hygiene_test.go, which builds without the tag so that an untagged
// `go vet` (just vet) can compile the package's tests.

// C-3: opted in, an OPEN step the agent never ran must not be recorded as
// done. Not DONE, no "closed" history entry, no completion memory.
func TestEndOfTurnHygiene_NoTaskTool_OptedIn_NeverRecordsACompletion(t *testing.T) {
	rig := newHygieneTestRigWithoutTaskTool(t)
	optInSettle(rig.agent)
	mem := &recordingGraphMemory{GraphMemoryStore: newTestGraphStore(t)}
	rig.taskManager.SetGraphMemory(mem)
	rig.agent.skillOrchestrator.ActivateSkill(rig.session.ID, &skills.Skill{Name: "sql"}, "test", "", 1.0)
	step := rig.seedTask(t, "sql", "never-ran", loomv1.TaskStatus_TASK_STATUS_OPEN, false)

	retries := 0
	_, outcome := rig.agent.runEndOfTurnHygiene(context.Background(), rig.session, &retries)
	require.NotNil(t, outcome)

	got, err := rig.taskManager.GetTask(context.Background(), step.ID)
	require.NoError(t, err)
	assert.NotEqual(t, loomv1.TaskStatus_TASK_STATUS_DONE, got.Status, "a step the agent did not do is not DONE")
	assert.Equal(t, loomv1.TaskStatus_TASK_STATUS_DEFERRED, got.Status)
	assert.Nil(t, got.ClosedAt, "a deferred step was not closed")
	assert.Equal(t, 0, mem.count(), "no completion memory for work that did not run")

	history, err := rig.taskManager.GetHistory(context.Background(), step.ID)
	require.NoError(t, err)
	require.NotEmpty(t, history)
	for _, h := range history {
		assert.NotEqual(t, "closed", h.Action, "no completion in the task history")
		assert.NotEqual(t, "DONE", h.NewStatus)
	}
	assert.Equal(t, "DEFERRED", history[len(history)-1].NewStatus)
}
