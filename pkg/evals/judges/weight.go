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

package judges

import (
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/evals/judgeweight"
)

// validateConfigWeight checks the weight of a judge config for the
// constructors (NewLLMJudge, NewAgentJudge, NewDecisionJudge), before they
// apply the default that turns 0 into 1. The rule is judgeweight.Validate;
// the error wraps judgeweight.ErrInvalid.
func validateConfigWeight(config *loomv1.JudgeConfig) error {
	return judgeweight.Validate(judgeweight.Label(config.GetName(), config.GetId()), config.GetWeight())
}
