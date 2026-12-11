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
	"sort"
	"strings"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/orchestration/workflowdef"
	"github.com/teradata-labs/loom/pkg/shuttle"
)

// Reserved parameters the engine supplies to every tool call it makes, so a
// tool knows where it is running and what the state before it handed forward.
// The names are workflowdef's (the same values): a check of the definition
// reads them there.
const (
	ParamDir     = workflowdef.ParamDir
	ParamState   = workflowdef.ParamState
	ParamSignal  = workflowdef.ParamSignal
	ParamMessage = workflowdef.ParamMessage
	// ParamRun is the id of the run a state belongs to. Every conversation of a
	// run is named from it (<run>-<agent>), so a state that has to name one — to
	// say which conversation another seat should start from — can.
	ParamRun = workflowdef.ParamRun
)

// ForkVarPrefix names the run variable that tells a seat where to start from.
// `fork:<agent>` holds a session id; the agent's first turn in this run copies
// that conversation and continues it as its own. It is a variable, not a field
// of the spec, because the parent is only known at run time — it is a
// conversation some earlier state, or some earlier run, actually had.
//
// Embedder API: the engine reads it, and a host writes it through WithRunVars;
// no host in this repository does. TestAHostGivenForkSeatsTheAgentInACopyOfTheConversation
// pins the contract. It is workflowdef.ForkVarPrefix, the same value.
const ForkVarPrefix = workflowdef.ForkVarPrefix

// SessionVarPrefix names the run variable that seats an agent in a
// conversation that already exists. `session:<agent>` holds a session id; the
// agent takes every turn of this run there, as itself — not a copy. It is how a
// loop's manager is the agent that planned its work: the one the person talked
// to, still holding that conversation, and still the one they are connected to
// when the loop needs them.
//
// Embedder API: the engine reads it, and a host writes it through WithRunVars;
// no host in this repository does. The tests in seated_conversation_test.go pin
// the contract. It is workflowdef.SessionVarPrefix, the same value.
const SessionVarPrefix = workflowdef.SessionVarPrefix

// ToolExecutor runs a tool by name. It is deliberately the shape of
// shuttle.Executor.Execute: a state machine's tool state is the same
// invocation an agent makes, minus the model that asked for it.
//
// Going through this rather than shelling out directly is what keeps one idea
// of what is permitted. A second execution path would be invisible to the
// permission chain, unsandboxed and unaudited — fine in a test, a hole in
// production.
//
// What an executor returns decides how the engine reads a call that did not
// succeed (refusalOf). It matters for a tool state that routes on its status
// (route_on: status): a tool that ran and failed takes the state's `error`
// route, and a call that was not made must not. An executor says that the
// tool ran and failed with an error, or with a result whose Success is
// false. It says that the call was not made in one of these ways, and the
// engine reads no other:
//
//   - A tool it does not have: an error that wraps ErrNoAgentHasTool. An
//     executor can also implement HasTool(name string) bool and answer false
//     for the tool; the engine then refuses a machine that names the tool
//     before any state runs, and reads any error of a call to it as a
//     refusal.
//   - A call that needs a person's approval: a result with Success false and
//     Error.Code agent.ToolApprovalRequiredCode ("approval_required").
//   - A call that a permission or admission rule denied: a result with
//     Success false and Error.Code "permission_denied", the code that
//     shuttle.Executor gives.
//   - A call that stopped because ctx is done: any error or failed result,
//     returned when ctx.Err() is not nil.
//
// An error or a failed result with none of these marks is a tool that ran
// and failed. AgentTools, the executor of the hosts in this repository,
// keeps this contract. shuttle.Executor.Execute does not keep the first
// point: it returns an error with no mark for a tool it cannot find ("tool
// not found: ..."), so a host that gives it to the engine as it is must wrap
// it. A tool the host's policy does not allow needs nothing from the
// executor: the engine's own guard refuses it (ErrRemoteToolNotAllowed).
type ToolExecutor interface {
	Execute(ctx context.Context, toolName string, params map[string]interface{}) (*shuttle.Result, error)
}

