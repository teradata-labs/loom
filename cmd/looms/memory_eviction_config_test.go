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

package main

import "testing"

func TestMemoryEvictionStorageConfig_Validate(t *testing.T) {
	tests := []struct {
		name    string
		cfg     MemoryEvictionStorageConfig
		wantErr bool
	}{
		{"disabled ignores values", MemoryEvictionStorageConfig{Enabled: false, DecayFactor: 5}, false},
		{"defaults", MemoryEvictionStorageConfig{Enabled: true, DecayFactor: 0.98, MinSalience: 0.1, IntervalSeconds: 3600, MaxIdleSeconds: 86400}, false},
		{"decay without max_idle is rejected", MemoryEvictionStorageConfig{Enabled: true, DecayFactor: 0.98, IntervalSeconds: 3600}, true},
		{"negative max_idle is rejected", MemoryEvictionStorageConfig{Enabled: true, DecayFactor: 0.9, MaxIdleSeconds: -1}, true},
		{"zero decay disables decay", MemoryEvictionStorageConfig{Enabled: true, DecayFactor: 0}, false},
		{"decay of 1", MemoryEvictionStorageConfig{Enabled: true, DecayFactor: 1}, true},
		{"decay above 1", MemoryEvictionStorageConfig{Enabled: true, DecayFactor: 1.5}, true},
		{"negative decay", MemoryEvictionStorageConfig{Enabled: true, DecayFactor: -0.5}, true},
		{"min salience above 1", MemoryEvictionStorageConfig{Enabled: true, DecayFactor: 0.9, MinSalience: 2}, true},
		{"negative interval", MemoryEvictionStorageConfig{Enabled: true, DecayFactor: 0.9, IntervalSeconds: -1}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.cfg.validate(); (err != nil) != tt.wantErr {
				t.Fatalf("validate() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}
