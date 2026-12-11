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
	"regexp"
	"sort"
	"strings"

	"github.com/teradata-labs/loom/pkg/prompts"
)

// The keys of the text the state-machine engine sends to a model. Each text is
// in prompts/orchestration/state_machine.yaml under its key, and the Go text in
// engineTextDefaults is the fallback when no registry is set or the registry
// has no usable text for the key.
const (
	// TextSignalContract is the last part of an agent step's prompt: the
	// signals the step may end with.
	TextSignalContract = "orchestration.state_machine.signal_contract"
	// TextSignalFields is one line after the signal contract for each signal
	// that must carry payload fields.
	TextSignalFields = "orchestration.state_machine.signal_fields"
	// TextEscalateInstruction is the way out, added to an agent step's
	// instructions.
	TextEscalateInstruction = "orchestration.state_machine.escalate_instruction"
	// TextSendBack is the turn an agent step gets when its answer is sent back.
	TextSendBack = "orchestration.state_machine.send_back"
	// TextMessageInFlight carries the message that came with the move.
	TextMessageInFlight = "orchestration.state_machine.message_in_flight"
	// TextWorkingFolder says where the step's tools start.
	TextWorkingFolder = "orchestration.state_machine.working_folder"
	// TextStepMapHeader is the first line of the manager's step map.
	TextStepMapHeader = "orchestration.state_machine.step_map_header"
	// TextStepMapAgent and the other TextStepMap keys are the step map's lines,
	// one for each kind of step.
	TextStepMapAgent        = "orchestration.state_machine.step_map_agent"
	TextStepMapTerminal     = "orchestration.state_machine.step_map_terminal"
	TextStepMapChildReturns = "orchestration.state_machine.step_map_child_returns"
	TextStepMapPhase        = "orchestration.state_machine.step_map_phase"
	TextStepMapChild        = "orchestration.state_machine.step_map_child"
	TextStepMapToolNamed    = "orchestration.state_machine.step_map_tool_named"
	TextStepMapTool         = "orchestration.state_machine.step_map_tool"

	// TextRaisedFrom is the first line of an escalation as its hearer gets
	// it: the path down to the step that raised it.
	TextRaisedFrom = "orchestration.state_machine.raised_from"
	// TextCanEndWith says what the step that raised an escalation can end
	// with; TextCanEndWithOnlyEscalate is the line for a step with no words of
	// its own.
	TextCanEndWith             = "orchestration.state_machine.can_end_with"
	TextCanEndWithOnlyEscalate = "orchestration.state_machine.can_end_with_only_escalate"
	// TextManagerWordHere is the manager's word that sends the walk back to
	// one of its machine's own steps.
	TextManagerWordHere = "orchestration.state_machine.manager_word_here"
	// TextManagerWordBelow is the manager's word that sends the walk back to
	// the step below that raised the escalation, and to no other.
	TextManagerWordBelow = "orchestration.state_machine.manager_word_below"
	// TextItSaid carries what the step that raised an escalation said.
	TextItSaid = "orchestration.state_machine.it_said"
	// TextUnusableEscalation is the escalation of a step whose answer the loop
	// could not read twice; TextUnusableSaid adds what the step said.
	TextUnusableEscalation = "orchestration.state_machine.unusable_escalation"
	TextUnusableSaid       = "orchestration.state_machine.unusable_said"
	// TextCouldNotRun is the escalation of a step that could not run.
	TextCouldNotRun = "orchestration.state_machine.could_not_run"

	// The TextReason keys say why the loop cannot use an agent step's answer.
	// The reason goes into the send-back turn and the unusable-answer
	// escalation.
	TextReasonEmpty         = "orchestration.state_machine.reason_empty"
	TextReasonNotJSON       = "orchestration.state_machine.reason_not_json"
	TextReasonNoSignal      = "orchestration.state_machine.reason_no_signal"
	TextReasonNotAWord      = "orchestration.state_machine.reason_not_a_word"
	TextReasonNotAWordPlain = "orchestration.state_machine.reason_not_a_word_plain"
	TextReasonMissingFields = "orchestration.state_machine.reason_missing_fields"
)

