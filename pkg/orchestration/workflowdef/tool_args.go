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
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/types/known/structpb"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
)

// This file holds what a definition says about a tool invocation beyond its
// name and its params. For its typed arguments (ToolState.args): the keys of
// a variable binding, the check of the definition, and the reader of the
// YAML `args:` mapping. The engine resolves args at each call (resolveArgs in
// pkg/orchestration) and reads a binding with ArgBinding, so the check and
// the engine have one rule for what a binding is. For the variable that keeps
// its output (ToolState.output_var): the name (OutputVar) and the check of it
// (checkOutputVar). For what it routes on (ToolState.route_on): the words of
// the YAML key and the check of a route in status mode (checkStatusRoutes).

// The keys of a variable binding in a tool's args. A mapping with ArgVarKey
// is replaced, at the call, by the value of the run variable it names;
// ArgAsKey gives the type of that value.
const (
	ArgVarKey = "$var"
	ArgAsKey  = "$as"
)

// argKeyPrefix begins every key that args reserves. A mapping with a key
// that begins with it is a binding, or is refused.
const argKeyPrefix = "$"

// The words ArgAsKey takes. ArgAsString is the default.
const (
	// ArgAsString puts the variable's text in as a string.
	ArgAsString = "string"
	// ArgAsNumber reads the variable's text as a JSON number.
	ArgAsNumber = "number"
	// ArgAsBool reads the text `true` or `false`.
	ArgAsBool = "bool"
	// ArgAsJSON parses the variable's text as JSON: any JSON value.
	ArgAsJSON = "json"
)

// argAsWords are the words ArgAsKey takes, in the order a refusal lists them.
var argAsWords = []string{ArgAsString, ArgAsNumber, ArgAsBool, ArgAsJSON}

// MaxExactInteger is the largest magnitude of a number of a tool's args:
// 2^53 - 1 (9007199254740991), the largest integer that a float64 holds and
// that no other integer rounds to. A tool's args hold every number as a
// float64 (google.protobuf.Struct). The float64 2^53 can be what 2^53 + 1
// was rounded to (9007199254740993.0 and 9007199254740993e0 both read as
// 2^53), so a float64 of that size is not known to be the number that was
// written. A number beyond the bound is refused wherever args are read
// (ArgNumberProblem): by the YAML loader, by the definition check, and by
// the engine, which also refuses one that a binding reads from a variable.
// The rule is applied to the float64: a fraction is rounded first, as for
// any number, so 9007199254740991.4 is taken as 2^53 - 1. wholeNumber, for
// the engine's own integer keys, has its own bound (2^53).
const MaxExactInteger = 1<<53 - 1

// ArgNumberProblem is what is wrong with a number that a tool's args hold, or
// "" for a number a tool can be given. A number that is not finite is
// refused: JSON has none. A number whose magnitude is above MaxExactInteger
// is refused: every float64 of that size is a whole number, and the one that
// args hold may not be the one that was written. The check reads the number
// after it became a float64, so the bound is the largest integer that no
// other integer rounds to. YAML and JSON read an
// integer too large for an int64 as a float64, so 100000000000000000001
// arrives as 100000000000000000000, with nothing to say so. The refusal
// does not show the number: the float64 can be a rounded form of what was
// written (9007199254740993 arrives through JSON as 9007199254740992), and a
// number in the message that the author did not write sends the author, or
// the model that wrote the definition, to look for the wrong value. The
// loader's refusal of a YAML integer does show its digits (inexactArg): those
// are the digits of the file.
//
// The YAML loader (argOf), the definition check (checkArgValue) and the
// engine's resolver (resolveArg in pkg/orchestration) call it, so a
// definition that came through JSON is held to the rule the loader has.
func ArgNumberProblem(n float64) string {
	switch {
	case math.IsNaN(n) || math.IsInf(n, 0):
		return fmt.Sprintf("must be a finite number, got %v", n)
	case math.Abs(n) > MaxExactInteger:
		return inexactNumberProblem
	}
	return ""
}

