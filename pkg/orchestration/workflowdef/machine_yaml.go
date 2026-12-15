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

package workflowdef

import (
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
)

// This file is the YAML loader of a state-machine spec. It reads every key it
// knows with the type the key has, and refuses what it does not read: a key
// it does not know (a misspelled `rout:` is not a route), and a value of
// another type (a quoted number is not a number). Each refusal names the
// path of the key in the file, for example `spec.states.CHECK.rout`. The
// loaders of the other patterns, in pkg/orchestration, are not strict in
// this way.
//
// It is the one loader of a state machine. pkg/orchestration calls
// LoadStateMachine for a workflow file (`looms workflow validate`, `looms
// workflow run`, a saved workflow that `looms serve` loads), and
// pkg/validation calls CheckStateMachineSpec (`looms validate`, and the
// weaver's create_workflow and update_workflow), so each of them refuses the
// same spec with the same message.

// specMap is one mapping of a state-machine spec, with the path of its place
// in the workflow file.
type specMap struct {
	path string
	m    map[string]interface{}
}

// specError is a refusal of the state-machine loader at a path of the file.
func specError(path, format string, args ...any) error {
	return fmt.Errorf("%w: %s: %s", ErrInvalidWorkflow, path, fmt.Sprintf(format, args...))
}

// at is the path of a key of s.
func (s specMap) at(key string) string { return s.path + "." + key }

