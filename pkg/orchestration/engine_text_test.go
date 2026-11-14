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
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/prompts"
)

// shippedPrompts is the prompt registry in this repository's prompts/.
func shippedPrompts(t *testing.T) prompts.PromptRegistry {
	t.Helper()
	reg := prompts.NewFileRegistry(filepath.Join("..", "..", "prompts"))
	require.NoError(t, reg.Reload(context.Background()), "load the shipped prompts")
	return reg
}

// Every key the engine asks for is in the shipped registry, and its text is
// the Go fallback, so a missing or drifted file fails here.
func TestEngineTextsInTheShippedRegistry(t *testing.T) {
	reg := shippedPrompts(t)
	keys := EngineTextKeys()
	require.Len(t, keys, len(engineTextDefaults), "every default has a key")
	for _, key := range keys {
		t.Run(key, func(t *testing.T) {
			got, err := reg.Get(context.Background(), key, nil)
			require.NoError(t, err, "the shipped registry has %s", key)
			assert.Equal(t, engineTextDefaults[key], got, "the shipped text of %s is its Go fallback", key)
		})
	}
}

// oldLoopMap is withLoopMap as it was before its text moved to the registry,
// kept here as the expected output.
func oldLoopMap(prompt string, sm *loomv1.StateMachinePattern, seat string) string {
	const header = "\n\nThe loop's steps, in walk order. To send the loop to one, end with its word; what you say above the word is what that step reads:\n"
	var b strings.Builder
	b.WriteString(header)
	for _, name := range walkOrder(sm) {
		if name == seat {
			continue
		}
		st := sm.GetStates()[name]
		switch {
		case st.GetAgent() != nil:
			fmt.Fprintf(&b, "- `%s` → %s: %s\n", strings.ToLower(name), name, firstLineOf(st.GetAgent().GetInstructions()))
		case st.GetTerminal():
			fmt.Fprintf(&b, "- %s: the loop ends here (not a step you can name)\n", name)
		case st.GetDelegate() != nil && routedWord(sm.GetStates()[seat], name) != "" && onlyBackTo(st, seat):
			fmt.Fprintf(&b, "- `%s` → %s: runs a child loop for you, and comes back to you\n", routedWord(sm.GetStates()[seat], name), name)
		case st.GetDelegate() != nil && routedWord(sm.GetStates()[seat], name) != "":
			fmt.Fprintf(&b, "- `%s` → %s: a phase; sent back after it stopped, it takes up at the step that stopped\n", routedWord(sm.GetStates()[seat], name), name)
		case st.GetDelegate() != nil:
			fmt.Fprintf(&b, "- %s: runs a child loop (not a step you can name)\n", name)
		case st.GetTool() != nil && routedWord(sm.GetStates()[seat], name) != "":
			fmt.Fprintf(&b, "- `%s` → %s: a fixed step the loop runs itself; sent back, it runs again\n", routedWord(sm.GetStates()[seat], name), name)
		default:
			fmt.Fprintf(&b, "- %s: a fixed step the loop runs itself (not a step you can name)\n", name)
		}
	}
	return prompt + strings.TrimRight(b.String(), "\n")
}

// managedMachine has a manager and one step of each kind the step map names.
func managedMachine() *loomv1.StateMachinePattern {
	next := func(s string) *loomv1.Transition {
		return &loomv1.Transition{Target: &loomv1.Transition_NextState{NextState: s}}
	}
	child := &loomv1.WorkflowPattern{Pattern: &loomv1.WorkflowPattern_StateMachine{StateMachine: &loomv1.StateMachinePattern{
		EntryState: "C", States: map[string]*loomv1.WorkflowState{"C": {Terminal: true}}}}}
	return &loomv1.StateMachinePattern{
		EntryState: "WRITE",
		LogicSeat:  "LEAD",
		SignalFields: map[string]*loomv1.SignalFields{
			"blocked": {Fields: []string{"reason"}},
		},
		States: map[string]*loomv1.WorkflowState{
			"WRITE": {Body: &loomv1.WorkflowState_Agent{Agent: &loomv1.AgentState{AgentId: "w", Instructions: "Write the draft.\nMore."}},
				Vocab: []string{"done", "blocked"}, Route: map[string]*loomv1.Transition{"done": next("TEST"), "blocked": next("LEAD")}},
			"TEST":  {Body: &loomv1.WorkflowState_Tool{Tool: &loomv1.ToolState{Tool: "t"}}, Route: map[string]*loomv1.Transition{"ok": next("PHASE")}},
			"PHASE": {Body: &loomv1.WorkflowState_Delegate{Delegate: &loomv1.DelegateState{Workflow: child}}, Route: map[string]*loomv1.Transition{"done": next("HELP")}},
			"HELP":  {Body: &loomv1.WorkflowState_Delegate{Delegate: &loomv1.DelegateState{Workflow: child}}, Route: map[string]*loomv1.Transition{"done": next("LEAD")}},
			"LEAD":  {Body: &loomv1.WorkflowState_Agent{Agent: &loomv1.AgentState{AgentId: "lead", Instructions: "Lead."}}, Route: map[string]*loomv1.Transition{"finish": next("DONE")}},
			"DONE":  {Terminal: true},
		},
	}
}

