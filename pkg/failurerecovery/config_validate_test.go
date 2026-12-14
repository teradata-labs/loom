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

package failurerecovery

import "testing"

func TestConfig_Validate(t *testing.T) {
	tests := []struct {
		name    string
		cfg     Config
		wantErr bool
	}{
		{"zero value", Config{}, false},
		{"valid", Config{SimilarityThreshold: 0.8, Proactive: ProactiveConfig{Threshold: 0.3}, InitialSalience: 0.6, MaxHints: 2, Classes: []string{ClassToolExec, ClassGuardrail}}, false},
		{"similarity above 1", Config{SimilarityThreshold: 82}, true},
		{"similarity negative", Config{SimilarityThreshold: -0.1}, true},
		{"proactive threshold above 1", Config{Proactive: ProactiveConfig{Threshold: 1.5}}, true},
		{"salience above 1", Config{InitialSalience: 2}, true},
		{"negative max hints", Config{MaxHints: -1}, true},
		{"negative timeout", Config{LLMAbstraction: LLMAbstractionConfig{TimeoutSec: -5}}, true},
		{"llm abstraction without user_scoped", Config{LLMAbstraction: LLMAbstractionConfig{Enabled: true}}, true},
		{"llm abstraction with user_scoped", Config{UserScoped: true, LLMAbstraction: LLMAbstractionConfig{Enabled: true}}, false},
		{"unknown class", Config{Classes: []string{"tool_exec", "toolexec"}}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.cfg.Validate(); (err != nil) != tt.wantErr {
				t.Fatalf("Validate() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}
