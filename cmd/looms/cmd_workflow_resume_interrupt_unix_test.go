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

//go:build unix

package main

import (
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An interrupt (Ctrl-C) of a resume that holds its run ends the run and
// takes the claim off: the command returns with the run's context error,
// the stored checkpoint has no claim, and the same checkpoint is resumed
// with no flag. Without the handler the process would end at once and leave
// a claim that holds until the command's deadline.
//
// The signal goes to this test process. The test takes interrupts itself
// first, so that a missing handler in the command fails the test and does
// not end the test binary.
func TestResume_AnInterruptEndsTheRunAndReleasesItsClaim(t *testing.T) {
	resumeClaimSetup(t)
	workflowPath, _ := markMachine(t, true)
	dir := t.TempDir()
	first, second := filepath.Join(dir, "first.checkpoint.pb"), filepath.Join(dir, "second.checkpoint.pb")
	pattern := runUntilPark(t, workflowPath, first)
	firstCkpt, err := readCheckpointFile(first)
	require.NoError(t, err, "read the first checkpoint")
	workflowID := firstCkpt.GetWorkflowId()
	workflowSuspendTo = second

	own := make(chan os.Signal, 1)
	signal.Notify(own, os.Interrupt)
	defer signal.Stop(own)

	held := holdResume(t, workflowPath, pattern, first)
	require.True(t, held.inside, "precondition: the resume is inside its run; it ended with: %v", held.err)
	require.NotNil(t, storedRecord(t, workflowID).GetResumeClaim(), "precondition: the held resume has claimed the run")

	require.NoError(t, syscall.Kill(syscall.Getpid(), syscall.SIGINT), "send the interrupt")
	select {
	case <-held.done:
	case <-time.After(time.Minute):
		t.Fatal("the interrupted resume did not end within a minute: the interrupt did not end the run")
	}
	require.ErrorContains(t, held.err, "context canceled", "the run ended with its context")
	assert.NoFileExists(t, second, "an interrupted resume wrote no checkpoint")
	stored := storedRecord(t, workflowID)
	require.NotNil(t, stored, "the stored checkpoint must still be there")
	assert.Nil(t, stored.GetResumeClaim(), "an interrupted resume must release its claim")

	out, err := resumeApproved(t, workflowPath, pattern, first, "", second)
	require.NoError(t, err, "the same checkpoint must be resumable after an interrupt, with no flag")
	assert.Contains(t, out, "WORKFLOW PARKED", "the run parks at its second gate")
}