// ArgBindingError is what is wrong with a mapping of a tool's args that has a
// key which begins with "$". Key is the key of the mapping the problem is at
// (ArgVarKey or ArgAsKey), or "" when it is the mapping as a whole. The
// definition check and the engine's resolver put the path of the mapping
// before it.
type ArgBindingError struct {
	Key     string
	Problem string
}

// Error is the problem, with its key when it has one.
func (e *ArgBindingError) Error() string {
	if e.Key == "" {
		return e.Problem
	}
	return e.Key + ": " + e.Problem
}

// At is the path the problem is at, for a mapping at path: the mapping's own
// path, or the path of the key the problem names.
func (e *ArgBindingError) At(path string) string {
	if e.Key == "" {
		return path
	}
	return ArgPath(path, e.Key)
}

// ArgBinding reads one mapping of a tool's args as a variable binding. bound
// is false when no key of the mapping begins with "$": the mapping is data,
// and name and as are empty. Otherwise the mapping is a binding: name is the
// run variable it names and as is the type of its value (ArgAsString when
// the mapping has no ArgAsKey). A mapping with such a key that is not a
// binding returns a problem: it has no ArgVarKey, its ArgVarKey is not a
// string or is empty after trimming, its ArgAsKey is not one of the four
// words, or it has a key other than these two.
//
// checkArgs (the definition check) and resolveArgs in pkg/orchestration (the
// engine, at each call) both call it.
func ArgBinding(fields map[string]*structpb.Value) (name, as string, bound bool, problem *ArgBindingError) {
	keys := make([]string, 0, len(fields))
	for key := range fields {
		keys = append(keys, key)
		if strings.HasPrefix(key, argKeyPrefix) {
			bound = true
		}
	}
	if !bound {
		return "", "", false, nil
	}
	sort.Strings(keys)

	variable, has := fields[ArgVarKey]
	if !has {
		return "", "", true, &ArgBindingError{Problem: fmt.Sprintf(
			"a mapping with a key that begins with %q binds a run variable and needs %q; it has %s",
			argKeyPrefix, ArgVarKey, quotedList(keys))}
	}
	for _, key := range keys {
		if key != ArgVarKey && key != ArgAsKey {
			return "", "", true, &ArgBindingError{Problem: fmt.Sprintf(
				"a variable binding takes %q and %q and nothing else; it also has %q", ArgVarKey, ArgAsKey, key)}
		}
	}
	text, isString := variable.GetKind().(*structpb.Value_StringValue)
	if !isString || strings.TrimSpace(text.StringValue) == "" {
		return "", "", true, &ArgBindingError{Key: ArgVarKey, Problem: "must be the name of a run variable, a string that is not empty"}
	}
	as = ArgAsString
	if kind, given := fields[ArgAsKey]; given {
		word, isString := kind.GetKind().(*structpb.Value_StringValue)
		if !isString || !containsWord(argAsWords, word.StringValue) {
			return "", "", true, &ArgBindingError{Key: ArgAsKey, Problem: fmt.Sprintf(
				"must be one of %s; got %s", strings.Join(argAsWords, ", "), describeArg(kind))}
		}
		as = word.StringValue
	}
	return text.StringValue, as, true, nil
}

// containsWord reports whether words has word.
func containsWord(words []string, word string) bool {
	for _, w := range words {
		if w == word {
			return true
		}
	}
	return false
}

// quotedList is the words in quotes, joined by commas.
func quotedList(words []string) string {
	quoted := make([]string, len(words))
	for i, word := range words {
		quoted[i] = strconv.Quote(word)
	}
	return strings.Join(quoted, ", ")
}

// describeArg names the kind of an args value for a refusal, with the value
// when it is a string.
func describeArg(v *structpb.Value) string {
	switch kind := v.GetKind().(type) {
	case *structpb.Value_StringValue:
		return "the string " + strconv.Quote(kind.StringValue)
	case *structpb.Value_NumberValue:
		return "a number"
	case *structpb.Value_BoolValue:
		return "a boolean"
	case *structpb.Value_ListValue:
		return "a list"
	case *structpb.Value_StructValue:
		return "a mapping"
	}
	return "nothing"
}

