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

package llm

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestEmptyIDCalls pins the pairing rule: results take the calls of the
// current assistant row in order, a row with no call left gets none, and a
// new assistant row forgets the calls of the row before it.
func TestEmptyIDCalls(t *testing.T) {
	t.Parallel()
	type step struct {
		reset    bool
		add      []string
		wantNext []string // "" stands for "no call left"
	}
	tests := []struct {
		name  string
		steps []step
	}{
		{name: "zero value has no call", steps: []step{{wantNext: []string{""}}}},
		{name: "calls are answered in order, then none is left", steps: []step{
			{reset: true, add: []string{"get_weather", "get_time"}, wantNext: []string{"get_weather", "get_time", ""}},
		}},
		{name: "a new assistant row forgets the calls before it", steps: []step{
			{reset: true, add: []string{"get_weather", "get_time"}, wantNext: []string{"get_weather"}},
			{reset: true, wantNext: []string{""}},
			{reset: true, add: []string{"count"}, wantNext: []string{"count", ""}},
		}},
		{name: "two calls of one tool are two calls", steps: []step{
			{reset: true, add: []string{"rows", "rows"}, wantNext: []string{"rows", "rows", ""}},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var calls EmptyIDCalls
			for i, s := range tt.steps {
				if s.reset {
					calls.Reset()
				}
				for _, name := range s.add {
					calls.Add(name)
				}
				for j, want := range s.wantNext {
					got, ok := calls.Next()
					assert.Equal(t, want, got, "step %d, result %d: the name of the call it answers", i, j)
					assert.Equal(t, want != "", ok, "step %d, result %d: whether a call was left", i, j)
				}
			}
		})
	}
}
