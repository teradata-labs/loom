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

package judgeweight

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidate(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		weight float64
		// shown is how a refusal must print the value; empty means the rule
		// accepts the weight.
		shown string
	}{
		{name: "NaN", weight: math.NaN(), shown: "NaN"},
		{name: "positive infinity", weight: math.Inf(1), shown: "+Inf"},
		{name: "negative infinity", weight: math.Inf(-1), shown: "-Inf"},
		{name: "negative", weight: -0.5, shown: "-0.5"},
		{name: "smallest negative", weight: -math.SmallestNonzeroFloat64, shown: "-5e-324"},
		{name: "zero", weight: 0},
		{name: "negative zero is zero", weight: math.Copysign(0, -1)},
		{name: "smallest positive", weight: math.SmallestNonzeroFloat64},
		{name: "fraction", weight: 0.25},
		{name: "one", weight: 1},
		{name: "above one", weight: 2.5},
		{name: "largest finite", weight: math.MaxFloat64},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := Validate("safety-judge", tt.weight)

			if tt.shown == "" {
				require.NoError(t, err, "the rule must accept this weight")
				return
			}
			require.Error(t, err, "the weight must be refused")
			require.ErrorIs(t, err, ErrInvalid, "a refusal must wrap ErrInvalid")
			assert.Contains(t, err.Error(), `"safety-judge"`, "the error must name the judge")
			assert.Contains(t, err.Error(), tt.shown+" given", "the error must show the value")
			assert.Contains(t, err.Error(), "a finite number that is 0 or greater", "the error must say what is allowed")
			assert.Contains(t, err.Error(), "means the default, 1", "the error must say what 0 means")
		})
	}
}

func TestLabel(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		judge    string
		id       string
		expected string
	}{
		{name: "a name wins over an id", judge: "Quality Judge", id: "quality", expected: "Quality Judge"},
		{name: "no name: the id", judge: "", id: "quality", expected: "quality"},
		{name: "neither", judge: "", id: "", expected: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.expected, Label(tt.judge, tt.id), "a judge is named by its name, else by its id")
		})
	}
}

// FuzzValidate checks the rule against its definition for any float64 bit
// pattern: a weight is accepted exactly when it is finite and not negative,
// and a refusal always carries the sentinel and the rule. A weight reaches
// Validate from a YAML file or a gRPC request.
func FuzzValidate(f *testing.F) {
	for _, weight := range []float64{
		math.NaN(), math.Inf(1), math.Inf(-1), -0.5, -math.SmallestNonzeroFloat64, 0,
		math.Copysign(0, -1), math.SmallestNonzeroFloat64, 0.25, 1, 2.5, math.MaxFloat64,
	} {
		f.Add("judge", math.Float64bits(weight))
	}
	f.Add("", math.Float64bits(1))
	f.Add("a \"quoted\"\nname", uint64(0x7ff8000000000001)) // a NaN with a payload

	f.Fuzz(func(t *testing.T, judge string, bits uint64) {
		weight := math.Float64frombits(bits)
		want := !math.IsNaN(weight) && !math.IsInf(weight, 0) && weight >= 0

		err := Validate(judge, weight)

		if want {
			if err != nil {
				t.Fatalf("Validate(%q, %v) refused a finite weight of 0 or more: %v", judge, weight, err)
			}
			return
		}
		if err == nil {
			t.Fatalf("Validate(%q, %v) accepted a weight that is not a finite number of 0 or more", judge, weight)
		}
		require.ErrorIs(t, err, ErrInvalid, "a refusal must wrap ErrInvalid")
		assert.Contains(t, err.Error(), "a finite number that is 0 or greater", "a refusal must say what is allowed")
	})
}
