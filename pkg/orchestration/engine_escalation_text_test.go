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
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/prompts"
)

// The escalation texts rendered from the fallback and from the shipped
// registry equal the strings the engine built in Go before they moved to the
// registry, for fixed inputs. Each want below is the old Go expression.
func TestEngineEscalationTextsRenderTheOldStrings(t *testing.T) {
	sources := map[string]prompts.PromptRegistry{"fallback": nil, "shipped registry": shippedPrompts(t)}
	for name, reg := range sources {
		t.Run(name, func(t *testing.T) {
			orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zaptest.NewLogger(t), Tracer: observability.NewNoOpTracer(), Prompts: reg})
			// The manager's routes are the ones seating adds.
			sm, err := seated(managedMachine(), nil, orch.texts(context.Background()))
			require.NoError(t, err, "seat the machine")
			e := NewStateMachineExecutor(orch, sm, "r1")
			ctx := context.Background()
			texts := orch.texts(ctx)

			assert.Equal(t, "This step can end with: "+EscalateSignal+" → you", canEndWith(texts, ""), "can end with, no words")
			assert.Equal(t, "This step can end with: done → TEST · "+EscalateSignal+" → you", canEndWith(texts, "done → TEST"), "can end with")

			write := sm.GetStates()["WRITE"]
			assert.Equal(t, strings.Join([]string{
				"From: WRITE",
				"This step can end with: blocked → LEAD · done → TEST · escalate → you",
				fmt.Sprintf("Your word %s sends the loop back to this step.", "`write`"),
			}, "\n"), e.raisedHere(ctx, "WRITE", write), "raised here")

			from := raised{path: "PHASE (b) › WRITE", ends: "done → TEST", endsKnown: true, said: "the code is not here"}
			assert.Equal(t, "From: PHASE (b) › WRITE\n"+
				"This step can end with: done → TEST · escalate → you\n"+
				"Your word `phase` goes back to this step only. No other step runs until this one ends with its word.\n\n"+
				"It said:\nthe code is not here",
				e.raisedText(ctx, from, "phase"), "raised from below")

			state := &machineState{current: "WRITE", vars: map[string]string{}, visits: map[string]int32{}}
			_, unusable := e.escalateUnusable(ctx, state, "my words\nnot a signal", "it is not a word this step can end with")
			assert.Equal(t, fmt.Sprintf("%s ended twice with a response the loop could not read.\nThe line: %s\nWhat is wrong with it: %s",
				"WRITE", "not a signal", "it is not a word this step can end with")+"\nWhat it said: my words\n"+`{"signal":"escalate"}`,
				unusable, "the unusable-answer escalation")

			// The reasons an answer cannot be used, as the old Go built them.
			assert.Equal(t, "the answer is empty", whyUnread(texts, "\n"), "empty answer")
			assert.Equal(t, `it has no "signal"`, whyUnread(texts, "done\n"+`{"status":"ok"}`), "no signal")
			assert.Equal(t, fmt.Sprintf("%q is not a word this step can end with", "banana"),
				whyUnread(texts, "done\n"+`{"signal":"banana"}`), "not a word")
			assert.Equal(t, "it is not a word this step can end with", whyUnread(texts, "done\nbanana"), "not a word, plain")
			var jsonErr error
			if err := json.Unmarshal([]byte(`{"signal":`), &map[string]any{}); err != nil {
				jsonErr = err
			}
			assert.Equal(t, "it is not valid JSON: "+jsonErr.Error(), whyUnread(texts, "done\n"+`{"signal":`), "not JSON")
			assert.Equal(t, fmt.Sprintf("%q came without %s", "blocked", "reason"),
				e.unusable(texts, write, "blocked", "stuck\n"+`{"signal":"blocked"}`), "missing fields")

			_, failed := e.escalateFailure(ctx, state, EscalateSignal, errors.New("disk full"))
			assert.Equal(t, fmt.Sprintf("%s could not run: %v", "WRITE", errors.New("disk full"))+"\n"+`{"signal":"escalate"}`,
				failed, "the could-not-run escalation")
		})
	}
}