// engineTextDefaults is the fallback text of each key. A test keeps the
// shipped registry file equal to it, so the two cannot drift.
var engineTextDefaults = map[string]string{
	TextSignalContract: "== SIGNAL CONTRACT ==\nYour reply MUST end with exactly one line: a JSON object whose \"signal\" is one of {{.signals}}. " +
		"Nothing after that line. A reply without it does not count as done.",
	TextSignalFields:        `With "{{.signal}}" the same object also carries: {{.fields}}.`,
	TextEscalateInstruction: `This step is {loom_state}. If you cannot do the work, say so, name this step, and end with {"signal":"escalate"}.`,
	TextSendBack: "Your response format or state is invalid.\nThe line: {{.line}}\nWhat is wrong with it: {{.reason}}\n" +
		"Your answer stands. Send it again in the expected format.",
	TextMessageInFlight:     "message in flight:\n{{.message}}",
	TextWorkingFolder:       "Working folder for this step: {{.dir}}",
	TextStepMapHeader:       "The loop's steps, in walk order. To send the loop to one, end with its word; what you say above the word is what that step reads:",
	TextStepMapAgent:        "- `{{.word}}` → {{.state}}: {{.purpose}}",
	TextStepMapTerminal:     "- {{.state}}: the loop ends here (not a step you can name)",
	TextStepMapChildReturns: "- `{{.word}}` → {{.state}}: runs a child loop for you, and comes back to you",
	TextStepMapPhase:        "- `{{.word}}` → {{.state}}: a phase; sent back after it stopped, it takes up at the step that stopped",
	TextStepMapChild:        "- {{.state}}: runs a child loop (not a step you can name)",
	TextStepMapToolNamed:    "- `{{.word}}` → {{.state}}: a fixed step the loop runs itself; sent back, it runs again",
	TextStepMapTool:         "- {{.state}}: a fixed step the loop runs itself (not a step you can name)",

	TextRaisedFrom:             "From: {{.path}}",
	TextCanEndWith:             "This step can end with: {{.ends}} · {{.escalate}} → you",
	TextCanEndWithOnlyEscalate: "This step can end with: {{.escalate}} → you",
	TextManagerWordHere:        "Your word `{{.word}}` sends the loop back to this step.",
	TextManagerWordBelow:       "Your word `{{.word}}` goes back to this step only. No other step runs until this one ends with its word.",
	TextItSaid:                 "It said:\n{{.said}}",
	TextUnusableEscalation: "{{.state}} ended twice with a response the loop could not read.\nThe line: {{.line}}\n" +
		"What is wrong with it: {{.reason}}",
	TextUnusableSaid: "What it said: {{.said}}",
	TextCouldNotRun:  "{{.state}} could not run: {{.cause}}",

	TextReasonEmpty:         "the answer is empty",
	TextReasonNotJSON:       "it is not valid JSON: {{.error}}",
	TextReasonNoSignal:      `it has no "signal"`,
	TextReasonNotAWord:      "{{.word}} is not a word this step can end with",
	TextReasonNotAWordPlain: "it is not a word this step can end with",
	TextReasonMissingFields: "{{.word}} came without {{.fields}}",
}

// EngineTextKeys returns every key the state-machine engine asks the prompt
// registry for. A host that ships its own registry can check that it has
// them all.
func EngineTextKeys() []string {
	keys := make([]string, 0, len(engineTextDefaults))
	for k := range engineTextDefaults {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// engineTextPlaceholder is a {{.name}} placeholder of an engine text.
var engineTextPlaceholder = regexp.MustCompile(`\{\{\.([a-zA-Z_][a-zA-Z0-9_]*)\}\}`)

// engineTexts renders the engine's text for one walk: from the registry when
// the orchestrator has one, else from engineTextDefaults. The zero value
// renders the defaults.
type engineTexts struct {
	ctx context.Context
	reg prompts.PromptRegistry
}

// texts is the engine text for a walk under ctx.
func (o *Orchestrator) texts(ctx context.Context) engineTexts {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return engineTexts{ctx: ctx, reg: o.prompts}
}

// render returns the text of key with vars put in.
//
// The registry is asked for the template with no variables, and the engine
// puts the values in itself, as plain text and in one pass. The registry's
// own interpolation escapes values for untrusted input: it turns new lines
// into spaces and quotes into entities, and that would change the signal
// contract's JSON list and every multi-line message. The values here are the
// engine's own (signal words, state names, folders) or text the engine
// already sent unchanged before the texts moved to the registry.
//
// A registry template that names a placeholder the engine does not fill, or
// that cannot be read, is not used: the fallback is. A value is not read
// again, so a value that holds "{{.x}}" stays as it is.
func (t engineTexts) render(key string, vars map[string]string) string {
	template := engineTextDefaults[key]
	if t.reg != nil {
		ctx := t.ctx
		if ctx == nil {
			ctx = context.Background()
		}
		if got, err := t.reg.Get(ctx, key, nil); err == nil && got != "" && fillsAll(got, vars) {
			template = got
		}
	}
	if len(vars) == 0 {
		return template
	}
	pairs := make([]string, 0, 2*len(vars))
	for _, k := range sortedKeys(vars) {
		pairs = append(pairs, "{{."+k+"}}", vars[k])
	}
	return strings.NewReplacer(pairs...).Replace(template)
}

// fillsAll reports whether every placeholder of a template is one vars fills,
// and the template has no other "{{".
func fillsAll(template string, vars map[string]string) bool {
	rest := engineTextPlaceholder.ReplaceAllStringFunc(template, func(p string) string {
		name := engineTextPlaceholder.FindStringSubmatch(p)[1]
		if _, ok := vars[name]; ok {
			return ""
		}
		return p
	})
	return !strings.Contains(rest, "{{")
}