// The texts rendered from the registry and from the fallback equal the
// strings the engine sent before they moved, for a fixed input.
func TestEngineTextsRenderTheOldStrings(t *testing.T) {
	sources := map[string]engineTexts{
		"fallback":          {},
		"shipped registry":  {ctx: context.Background(), reg: shippedPrompts(t)},
		"cancelled context": {ctx: canceledContext(), reg: shippedPrompts(t)},
	}
	sm := managedMachine()
	write := sm.GetStates()["WRITE"]
	for name, texts := range sources {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t,
				"\n\n== SIGNAL CONTRACT ==\nYour reply MUST end with exactly one line: a JSON object whose \"signal\" is one of [\"blocked\", \"done\", \"escalate\"]. "+
					"Nothing after that line. A reply without it does not count as done.\nWith \"blocked\" the same object also carries: [\"reason\"].",
				signalContractText(texts, sm, write), "the signal contract")
			assert.Equal(t,
				"do it\n\nThis step is {loom_state}. If you cannot do the work, say so, name this step, and end with {\"signal\":\"escalate\"}.",
				withTheWayOutText(write, "do it", texts), "the way out")
			assert.Equal(t,
				"Your response format or state is invalid.\nThe line: {\"signal\": \"nope\"}\nWhat is wrong with it: it is not a word\n"+
					"Your answer stands. Send it again in the expected format.",
				sendBackText(texts, `{"signal": "nope"}`, "it is not a word"), "the send-back turn")
			assert.Equal(t, "message in flight:\nline one\nline <two> & {{.dir}}",
				texts.render(TextMessageInFlight, map[string]string{"message": "line one\nline <two> & {{.dir}}"}),
				"a message is put in as it is, new lines, markup and braces included")
			assert.Equal(t, "Working folder for this step: /work/run-1",
				texts.render(TextWorkingFolder, map[string]string{"dir": "/work/run-1"}), "the working folder")

			seatedSM, err := seated(sm, nil, texts)
			require.NoError(t, err, "seat the machine")
			got := seatedSM.GetStates()["LEAD"].GetAgent().GetInstructions()
			want := oldLoopMap("Lead.", seatedSM, "LEAD")
			assert.Equal(t, want, got, "the manager's step map")
			for _, line := range []string{"- `write` → WRITE: Write the draft.", "- DONE: the loop ends here", "- `test` → TEST: a fixed step",
				"- `phase` → PHASE: a phase;", "- `help` → HELP: runs a child loop for you"} {
				assert.Contains(t, got, line, "the step map has the line of each kind")
			}
			assert.Equal(t, got, withLoopMap(got, seatedSM, "LEAD", texts), "the step map is added once")
		})
	}
}

// canceledContext is a context that is already cancelled. The registry read
// does not depend on it: a cancelled walk still renders its texts.
func canceledContext() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

// A registry text replaces the fallback; a registry text with a placeholder
// the engine does not fill is not used; a key the registry does not have
// falls back.
func TestEngineTextsUseTheRegistry(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "orchestration"), 0o750), "create the prompt directory")
	override := `---
name: orchestration
namespace: loom.state_machine
---
prompts:
  - id: working_folder
    content: |
      Work in {{.dir}} only.
  - id: send_back
    content: |
      Wrong: {{.line}} ({{.reason}}) {{.unknown}}
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "orchestration", "state_machine.yaml"), []byte(override), 0o600), "write the override")
	reg := prompts.NewFileRegistry(dir)
	require.NoError(t, reg.Reload(context.Background()), "load the override")
	texts := engineTexts{ctx: context.Background(), reg: reg}

	assert.Equal(t, "Work in /w only.", texts.render(TextWorkingFolder, map[string]string{"dir": "/w"}), "the registry's text is used")
	assert.Equal(t, invalidResponse("x", "y"), sendBackText(texts, "x", "y"), "a text with a placeholder the engine does not fill falls back")
	assert.Equal(t, engineTextDefaults[TextStepMapHeader], texts.render(TextStepMapHeader, nil), "a key the registry does not have falls back")

	orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Prompts: reg})
	assert.Equal(t, "Work in /w only.", orch.texts(context.Background()).render(TextWorkingFolder, map[string]string{"dir": "/w"}),
		"Config.Prompts reaches the engine")
	orch.SetPrompts(nil)
	assert.Equal(t, "Working folder for this step: /w", orch.texts(context.Background()).render(TextWorkingFolder, map[string]string{"dir": "/w"}),
		"SetPrompts(nil) restores the fallback")
}