// ArgsTopLevelProblem is what is wrong with args whose top level has a key
// that begins with "$". The top level is the tool's parameters, by name, so
// it cannot be replaced by one variable. checkArgs and resolveArgs in
// pkg/orchestration give it.
const ArgsTopLevelProblem = "the top level of args is the tool's parameters and cannot be a variable binding; bind each argument"

// ArgPath is the path of the key of a mapping at path, as the refusals of
// args write it: `args.where.id`. checkArgs and resolveArgs in
// pkg/orchestration build their paths with it and with ArgIndexPath.
func ArgPath(path, key string) string { return path + "." + key }

// ArgIndexPath is the path of entry i of a list at path: `args.ids[2]`.
func ArgIndexPath(path string, i int) string { return fmt.Sprintf("%s[%d]", path, i) }

// checkToolCall refuses a tool invocation that its definition alone shows to
// be wrong. where names it in the refusal: `state "S" tool`, or `state "S"
// signal "w" hook` and `state "S" signal "w" next_tool` for an edge. body
// says the tool is a state's body, and not an edge's hook or computed
// destination. ValidateStateMachine calls it for every tool state's body,
// hook and computed destination.
//
// It refuses a tool that gives both params and args, an args mapping that
// breaks the "$" rule (checkArgs), an output_var on an edge's tool, and an
// output_var that a state's body may not write (checkOutputVar), and a
// route_on on an edge's tool or with a value the engine does not know. What
// route_on: status asks of the state's route is checkStatusRoutes's.
func checkToolCall(where string, t *loomv1.ToolState, body bool) error {
	if t == nil {
		return nil
	}
	// An args message with no field is still the args key: a tool that
	// writes it beside params gives both.
	if len(t.GetParams()) > 0 && t.GetArgs() != nil {
		return Defectf("%s gives both params and args; a tool takes one of them", where)
	}
	if err := checkArgs(where+" args", t.GetArgs()); err != nil {
		return err
	}
	if !body {
		if t.GetOutputVar() != "" {
			return Defectf("%s gives output_var; only the tool of a state's body keeps its output in a run variable", where)
		}
		if t.GetRouteOn() != loomv1.ToolRouteOn_TOOL_ROUTE_ON_UNSPECIFIED {
			return Defectf("%s gives route_on; only the tool of a state's body routes", where)
		}
		return nil
	}
	switch t.GetRouteOn() {
	case loomv1.ToolRouteOn_TOOL_ROUTE_ON_UNSPECIFIED, loomv1.ToolRouteOn_TOOL_ROUTE_ON_SIGNAL, loomv1.ToolRouteOn_TOOL_ROUTE_ON_STATUS:
	default:
		return Defectf("%s route_on: must be %s or %s, got the value %d", where, RouteOnSignal, RouteOnStatus, int32(t.GetRouteOn()))
	}
	return checkOutputVar(where, t.GetOutputVar())
}

// The words the YAML key `route_on` of a tool takes (ToolState.route_on).
const (
	// RouteOnSignal routes a tool state on the signal read from its output.
	// It is the default.
	RouteOnSignal = "signal"
	// RouteOnStatus routes a tool state on whether its call succeeded.
	RouteOnStatus = "status"
)

// The route keys of a tool state that routes on its status. The engine gives
// them (runToolState in pkg/orchestration): a call that succeeded takes
// StatusOKRoute, and a call that failed takes StatusErrorRoute.
const (
	StatusOKRoute    = "ok"
	StatusErrorRoute = "error"
)

// checkStatusRoutes refuses the route of a tool state name that routes on its
// status (route_on: status) and whose route is not what that mode has: the
// key StatusOKRoute, which is required, and the key StatusErrorRoute, which
// is optional. Any other key is refused: in this mode the engine never gives
// another word, so the edge could not be taken. It checks a state of any
// other kind, and a tool state that routes on its signal, for nothing.
// ValidateStateMachine calls it with the route as the definition has it,
// before a manager's routes are added (SeatRoutes).
func checkStatusRoutes(name string, st *loomv1.WorkflowState) error {
	if st.GetTool().GetRouteOn() != loomv1.ToolRouteOn_TOOL_ROUTE_ON_STATUS {
		return nil
	}
	keys := make([]string, 0, len(st.GetRoute()))
	for key := range st.GetRoute() {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if key != StatusOKRoute && key != StatusErrorRoute {
			return Defectf("state %q route.%s: a tool state with route_on: %s routes %q and %q and no other word",
				name, key, RouteOnStatus, StatusOKRoute, StatusErrorRoute)
		}
	}
	if _, has := st.GetRoute()[StatusOKRoute]; !has {
		return Defectf("state %q route: a tool state with route_on: %s needs the route %q", name, RouteOnStatus, StatusOKRoute)
	}
	return nil
}

