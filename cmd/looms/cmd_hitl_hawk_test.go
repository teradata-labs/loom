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
//go:build hawk

package main

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// With observability.hawk_endpoint set, in a build with the tag hawk, the
// `looms hitl` commands trace to Hawk. The Hawk tracer keeps spans in a
// buffer and sends them on a timer, and only its Close sends what the
// buffer still holds. The commands did not close it: a command that ended
// before the first tick, which is every command, sent nothing. A command
// that returns now closes the tracer after its own span has ended.
func TestHitlListSendsItsSpanToHawkWhenItReturns(t *testing.T) {
	isolateWorkflowStorage(t)
	origDB, origUser, origSession, origAgent := hitlCLIDBPath, hitlUser, hitlSessionID, hitlAgentID
	t.Cleanup(func() { hitlCLIDBPath, hitlUser, hitlSessionID, hitlAgentID = origDB, origUser, origSession, origAgent })
	hitlCLIDBPath, hitlUser, hitlSessionID, hitlAgentID = filepath.Join(t.TempDir(), "hitl.db"), "", "", ""
	sink := newHawkSink(t)
	config.Observability.Enabled = true
	config.Observability.HawkEndpoint = sink.srv.URL

	out := captureStdout(t, func() { runHitlList(hitlListCmd, nil) })
	require.NotEmpty(t, out, "precondition: the command ran to its end and printed its answer")
	assert.Contains(t, sink.spans(), "cli.hitl.list", "the command's span reached Hawk when the command returned")
}