// keys are the keys of s, sorted. The loader reads every mapping in this
// order, so a spec with more than one defect is refused for the same one each
// time, by every caller.
func (s specMap) keys() []string {
	keys := make([]string, 0, len(s.m))
	for key := range s.m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// only refuses a key of s that is not one of known. The keys are read in
// order, so the same file is refused for the same key each time.
func (s specMap) only(known ...string) error {
	return s.onlyListing(known)
}

// onlyListing refuses a key of s that is neither one of listed nor one of
// alsoRead, and names listed as the keys of the mapping. alsoRead are keys
// that the loader reads here so that a check after it can refuse them with
// a message of their own: they are not keys a person may write at this
// place, so the list of an unknown key's refusal leaves them out.
func (s specMap) onlyListing(listed []string, alsoRead ...string) error {
	for _, key := range s.keys() {
		if !slices.Contains(listed, key) && !slices.Contains(alsoRead, key) {
			sorted := append([]string(nil), listed...)
			sort.Strings(sorted)
			return specError(s.at(key), "unknown key; the keys here are %s", strings.Join(sorted, ", "))
		}
	}
	return nil
}

// value is the value of key and whether the file gives one. A key written
// with no value (YAML null) is a key that is not there.
func (s specMap) value(key string) (interface{}, bool) {
	v, ok := s.m[key]
	return v, ok && v != nil
}

// str reads a string; "" when the key is not there.
func (s specMap) str(key string) (string, error) {
	v, ok := s.value(key)
	if !ok {
		return "", nil
	}
	text, ok := v.(string)
	if !ok {
		return "", specError(s.at(key), "must be a string, got %s", describeYAML(v))
	}
	return text, nil
}

// boolean reads a YAML boolean; false when the key is not there.
func (s specMap) boolean(key string) (bool, error) {
	v, ok := s.value(key)
	if !ok {
		return false, nil
	}
	b, ok := v.(bool)
	if !ok {
		return false, specError(s.at(key), "must be true or false, got %s", describeYAML(v))
	}
	return b, nil
}

// integer reads a YAML integer; 0 when the key is not there. A quoted number
// is a string and is refused: read as 0 it would be the default, with nothing
// to say so. A float with no fraction is an integer (wholeNumber).
func (s specMap) integer(key string) (int32, error) {
	v, ok := s.value(key)
	if !ok {
		return 0, nil
	}
	if n, ok := wholeNumber(v); ok {
		return int32Of(n), nil
	}
	return 0, specError(s.at(key), "must be an integer, got %s", describeYAML(v))
}

// integer64 reads a YAML integer as an int64; 0 when the key is not there.
// It is integer for a key that the proto holds as an int64 (a wait state's
// seconds): the value is not capped at the int32 range, so a number above
// the key's own bound reaches the check that names that bound.
func (s specMap) integer64(key string) (int64, error) {
	v, ok := s.value(key)
	if !ok {
		return 0, nil
	}
	if n, ok := wholeNumber(v); ok {
		return n, nil
	}
	return 0, specError(s.at(key), "must be an integer, got %s", describeYAML(v))
}

// number reads a YAML number; 0 when the key is not there. A quoted number
// is refused: read as 0, a `max_cost_usd: "5"` would be no cost cap.
func (s specMap) number(key string) (float64, error) {
	v, ok := s.value(key)
	if !ok {
		return 0, nil
	}
	switch n := v.(type) {
	case float64:
		return n, nil
	case int:
		return float64(n), nil
	case int64:
		return float64(n), nil
	}
	return 0, specError(s.at(key), "must be a number, got %s", describeYAML(v))
}

// object reads a mapping; ok is false when the key is not there.
func (s specMap) object(key string) (specMap, bool, error) {
	v, ok := s.value(key)
	if !ok {
		return specMap{}, false, nil
	}
	m, ok := v.(map[string]interface{})
	if !ok {
		return specMap{}, false, specError(s.at(key), "must be a mapping, got %s", describeYAML(v))
	}
	return specMap{path: s.at(key), m: m}, true, nil
}

// words reads a list of words (state names, signals, variable names): each
// entry is a string, or a number or boolean that is taken as its text. A
// value that is not a list, and an entry that is a list or a mapping, are
// refused.
func (s specMap) words(key string) ([]string, error) {
	v, ok := s.value(key)
	if !ok {
		return nil, nil
	}
	list, ok := v.([]interface{})
	if !ok {
		return nil, specError(s.at(key), "must be a list, got %s", describeYAML(v))
	}
	out := make([]string, 0, len(list))
	for i, entry := range list {
		word, ok := scalarText(entry)
		if !ok {
			return nil, specError(fmt.Sprintf("%s[%d]", s.at(key), i), "must be a word, got %s", describeYAML(entry))
		}
		out = append(out, word)
	}
	return out, nil
}

// texts reads a mapping of name to a value that becomes a string (a tool's
// params, a delegate's vars): each value is a string, a number or a boolean.
// A value that is a list or a mapping is refused: as a string it would be
// Go's print of it.
func (s specMap) texts(key string) (map[string]string, bool, error) {
	obj, ok, err := s.object(key)
	if err != nil || !ok {
		return nil, false, err
	}
	out := make(map[string]string, len(obj.m))
	for _, name := range obj.keys() {
		v := obj.m[name]
		text, ok := scalarText(v)
		if !ok && v != nil {
			return nil, false, specError(obj.at(name), "must be a string, a number or a boolean, got %s", describeYAML(v))
		}
		out[name] = text
	}
	return out, true, nil
}

// scalarText is the text of a YAML scalar, and false for a list, a mapping
// or null.
func scalarText(v interface{}) (string, bool) {
	switch s := v.(type) {
	case string:
		return s, true
	case bool, int, int64, uint64, float64:
		return fmt.Sprint(s), true
	}
	return "", false
}

// describeYAML names the kind of a YAML value for a refusal, with the value
// when it is short.
func describeYAML(v interface{}) string {
	switch t := v.(type) {
	case nil:
		return "nothing"
	case string:
		return "the string " + strconv.Quote(t)
	case bool:
		return fmt.Sprintf("the boolean %v", t)
	case int, int64, uint64, float64:
		return fmt.Sprintf("the number %v", t)
	case []interface{}:
		return "a list"
	case map[string]interface{}:
		return "a mapping"
	case map[interface{}]interface{}:
		return "a mapping with a key that is not a string"
	}
	return fmt.Sprintf("a %T", v)
}

// The keys the loader reads at each level of a state-machine spec.
var (
	machineKeys = []string{"type", "entry_state", "states", "max_transitions", "max_cost_usd", "dir", "agent_dir",
		"logic_seat", "loopback_states", "bubble_signals", "signal_fields"}
	stateKeys = []string{"agent", "tool", "delegate", "wait", "terminal", "route", "vocab", "hitl_gate"}
	agentKeys = []string{"agent_id", "instructions", "session_key_suffix", "fork_of"}
	toolKeys  = []string{"name", "params", "args", "output_var", "route_on"}
	waitKeys  = []string{waitSecondsKey, waitUntilKey, waitFromVarKey}
	// edgeToolKeys are the keys of a hook and of a next_tool. bodyOnlyToolKeys
	// are the keys of a state's tool that an edge's tool does not have: the
	// loader reads them on an edge so that ValidateStateMachine refuses them
	// there by name, and does not list them for a key it does not know.
	edgeToolKeys     = []string{"name", "params", "args"}
	bodyOnlyToolKeys = []string{"output_var", "route_on"}
	delegateKeys     = []string{"workflow", "items_key", "dir_template", "step", "max_parallel", "min_budget_usd", "vars", "inherit"}
	edgeKeys         = []string{"next_state", "next_tool", "checkpoint", "enter", "hook", "dismiss"}
	gateKeys         = []string{"prompt_template", "request_type", "timeout_seconds", "revise_target_stage_id", "max_revisions", "on_timeout"}
)

// stalePromptKeys are the keys of an agent body that an earlier form of the
// spec had. They are refused by name, with the key to use.
var stalePromptKeys = []string{"mint_prompt", "resume_prompt"}

// ChildLoader reads a workflow of another type (a pipeline, a fork-join and
// so on) that is written into a delegate state. spec is the mapping under
// `workflow:`, with its own `type:`. The loaders of the other types are in
// pkg/orchestration, which gives LoadStateMachine its convertToProto.
type ChildLoader func(spec map[string]interface{}) (*loomv1.WorkflowPattern, error)

// LoadStateMachine converts the `spec:` mapping of a state-machine workflow
// file to the StateMachinePattern proto. Every refusal is an
// ErrInvalidWorkflow; a refusal of ValidateStateMachine is an
// ErrInvalidMachine too.
//
// The graph is checked here rather than at the first bad transition: a route
// naming a state that does not exist, or a machine with no way to finish, is
// an authoring mistake and should cost nothing to find. The loader refuses
// what only the YAML can show: a key it does not read, a value of the wrong
// type, a state with two bodies, an edge with both a destination and a tool,
// a delegate that names no workflow, a wait whose key is written with an
// empty value, and a signal_fields entry for a signal that no agent state
// can end with. Everything else the definition shows is
// ValidateStateMachine's, which the engine also calls.
//
// other reads a child of another type written into a delegate state. A child
// state machine written into a state is read by this loader. With a nil
// other, a child of another type is refused.
//
// pkg/orchestration calls it from its workflow loader
// (convertStateMachinePattern).
func LoadStateMachine(spec map[string]interface{}, other ChildLoader) (*loomv1.WorkflowPattern, error) {
	return loader{other: other}.convertStateMachineSpec(specMap{path: "spec", m: spec})
}

// CheckStateMachineSpec reports the first refusal that LoadStateMachine has
// for the `spec:` mapping of a state-machine workflow file, with the same
// error and the same text; nil when it has none. It is for a caller that
// checks a file and does not run it, and that cannot import
// pkg/orchestration: pkg/validation calls it.
//
// It does not read a child of another type that is written into a delegate
// state: the loaders of the other types are in pkg/orchestration. Such a
// child is accepted here whatever it holds, and LoadStateMachine refuses a
// defect of it when the file is loaded. A child state machine written into a
// state is checked whole.
func CheckStateMachineSpec(spec map[string]interface{}) error {
	notRead := func(map[string]interface{}) (*loomv1.WorkflowPattern, error) {
		return &loomv1.WorkflowPattern{}, nil
	}
	_, err := loader{other: notRead}.convertStateMachineSpec(specMap{path: "spec", m: spec})
	return err
}

// loader is one read of a state-machine spec.
type loader struct {
	// other reads a child of another type written into a delegate state.
	other ChildLoader
}

// convertStateMachineSpec reads a state-machine spec at a path of the file:
// `spec` for the workflow's own machine, and
// `spec.states.<STATE>.delegate.workflow` for a child machine written into a
// delegate state.
func (l loader) convertStateMachineSpec(spec specMap) (*loomv1.WorkflowPattern, error) {
	if err := spec.only(machineKeys...); err != nil {
		return nil, err
	}
	machine := &loomv1.StateMachinePattern{}
	var err error
	// A missing entry_state or states map is refused below, by
	// ValidateStateMachine, with the text the engine gives.
	if machine.EntryState, err = spec.str("entry_state"); err != nil {
		return nil, err
	}
	if machine.MaxTransitions, err = spec.integer("max_transitions"); err != nil {
		return nil, err
	}
	if machine.MaxCostUsd, err = spec.number("max_cost_usd"); err != nil {
		return nil, err
	}
	if machine.Dir, err = spec.str("dir"); err != nil {
		return nil, err
	}
	if machine.AgentDir, err = spec.str("agent_dir"); err != nil {
		return nil, err
	}
	seat, err := spec.str("logic_seat")
	if err != nil {
		return nil, err
	}
	machine.LogicSeat = strings.TrimSpace(seat)
	if machine.LoopbackStates, err = spec.words("loopback_states"); err != nil {
		return nil, err
	}
	if machine.BubbleSignals, err = lowerWords(spec, "bubble_signals"); err != nil {
		return nil, err
	}
	fields, hasFields, err := spec.object("signal_fields")
	if err != nil {
		return nil, err
	}
	if hasFields {
		machine.SignalFields = map[string]*loomv1.SignalFields{}
		for _, signal := range fields.keys() {
			if _, given := fields.value(signal); !given {
				return nil, specError(fields.at(signal), "must be a list, got nothing")
			}
			names, err := fields.words(signal)
			if err != nil {
				return nil, err
			}
			machine.SignalFields[strings.ToLower(signal)] = &loomv1.SignalFields{Fields: names}
		}
	}

	states, hasStates, err := spec.object("states")
	if err != nil {
		return nil, err
	}
	if hasStates {
		machine.States = make(map[string]*loomv1.WorkflowState, len(states.m))
		for _, name := range states.keys() {
			if _, given := states.value(name); !given {
				return nil, specError(states.at(name), "must be a mapping, got nothing")
			}
			raw, _, err := states.object(name)
			if err != nil {
				return nil, err
			}
			st, err := l.convertMachineState(name, raw)
			if err != nil {
				return nil, err
			}
			machine.States[name] = st
		}
	}

	// Everything the definition alone shows is checked by the function the
	// engine calls before any state runs, so `looms validate`, the weaver,
	// `looms workflow validate`, a dry run, a saved workflow that looms serve
	// loads and a run all refuse the same machine with the same error.
	if err := ValidateStateMachine(machine); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidWorkflow, err)
	}
	if hasFields {
		if err := checkSignalFieldsAreRead(fields, machine); err != nil {
			return nil, err
		}
	}

	return &loomv1.WorkflowPattern{
		Pattern: &loomv1.WorkflowPattern_StateMachine{StateMachine: machine},
	}, nil
}