// OutputVar is the run variable that keeps the output of a tool state's
// body: ToolState.output_var without its surrounding spaces, or "" when the
// state names none. checkOutputVar and the engine (runToolState in
// pkg/orchestration) read the name here, so both use the same one.
func OutputVar(t *loomv1.ToolState) string {
	return strings.TrimSpace(t.GetOutputVar())
}

// checkOutputVar refuses an output_var that a tool state's body may not
// write. The write is the engine's, and the engine would make it whatever
// the name is, so the names that mean something to the engine are refused
// here: a name that begins with EngineVarPrefix (the engine's notes on a
// walk), a reserved parameter name (the engine supplies those, and never
// reads them from a variable), and a name that begins with ForkVarPrefix or
// SessionVarPrefix (those seat an agent in a conversation). A name that is
// only spaces is refused: the key was given and names nothing.
func checkOutputVar(where, written string) error {
	if written == "" {
		return nil
	}
	name := strings.TrimSpace(written)
	switch {
	case name == "":
		return Defectf("%s output_var: must name a run variable; it is blank", where)
	case strings.HasPrefix(name, EngineVarPrefix):
		return Defectf("%s output_var %q: a name that begins with %q is the engine's own", where, name, EngineVarPrefix)
	case ReservedParam(name):
		return Defectf("%s output_var %q: is a name the engine supplies (%s)", where, name, strings.Join(reservedParams, ", "))
	case strings.HasPrefix(name, ForkVarPrefix), strings.HasPrefix(name, SessionVarPrefix):
		return Defectf("%s output_var %q: a name that begins with %q or %q seats an agent in a conversation", where, name, ForkVarPrefix, SessionVarPrefix)
	}
	return nil
}

// checkArgs refuses a tool's args that break the "$" rule: at any depth, a
// mapping with a key that begins with "$" must be a variable binding
// (ArgBinding). The top level is the tool's parameters, so it cannot be a
// binding itself. It also refuses a number that a tool cannot be given
// (ArgNumberProblem), at any depth. Each refusal names the path of the mapping, and the same
// args are refused for the same mapping each time: keys are read in order.
func checkArgs(path string, args *structpb.Struct) error {
	if args == nil {
		return nil
	}
	if _, _, bound, _ := ArgBinding(args.GetFields()); bound {
		return Defectf("%s: %s", path, ArgsTopLevelProblem)
	}
	return checkArgFields(path, args.GetFields())
}

// checkArgFields checks each value of a mapping of args, in key order.
func checkArgFields(path string, fields map[string]*structpb.Value) error {
	keys := make([]string, 0, len(fields))
	for key := range fields {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if err := checkArgValue(ArgPath(path, key), fields[key]); err != nil {
			return err
		}
	}
	return nil
}

// checkArgValue checks one value of args at path, and what is below it.
func checkArgValue(path string, v *structpb.Value) error {
	switch kind := v.GetKind().(type) {
	case *structpb.Value_StructValue:
		fields := kind.StructValue.GetFields()
		_, _, bound, problem := ArgBinding(fields)
		if problem != nil {
			return Defectf("%s: %s", problem.At(path), problem.Problem)
		}
		if bound {
			return nil
		}
		return checkArgFields(path, fields)
	case *structpb.Value_ListValue:
		for i, entry := range kind.ListValue.GetValues() {
			if err := checkArgValue(ArgIndexPath(path, i), entry); err != nil {
				return err
			}
		}
	case *structpb.Value_NumberValue:
		if problem := ArgNumberProblem(kind.NumberValue); problem != "" {
			return Defectf("%s: %s", path, problem)
		}
	}
	return nil
}

