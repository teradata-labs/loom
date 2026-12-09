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

package client

// maxAbandonedIDs bounds how many given-up request IDs a client remembers.
// Late answers come within moments of the cancellation; a client that gives
// up on more requests than this before their answers arrive only loses the
// debug-instead-of-warn downgrade for the oldest ones.
const maxAbandonedIDs = 256

// abandonedIDs is a bounded set of request IDs, oldest evicted first. The
// zero value is ready to use. It is not safe for concurrent use: Client
// guards it with pendingMu, the lock that guards the pending map, so an ID
// moves from pending to abandoned with no gap a response could fall into.
type abandonedIDs struct {
	ids   map[string]struct{}
	order []string // insertion order, for eviction
}

// add remembers id, evicting the oldest ID when the set is full.
func (a *abandonedIDs) add(id string) {
	if a.ids == nil {
		a.ids = make(map[string]struct{})
	}
	if _, ok := a.ids[id]; ok {
		return
	}
	if len(a.order) >= maxAbandonedIDs {
		oldest := a.order[0]
		a.order = a.order[1:]
		delete(a.ids, oldest)
	}
	a.ids[id] = struct{}{}
	a.order = append(a.order, id)
}

// take reports whether id was remembered, and forgets it: a request has at
// most one answer.
func (a *abandonedIDs) take(id string) bool {
	if _, ok := a.ids[id]; !ok {
		return false
	}
	delete(a.ids, id)
	for i, v := range a.order {
		if v == id {
			a.order = append(a.order[:i], a.order[i+1:]...)
			break
		}
	}
	return true
}