// lowerWords is specMap.words with each word in lower case: signals are
// compared in lower case.
func lowerWords(s specMap, key string) ([]string, error) {
	out, err := s.words(key)
	for i := range out {
		out[i] = strings.ToLower(out[i])
	}
	return out, err
}

// convertMachineState reads one state of a state-machine spec. name is the
// state's name, for the refusals that name the state and not a key.
func (l loader) convertMachineState(name string, raw specMap) (*loomv1.WorkflowState, error) {
	if err := raw.only(stateKeys...); err != nil {
		return nil, err
	}
	st := &loomv1.WorkflowState{}
	var err error
	if st.Terminal, err = raw.boolean("terminal"); err != nil {
		return nil, err
	}

	bodies := 0
	agent, ok, err := raw.object("agent")
	if err != nil {
		return nil, err
	}
	if ok {
		bodies++
		// A state's instructions are one text. A spec still written with the
		// two-prompt keys is refused by name, so a stale file fails here
		// rather than walking with its text missing.
		for _, gone := range stalePromptKeys {
			if _, stale := agent.m[gone]; stale {
				return nil, fmt.Errorf("%w: state %q uses %q; a state's text is 'instructions'", ErrInvalidWorkflow, name, gone)
			}
		}
		if err := agent.only(agentKeys...); err != nil {
			return nil, err
		}
		// An agent body with no agent_id is refused by ValidateStateMachine.
		body := &loomv1.AgentState{}
		if body.AgentId, err = agent.str("agent_id"); err != nil {
			return nil, err
		}
		if body.Instructions, err = agent.str("instructions"); err != nil {
			return nil, err
		}
		if body.SessionKeySuffix, err = agent.str("session_key_suffix"); err != nil {
			return nil, err
		}
		if body.ForkOf, err = agent.str("fork_of"); err != nil {
			return nil, err
		}
		st.Body = &loomv1.WorkflowState_Agent{Agent: body}
	}
	tool, ok, err := raw.object("tool")
	if err != nil {
		return nil, err
	}
	if ok {
		bodies++
		body, err := parseToolState(tool, true)
		if err != nil {
			return nil, err
		}
		st.Body = &loomv1.WorkflowState_Tool{Tool: body}
	}
	delegate, ok, err := raw.object("delegate")
	if err != nil {
		return nil, err
	}
	if ok {
		bodies++
		body, err := l.convertDelegateState(name, delegate)
		if err != nil {
			return nil, err
		}
		st.Body = &loomv1.WorkflowState_Delegate{Delegate: body}
	}
	wait, ok, err := raw.object("wait")
	if err != nil {
		return nil, err
	}
	if ok {
		bodies++
		body, err := parseWaitState(wait)
		if err != nil {
			return nil, err
		}
		st.Body = &loomv1.WorkflowState_Wait{Wait: body}
	}
	// The message cannot hold two bodies, so the loader refuses them. A
	// state with no body that is not terminal is refused by
	// ValidateStateMachine.
	if bodies > 1 {
		return nil, fmt.Errorf("%w: state %q declares more than one body", ErrInvalidWorkflow, name)
	}

	if st.Vocab, err = lowerWords(raw, "vocab"); err != nil {
		return nil, err
	}

	gate, hasGate, err := raw.object("hitl_gate")
	if err != nil {
		return nil, err
	}
	if hasGate {
		if st.HitlGate, err = convertMachineGate(raw, gate); err != nil {
			return nil, err
		}
	}

	route, hasRoute, err := raw.object("route")
	if err != nil {
		return nil, err
	}
	if hasRoute {
		st.Route = make(map[string]*loomv1.Transition, len(route.m))
		for _, signal := range route.keys() {
			tr, err := parseTransition(route.at(signal), route.m[signal])
			if err != nil {
				return nil, err
			}
			st.Route[strings.ToLower(signal)] = tr
		}
	}
	return st, nil
}