// argsOf reads the YAML `args:` mapping of a tool into the Struct that
// ToolState.args holds. args is data: the loader's unknown-key rule does not
// apply inside it. A value is a string, a number, a boolean, null, a list or
// a mapping with string keys; anything else is refused with its path (a
// mapping with a key that is not a string, a date that is not in quotes). A
// number beyond MaxExactInteger is refused, as an integer or as the float64
// that YAML makes of an integer too large for an int64: the Struct holds
// every number as a float64, which would give the tool another integer. The "$" rule is
// not checked here: ValidateStateMachine checks it for a definition from any
// source. parseToolState calls it.
func argsOf(args specMap) (*structpb.Struct, error) {
	out := &structpb.Struct{Fields: make(map[string]*structpb.Value, len(args.m))}
	for _, key := range args.keys() {
		v, err := argOf(args.at(key), args.m[key])
		if err != nil {
			return nil, err
		}
		out.Fields[key] = v
	}
	return out, nil
}

// argOf reads one YAML value of args at path.
func argOf(path string, v interface{}) (*structpb.Value, error) {
	switch value := v.(type) {
	case nil:
		return structpb.NewNullValue(), nil
	case string:
		if !utf8.ValidString(value) {
			return nil, specError(path, "must be text in UTF-8")
		}
		return structpb.NewStringValue(value), nil
	case bool:
		return structpb.NewBoolValue(value), nil
	case int:
		return exactArg(path, int64(value))
	case int64:
		return exactArg(path, value)
	case uint64:
		if value > MaxExactInteger {
			return nil, inexactArg(path, strconv.FormatUint(value, 10))
		}
		return structpb.NewNumberValue(float64(value)), nil
	case float64:
		if problem := ArgNumberProblem(value); problem != "" {
			return nil, specError(path, "%s", problem)
		}
		return structpb.NewNumberValue(value), nil
	case []interface{}:
		list := &structpb.ListValue{Values: make([]*structpb.Value, 0, len(value))}
		for i, entry := range value {
			item, err := argOf(ArgIndexPath(path, i), entry)
			if err != nil {
				return nil, err
			}
			list.Values = append(list.Values, item)
		}
		return structpb.NewListValue(list), nil
	case map[string]interface{}:
		inner, err := argsOf(specMap{path: path, m: value})
		if err != nil {
			return nil, err
		}
		return structpb.NewStructValue(inner), nil
	case time.Time:
		// YAML reads a date or a time that is not in quotes as a timestamp,
		// and the text the file had is gone.
		return nil, specError(path, "is a date or a time that is not in quotes; write it in quotes to give the tool that text")
	}
	return nil, specError(path, "must be a string, a number, a boolean, a list or a mapping, got %s", describeYAML(v))
}

// exactArg is the integer n of args as a number, or the refusal of an integer
// whose magnitude is beyond MaxExactInteger.
func exactArg(path string, n int64) (*structpb.Value, error) {
	if n > MaxExactInteger || n < -MaxExactInteger {
		return nil, inexactArg(path, strconv.FormatInt(n, 10))
	}
	return structpb.NewNumberValue(float64(n)), nil
}

// inexactArg is the loader's refusal of an integer that a float64 does not
// hold exactly.
func inexactArg(path, integer string) error {
	return specError(path, "%s", inexactIntegerProblem(integer))
}

// inexactIntegerProblem is what is wrong with an integer of args that YAML
// gave as an integer and whose magnitude is above MaxExactInteger. digits is
// the integer as the file has it, so the refusal shows what the author wrote.
func inexactIntegerProblem(digits string) string {
	return fmt.Sprintf("the integer %s is beyond what a number holds exactly (2^53 - 1 = %d); write it as a string", digits, int64(MaxExactInteger))
}

// inexactNumberProblem is what is wrong with a float64 of args whose
// magnitude is above MaxExactInteger: a literal such as 1e+20, an integer
// that was too large for an int64, or any number of a definition that came
// through JSON. It names no value (ArgNumberProblem says why).
var inexactNumberProblem = fmt.Sprintf("this number is beyond what a number holds exactly (2^53 - 1 = %d), and what args hold may not be the number that was written; write it as a string", int64(MaxExactInteger))