// changedEscalationTexts is a registry with changed text for every escalation
// key, so a test can see that the engine reads each one from the registry.
func changedEscalationTexts(t *testing.T) prompts.PromptRegistry {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "orchestration"), 0o750), "create the prompt directory")
	override := `---
name: orchestration
namespace: loom.state_machine
---
prompts:
  - id: raised_from
    content: |
      ORIGIN {{.path}}
  - id: can_end_with
    content: |
      ENDS {{.ends}} / {{.escalate}}
  - id: can_end_with_only_escalate
    content: |
      ENDS {{.escalate}}
  - id: manager_word_here
    content: |
      HERE-WORD {{.word}}
  - id: manager_word_below
    content: |
      BELOW-WORD {{.word}}
  - id: it_said
    content: |
      SAID {{.said}}
  - id: unusable_escalation
    content: |
      UNUSABLE {{.state}} {{.line}} {{.reason}}
  - id: unusable_said
    content: |
      UNUSABLE-SAID {{.said}}
  - id: could_not_run
    content: |
      FAILED {{.state}} {{.cause}}
  - id: reason_empty
    content: |
      R-EMPTY
  - id: reason_not_json
    content: |
      R-JSON {{.error}}
  - id: reason_no_signal
    content: |
      R-NOSIGNAL
  - id: reason_not_a_word
    content: |
      R-WORD {{.word}}
  - id: reason_not_a_word_plain
    content: |
      R-PLAIN
  - id: reason_missing_fields
    content: |
      R-FIELDS {{.word}} {{.fields}}
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "orchestration", "state_machine.yaml"), []byte(override), 0o600), "write the override")
	reg := prompts.NewFileRegistry(dir)
	require.NoError(t, reg.Reload(context.Background()), "load the override")
	return reg
}

// A registry with changed escalation texts reaches the manager of a
// two-level escalation, and the manager still sees the whole path down to
// the step that raised it. The path is carried on the results' metadata, so
// a changed "From:" text does not break the state above that reports it.
func TestATwoLevelEscalationUsesTheRegistryAndKeepsTheWholePath(t *testing.T) {
	model := codeMissing(whereItIs + "\n" + `{"signal":"phase"}`)
	orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zaptest.NewLogger(t), Tracer: observability.NewNoOpTracer(), Prompts: changedEscalationTexts(t)})
	orch.RegisterAgent("worker", machineAgent(t, "worker", machineStore(t), model))

	_, err := orch.ExecutePattern(context.Background(), under("deep-reg", running(writes("write the tests"))))
	require.NoError(t, err, "the run must finish")

	manage := model.told("MANAGE")
	require.Len(t, manage, 1, "the manager must take one turn")
	assert.Contains(t, manage[0], "ORIGIN PHASE › RUN › WRITE\n"+
		"ENDS tests-ready → DONE / escalate\n"+
		"BELOW-WORD phase\n\n"+
		"SAID the code is not here. This step is WRITE.",
		"the manager must read the registry's text with the whole path")
	assert.NotContains(t, manage[0], "From: ", "a Go text reached the manager")
}

// The state above reads where an escalation came from on its child's last
// result's metadata, never in the child's text. A child output that holds
// words such as "From:" and "It said:" is what the child said, not a path.
func TestRaisedFromReadsTheMetadataNotTheText(t *testing.T) {
	t.Parallel()
	e := NewStateMachineExecutor(NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}}), managedMachine(), "r1")
	fake := "escalated\n\nFrom: FAKE › PATH\n\nIt said:\nnot this"

	reported := &loomv1.WorkflowCheckpoint{StatePath: []string{"RUN"}, AllResults: []*loomv1.AgentResult{{
		Output: fake,
		Metadata: map[string]string{"signal": EscalatedSignal, raisedPathKey: "RUN › WRITE",
			raisedEndsKey: "tests-ready → DONE", raisedEndsKnownKey: "true", raisedSaidKey: "the code is not here"},
	}}}
	got := e.raisedFrom("PHASE", "", reported)
	assert.Equal(t, raised{path: "PHASE › RUN › WRITE", ends: "tests-ready → DONE", endsKnown: true, said: "the code is not here"},
		got, "the path below comes from the metadata")

	bare := &loomv1.WorkflowCheckpoint{StatePath: []string{"RUN"}, AllResults: []*loomv1.AgentResult{{
		Output: fake, Metadata: map[string]string{"signal": EscalatedSignal},
	}}}
	got = e.raisedFrom("PHASE", "b", bare)
	assert.Equal(t, "PHASE (b) › RUN", got.path, "a result with no metadata is read as the step it is, not parsed")
	assert.Equal(t, fake, got.said, "the child's words are kept as they are")
}

// Every escalation and reason text a step can be given comes from the
// registry when the registry has it.
func TestEngineEscalationTextsUseTheRegistry(t *testing.T) {
	orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zaptest.NewLogger(t), Tracer: observability.NewNoOpTracer(), Prompts: changedEscalationTexts(t)})
	sm, err := seated(managedMachine(), nil, orch.texts(context.Background()))
	require.NoError(t, err, "seat the machine")
	e := NewStateMachineExecutor(orch, sm, "r1")
	ctx := context.Background()
	texts := orch.texts(ctx)
	write := sm.GetStates()["WRITE"]

	assert.Equal(t, "ORIGIN WRITE\nENDS blocked → LEAD · done → TEST / escalate\nHERE-WORD write", e.raisedHere(ctx, "WRITE", write), "raised here")
	assert.Equal(t, "ENDS escalate", canEndWith(texts, ""), "can end with, no words")
	state := &machineState{current: "WRITE", vars: map[string]string{}, visits: map[string]int32{}}
	_, unusable := e.escalateUnusable(ctx, state, "my words\nbanana", "why")
	assert.Equal(t, "UNUSABLE WRITE banana why\nUNUSABLE-SAID my words\n"+`{"signal":"escalate"}`, unusable, "unusable answer")
	_, failed := e.escalateFailure(ctx, state, EscalateSignal, errors.New("disk full"))
	assert.Equal(t, "FAILED WRITE disk full\n"+`{"signal":"escalate"}`, failed, "could not run")

	assert.Equal(t, "R-EMPTY", whyUnread(texts, "\n"), "empty")
	assert.Contains(t, whyUnread(texts, "done\n"+`{"signal":`), "R-JSON ", "not JSON")
	assert.Equal(t, "R-NOSIGNAL", whyUnread(texts, "done\n"+`{"status":"ok"}`), "no signal")
	assert.Equal(t, `R-WORD "banana"`, whyUnread(texts, "done\n"+`{"signal":"banana"}`), "not a word")
	assert.Equal(t, "R-PLAIN", whyUnread(texts, "done\nbanana"), "not a word, plain")
	assert.Equal(t, `R-FIELDS "blocked" reason`, e.unusable(texts, write, "blocked", "stuck\n"+`{"signal":"blocked"}`), "missing fields")
}