// convertDelegateState reads a delegate body. A child is written into the
// state, or named: a name is found when the state runs, by whoever hosts the
// engine. A child written in is its own spec and follows the rules of its own
// type: a state machine is read by this loader, with its path; another
// pattern by that pattern's loader (l.other).
func (l loader) convertDelegateState(name string, raw specMap) (*loomv1.DelegateState, error) {
	if err := raw.only(delegateKeys...); err != nil {
		return nil, err
	}
	body := &loomv1.DelegateState{}
	switch wf, _ := raw.value("workflow"); child := wf.(type) {
	case map[string]interface{}:
		var (
			pattern *loomv1.WorkflowPattern
			err     error
		)
		switch kind, _ := child["type"].(string); {
		case kind == "state-machine":
			pattern, err = l.convertStateMachineSpec(specMap{path: raw.at("workflow"), m: child})
		case l.other != nil:
			pattern, err = l.other(child)
		default:
			err = specError(raw.at("workflow"), "is a workflow of another type, and this loader was given no reader for one")
		}
		if err != nil {
			return nil, fmt.Errorf("state %q delegated workflow: %w", name, err)
		}
		body.Workflow = pattern
	case string:
		body.WorkflowName = strings.TrimSpace(child)
	}
	if body.Workflow == nil && body.WorkflowName == "" {
		return nil, fmt.Errorf("%w: state %q delegates but names no workflow", ErrInvalidWorkflow, name)
	}
	var err error
	if body.ItemsKey, err = raw.str("items_key"); err != nil {
		return nil, err
	}
	if body.DirTemplate, err = raw.str("dir_template"); err != nil {
		return nil, err
	}
	if body.Step, err = raw.boolean("step"); err != nil {
		return nil, err
	}
	if body.MaxParallel, err = raw.integer("max_parallel"); err != nil {
		return nil, err
	}
	if body.MinBudgetUsd, err = raw.number("min_budget_usd"); err != nil {
		return nil, err
	}
	if vars, ok, err := raw.texts("vars"); err != nil {
		return nil, err
	} else if ok {
		body.Vars = vars
	}
	// The parent's variables its children are handed, by name.
	names, err := raw.words("inherit")
	if err != nil {
		return nil, err
	}
	for _, n := range names {
		if n = strings.TrimSpace(n); n != "" {
			body.Inherit = append(body.Inherit, n)
		}
	}
	return body, nil
}

