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
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"

	"google.golang.org/protobuf/types/known/structpb"

	"github.com/teradata-labs/loom/pkg/orchestration/workflowdef"
)

// This file resolves a tool's typed arguments (ToolState.args) for one call.
// What a definition may write in args, and the check of it, are in
// pkg/orchestration/workflowdef (tool_args.go).

// argError is why a tool's args could not be resolved for a call: the path of
// the argument, and what is wrong. It names the variable and never its value:
// a variable is often a model's words or a tool's rows, and the message goes
// to a log, a checkpoint and the next state.
type argError struct {
	path   string
	reason string
}

// Error is `argument <path>: <reason>`.
func (e *argError) Error() string { return "argument " + e.path + ": " + e.reason }

// resolveArgs resolves a tool's args for one call, into the parameters the
// ToolExecutor takes. reserved are the names the engine supplies and vars the
// run's variables, as for interpolateRun. runTool calls it once per call,
// before the tool is called.
//
//   - A string is read with interpolateRun, exactly as a params value is: one
//     reading, and a value that is put in is not read again.
//   - A mapping that is a variable binding (workflowdef.ArgBinding: it has
//     "$var") is replaced by the value of the variable it names. A reserved
//     name wins over a run variable of the same name, as in interpolateRun.
//     The value is put in whole, with the type "$as" gives, and is never read
//     for placeholders or for bindings.
//   - A number, a boolean, null, a list and any other mapping pass through. A
//     key is never interpolated. A number that a tool cannot be given
//     (workflowdef.ArgNumberProblem) is refused, as the definition check
//     refuses it.
//
// The result holds no binding of the definition: each is replaced, or the
// call fails. It fails, with an *argError, when a binding names a variable
// the run does not have, when a value does not convert to its type, and for
// a mapping that the definition check refuses (ValidateStateMachine refuses
// it before any state runs; it is refused here too, so that such a mapping
// never reaches a tool as data). The same args fail for the same argument
// each time: keys are read in order.
func resolveArgs(args *structpb.Struct, reserved, vars map[string]string) (map[string]interface{}, error) {
	if _, _, bound, _ := workflowdef.ArgBinding(args.GetFields()); bound {
		return nil, &argError{path: argsPath, reason: workflowdef.ArgsTopLevelProblem}
	}
	return resolveArgFields(argsPath, args.GetFields(), reserved, vars)
}

// argsPath is the path of a tool's args, before the path of an argument.
const argsPath = "args"