// The three places a state machine calls a tool. Each is the name of the span
// the call is traced under.
const (
	// toolAsBody is a tool state's body.
	toolAsBody = "state_machine.tool"
	// toolAsHook is the side effect an edge fires before the move.
	toolAsHook = "state_machine.hook"
	// toolAsNext is the tool that computes an edge's destination.
	toolAsNext = "state_machine.next_tool"
)

// The two route keys of a tool state that routes on its status (route_on:
// status, runToolState): a call that succeeded takes okRoute, and a call
// that failed takes errorRoute. The engine gives them, for such a state
// only. On a tool state that routes on its signal, on an agent or delegate
// state, on an edge's hook and on a computed destination, `ok` and `error`
// are plain words. They are workflowdef's (the same values): the check of
// the definition reads them there.
const (
	okRoute    = workflowdef.StatusOKRoute
	errorRoute = workflowdef.StatusErrorRoute
)

// Metadata keys of a tool state's result (AgentResult.Metadata).
const (
	// reservedRouteKey holds the route key the engine gave the visit of a
	// state that routes on its status: okRoute or errorRoute. It is absent
	// when the word was read from the tool's output. Resume reads it
	// (ranBefore), so a walk taken up after the body ran does with the answer
	// what the unbroken walk does.
	reservedRouteKey = "reserved_route"
	// callFailedKey is "true" on the result of a call that failed and took
	// the errorRoute. The result's output is then the error text.
	callFailedKey = "call_failed"
)

// Why a tool state did not get an answer from its tool although the tool did
// not fail: the call was refused or stopped, or the engine itself could not
// make the call or keep its output. None of them is a failed call. Each word
// is the value of the span attribute tool.refusal (state.refusal for the two
// that are the engine's own) and of the log field "refusal".
const (
	// refusalStopped: the run's context is done. The run is being stopped.
	refusalStopped = "stopped"
	// refusalNoExecutor: the host gave the engine no ToolExecutor.
	refusalNoExecutor = "no_tool_executor"
	// refusalNotAllowed: the host's policy does not allow the tool
	// (ErrRemoteToolNotAllowed).
	refusalNotAllowed = "tool_not_allowed"
	// refusalUnknownTool: the executor has no such tool (ErrNoAgentHasTool, or
	// an executor that says so through HasTool).
	refusalUnknownTool = "unknown_tool"
	// refusalApproval: the call needs a person's approval
	// (agent.ToolApprovalRequiredCode).
	refusalApproval = "approval_required"
	// refusalDenied: the executor's permission checker or admission chain
	// denied the call (permissionDeniedCode).
	refusalDenied = "permission_denied"
	// refusalArgs: the engine could not resolve the tool's args (resolveArgs),
	// so it did not call the tool. The fault is the definition's or the
	// data's, not the tool's.
	refusalArgs = "args_unresolved"
	// refusalOutputTooLarge: the tool ran and succeeded, and the engine could
	// not keep its output in the state's output_var (keepOutput). The call
	// did not fail: a route that ran it again would run a call that
	// succeeded a second time.
	refusalOutputTooLarge = "output_too_large"
)

// permissionDeniedCode is the error code of the result that shuttle.Executor
// gives for a call its permission checker or its admission chain denied
// (Executor.admit). pkg/shuttle has no name for the code; pkg/luasandbox
// keeps the same copy (CodePermissionDenied). The rows of
// TestARefusedOrStoppedCallNeverTakesTheErrorRoute that deny a call run it
// through the executor itself, so a change of the code there fails here.
const permissionDeniedCode = "permission_denied"

