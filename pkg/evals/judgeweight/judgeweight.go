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

// Package judgeweight holds the rule for the weight of an eval judge.
//
// It is a leaf package: it imports only the standard library. The eval suite
// loader (pkg/evals), the judges (pkg/evals/judges) and the judge service
// (pkg/server) all need the rule, and pkg/evals must not import
// pkg/evals/judges for it: that package imports pkg/agent, which would
// almost double what a default build of pkg/evals compiles.
package judgeweight

import (
	"errors"
	"fmt"
	"math"
	"strconv"
)

// ErrInvalid marks every refusal of a judge weight: a weight that is not a
// finite number of 0 or more (Validate) and, in a hawk build, a weighted
// average in which every judge that returned a verdict has weight 0
// (judges.Aggregator.Aggregate). Callers test for it with errors.Is; the
// wrapping error names the judge and the value.
var ErrInvalid = errors.New("invalid judge weight")

// rule is the sentence every weight refusal ends with, so a user reads the
// same rule wherever the weight was refused.
const rule = "a weight must be a finite number that is 0 or greater (0 or no weight means the default, 1)"

// Validate reports whether weight is acceptable as a judge weight. It is
// the one statement of the rule, and every place a weight enters calls it:
// the eval suite loader (evals.LoadEvalSuite), the judge service
// (JudgeServer.RegisterJudge), the constructors (judges.NewLLMJudge,
// NewAgentJudge, NewDecisionJudge) and, in a hawk build,
// judges.Registry.Register and judges.Aggregator.Aggregate.
// evals.ValidateEvalSuite calls it too; that function is an exported check
// that no code in this repository calls.
//
// The rule: a weight is a finite number that is 0 or greater. NaN, an
// infinity and a negative number are refused with an error that wraps
// ErrInvalid and names the judge and the value. Nothing is clamped.
//
// 0 is accepted because it is what a config carries when no weight was
// written (the proto3 default of JudgeConfig.weight, and an omitted YAML
// key). The constructors read 0 as the default weight, 1. Validate does not
// apply that default; it only checks.
//
// judge is the name shown in the error; Label gives it.
func Validate(judge string, weight float64) error {
	if math.IsNaN(weight) || math.IsInf(weight, 0) || weight < 0 {
		return fmt.Errorf("judge %q: %w: %s given; %s",
			judge, ErrInvalid, strconv.FormatFloat(weight, 'g', -1, 64), rule)
	}
	return nil
}

// Label is how a refusal names a judge: by its name, or by its id when it
// has no name. Every caller of Validate uses it, so a judge is named the
// same way wherever its weight is refused.
func Label(name, id string) string {
	if name != "" {
		return name
	}
	return id
}