// resolveArgFields resolves each value of a mapping of args, in key order.
func resolveArgFields(path string, fields map[string]*structpb.Value, reserved, vars map[string]string) (map[string]interface{}, error) {
	keys := make([]string, 0, len(fields))
	for key := range fields {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	out := make(map[string]interface{}, len(fields))
	for _, key := range keys {
		value, err := resolveArg(workflowdef.ArgPath(path, key), fields[key], reserved, vars)
		if err != nil {
			return nil, err
		}
		out[key] = value
	}
	return out, nil
}

// resolveArg resolves one value of args at path, and what is below it.
func resolveArg(path string, v *structpb.Value, reserved, vars map[string]string) (interface{}, error) {
	switch kind := v.GetKind().(type) {
	case *structpb.Value_StringValue:
		return interpolateRun(kind.StringValue, reserved, vars), nil
	case *structpb.Value_NumberValue:
		if problem := workflowdef.ArgNumberProblem(kind.NumberValue); problem != "" {
			return nil, &argError{path: path, reason: problem}
		}
		return kind.NumberValue, nil
	case *structpb.Value_BoolValue:
		return kind.BoolValue, nil
	case *structpb.Value_ListValue:
		values := kind.ListValue.GetValues()
		out := make([]interface{}, 0, len(values))
		for i, entry := range values {
			value, err := resolveArg(workflowdef.ArgIndexPath(path, i), entry, reserved, vars)
			if err != nil {
				return nil, err
			}
			out = append(out, value)
		}
		return out, nil
	case *structpb.Value_StructValue:
		fields := kind.StructValue.GetFields()
		name, as, bound, problem := workflowdef.ArgBinding(fields)
		if problem != nil {
			return nil, &argError{path: problem.At(path), reason: problem.Problem}
		}
		if bound {
			return bindArg(path, name, as, reserved, vars)
		}
		return resolveArgFields(path, fields, reserved, vars)
	}
	// Null, and a value with no kind.
	return nil, nil
}

// bindArg is the value of the run variable name, with the type as gives
// (workflowdef.ArgAs*), for the binding at path. A reserved name is taken
// from reserved and never from vars, as interpolateRun does.
func bindArg(path, name, as string, reserved, vars map[string]string) (interface{}, error) {
	text, has := reserved[name]
	if !has {
		text, has = vars[name]
	}
	if !has {
		return nil, &argError{path: path, reason: fmt.Sprintf("the run has no variable %q", name)}
	}
	switch as {
	case workflowdef.ArgAsNumber:
		value, err := jsonValue(text)
		if err != nil {
			return nil, &argError{path: path, reason: fmt.Sprintf("the variable %q does not convert to a number: %s", name, err)}
		}
		number, isNumber := value.(float64)
		if !isNumber {
			return nil, &argError{path: path, reason: fmt.Sprintf("the variable %q does not convert to a number: it is not a number", name)}
		}
		return number, nil
	case workflowdef.ArgAsBool:
		switch strings.TrimSpace(text) {
		case "true":
			return true, nil
		case "false":
			return false, nil
		}
		return nil, &argError{path: path, reason: fmt.Sprintf("the variable %q does not convert to a bool: it is not the text true or false", name)}
	case workflowdef.ArgAsJSON:
		value, err := jsonValue(text)
		if err != nil {
			return nil, &argError{path: path, reason: fmt.Sprintf("the variable %q does not convert to JSON: %s", name, err)}
		}
		return value, nil
	}
	return text, nil
}

// jsonValue parses text as one JSON value: an object is a
// map[string]interface{}, an array a []interface{}, a number a float64. The
// error says what is wrong and does not quote the text: text that is not
// JSON, text with more after the value, and a number that a float64 does
// not hold exactly (a float64 beyond workflowdef.MaxExactInteger), which
// would reach the tool as another number. bindArg calls it for "$as: number" and
// "$as: json".
func jsonValue(text string) (interface{}, error) {
	decoder := json.NewDecoder(bytes.NewReader([]byte(text)))
	decoder.UseNumber()
	var value interface{}
	if err := decoder.Decode(&value); err != nil {
		return nil, errors.New("it is not JSON")
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("it has text after the JSON value")
	}
	return exactNumbers(value)
}

// exactNumbers replaces every json.Number in a decoded JSON value with its
// float64, at any depth, and refuses a number that a tool cannot be given
// (exactNumber).
func exactNumbers(value interface{}) (interface{}, error) {
	switch v := value.(type) {
	case json.Number:
		return exactNumber(v)
	case []interface{}:
		for i, entry := range v {
			exact, err := exactNumbers(entry)
			if err != nil {
				return nil, err
			}
			v[i] = exact
		}
	case map[string]interface{}:
		for key, entry := range v {
			exact, err := exactNumbers(entry)
			if err != nil {
				return nil, err
			}
			v[key] = exact
		}
	}
	return value, nil
}

// exactNumber is the float64 of a JSON number that a binding read from a
// variable. It holds the number to the rule a literal of args has
// (workflowdef.ArgNumberProblem), for each form of text: an integer, a number
// with a fraction (100000000000000000001.0) or with an exponent (1e20). A
// literal 1e20 in args is refused, so the same text in a variable is refused
// too. The rule is applied to the float64 the text reads as:
// 9007199254740993.0 reads as the float64 2^53, which is refused because it
// is not known to be what was written, and 9007199254740991.4 reads as
// 2^53 - 1 and is taken (a fraction is rounded, as for any number). The
// error does not quote the number: it is a variable's value.
func exactNumber(n json.Number) (float64, error) {
	literal := n.String()
	if !strings.ContainsAny(literal, ".eE") {
		integer, err := strconv.ParseInt(literal, 10, 64)
		if err != nil || integer > workflowdef.MaxExactInteger || integer < -workflowdef.MaxExactInteger {
			return 0, errors.New("it has an integer beyond what a number holds exactly (2^53 - 1)")
		}
		return float64(integer), nil
	}
	number, err := n.Float64()
	if err != nil {
		return 0, errors.New("it has a number out of range")
	}
	if workflowdef.ArgNumberProblem(number) != "" {
		return 0, errors.New("it has a number beyond what a number holds exactly (2^53 - 1)")
	}
	return number, nil
}
