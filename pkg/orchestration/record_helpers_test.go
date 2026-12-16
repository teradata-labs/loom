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
	"encoding/json"
	"strings"
	"testing"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
)

// anyWalkPlaceOf is the engine's record of run id in whichever walk holds
// it. The records are keyed by walk (recordKey), and a test reads them from
// outside every walk. It fails the test when two walks hold a record of id.
func (m *memRecords) anyWalkPlaceOf(t *testing.T, id string) (Place, bool) {
	t.Helper()
	m.mu.Lock()
	var keys []string
	for key := range m.runs {
		if strings.HasSuffix(key, recordSep+id) {
			keys = append(keys, key)
		}
	}
	m.mu.Unlock()
	switch len(keys) {
	case 0:
		return Place{}, false
	case 1:
		walk := strings.TrimSuffix(keys[0], recordSep+id)
		return m.PlaceOf(withWalk(t.Context(), walk), id)
	}
	t.Fatalf("%d walks hold a record of run %s", len(keys), id)
	return Place{}, false
}

// recordIn is the record of run id that a top run's checkpoint carries
// (recordsVar). A parked walk's records are no longer in memory (endWalk):
// the checkpoint is where a test reads where a child stood when it parked.
func recordIn(t *testing.T, ckpt *loomv1.WorkflowCheckpoint, id string) (Place, bool) {
	t.Helper()
	raw := ckpt.GetVars()[recordsVar]
	if raw == "" {
		return Place{}, false
	}
	var saved savedRecords
	if err := json.Unmarshal([]byte(raw), &saved); err != nil {
		t.Fatalf("the checkpoint's records cannot be read: %v", err)
	}
	p, ok := saved.Runs[id]
	if !ok {
		return Place{}, false
	}
	return Place(p), true
}
