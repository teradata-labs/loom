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

// Package workflowdef holds the parts of a workflow definition that need
// nothing but the generated proto: the strict YAML loader of a state-machine
// spec, the checks of a state machine that its definition alone shows, the
// routes and words a manager (logic_seat) gives a machine, and the reader of
// a hitl_gate block.
//
// It is a leaf: it imports the generated proto, the protobuf runtime (the
// Struct of a tool's args) and the standard library, and no other package of
// this module. That is why it exists. pkg/validation
// (`looms validate`, and the weaver's create_workflow and update_workflow)
// and pkg/orchestration (`looms workflow validate`, `looms workflow run`,
// `looms serve`, the engine) must refuse the same state machine with the
// same message. pkg/orchestration imports pkg/validation through pkg/agent
// and pkg/shuttle/builtin, so pkg/validation cannot call it. Both call this
// package.
//
// pkg/orchestration keeps the names a host uses (ValidateStateMachine,
// ErrInvalidMachine, ErrInvalidWorkflow, Seated, EscalateSignal and the
// others) as forwards to this package. The engine that runs a machine, and
// the loaders of the other patterns, are in pkg/orchestration.
package workflowdef

import (
	"errors"
	"math"
)

// ErrInvalidWorkflow marks a workflow definition that a loader refuses. Every
// refusal of LoadStateMachine is one. pkg/orchestration exports it as
// orchestration.ErrInvalidWorkflow (the same value), and its loaders of the
// other patterns return it too.
var ErrInvalidWorkflow = errors.New("invalid workflow structure")

// The reserved parameters: the names the engine supplies to every tool call
// and wherever a state's text is interpolated. pkg/orchestration exports
// them under the same names (ParamDir and the others), with what each holds.
// They are here because a check of the definition reads them
// (checkOutputVar).
const (
	ParamDir     = "loom_dir"
	ParamState   = "loom_state"
	ParamSignal  = "loom_signal"
	ParamMessage = "loom_message"
	ParamRun     = "loom_run"
)

// reservedParams lists the reserved parameters, in the order a refusal
// prints them.
var reservedParams = []string{ParamDir, ParamState, ParamSignal, ParamMessage, ParamRun}

// ReservedParam reports whether name is a reserved parameter. The engine
// calls it (reservedParam in pkg/orchestration) for a variable a model
// writes, and checkOutputVar for a tool state's output_var.
func ReservedParam(name string) bool {
	return containsWord(reservedParams, name)
}

// The prefixes of the run variables that mean something to the engine.
// pkg/orchestration exports ForkVarPrefix and SessionVarPrefix under the same
// names, with what a variable of each does.
const (
	// EngineVarPrefix begins the engine's own notes on a walk. No state and
	// no host writes a variable with it.
	EngineVarPrefix = "__"
	// ForkVarPrefix begins the variable that names the conversation an
	// agent's first turn copies: `fork:<agent>`.
	ForkVarPrefix = "fork:"
	// SessionVarPrefix begins the variable that seats an agent in a
	// conversation that exists: `session:<agent>`.
	SessionVarPrefix = "session:"
)

// int32Of is n as an int32, capped at the ends of the int32 range. The YAML
// readers call it for a key that the proto holds as an int32. It does what
// types.SafeInt32FromInt64 does; pkg/types is not imported here, because it
// imports the tool and storage packages and this package is a leaf.
func int32Of(n int64) int32 {
	const maxInt32, minInt32 = 1<<31 - 1, -1 << 31
	if n > maxInt32 {
		return maxInt32
	}
	if n < minInt32 {
		return minInt32
	}
	return int32(n)
}

// wholeNumber reads a YAML or JSON value as an integer. A float with no
// fraction is one: a definition that reached the loader through JSON holds
// every number as a float64, and YAML writes a float64 of a million or more
// with an exponent (1e+06), which reads back as a float. A fraction, and a
// float too large to be exact, are not integers. pkg/agent has a helper of
// the same name for a Lua tool's JSON arguments (lua_tool.go), which takes a
// whole float up to the int64 range; this package is a leaf and cannot share
// it. A change to what counts as an integer belongs in both.
func wholeNumber(v interface{}) (int64, bool) {
	switch n := v.(type) {
	case int:
		return int64(n), true
	case int32:
		return int64(n), true
	case int64:
		return n, true
	case float64:
		// Every whole float64 up to 2^53 is exact (MaxExactInteger).
		if n != math.Trunc(n) || n < -MaxExactInteger || n > MaxExactInteger {
			return 0, false
		}
		return int64(n), true
	}
	return 0, false
}
