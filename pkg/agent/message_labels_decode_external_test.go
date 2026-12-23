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
package agent_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/agent"
)

// A consumer outside pkg/agent reads a stored summary's joined label values
// with agent.SplitJoinedLabel — the exported inverse of the default label
// join's output format. Splitting the raw string on "," mangles every value
// that contains a comma, so the decoder is the only supported reader.
func TestSplitJoinedLabel_DecodesDefaultJoinOutput(t *testing.T) {
	// The exact shape a fold produces for two comma-containing values
	// (TestMessageLabels_DefaultJoinKeepsOpaqueValues pins the encoding).
	require.Equal(t, []string{"Doe, Jane", "Smith, John"},
		agent.SplitJoinedLabel(`Doe\, Jane,Smith\, John`))

	// A plain value without escapes round-trips to itself.
	require.Equal(t, []string{"confidential"}, agent.SplitJoinedLabel("confidential"))

	// Two plain values split on the unescaped comma.
	require.Equal(t, []string{"a", "b"}, agent.SplitJoinedLabel("a,b"))

	// Backslash-and-comma content survives its own escape.
	require.Equal(t, []string{`C:\dir, file`}, agent.SplitJoinedLabel(`C:\\dir\, file`))

	// JSON content comes back as one value.
	require.Equal(t, []string{`{"a":1,"b":2}`}, agent.SplitJoinedLabel(`{"a":1\,"b":2}`))
}