// parseWaitState reads a wait body: `seconds`, `until` or `from_var`. Which
// of them a wait state may set, and what each may hold, is
// ValidateStateMachine's (checkWait). The loader refuses here what the
// message has no way to hold: a key that is written with the value the
// message reads as "not set" (`seconds: 0`, `until: ""`, `from_var: ""`).
// Left to the check, such a wait would be refused for having none of the
// three, or would pass with the key ignored beside another one.
func parseWaitState(raw specMap) (*loomv1.WaitState, error) {
	if err := raw.only(waitKeys...); err != nil {
		return nil, err
	}
	body := &loomv1.WaitState{}
	var err error
	if body.Seconds, err = raw.integer64(waitSecondsKey); err != nil {
		return nil, err
	}
	if _, given := raw.value(waitSecondsKey); given && body.Seconds == 0 {
		return nil, specError(raw.at(waitSecondsKey), "must be from 1 to %d (MaxWaitSeconds, ten years of 365 days), got 0", MaxWaitSeconds)
	}
	// A time that is not in quotes is a YAML timestamp, and not a string.
	// YAML takes more forms than RFC 3339 has (a date alone, a space for
	// the T), so it is not turned back into text: the refusal says to quote
	// it.
	if v, _ := raw.value(waitUntilKey); isYAMLTime(v) {
		return nil, specError(raw.at(waitUntilKey), "must be a time in RFC 3339 written in quotes, for example \"2027-01-31T09:00:00Z\"; without quotes YAML reads it as a date and not as text")
	}
	if body.Until, err = raw.str(waitUntilKey); err != nil {
		return nil, err
	}
	if _, given := raw.value(waitUntilKey); given && body.Until == "" {
		return nil, specError(raw.at(waitUntilKey), "must be a time in RFC 3339, for example 2027-01-31T09:00:00Z; it is empty")
	}
	if body.FromVar, err = raw.str(waitFromVarKey); err != nil {
		return nil, err
	}
	if _, given := raw.value(waitFromVarKey); given && body.FromVar == "" {
		return nil, specError(raw.at(waitFromVarKey), "must name a run variable; it is empty")
	}
	return body, nil
}

