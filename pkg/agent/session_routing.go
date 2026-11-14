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

package agent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/teradata-labs/loom/pkg/types"
)

// ThreadKinds names the session_context values of the caller's own that
// belong in a thread. A host tags the traffic between its parts with its own
// values (a report from a run, a timer, a hand-over); the framework does not
// know them, so the host that reads a thread says which of them the thread
// holds. The zero value names none.
//
// Embedder API: no code in this repository calls it; it is kept for hosts that
// embed loom. TestThreadTagsComeFromTheCaller pins the contract.
type ThreadKinds struct {
	// Exact are whole session_context values.
	Exact []types.SessionContext
	// Prefixes match a session_context that starts with one of them, for
	// values that carry an id after a fixed head. An empty prefix is ignored.
	Prefixes []string
}

// holds is whether a message with this session_context belongs in a thread.
// The framework's own contexts are fixed: a message with no context, a direct
// one and a coordinator one are in every thread; a shared one (another
// agent's memory) and the usage row of rewound turns are in none. Any other
// value is the host's, and is in when k names it.
func (k ThreadKinds) holds(c types.SessionContext) bool {
	switch c {
	case "", types.SessionContextDirect, types.SessionContextCoordinator:
		return true
	case types.SessionContextShared, types.SessionContextRewound:
		return false
	}
	for _, exact := range k.Exact {
		if exact != "" && c == exact {
			return true
		}
	}
	for _, prefix := range k.Prefixes {
		if prefix != "" && strings.HasPrefix(string(c), prefix) {
			return true
		}
	}
	return false
}

// ThreadMessage is a message together with the session it was said in.
//
// A message on its own does not say which session it came from, and a thread is
// several sessions interleaved — so without this the caller could order the
// conversation but not tell who was speaking where.
type ThreadMessage struct {
	Message
	SessionID string
}

// LoadThreadMessages reads one conversation that several agents spoke in. A
// host calls it to show a person the conversation.
//
// A conversation is a root session plus a session per agent that was handed it,
// so what a person saw on screen is spread across rows that no single
// session-scoped read returns. This gathers a named set and puts it back in the
// order it happened.
//
// The set is passed in rather than derived from parent_session_id, because being
// a child of the root is not the same as being part of the conversation: work
// given to an agent that was never handed the conversation writes into a child
// session too, and that belongs in its own view, not here.
//
// Ordering is by message id, which is one autoincrement across every session and
// so is monotonic across the whole set. Timestamps are stored to the second and
// several messages routinely share one, which makes them unusable for this.
//
// Which messages belong is decided by their session_context (ThreadKinds.holds):
// the framework's direct and coordinator messages always, shared memory never,
// and the host's own tags when kinds names them. The messages keep their
// session_context, so the host can fold its machinery away from the person and
// open it on request.
//
// Embedder API: no code in this repository calls it; it is kept for hosts that
// embed loom. The TestThread* tests in session_routing_test.go pin
// the contract.
func LoadThreadMessages(ctx context.Context, store SessionStorage, sessionIDs []string, kinds ThreadKinds) ([]ThreadMessage, error) {
	seen := make(map[string]bool, len(sessionIDs))
	var out []ThreadMessage
	for _, id := range sessionIDs {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true

		msgs, err := store.LoadMessages(ctx, id)
		if err != nil {
			return nil, fmt.Errorf("load the messages of session %s for a thread: %w", id, err)
		}
		for _, m := range msgs {
			if !kinds.holds(m.SessionContext) {
				continue
			}
			out = append(out, ThreadMessage{Message: m, SessionID: id})
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		return messageSeq(out[i].ID) < messageSeq(out[j].ID)
	})
	return out, nil
}

// messageSeq reads the store's autoincrement out of a message id. An id that is
// not a number sorts first and keeps its relative position, which is what a
// stable sort gives it — better than dropping a message because its id was
// minted somewhere unexpected.
func messageSeq(id string) int64 {
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return -1
	}
	return n
}

// SetHolding records which run has a conversation. An empty runID hands it back.
func (s *SessionStore) SetHolding(ctx context.Context, sessionID, runID string) error {
	ctx, span := s.tracer.StartSpan(ctx, "session_store.set_holding")
	defer s.tracer.EndSpan(span)
	span.SetAttribute("session_id", sessionID)
	span.SetAttribute("holding", runID)

	if owned, err := s.ownsSession(ctx, sessionID); err != nil {
		return err
	} else if !owned {
		return fmt.Errorf("session %s not found", sessionID)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.ExecContext(ctx,
		`UPDATE sessions SET holding = ? WHERE id = ? AND user_id = ?`,
		runID, sessionID, storeUserID(ctx))
	return err
}

// Holding returns the run that has this conversation, or "" for nobody — which
// means the conversation's own agent answers. A session with no row, or one
// the caller does not own, reads as nobody. A store failure is returned: the
// router must not read a failed lookup as "nobody holds it" and answer a
// message that belongs to a run.
func (s *SessionStore) Holding(ctx context.Context, sessionID string) (string, error) {
	if owned, err := s.ownsSession(ctx, sessionID); err != nil {
		return "", err
	} else if !owned {
		return "", nil
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	var holding string
	err := s.db.QueryRowContext(ctx,
		`SELECT COALESCE(holding, '') FROM sessions WHERE id = ? AND user_id = ?`,
		sessionID, storeUserID(ctx)).Scan(&holding)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil // absent reads as nobody holding it
	}
	if err != nil {
		return "", fmt.Errorf("read who holds session %s: %w", sessionID, err)
	}
	return holding, nil
}
