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

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
)

// ParseHITLGate parses an optional hitl_gate block from a pipeline stage or a
// state of a state machine. It returns nil when the mapping has no gate.
//
// The state-machine loader of this package calls it for a state, after it
// has checked the keys and their types with their paths. The pipeline loader
// in pkg/orchestration calls it for a stage. It is here because the
// state-machine loader needs it and this package imports nothing of
// pkg/orchestration.
//
// YAML shape:
//
//	hitl_gate:
//	  prompt_template: "Review this DDL:\n{{output}}"   # optional
//	  request_type: approval                             # optional
//	  timeout_seconds: 1800                              # optional
//	  revise_target_stage_id: ddl-designer               # optional
//	  max_revisions: 3                                   # optional
//	  on_timeout: fail | reject | approve                # optional
func ParseHITLGate(stageMap map[string]interface{}) (*loomv1.HITLGate, error) {
	gateRaw, ok := stageMap["hitl_gate"]
	if !ok || gateRaw == nil {
		return nil, nil
	}
	gateMap, ok := gateRaw.(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("hitl_gate must be an object")
	}

	gate := &loomv1.HITLGate{}
	gate.PromptTemplate, _ = gateMap["prompt_template"].(string)
	gate.RequestType, _ = gateMap["request_type"].(string)
	gate.ReviseTargetStageId, _ = gateMap["revise_target_stage_id"].(string)

	if raw, ok := gateMap["timeout_seconds"]; ok {
		switch v := raw.(type) {
		case int:
			gate.TimeoutSeconds = int32Of(int64(v))
		case int32:
			gate.TimeoutSeconds = v
		case int64:
			gate.TimeoutSeconds = int32Of(v)
		default:
			return nil, fmt.Errorf("hitl_gate.timeout_seconds must be an integer, got %T", v)
		}
	}
	if raw, ok := gateMap["max_revisions"]; ok {
		switch v := raw.(type) {
		case int:
			gate.MaxRevisions = int32Of(int64(v))
		case int32:
			gate.MaxRevisions = v
		case int64:
			gate.MaxRevisions = int32Of(v)
		default:
			return nil, fmt.Errorf("hitl_gate.max_revisions must be an integer, got %T", v)
		}
	}
	if raw, ok := gateMap["on_timeout"]; ok {
		s, ok := raw.(string)
		if !ok {
			return nil, fmt.Errorf("hitl_gate.on_timeout must be a string")
		}
		switch s {
		case "", "fail":
			gate.OnTimeout = loomv1.GateTimeoutAction_GATE_TIMEOUT_ACTION_FAIL
		case "reject":
			gate.OnTimeout = loomv1.GateTimeoutAction_GATE_TIMEOUT_ACTION_REJECT
		case "approve":
			gate.OnTimeout = loomv1.GateTimeoutAction_GATE_TIMEOUT_ACTION_APPROVE
		default:
			return nil, fmt.Errorf("hitl_gate.on_timeout must be one of fail, reject, approve (got %q)", s)
		}
	}

	return gate, nil
}
