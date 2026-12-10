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
	"errors"
	"fmt"
	"math"
	"strconv"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
)

// ErrInvalidWeight marks every refusal of a judge weight: a weight that is
// not a finite number of 0 or more (ValidateWeight) and, in a hawk build, a
// weighted average in which every judge that returned a verdict has weight 0
// (Aggregator.Aggregate). Callers test for it with errors.Is; the wrapping
// error names the judge and the value.
var ErrInvalidWeight = errors.New("invalid judge weight")

// weightRule is the sentence every weight refusal ends with, so a user reads
// the same rule wherever the weight was refused.
const weightRule = "a weight must be a finite number that is 0 or greater (0 or no weight means the default, 1)"

// ValidateWeight reports whether weight is acceptable as a judge weight. It
// is the one statement of the rule, and every place a weight enters calls
// it: the eval suite loader (evals.LoadEvalSuite, evals.ValidateEvalSuite),
// the judge service (JudgeServer.RegisterJudge), the constructors
// (NewLLMJudge, NewAgentJudge, NewDecisionJudge) and, in a hawk build,
// Registry.Register and Aggregator.Aggregate.
//
// The rule: a weight is a finite number that is 0 or greater. NaN, an
// infinity and a negative number are refused with an error that wraps
// ErrInvalidWeight and names the judge and the value. Nothing is clamped.
//
// 0 is accepted because it is what a config carries when no weight was
// written (the proto3 default of JudgeConfig.weight, and an omitted YAML
// key). The constructors read 0 as the default weight, 1. ValidateWeight
// does not apply that default; it only checks.
//
// judge is the name shown in the error (the judge's name, or its id).
func ValidateWeight(judge string, weight float64) error {
	if math.IsNaN(weight) || math.IsInf(weight, 0) || weight < 0 {
		return fmt.Errorf("judge %q: %w: %s given; %s",
			judge, ErrInvalidWeight, formatNumber(weight), weightRule)
	}
	return nil
}

// formatNumber prints a weight or a score in an error the way a user wrote
// it: the shortest decimal that reads back as the same number, and NaN, +Inf
// and -Inf by name.
func formatNumber(value float64) string {
	return strconv.FormatFloat(value, 'g', -1, 64)
}

// validateConfigWeight checks the weight of a judge config for the
// constructors, before they apply the default.
func validateConfigWeight(config *loomv1.JudgeConfig) error {
	return ValidateWeight(judgeLabel(config.GetName(), config.GetId()), config.GetWeight())
}

// judgeLabel is how a refusal names a judge: by its name, or by its id when
// it has no name.
func judgeLabel(name, id string) string {
	if name != "" {
		return name
	}
	return id
}