// isYAMLTime reports whether v is a value that YAML read as a timestamp: a
// date or a time written with no quotes.
func isYAMLTime(v interface{}) bool {
	_, ok := v.(time.Time)
	return ok
}

// convertMachineGate reads a state's hitl_gate. It checks the keys and their
// types here, with their paths, and gives the mapping to ParseHITLGate, the
// reader a pipeline's stage gate shares, for the values.
func convertMachineGate(state, gate specMap) (*loomv1.HITLGate, error) {
	if err := gate.only(gateKeys...); err != nil {
		return nil, err
	}
	for _, key := range []string{"prompt_template", "request_type", "revise_target_stage_id", "on_timeout"} {
		if _, err := gate.str(key); err != nil {
			return nil, err
		}
	}
	for _, key := range []string{"timeout_seconds", "max_revisions"} {
		if _, err := gate.integer(key); err != nil {
			return nil, err
		}
	}
	parsed, err := ParseHITLGate(state.m)
	if err != nil {
		return nil, specError(gate.path, "%s", err)
	}
	return parsed, nil
}

// parseTransition reads one edge, at its path. A bare string is the common
// case - the destination and nothing else - so it stays writable as one.
func parseTransition(path string, raw interface{}) (*loomv1.Transition, error) {
	if next, ok := raw.(string); ok {
		return &loomv1.Transition{Target: &loomv1.Transition_NextState{NextState: next}}, nil
	}
	m, ok := raw.(map[string]interface{})
	if !ok {
		return nil, specError(path, "must be a state name or a mapping, got %s", describeYAML(raw))
	}
	edge := specMap{path: path, m: m}
	if err := edge.only(edgeKeys...); err != nil {
		return nil, err
	}
	tr := &loomv1.Transition{}
	next, err := edge.str("next_state")
	if err != nil {
		return nil, err
	}
	computed, hasComputed, err := edge.object("next_tool")
	if err != nil {
		return nil, err
	}
	switch {
	case next != "" && hasComputed:
		return nil, specError(path, "names both a destination (next_state) and a tool to compute one (next_tool)")
	case next != "":
		tr.Target = &loomv1.Transition_NextState{NextState: next}
	case hasComputed:
		tool, err := parseToolState(computed, false)
		if err != nil {
			return nil, err
		}
		tr.Target = &loomv1.Transition_NextTool{NextTool: tool}
	default:
		// An edge with neither is refused by ValidateStateMachine, which
		// names the state and the signal.
	}
	if tr.Checkpoint, err = edge.boolean("checkpoint"); err != nil {
		return nil, err
	}
	if tr.Enter, err = edge.str("enter"); err != nil {
		return nil, err
	}
	hook, hasHook, err := edge.object("hook")
	if err != nil {
		return nil, err
	}
	if hasHook {
		if tr.Hook, err = parseToolState(hook, false); err != nil {
			return nil, err
		}
	}
	if tr.Dismiss, err = edge.words("dismiss"); err != nil {
		return nil, err
	}
	return tr, nil
}