// toolCall is how one call of runTool ended.
type toolCall struct {
	// output is what a call that succeeded produced, as text. runTool does
	// not read it for a signal: who reads one says so (runToolState for a
	// state that routes on its signal, resolveTransition for a computed
	// destination), and a state that routes on its status reads none.
	output string
	// failed says the call was made and failed: the tool reported failure, or
	// the executor returned an error for the call itself. runTool sets it
	// beside the error. It is false for a refusal, for a run that is being
	// stopped, and when the engine did not make the call (args it could not
	// resolve). It is a field, and not a type of the error, because the error
	// wraps what the executor returned: an executor that runs a workflow of
	// its own can return an error of that engine, and a search of the chain
	// would take that inner failure for this call's.
	failed bool
	// refusal is why a call that did not succeed is not a failed call (the
	// refusal* words); "" when the call succeeded or failed.
	refusal string
}

// refusalOf is why a tool call that did not succeed was refused or stopped,
// or "" when the call was made and failed. tools is the executor the call
// went to, name the tool, and result and err what the executor returned.
// runTool calls it.
//
// A refusal is told from a failure by how the hosts of this repository report
// it. The run's context is done. The error is ErrRemoteToolNotAllowed (the
// policy's guard) or ErrNoAgentHasTool (AgentTools), or the executor says it
// has no such tool (toolLister: agent.Agent.ExecuteTool returns an error
// with no sentinel for a tool that was removed after AgentTools chose its
// agent). The result's error code is agent.ToolApprovalRequiredCode or
// permissionDeniedCode; agent.Agent.ExecuteTool and shuttle.Executor return
// those refusals as results, not as errors. A tool whose own result carries
// one of the two codes is therefore taken as refused too, as
// pkg/agent/lua_host.go takes it: the engine has nothing else to read. An
// embedder's ToolExecutor is read by the same marks. Everything else is a
// failed call, which includes an error for a deadline of the tool's own
// while the run's context is live.
func refusalOf(ctx context.Context, tools ToolExecutor, name string, result *shuttle.Result, err error) string {
	if ctx.Err() != nil {
		return refusalStopped
	}
	if err != nil {
		switch {
		case errors.Is(err, ErrRemoteToolNotAllowed):
			return refusalNotAllowed
		case errors.Is(err, ErrNoAgentHasTool):
			return refusalUnknownTool
		}
		if lister, ok := tools.(toolLister); ok && !lister.HasTool(name) {
			return refusalUnknownTool
		}
		return ""
	}
	if result == nil || result.Success || result.Error == nil {
		return ""
	}
	switch result.Error.Code {
	case agent.ToolApprovalRequiredCode:
		return refusalApproval
	case permissionDeniedCode:
		return refusalDenied
	}
	return ""
}

// unsuccessful is the toolCall of a call that the executor did not answer
// with success: a refusal or a stopped run when refusalOf names one, and a
// failed call otherwise. runTool calls it for an error of the executor and
// for a result that reports failure.
func unsuccessful(ctx context.Context, tools ToolExecutor, name string, result *shuttle.Result, err error) toolCall {
	refusal := refusalOf(ctx, tools, name, result, err)
	return toolCall{failed: refusal == "", refusal: refusal}
}

// unsuccessfulResultWords is what the error of runTool says about a result
// that reports no success, between the tool's name and the result's own
// text. A call that was made and failed "reported failure". A call that the
// executor refused "was refused (<refusal>)", with the word of refusalOf
// (approval_required, permission_denied): the tool did not run, so it
// reported nothing, and a person who answers the park must see why a state
// with an `error` route did not take it. A call cut off because the run is
// being stopped "was stopped".
func unsuccessfulResultWords(call toolCall) string {
	switch call.refusal {
	case "":
		return "reported failure"
	case refusalStopped:
		return "was stopped"
	default:
		return fmt.Sprintf("was refused (%s)", call.refusal)
	}
}

