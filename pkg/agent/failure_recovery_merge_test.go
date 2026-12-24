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

package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/memory"
	"github.com/teradata-labs/loom/pkg/types"
)

func TestFormatBatchFailureRecovery(t *testing.T) {
	batch := []frBatchHint{
		{Tool: "sql", Hints: []string{"quote the table name", "use LIMIT instead of TOP"}},
		{Tool: "sql", Hints: []string{"quote the table name"}}, // repeat
		{Tool: "http", Hints: []string{"send a JSON body", "retry with a longer timeout"}},
	}

	out := formatBatchFailureRecovery(batch, nil)
	assert.Contains(t, out, failureRecoveryHintMarker)
	assert.Contains(t, out, "not verified for this call")
	assert.Equal(t, 1, countOccurrences(out, "quote the table name"), "repeat dropped")
	assert.Equal(t, maxMergedFailureRecoveryHints, countOccurrences(out, "\n- "), "capped")
	assert.NotContains(t, out, "longer timeout", "fourth distinct remedy is over the cap")

	// A remedy that restates a lane lesson is dropped.
	out = formatBatchFailureRecovery(batch[:1], []string{"Always quote the table name in SQL"})
	assert.NotContains(t, out, "quote the table name")
	assert.Contains(t, out, "LIMIT")

	assert.Equal(t, "", formatBatchFailureRecovery(batch[:1], []string{"quote the table name; use LIMIT instead of TOP"}))
	assert.Equal(t, "", formatBatchFailureRecovery(nil, nil))
}

func TestDedupeProactiveHintsAndMerge(t *testing.T) {
	lane := "Relevant memories:\n- Always quote the table name in SQL"
	got := dedupeProactiveHints([]string{"quote the table name", "use LIMIT", "b one", "c two", "d three"}, lane)
	assert.NotContains(t, got, "quote the table name")
	assert.Len(t, got, maxMergedFailureRecoveryHints)

	m, p := mergeTurnNotes("lane", "pitfalls")
	assert.Equal(t, "lane\n\npitfalls", m)
	assert.Equal(t, "", p)
	m, p = mergeTurnNotes("", "pitfalls")
	assert.Equal(t, "", m)
	assert.Equal(t, "pitfalls", p)
}

func TestInjectBatchRecall_HintAloneIsStillDelivered(t *testing.T) {
	a := &Agent{}
	session := &types.Session{ID: "s1"}
	a.injectBatchRecall(context.Background(), session,
		[]string{"boom"}, []frBatchHint{{Tool: "sql", Hints: []string{"quote the table name"}}})

	msgs := session.GetMessages()
	require.Len(t, msgs, 1)
	assert.Equal(t, roleLessonReminder, msgs[0].Role)
	assert.Contains(t, msgs[0].Content, "<system-reminder>")
	assert.Contains(t, msgs[0].Content, failureRecoveryHintMarker)

	// No hints, no lane: nothing is added.
	session2 := &types.Session{ID: "s2"}
	a.injectBatchRecall(context.Background(), session2, []string{"boom"}, nil)
	assert.Empty(t, session2.GetMessages())
}

func countOccurrences(s, sub string) int {
	n := 0
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			n++
		}
	}
	return n
}

// The lane and failure-recovery deliver one reminder for one failed batch: the
// lane's lessons first, then the labelled remedies; a remedy that restates the
// lesson is dropped.
func TestInjectBatchRecall_LaneAndHintShareOneReminder(t *testing.T) {
	store := newTestGraphMemoryStore(t)
	ctx := context.Background()
	_, err := store.Remember(ctx, &memory.Memory{
		AgentID:       fleetLessonAgentID,
		Content:       "numeric overflow inserting CC_Number into an INTEGER column - declare the column BIGINT",
		MemoryType:    memory.MemoryTypeLesson,
		Source:        "lesson_mined",
		MemoryAgentID: "runner-4o-09",
		Salience:      0.9,
	})
	require.NoError(t, err)

	a := &Agent{
		graphMemoryStore:  store,
		config:            &Config{Name: "runner-4o-01"},
		graphMemoryConfig: &loomv1.GraphMemoryConfig{Enabled: true, FleetLessonSharing: true},
	}
	session := &types.Session{ID: "s-merge-1"}
	errText := "Error 2616: numeric overflow occurred during computation of CC_Number"

	a.injectBatchRecall(ctx, session, []string{errText}, []frBatchHint{{
		Tool: "sql",
		Hints: []string{
			"declare the column BIGINT for numeric overflow inserting CC_Number into an INTEGER column",
			"retry with a smaller batch",
		},
	}})

	msgs := session.GetMessages()
	require.Len(t, msgs, 1, "one reminder, not two")
	body := msgs[0].Content
	assert.Equal(t, roleLessonReminder, msgs[0].Role)
	assert.Contains(t, body, "matched to the error just hit")
	assert.Contains(t, body, failureRecoveryHintMarker)
	assert.Contains(t, body, "retry with a smaller batch")
	assert.Equal(t, 1, countOccurrences(body, "BIGINT"), "restated remedy dropped")
	assert.Less(t, strings.Index(body, "BIGINT"), strings.Index(body, failureRecoveryHintMarker), "lessons come first")
}