// parseToolState reads a tool invocation (a tool state's body, an edge's hook
// or next_tool): a name, its arguments, as text (`params`) or with their
// types (`args`, argsOf), the variable that keeps its output (`output_var`)
// and what it routes on (`route_on`). A tool that gives both params and args,
// an output_var or a route_on on an edge's tool, an output_var that a state
// may not write and a route that route_on: status does not have are refused
// by ValidateStateMachine. An output_var written as an empty string, and a
// route_on that is not one of its two words, are refused here: the message
// has no way to hold them. So is a tool with a params key and an args key
// when its params are empty: the message cannot say that params was given.
//
// body says the tool is a state's body. For an edge's tool, a key the loader
// does not know is refused with the keys an edge's tool has (edgeToolKeys).
func parseToolState(raw specMap, body bool) (*loomv1.ToolState, error) {
	known, alsoRead := toolKeys, []string(nil)
	if !body {
		known, alsoRead = edgeToolKeys, bodyOnlyToolKeys
	}
	if err := raw.onlyListing(known, alsoRead...); err != nil {
		return nil, err
	}
	name, err := raw.str("name")
	if err != nil {
		return nil, err
	}
	if name == "" {
		return nil, specError(raw.at("name"), "a tool needs a name")
	}
	tool := &loomv1.ToolState{Tool: name, Params: map[string]string{}}
	params, ok, err := raw.texts("params")
	if err != nil {
		return nil, err
	}
	if ok {
		tool.Params = params
	}
	args, ok, err := raw.object("args")
	if err != nil {
		return nil, err
	}
	if ok {
		if tool.Args, err = argsOf(args); err != nil {
			return nil, err
		}
		// A params key with no entry is no params in the message, and
		// ValidateStateMachine could not see it beside args.
		if _, given := raw.value("params"); given && len(tool.Params) == 0 {
			return nil, specError(raw.path, "gives both params and args; a tool takes one of them")
		}
	}
	if tool.OutputVar, err = raw.str("output_var"); err != nil {
		return nil, err
	}
	if _, given := raw.value("output_var"); given && tool.OutputVar == "" {
		return nil, specError(raw.at("output_var"), "must name a run variable; it is empty")
	}
	if on, given := raw.value("route_on"); given {
		switch on {
		case RouteOnSignal:
			tool.RouteOn = loomv1.ToolRouteOn_TOOL_ROUTE_ON_SIGNAL
		case RouteOnStatus:
			tool.RouteOn = loomv1.ToolRouteOn_TOOL_ROUTE_ON_STATUS
		default:
			return nil, specError(raw.at("route_on"), "must be %s or %s, got %s", RouteOnSignal, RouteOnStatus, describeYAML(on))
		}
	}
	return tool, nil
}