// runTool invokes a tool state, an edge's hook or the tool that computes an
// edge's destination, and returns its output. A caller that routes on a
// signal reads it from that output exactly as an agent's is read, so a
// deterministic body is not a trusted one: an unexpected signal from a tool
// is unroutable in the same way.
//
// The tool's arguments are its params, each interpolated with the run's
// values, or its typed args (resolveArgs), beside the reserved parameters the
// engine supplies.
//
// A call that does not succeed returns an error: `state "S" tool "T" failed:
// ...` for an error of the executor, and `state "S" tool "T" reported
// failure: ...` (toolError) for a result that reports failure. A result
// that is a refusal reads `state "S" tool "T" was refused (<refusal>): ...`,
// and one of a run that is being stopped `... was stopped: ...`
// (unsuccessfulResultWords). Args that
// cannot be resolved return `state "S" tool "T": argument <path>: ...`; the
// tool is not called, and the call is the engine's own refusal (refusalArgs).
// The toolCall beside the error says which it was: a failed call (failed),
// or a refusal or a stopped run (refusal, refusalOf).
// Only runToolState reads the difference, for a state that routes on its
// status; for every other call an error is the step's.
//
// Every call is traced under the span its role names (toolAsBody, toolAsHook,
// toolAsNext), with the state, the tool, and for an edge the word that took
// it. A hook and a computed destination run between states, outside any
// state's span: without a span of their own, a commit that hung on an edge
// would show in a trace as time nobody spent. A call that was refused or
// stopped has the attribute tool.refusal; a call that failed has
// tool.call_failed.
func (e *StateMachineExecutor) runTool(ctx context.Context, role string, t *loomv1.ToolState, stateName, signal, message string, vars map[string]string) (call toolCall, err error) {
	ctx, span := e.orchestrator.tracer.StartSpan(ctx, role)
	defer e.orchestrator.tracer.EndSpan(span)
	if span != nil {
		span.SetAttribute("workflow.id", e.workflowID)
		span.SetAttribute("state.name", stateName)
		span.SetAttribute("tool.name", t.GetTool())
		if signal != "" {
			span.SetAttribute("edge.signal", signal)
		}
		defer func() {
			if err != nil {
				span.RecordError(err)
			}
			if call.refusal != "" {
				span.SetAttribute("tool.refusal", call.refusal)
			}
			if call.failed {
				span.SetAttribute("tool.call_failed", true)
			}
		}()
	}

	tools := e.tools(ctx)
	if tools == nil {
		return toolCall{refusal: refusalNoExecutor}, fmt.Errorf("state %q calls tool %q but no ToolExecutor is configured", stateName, t.GetTool())
	}

	reserved := map[string]string{
		ParamDir:     e.dir,
		ParamState:   stateName,
		ParamSignal:  signal,
		ParamMessage: message,
		ParamRun:     e.workflowID,
	}

	params := map[string]interface{}{}
	for k, v := range reserved {
		params[k] = v
	}
	// A tool's arguments interpolate against the run: where it is working, and
	// whatever it has worked out so far. Without this a command cannot name the
	// directory it is meant to act on, which is most of what a process does.
	for k, v := range t.GetParams() {
		params[k] = interpolateRun(v, reserved, vars)
	}
	// Typed arguments are resolved once, here. A definition gives params or
	// args (ValidateStateMachine), and a key of either that names a reserved
	// parameter replaces the engine's value, as it always has for params.
	if t.GetArgs() != nil {
		args, err := resolveArgs(t.GetArgs(), reserved, vars)
		if err != nil {
			// The tool is not called, so it did not fail: the engine
			// refuses the call itself.
			return toolCall{refusal: refusalArgs},
				fmt.Errorf("state %q tool %q: %w", stateName, t.GetTool(), err)
		}
		for k, v := range args {
			params[k] = v
		}
	}

	result, err := tools.Execute(ctx, t.GetTool(), params)
	if err != nil {
		return unsuccessful(ctx, tools, t.GetTool(), result, err),
			fmt.Errorf("state %q tool %q failed: %w", stateName, t.GetTool(), err)
	}
	if result != nil && !result.Success {
		call := unsuccessful(ctx, tools, t.GetTool(), result, nil)
		return call, fmt.Errorf("state %q tool %q %s: %s", stateName, t.GetTool(), unsuccessfulResultWords(call), toolError(result))
	}

	return toolCall{output: toolOutput(result)}, nil
}

