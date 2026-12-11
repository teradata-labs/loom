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
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
	"google.golang.org/protobuf/proto"

	"github.com/teradata-labs/loom/pkg/observability"
)

// --- A list entry that names no usable value ---------------------------------

// A JSON null is an absent field, and an object or array is refused: their
// Go text ("<nil>", "map[]") would name a child or a folder.
func TestParseList_AnEntryWithANullOrNestedFieldIsNotTakenAsText(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		raw      string
		wantItem string
		wantDir  string
		wantVar  map[string]string
		wantErr  string
	}{
		{name: "null item", raw: `[{"item":null}]`, wantErr: `the entry has no "item"`},
		{name: "null dir", raw: `[{"item":"a","dir":null}]`, wantItem: "a"},
		{name: "object item", raw: `[{"item":{}}]`, wantErr: `"item" is an object or an array`},
		{name: "array dir", raw: `[{"item":"a","dir":["x"]}]`, wantErr: `"dir" is an object or an array`},
		{name: "boolean item", raw: `[{"item":true}]`, wantErr: `"item" is true or false`},
		{name: "number dir", raw: `[{"item":"a","dir":7}]`, wantErr: `"dir" is a number`},
		{name: "number item keeps its text", raw: `[{"item":12345678901234567890}]`, wantItem: "12345678901234567890"},
		{name: "null constant is left out", raw: `[{"item":"a","env":null,"fast":true}]`, wantItem: "a", wantVar: map[string]string{"fast": "true"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := parseList(tc.raw)
			if tc.wantErr != "" {
				require.Error(t, err, "parseList(%q) must refuse", tc.raw)
				assert.ErrorContains(t, err, tc.wantErr, "the refusal says what is wrong")
				return
			}
			require.NoError(t, err, "parseList(%q)", tc.raw)
			require.Len(t, got, 1, "one entry")
			assert.Equal(t, tc.wantItem, got[0].Item, "the item")
			assert.Equal(t, tc.wantDir, got[0].Dir, "the folder")
			if tc.wantVar != nil {
				assert.Equal(t, tc.wantVar, got[0].Vars, "the constants")
			}
		})
	}
}

// --- firstLineOf cuts on a rune boundary -------------------------------------

// A line longer than firstLineMax bytes with a multibyte character across
// the cut is cut before that character, so the text stays valid UTF-8.
func TestFirstLineOfCutsOnARuneBoundary(t *testing.T) {
	t.Parallel()
	for _, lead := range []int{0, 1, 2} {
		line := strings.Repeat("a", 139-lead) + strings.Repeat("é", 10)
		require.Greater(t, len(line), firstLineMax, "precondition: the line is longer than the cut")
		got := firstLineOf(line)
		assert.True(t, utf8.ValidString(got), "the cut line must be valid UTF-8 (lead %d): %q", lead, got)
		assert.True(t, strings.HasSuffix(got, "…"), "a cut line ends with an ellipsis")
		assert.LessOrEqual(t, len(strings.TrimSuffix(got, "…")), firstLineMax, "the cut keeps at most firstLineMax bytes")
	}
	assert.Equal(t, "short", firstLineOf("\n  short\nnext"), "a short line is kept whole")
}

// A list entry that cannot be used parks the run with the refusal in the
// checkpoint's error. With a multibyte character across the cut, the
// checkpoint must still marshal: a park that cannot be stored cannot be
// resumed.
func TestAListRefusalWithMultibyteTextParksWithACheckpointThatMarshals(t *testing.T) {
	t.Parallel()
	list := `[["a` + strings.Repeat("é", 100) + `"]]`
	tools := newListTools(`{"signal": "listed", "repos": ` + list + `}`)
	orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zaptest.NewLogger(t),
		Tracer: observability.NewNoOpTracer(), ToolExecutor: tools})
	_, err := orch.ExecutePattern(context.Background(), listPattern(false))
	var parked *WorkflowSuspended
	require.True(t, errors.As(err, &parked), "the refused list parks the run: %v", err)
	assert.True(t, utf8.ValidString(parked.Checkpoint.GetError()), "the checkpoint's error must be valid UTF-8")
	_, merr := proto.Marshal(parked.Checkpoint)
	assert.NoError(t, merr, "the checkpoint must marshal")
}
