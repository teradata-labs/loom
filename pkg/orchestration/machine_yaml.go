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
	"go.uber.org/zap"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/orchestration/workflowdef"
)

// convertStateMachinePattern converts spec to StateMachinePattern proto. The
// workflow loader (convertToProto) calls it for `type: state-machine`.
//
// The loader of a state machine is workflowdef.LoadStateMachine: it is in a
// leaf package so that pkg/validation, which this package imports through
// pkg/agent, runs the same loader (workflowdef.CheckStateMachineSpec) and
// refuses the same file with the same message. What it refuses is said
// there. A child of another type that is written into a delegate state is
// read by this package's loader of that type, with logger for its tolerance
// warnings.
func convertStateMachinePattern(spec map[string]interface{}, logger *zap.Logger) (*loomv1.WorkflowPattern, error) {
	return workflowdef.LoadStateMachine(spec, func(child map[string]interface{}) (*loomv1.WorkflowPattern, error) {
		return convertToProto(&WorkflowConfig{Spec: child}, logger)
	})
}
