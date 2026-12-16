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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/checkpoint"
)

// The name of the walk variable is defined in pkg/checkpoint, where a store
// reads it. It must stay one of the engine's own names: a run that is
// started with such a name is refused, and no state's output can write one,
// which is what keeps a walk id from being forged.
func TestWalkVarIsAnEngineName(t *testing.T) {
	require.True(t, strings.HasPrefix(walkVar, ownPrefix),
		"checkpoint.WalkVar (%q) must begin with the engine's prefix %q", walkVar, ownPrefix)
	ckpt := &loomv1.WorkflowCheckpoint{Vars: map[string]string{walkVar: "walk-1"}}
	assert.Equal(t, "walk-1", WalkID(ckpt), "the engine reads the walk id")
	assert.Equal(t, WalkID(ckpt), checkpoint.WalkID(ckpt), "a store reads the same walk id as the engine")
}

// A host's claim is on the stored copy of a checkpoint. The note that the
// run finished takes the place of that copy and must not carry the claim on:
// a claim with no end would stay on the note for ever.
func TestFinishedRecord_HasNoClaim(t *testing.T) {
	ckpt := &loomv1.WorkflowCheckpoint{
		CheckpointVersion: CheckpointVersion,
		WorkflowId:        "run-1",
		PatternType:       "state_machine",
		CreatedAtMs:       1000,
		Vars:              map[string]string{walkVar: "walk-1"},
		ResumeClaim:       &loomv1.ResumeClaim{Claimant: "host a, process 1", ClaimedAtMs: 2000},
	}
	record := FinishedRecord(ckpt, time.UnixMilli(5000))
	assert.Nil(t, record.GetResumeClaim(), "the note that a run finished carries no claim")
	assert.NotNil(t, ckpt.GetResumeClaim(), "FinishedRecord does not change the checkpoint it is given")
}