// toolOutput is what a state produced, as text.
//
// A tool's result is not always the text it produced: a shell tool reports an
// envelope — exit code, stderr, working directory — with the command's own
// output inside it. Reading the envelope would make the signal the JSON of the
// wrapper, and every shell state would look like it emitted nothing usable.
// So the text a state produced is taken from the result's own output field
// when it has one, and only otherwise from the whole result.
func toolOutput(r *shuttle.Result) string {
	if r == nil || r.Data == nil {
		return ""
	}
	if s, ok := r.Data.(string); ok {
		return s
	}
	if m, ok := r.Data.(map[string]interface{}); ok {
		for _, field := range []string{"stdout", "output", "content", "text", "result"} {
			if v, ok := m[field].(string); ok && strings.TrimSpace(v) != "" {
				return v
			}
		}
	}
	if b, err := json.Marshal(r.Data); err == nil {
		return string(b)
	}
	return fmt.Sprintf("%v", r.Data)
}

// interpolateRun replaces {name} with the run's own values: the reserved ones
// the engine supplies, then anything the run has recorded for itself. A name
// the engine supplies is never taken from the run's variables.
//
// It reads the text once. A value that is put in is not read again, so a
// placeholder inside a value stays as it was written: a variable or a message
// is often a model's words, and a second reading would let those words pull in
// any other variable of the run. Reading once also makes the result the same
// on every call — a replacement per name, in map order, gave `{a}` with
// a="{b}" two different results from one run to the next.
//
// What is put in is put in as plain text. Nothing here quotes a value for the
// tool that receives it: a parameter that a tool hands to a shell carries
// whatever the variable holds.
func interpolateRun(value string, reserved, vars map[string]string) string {
	if !strings.Contains(value, "{") {
		return value
	}
	pairs := make([]string, 0, 2*(len(reserved)+len(vars)))
	for _, k := range sortedKeys(reserved) {
		pairs = append(pairs, "{"+k+"}", reserved[k])
	}
	for _, k := range sortedKeys(vars) {
		if _, engine := reserved[k]; engine {
			continue
		}
		pairs = append(pairs, "{"+k+"}", vars[k])
	}
	return strings.NewReplacer(pairs...).Replace(value)
}

// sortedKeys is a map's keys in order, so what is built from them is the same
// on every call.
func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// toolError is what a failed tool state parks with. A shell that exits non-zero
// says why on stderr; a park that keeps only the exit code sends whoever
// resumes it back to re-run the command just to read it.
func toolError(r *shuttle.Result) string {
	msg := "no error detail"
	if r.Error != nil {
		msg = r.Error.Message
	}
	if m, ok := r.Data.(map[string]interface{}); ok {
		for _, field := range []string{"stderr", "stdout"} {
			if v, ok := m[field].(string); ok && strings.TrimSpace(v) != "" {
				return msg + "\n" + field + ":\n" + tailOf(strings.TrimSpace(v), 1200)
			}
		}
	}
	return msg
}

// tailOf keeps the end of a text, where a failing command says what stopped it.
func tailOf(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return "…" + s[len(s)-n:]
}

// validateToolCoverage reports the first tool a pattern names that cannot run.
// A machine that names no tools needs no executor at all.
func validateToolCoverage(sm *loomv1.StateMachinePattern, exec ToolExecutor) error {
	if exec != nil {
		return nil
	}
	for name, st := range sm.GetStates() {
		if t := st.GetTool(); t != nil {
			return fmt.Errorf("state %q calls tool %q but no ToolExecutor is configured", name, t.GetTool())
		}
		for signal, tr := range st.GetRoute() {
			if t := tr.GetNextTool(); t != nil {
				return fmt.Errorf("state %q signal %q computes its destination with tool %q but no ToolExecutor is configured", name, signal, t.GetTool())
			}
			if t := tr.GetHook(); t != nil {
				return fmt.Errorf("state %q signal %q fires tool %q but no ToolExecutor is configured", name, signal, t.GetTool())
			}
		}
	}
	return nil
}