// checkSignalFieldsAreRead refuses a signal_fields entry for a signal that no
// agent state of the machine can end with. The engine reads signal_fields only
// for the answer of an agent state (StateMachineExecutor.unusable), so such an
// entry is never read: the fields it asks for are never checked. An agent
// state can end with a signal that its route names or that is in its
// vocabulary (StateVocab, which adds `escalate`); an agent state with no route
// and no vocabulary can end with any signal. The manager's routes and words
// are the ones the engine gives it when it seats the machine (SeatRoutes).
// machine has passed ValidateStateMachine.
func checkSignalFieldsAreRead(fields specMap, machine *loomv1.StateMachinePattern) error {
	seatedMachine, err := SeatRoutes(machine, nil)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidWorkflow, err)
	}
	var agents []*loomv1.WorkflowState
	for _, st := range seatedMachine.GetStates() {
		if st.GetAgent() != nil {
			agents = append(agents, st)
		}
	}
next:
	for _, signal := range fields.keys() {
		word := NormalizeSignal(signal)
		for _, st := range agents {
			allowed := StateVocab(st)
			if _, routed := st.GetRoute()[word]; routed || len(allowed) == 0 || slices.Contains(allowed, word) {
				continue next
			}
		}
		return specError(fields.at(signal), "no agent state can end with the signal %q, so these fields are never checked; signal_fields is read for agent states only", word)
	}
	return nil
}
