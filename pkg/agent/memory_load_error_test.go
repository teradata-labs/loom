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
	"errors"
	"fmt"
	"github.com/teradata-labs/loom/pkg/prompts"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/teradata-labs/loom/pkg/observability"
)

// loadFailingStore is the SQLite store with a LoadSession that fails with
// err, as a store whose database is unreachable does.
type loadFailingStore struct {
	*SessionStore
	err      error
	existsOK bool
}

func (s loadFailingStore) LoadSession(context.Context, string) (*Session, error) {
	return nil, s.err
}

// SessionExists fails too unless existsOK: an unreachable store answers
// nothing. With existsOK the row is there and only its load fails (a decode
// error, a timeout on the message read).
func (s loadFailingStore) SessionExists(ctx context.Context, id string) (bool, error) {
	if s.existsOK {
		return true, nil
	}
	return false, s.err
}

// A store that fails to load a session is not a new session: the session
// starts with no history in memory, and an error-level line with the session
// id says why. A session the store does not have (ErrSessionNotFound, which
// loom's SQLite store returns for every new session) logs nothing.
func TestGetOrCreateSession_LogsAStoreThatCannotLoadTheSession(t *testing.T) {
	tests := []struct {
		name     string
		loadErr  error // nil: the plain SQLite store, with no such session
		existsOK bool
		wantLog  bool
	}{
		{name: "the store is unreachable", loadErr: errors.New("dial tcp: connection refused"), wantLog: true},
		{name: "the row exists but its load fails", loadErr: errors.New("dial tcp: connection refused"), existsOK: true, wantLog: true},
		{name: "the store has no such session", loadErr: nil, wantLog: false},
		{name: "an embedder store wraps ErrSessionNotFound", loadErr: errors.Join(errors.New("no row"), ErrSessionNotFound), wantLog: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			core, logs := observer.New(zapcore.ErrorLevel)
			restore := zap.ReplaceGlobals(zap.New(core))
			defer restore()

			sqlite, err := NewSessionStore(filepath.Join(t.TempDir(), "s.db"), observability.NewNoOpTracer())
			require.NoError(t, err, "the store must open")
			t.Cleanup(func() { _ = sqlite.Close() })
			var store SessionStorage = sqlite
			if tt.loadErr != nil {
				store = loadFailingStore{SessionStore: sqlite, err: tt.loadErr, existsOK: tt.existsOK}
			}

			sess := NewMemoryWithStore(store).GetOrCreateSession(context.Background(), "s-load")
			require.NotNil(t, sess, "a session is always returned")
			assert.Empty(t, sess.Messages, "the session starts with no history")

			found := logs.FilterMessageSnippet("could not load the session").All()
			if !tt.wantLog {
				assert.Empty(t, found, "a session the store does not have was logged as a failed load")
				return
			}
			require.Len(t, found, 1, "the failed load was not logged once")
			fields := found[0].ContextMap()
			assert.Equal(t, "s-load", fields["session_id"], "the line does not name the session")
			assert.Contains(t, fields["error"], "connection refused", "the line does not carry the store's error")
		})
	}
}

// flakyLoadStore fails LoadSession while down is set and counts the loads
// and the session saves it sees.
type flakyLoadStore struct {
	*SessionStore
	down  atomic.Bool
	loads atomic.Int32
	saves atomic.Int32
}

func (s *flakyLoadStore) LoadSession(ctx context.Context, id string) (*Session, error) {
	s.loads.Add(1)
	if s.down.Load() {
		return nil, errors.New("dial tcp: connection refused")
	}
	return s.SessionStore.LoadSession(ctx, id)
}

func (s *flakyLoadStore) SaveSession(ctx context.Context, sess *Session) error {
	s.saves.Add(1)
	return s.SessionStore.SaveSession(ctx, sess)
}

// A session whose load failed is served empty for that turn only: it is
// cached (in-turn lookups find it), it does not overwrite the stored row, the
// next GetOrCreateSession retries the load, and a load that succeeds brings
// the history back and ends the retries.
func TestGetOrCreateSession_RetriesAFailedLoadOnTheNextCall(t *testing.T) {
	ctx := context.Background()
	sqlite, err := NewSessionStore(filepath.Join(t.TempDir(), "s.db"), observability.NewNoOpTracer())
	require.NoError(t, err, "the store must open")
	t.Cleanup(func() { _ = sqlite.Close() })
	require.NoError(t, sqlite.SaveSession(ctx, &Session{ID: "s-flaky", AgentID: "a", Context: map[string]interface{}{}}))
	require.NoError(t, sqlite.SaveMessage(ctx, "s-flaky", &Message{Role: "user", Content: "earlier question"}, true))

	store := &flakyLoadStore{SessionStore: sqlite}
	store.down.Store(true)
	mem := NewMemoryWithStore(store)

	first := mem.GetOrCreateSession(ctx, "s-flaky")
	assert.Empty(t, first.Messages, "a failed load starts the turn with no history")
	inTurn, ok := mem.GetSession("s-flaky")
	require.True(t, ok, "the turn's session is cached for in-turn lookups")
	assert.Same(t, first, inTurn)
	assert.Zero(t, store.saves.Load(), "the empty placeholder overwrote the stored session row")

	again := mem.ReloadPendingSession(ctx, "s-flaky", "")
	assert.Same(t, first, again, "a retry that fails again keeps serving the same session")
	assert.Equal(t, int32(2), store.loads.Load(), "the turn holder did not retry the load (once, outside the lock)")

	// The store is back. A caller that does not hold the turn (any
	// GetOrCreateSession*) is still served the stand-in: swapping it now
	// would take the session from under a running turn.
	store.down.Store(false)
	assert.Same(t, first, mem.GetOrCreateSession(ctx, "s-flaky"), "a non-holder swapped the session")
	assert.Equal(t, int32(2), store.loads.Load(), "a non-holder retried the load")

	recovered := mem.ReloadPendingSession(ctx, "s-flaky", "")
	assert.NotSame(t, first, recovered, "the recovered load did not replace the empty session")
	require.Len(t, recovered.Messages, 1, "the stored history is back")
	assert.Equal(t, "earlier question", recovered.Messages[0].Content)

	loads := store.loads.Load()
	assert.Same(t, recovered, mem.ReloadPendingSession(ctx, "s-flaky", ""))
	assert.Same(t, recovered, mem.GetOrCreateSession(ctx, "s-flaky"))
	assert.Equal(t, loads, store.loads.Load(), "a loaded session is reloaded again")
	assert.Zero(t, store.saves.Load(), "no placeholder save at any point")
}

// A session the store fails to load is not driven: Chat refuses the turn with
// ErrSessionNotLoaded and appends nothing, and the empty placeholder is never
// saved over the stored session row (CreateSession's name save goes through
// PersistSession, which leaves the row as stored).
func TestPersistSession_LeavesTheStoredRowAloneAfterAFailedLoad(t *testing.T) {
	ctx := context.Background()
	sqlite, err := NewSessionStore(filepath.Join(t.TempDir(), "s.db"), observability.NewNoOpTracer())
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlite.Close() })
	require.NoError(t, sqlite.SaveSession(ctx, &Session{ID: "s-keep", Name: "keep-me", AgentID: "a",
		Context: map[string]interface{}{"k": "v"}, TotalCostUSD: 5.0, TotalTokens: 1000}))
	require.NoError(t, sqlite.SaveMessage(ctx, "s-keep", &Message{Role: "user", Content: "earlier"}, true))

	store := &flakyLoadStore{SessionStore: sqlite}
	store.down.Store(true)
	cfg := DefaultConfig()
	cfg.PatternConfig = DefaultPatternConfig()
	cfg.PatternConfig.UseLLMClassifier = false
	ag := NewAgent(&mockBackend{}, &simpleLLM{response: "hi"}, WithConfig(cfg), WithMemory(NewMemoryWithStore(store)))

	_, err = ag.Chat(ctx, "s-keep", "new question")
	require.ErrorIs(t, err, ErrSessionNotLoaded, "a turn ran on a stand-in session")
	ag.CreateSession(ctx, "s-keep", "renamed by a placeholder")

	got, err := sqlite.LoadSession(ctx, "s-keep")
	require.NoError(t, err)
	assert.Equal(t, "keep-me", got.Name, "the placeholder overwrote the stored name")
	assert.GreaterOrEqual(t, got.TotalCostUSD, 5.0, "the placeholder overwrote the stored cost")
	assert.Equal(t, "v", got.Context["k"], "the placeholder overwrote the stored context")
	assert.Zero(t, store.saves.Load(), "a session row was saved from the placeholder")
	var contents []string
	for _, m := range got.Messages {
		contents = append(contents, m.Content)
	}
	assert.NotContains(t, contents, "new question", "the refused turn wrote into the stored session")

	_, err = ag.CompactSession(ctx, "s-keep", CompactOptions{})
	require.ErrorIs(t, err, ErrSessionNotLoaded, "a stand-in session was compacted")

	// Once the store answers, the next turn loads the real session and its
	// saves go through again.
	store.down.Store(false)
	_, err = ag.Chat(ctx, "s-keep", "next question")
	require.NoError(t, err)
	sess := ag.memory.GetOrCreateSession(ctx, "s-keep")
	assert.Equal(t, "keep-me", sess.Name, "the next turn did not load the stored session")
	var seen []string
	for _, m := range sess.Messages {
		seen = append(seen, m.Content)
	}
	assert.Contains(t, seen, "earlier", "the stored history is missing after the reload")
	assert.Contains(t, seen, "next question", "the turn after the reload is missing")
	assert.Positive(t, store.saves.Load(), "a loaded session's save was skipped")
}

// hostNotFoundStore is a host store whose LoadSession reports a missing
// session with its own error, not wrapping ErrSessionNotFound (tera-backend
// wraps its database.ErrNotFound).
type hostNotFoundStore struct {
	*SessionStore
	saves atomic.Int32
}

var errHostNotFound = errors.New("database: not found")

func (s *hostNotFoundStore) LoadSession(ctx context.Context, id string) (*Session, error) {
	if _, err := s.SessionStore.LoadSession(ctx, id); err != nil {
		return nil, fmt.Errorf("failed to load session %s: %w", id, errHostNotFound)
	}
	return s.SessionStore.LoadSession(ctx, id)
}

func (s *hostNotFoundStore) SaveSession(ctx context.Context, sess *Session) error {
	s.saves.Add(1)
	return s.SessionStore.SaveSession(ctx, sess)
}

// A host store's own not-found error is not an outage: SessionExists says the
// row is not there, so the session is created and its row saved (messages
// need the row), with no error line and no reload retry.
func TestGetOrCreateSession_AHostStoresNotFoundCreatesTheSession(t *testing.T) {
	core, logs := observer.New(zapcore.ErrorLevel)
	restore := zap.ReplaceGlobals(zap.New(core))
	defer restore()
	ctx := context.Background()
	sqlite, err := NewSessionStore(filepath.Join(t.TempDir(), "s.db"), observability.NewNoOpTracer())
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlite.Close() })
	store := &hostNotFoundStore{SessionStore: sqlite}
	mem := NewMemoryWithStore(store)

	sess := mem.GetOrCreateSession(ctx, "s-new")
	require.NotNil(t, sess)
	assert.Equal(t, int32(1), store.saves.Load(), "the new session's row was not saved")
	assert.Empty(t, logs.FilterMessageSnippet("could not load the session").All(), "a missing session was logged as a failed load")
	assert.False(t, mem.isLoadPlaceholder(sess), "a new session was marked for reload")
	exists, err := sqlite.SessionExists(ctx, "s-new")
	require.NoError(t, err)
	assert.True(t, exists, "the row messages need was not created")
	require.NoError(t, mem.PersistSession(ctx, sess))
	assert.Equal(t, int32(2), store.saves.Load(), "a later save of the new session was skipped")
}

// Without an execution log there is no session lease, so a turn can still hold
// the stand-in after another caller reloaded the recovered session into the
// cache. A save of that old stand-in must still be skipped: the mark is on
// the object, not on the cache entry.
func TestPersistSession_SkipsAStandInThatWasReplacedInTheCache(t *testing.T) {
	ctx := context.Background()
	sqlite, err := NewSessionStore(filepath.Join(t.TempDir(), "s.db"), observability.NewNoOpTracer())
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlite.Close() })
	require.NoError(t, sqlite.SaveSession(ctx, &Session{ID: "s-stale", Name: "kept-name", AgentID: "a", Context: map[string]interface{}{}}))

	store := &flakyLoadStore{SessionStore: sqlite}
	store.down.Store(true)
	mem := NewMemoryWithStore(store)
	standIn := mem.GetOrCreateSession(ctx, "s-stale")

	store.down.Store(false)
	recovered := mem.ReloadPendingSession(ctx, "s-stale", "")
	require.NotSame(t, standIn, recovered, "the recovered session did not replace the stand-in")

	require.NoError(t, mem.PersistSession(ctx, standIn), "a stand-in save is skipped, not an error")
	got, err := sqlite.LoadSession(ctx, "s-stale")
	require.NoError(t, err)
	assert.Equal(t, "kept-name", got.Name, "the replaced stand-in was saved over the recovered row")

	require.NoError(t, mem.PersistSession(ctx, recovered))
	assert.Equal(t, int32(1), store.saves.Load(), "the recovered session's save was skipped")
}

// Resuming needs the stored history: a session the store still cannot load is
// refused with ErrSessionNotLoaded instead of resuming the empty stand-in.
func TestResume_RefusesASessionTheStoreCannotLoad(t *testing.T) {
	ctx := context.Background()
	sqlite, err := NewSessionStore(filepath.Join(t.TempDir(), "s.db"), observability.NewNoOpTracer())
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlite.Close() })
	require.NoError(t, sqlite.SaveSession(ctx, &Session{ID: "s-down", AgentID: "a", Context: map[string]interface{}{}}))
	store := &flakyLoadStore{SessionStore: sqlite}
	store.down.Store(true)
	cfg := DefaultConfig()
	cfg.PatternConfig = DefaultPatternConfig()
	cfg.PatternConfig.UseLLMClassifier = false
	ag := NewAgent(&mockBackend{}, &mockSimpleLLM{}, WithConfig(cfg),
		WithEventLog(&recordingEventLog{}), WithMemory(NewMemoryWithStore(store)))

	_, err = ag.ResumeSession(ctx, "s-down")
	assert.ErrorIs(t, err, ErrSessionNotLoaded, "ResumeSession")
	_, err = ag.ResolveExecutionGap(ctx, "s-down", GapSucceeded, []byte(`{}`))
	assert.ErrorIs(t, err, ErrSessionNotLoaded, "ResolveExecutionGap")
	assert.Zero(t, store.saves.Load(), "a refused resume saved the stand-in")
}

// blockingLoadStore blocks LoadSession of one id until released, failing it
// then, as a store timing out during an outage does.
type blockingLoadStore struct {
	*SessionStore
	slowID  string
	entered chan struct{}
	release chan struct{}
	down    atomic.Bool
}

func (s *blockingLoadStore) LoadSession(ctx context.Context, id string) (*Session, error) {
	if id == s.slowID && s.down.Load() {
		select {
		case s.entered <- struct{}{}:
		default:
		}
		<-s.release
		return nil, errors.New("dial tcp: i/o timeout")
	}
	return s.SessionStore.LoadSession(ctx, id)
}

func (s *blockingLoadStore) SessionExists(ctx context.Context, id string) (bool, error) {
	if id == s.slowID && s.down.Load() {
		return false, errors.New("dial tcp: i/o timeout")
	}
	return s.SessionStore.SessionExists(ctx, id)
}

// A retry that waits on a slow store must not hold Memory's lock: another
// session is served meanwhile.
func TestReloadPendingSession_ASlowRetryDoesNotStallOtherSessions(t *testing.T) {
	ctx := context.Background()
	sqlite, err := NewSessionStore(filepath.Join(t.TempDir(), "s.db"), observability.NewNoOpTracer())
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlite.Close() })
	require.NoError(t, sqlite.SaveSession(ctx, &Session{ID: "s-slow", AgentID: "a", Context: map[string]interface{}{}}))
	store := &blockingLoadStore{SessionStore: sqlite, slowID: "s-slow", entered: make(chan struct{}, 1), release: make(chan struct{})}
	mem := NewMemoryWithStore(store)

	// The first load fails at once, so the session becomes a stand-in.
	store.down.Store(true)
	go func() { <-store.entered; store.release <- struct{}{} }()
	standIn := mem.GetOrCreateSession(ctx, "s-slow")

	done := make(chan *Session)
	go func() { done <- mem.ReloadPendingSession(ctx, "s-slow", "") }()
	<-store.entered // the retry is waiting on the store

	other := make(chan *Session)
	go func() { other <- mem.GetOrCreateSession(ctx, "s-other") }()
	select {
	case s := <-other:
		assert.Equal(t, "s-other", s.ID)
	case <-time.After(5 * time.Second):
		t.Fatal("another session stalled behind a retry waiting on the store")
	}
	close(store.release)
	assert.Same(t, standIn, <-done, "a retry that fails keeps the stand-in")
}

// A retry whose probe fails returns what is cached when the probe comes back,
// not the stand-in it saw before the probe. While this caller's probe waits
// on a slow store, the store recovers and a second caller's retry replaces
// the stand-in with the stored session. This caller must get that session: a
// turn on the stand-in would be refused with ErrSessionNotLoaded although the
// session is loaded.
func TestReloadPendingSession_AFailedProbeReturnsTheSessionAnotherCallerRecovered(t *testing.T) {
	ctx := context.Background()
	sqlite, err := NewSessionStore(filepath.Join(t.TempDir(), "s.db"), observability.NewNoOpTracer())
	require.NoError(t, err, "the SQLite store must open")
	t.Cleanup(func() { _ = sqlite.Close() })
	require.NoError(t, sqlite.SaveSession(ctx, &Session{ID: "s-slow", AgentID: "a", Context: map[string]interface{}{}}),
		"the stored session must save")
	require.NoError(t, sqlite.SaveMessage(ctx, "s-slow", &Message{Role: "user", Content: "the stored question"}, true),
		"the stored message must save")
	store := &blockingLoadStore{SessionStore: sqlite, slowID: "s-slow", entered: make(chan struct{}, 1), release: make(chan struct{})}
	mem := NewMemoryWithStore(store)

	// The first load fails at once, so the session becomes a stand-in.
	store.down.Store(true)
	go func() { <-store.entered; store.release <- struct{}{} }()
	standIn := mem.GetOrCreateSession(ctx, "s-slow")
	require.True(t, mem.isLoadPlaceholder(standIn), "a session whose load failed is a stand-in")

	// This caller's probe enters the store while it is down, and waits.
	slow := make(chan *Session)
	go func() { slow <- mem.ReloadPendingSession(ctx, "s-slow", "") }()
	<-store.entered

	// The store recovers. A second caller's retry loads the stored session.
	store.down.Store(false)
	recovered := mem.ReloadPendingSession(ctx, "s-slow", "")
	require.NotSame(t, standIn, recovered, "the second caller's retry must replace the stand-in")
	require.False(t, mem.isLoadPlaceholder(recovered), "the recovered session is not a stand-in")
	require.Len(t, recovered.Messages, 1, "the recovered session has the stored message")

	// The first caller's probe now fails. It must return what is cached.
	close(store.release)
	got := <-slow
	assert.Same(t, recovered, got, "the caller whose probe failed must get the session the other caller recovered")
	assert.False(t, mem.isLoadPlaceholder(got), "a turn on a stand-in would be refused with ErrSessionNotLoaded")
}

// outageStore fails both LoadSession and SessionExists while down, as a store
// that cannot be reached does; otherwise it is the store it wraps.
type outageStore struct {
	SessionStorage
	down atomic.Bool
}

func (s *outageStore) LoadSession(ctx context.Context, id string) (*Session, error) {
	if s.down.Load() {
		return nil, errors.New("dial tcp: connection refused")
	}
	return s.SessionStorage.LoadSession(ctx, id)
}

func (s *outageStore) SessionExists(ctx context.Context, id string) (bool, error) {
	if s.down.Load() {
		return false, errors.New("dial tcp: connection refused")
	}
	return s.SessionStorage.SessionExists(ctx, id)
}

// A brand-new session first seen during an outage is a stand-in; when the
// store comes back and reports it missing, the stand-in becomes the session:
// its mark is cleared, its row is created, and saves and compaction work.
func TestReloadPendingSession_ANewSessionSeenInAnOutageBecomesTheSession(t *testing.T) {
	ctx := context.Background()
	sqlite, err := NewSessionStore(filepath.Join(t.TempDir(), "s.db"), observability.NewNoOpTracer())
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlite.Close() })
	store := &outageStore{SessionStorage: sqlite}
	store.down.Store(true)
	mem := NewMemoryWithStore(store)

	standIn := mem.GetOrCreateSession(ctx, "s-new")
	require.True(t, mem.isLoadPlaceholder(standIn), "a session seen in an outage is a stand-in")

	store.down.Store(false)
	sess := mem.ReloadPendingSession(ctx, "s-new", "a")
	assert.Same(t, standIn, sess, "the stand-in is the session once the store reports it missing")
	assert.False(t, mem.isLoadPlaceholder(sess), "the stand-in mark was not cleared")
	exists, err := sqlite.SessionExists(ctx, "s-new")
	require.NoError(t, err)
	assert.True(t, exists, "the new session's row was not created")
	require.NoError(t, sqlite.SaveMessage(ctx, "s-new", &Message{Role: "user", Content: "hello"}, true), "a message cannot be saved")
	sess.Name = "named later"
	require.NoError(t, mem.PersistSession(ctx, sess))
	got, err := sqlite.LoadSession(ctx, "s-new")
	require.NoError(t, err)
	assert.Equal(t, "named later", got.Name, "a later save of the session was skipped")
}

// failingSaveStore is the SQLite store whose next failSaves SaveSession calls
// fail, as a locked database does. Loads pass through.
type failingSaveStore struct {
	*SessionStore
	failSaves atomic.Int32
}

func (s *failingSaveStore) SaveSession(ctx context.Context, sess *Session) error {
	if s.failSaves.Add(-1) >= 0 {
		return errors.New("database is locked")
	}
	return s.SessionStore.SaveSession(ctx, sess)
}

// A new session whose first save fails has no stored row. The failure is
// logged with the session id on the Memory's logger, and the session is
// marked (rowPending) until the row exists: Memory.ensurePendingSessionRow
// creates it before a session lease, a PersistSession that succeeds clears
// the mark (the path without the execution log), and DeleteSession drops it.
// The session is not a stand-in: saves write it.
func TestGetOrCreateSession_AFailedFirstSaveIsLoggedAndMarked(t *testing.T) {
	rowPending := func(m *Memory, id string) bool {
		m.mu.RLock()
		defer m.mu.RUnlock()
		return m.rowPending[id]
	}

	tests := []struct {
		name string
		// recover creates the row; it returns the error of the step.
		recover func(ctx context.Context, m *Memory, sess *Session) error
		// wantRow: the store has the session row after recover.
		wantRow bool
	}{
		{
			name: "the row is created before the session lease",
			recover: func(ctx context.Context, m *Memory, _ *Session) error {
				return m.ensurePendingSessionRow(ctx, "s-save")
			},
			wantRow: true,
		},
		{
			name:    "the next PersistSession creates the row (no execution log)",
			recover: func(ctx context.Context, m *Memory, sess *Session) error { return m.PersistSession(ctx, sess) },
			wantRow: true,
		},
		{
			name: "DeleteSession drops the mark",
			recover: func(_ context.Context, m *Memory, _ *Session) error {
				m.DeleteSession("s-save")
				return nil
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			sqlite, err := NewSessionStore(filepath.Join(t.TempDir(), "s.db"), observability.NewNoOpTracer())
			require.NoError(t, err, "the store must open")
			t.Cleanup(func() { _ = sqlite.Close() })
			store := &failingSaveStore{SessionStore: sqlite}
			store.failSaves.Store(1)

			core, logs := observer.New(zapcore.ErrorLevel)
			m := NewMemoryWithStore(store)
			m.SetLogger(zap.New(core))

			sess := m.GetOrCreateSession(ctx, "s-save")
			require.NotNil(t, sess, "a session is always returned")
			found := logs.FilterMessageSnippet("the first save of a new session failed").All()
			require.Len(t, found, 1, "the failed first save must be logged once, on the Memory's logger")
			fields := found[0].ContextMap()
			assert.Equal(t, "s-save", fields["session_id"], "the line must name the session")
			assert.Contains(t, fields["error"], "database is locked", "the line must carry the store's error")
			require.True(t, rowPending(m, "s-save"), "the session must be marked as having no row")
			assert.False(t, m.isLoadPlaceholder(sess), "a new session is not a stand-in")
			exists, err := sqlite.SessionExists(ctx, "s-save")
			require.NoError(t, err, "the store must answer")
			require.False(t, exists, "precondition: the store has no row")

			require.NoError(t, tt.recover(ctx, m, sess), "the recovery step must succeed")

			assert.False(t, rowPending(m, "s-save"), "the mark must be cleared")
			exists, err = sqlite.SessionExists(ctx, "s-save")
			require.NoError(t, err, "the store must answer")
			assert.Equal(t, tt.wantRow, exists, "the session row in the store")
		})
	}

	t.Run("a save that still fails keeps the mark", func(t *testing.T) {
		ctx := context.Background()
		sqlite, err := NewSessionStore(filepath.Join(t.TempDir(), "s.db"), observability.NewNoOpTracer())
		require.NoError(t, err, "the store must open")
		t.Cleanup(func() { _ = sqlite.Close() })
		store := &failingSaveStore{SessionStore: sqlite}
		store.failSaves.Store(2)
		m := NewMemoryWithStore(store)
		m.SetLogger(zap.NewNop())

		sess := m.GetOrCreateSession(ctx, "s-save")
		require.Error(t, m.PersistSession(ctx, sess), "the second save fails too")
		assert.True(t, rowPending(m, "s-save"), "the mark must stay while the store has no row")
		require.NoError(t, m.PersistSession(ctx, sess), "the third save succeeds")
		assert.False(t, rowPending(m, "s-save"), "the mark must be cleared by the save that succeeds")
	})
}

// rowProbeStore is the SQLite store with a load outage, counted loads, a
// failing first save and scripted SessionExists answers.
type rowProbeStore struct {
	*SessionStore
	down      atomic.Bool  // LoadSession and SessionExists fail
	loads     atomic.Int32 // LoadSession calls
	failSaves atomic.Int32 // the next SaveSession calls that fail
	saves     atomic.Int32 // SaveSession calls
	existsErr atomic.Bool  // SessionExists fails
	// existsNo makes SessionExists answer false whatever the table holds, as
	// when another writer inserts the row just after the check.
	existsNo atomic.Bool
}

func (s *rowProbeStore) LoadSession(ctx context.Context, id string) (*Session, error) {
	s.loads.Add(1)
	if s.down.Load() {
		return nil, errors.New("dial tcp: connection refused")
	}
	return s.SessionStore.LoadSession(ctx, id)
}

func (s *rowProbeStore) SaveSession(ctx context.Context, sess *Session) error {
	s.saves.Add(1)
	if s.failSaves.Add(-1) >= 0 {
		return errors.New("database is locked")
	}
	return s.SessionStore.SaveSession(ctx, sess)
}

func (s *rowProbeStore) SessionExists(ctx context.Context, id string) (bool, error) {
	if s.down.Load() || s.existsErr.Load() {
		return false, errors.New("dial tcp: connection refused")
	}
	if s.existsNo.Load() {
		return false, nil
	}
	return s.SessionStore.SessionExists(ctx, id)
}

// noRowCreatorStore hides CreateSessionIfAbsent, as an embedder's store that
// does not implement SessionRowCreator.
type noRowCreatorStore struct{ SessionStorage }

// ensurePendingSessionRow, the step before the session lease, asks the store
// with SessionExists and does not load the session (the lease holder loads it
// once, afterwards). It writes only when the store has no row, logs what it
// did on the Memory's logger, and words the line by the outcome: "created"
// only when a row was inserted.
//
// One path loads: a store without CreateSessionIfAbsent that answered "no
// row". SaveSession would write over a row, so the step loads the session
// first and saves nothing when it loads (pre-PR review round 2, Q7: a store
// whose SessionExists wrongly answers false must not get an empty row saved
// over a real one).
func TestEnsurePendingSessionRow_AsksWithoutALoadAndLogsTheOutcome(t *testing.T) {
	const (
		createdLine = "the store had no row for the session; created it before the session's next write"
		takenLine   = "the session's row was already taken when the store was asked to create it; nothing was written"
		loadsLine   = "the store answered that the session has no row, but it loads the session; nothing was written"
	)
	tests := []struct {
		name string
		// seeded: the store has the session's row (name "stored") before
		// the outage.
		seeded bool
		// firstSaveFails makes the session a new one with no row
		// (rowPending) instead of a stand-in.
		firstSaveFails bool
		// seedLate stores the session's row (name "stored") after the
		// session is cached with no row.
		seedLate  bool
		existsErr bool
		existsNo  bool
		noCreator bool
		wantErr   string // empty: no error
		wantRow   bool   // the store has the row afterwards
		wantLine  string // empty: no line about the row
		wantLoads int32  // LoadSession calls of the step
		wantSaves int32  // SaveSession calls of the step
	}{
		{name: "stand-in, the store has no row: created", wantRow: true, wantLine: createdLine},
		{name: "stand-in, the store has the row: nothing written", seeded: true, wantRow: true},
		{name: "stand-in, the row appears after the check: nothing written, and the line says so", seeded: true, existsNo: true, wantRow: true, wantLine: takenLine},
		{name: "stand-in, the store cannot answer: left alone", existsErr: true},
		{name: "stand-in, a store without CreateSessionIfAbsent: loaded, then saved", noCreator: true, wantRow: true, wantLine: createdLine, wantLoads: 1, wantSaves: 1},
		{name: "stand-in, a store without CreateSessionIfAbsent that wrongly answers no row: nothing saved", seeded: true, existsNo: true, noCreator: true, wantRow: true, wantLine: loadsLine, wantLoads: 1},
		{name: "new session with no row, a store without CreateSessionIfAbsent that wrongly answers no row: nothing saved", firstSaveFails: true, seedLate: true, existsNo: true, noCreator: true, wantRow: true, wantLine: loadsLine, wantLoads: 1},
		{name: "new session with no row: created", firstSaveFails: true, wantRow: true, wantLine: createdLine},
		{name: "new session with no row, the store cannot answer: an error", firstSaveFails: true, existsErr: true, wantErr: "checking the row of session s-row"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			sqlite, err := NewSessionStore(filepath.Join(t.TempDir(), "s.db"), observability.NewNoOpTracer())
			require.NoError(t, err, "the store must open")
			t.Cleanup(func() { _ = sqlite.Close() })
			if tt.seeded {
				require.NoError(t, sqlite.SaveSession(ctx, &Session{ID: "s-row", Name: "stored", Context: map[string]interface{}{}}), "seed the row")
			}
			probe := &rowProbeStore{SessionStore: sqlite}
			var store SessionStorage = probe
			if tt.noCreator {
				store = noRowCreatorStore{probe}
			}
			core, logs := observer.New(zapcore.InfoLevel)
			m := NewMemoryWithStore(store)
			m.SetLogger(zap.New(core))

			if tt.firstSaveFails {
				probe.failSaves.Store(1)
				sess := m.GetOrCreateSession(ctx, "s-row")
				require.False(t, m.isLoadPlaceholder(sess), "precondition: a real new session")
			} else {
				probe.down.Store(true)
				sess := m.GetOrCreateSession(ctx, "s-row")
				require.True(t, m.isLoadPlaceholder(sess), "precondition: a stand-in")
				probe.down.Store(false)
			}
			if tt.seedLate {
				require.NoError(t, sqlite.SaveSession(ctx, &Session{ID: "s-row", Name: "stored", Context: map[string]interface{}{}}), "seed the row late")
			}
			probe.existsErr.Store(tt.existsErr)
			probe.existsNo.Store(tt.existsNo)
			loadsBefore := probe.loads.Load()
			savesBefore := probe.saves.Load()
			linesBefore := logs.FilterMessageSnippet("before the session's next write").Len()

			err = m.ensurePendingSessionRow(ctx, "s-row")

			if tt.wantErr == "" {
				require.NoError(t, err, "the step must not fail")
			} else {
				require.Error(t, err, "a session with no row and a store that cannot answer must fail the lease")
				assert.Contains(t, err.Error(), tt.wantErr, "the error must say what failed")
			}
			assert.Equal(t, tt.wantLoads, probe.loads.Load()-loadsBefore, "the loads of the step (only a store without CreateSessionIfAbsent that answered no row is loaded)")
			assert.Equal(t, tt.wantSaves, probe.saves.Load()-savesBefore, "the saves of the step (only a store without CreateSessionIfAbsent whose session does not load is saved)")
			exists, err := sqlite.SessionExists(ctx, "s-row")
			require.NoError(t, err, "the store must answer")
			assert.Equal(t, tt.wantRow, exists, "the session row in the store")
			if tt.seeded || tt.seedLate {
				got, err := sqlite.LoadSession(ctx, "s-row")
				require.NoError(t, err, "the seeded session must load")
				assert.Equal(t, "stored", got.Name, "the stored row must not be written over")
			}
			lines := logs.FilterMessageSnippet("before the session's next write").All()[linesBefore:]
			if tt.wantLine == "" {
				assert.Empty(t, lines, "nothing was written, so no line says a row was created")
				return
			}
			require.Len(t, lines, 1, "one line, on the Memory's logger, says what the step did")
			assert.Contains(t, lines[0].Message, tt.wantLine, "the line must match the outcome")
			assert.Equal(t, "s-row", lines[0].ContextMap()["session_id"], "the line must name the session")
		})
	}
}

// A stand-in whose store then answers "no such session" is the session from
// then on, and its row is saved. When that save fails the session is cached
// with no row, the same state as a failed first save of a new session, and
// it is reported the same way: at error level, on the Memory's logger, with
// the session id. The line was a warning on the global logger, which an
// embedder that set Memory.SetLogger did not see (pre-PR review round 2,
// R13).
func TestReloadPendingSession_AFailedRowSaveIsLoggedOnTheMemoryLogger(t *testing.T) {
	ctx := context.Background()
	sqlite, err := NewSessionStore(filepath.Join(t.TempDir(), "s.db"), observability.NewNoOpTracer())
	require.NoError(t, err, "the store must open")
	t.Cleanup(func() { _ = sqlite.Close() })
	probe := &rowProbeStore{SessionStore: sqlite}
	core, logs := observer.New(zapcore.ErrorLevel)
	m := NewMemoryWithStore(probe)
	m.SetLogger(zap.New(core))

	probe.down.Store(true)
	require.True(t, m.isLoadPlaceholder(m.GetOrCreateSession(ctx, "s-reload")), "precondition: a stand-in")
	probe.down.Store(false)
	probe.failSaves.Store(1)

	got := m.ReloadPendingSession(ctx, "s-reload", "")

	require.False(t, m.isLoadPlaceholder(got), "the store has no such session, so the stand-in is the session")
	lines := logs.FilterMessageSnippet("the store has no such session, and creating its row failed").All()
	require.Len(t, lines, 1, "one line on the Memory's logger, at error level, must report the failed save")
	assert.Equal(t, "s-reload", lines[0].ContextMap()["session_id"], "the line must name the session")
	assert.Contains(t, lines[0].ContextMap()["error"], "database is locked", "the line must carry the save error")
	m.mu.RLock()
	marked := m.rowPending["s-reload"]
	m.mu.RUnlock()
	assert.True(t, marked, "the session must be marked as having no row")
}

// lockProbeCompressor is a compressor whose framing lookup takes the
// Memory's read lock, as a prompt registry that reads agent state can. A
// lookup made while the Memory's write lock is held never returns.
type lockProbeCompressor struct {
	m       *Memory
	lookups atomic.Int32
}

func (c *lockProbeCompressor) CompressMessages(context.Context, []Message) (string, error) {
	return "summary", nil
}
func (c *lockProbeCompressor) IsEnabled() bool { return true }
func (c *lockProbeCompressor) foldPrompt(_ context.Context, key string) string {
	c.lookups.Add(1)
	c.m.GetSession("another-session") // takes m.mu for reading
	return foldPromptFallbacks[key]
}

// A session built while the agent's model changes takes the current
// compressor before it is cached. The compressor's framing text is a
// prompt-registry lookup; getOrCreate must make it without the Memory's
// lock, as applyModelUpdate does, or a registry that calls back into the
// Memory stalls every session.
func TestGetOrCreateSession_ResolvesTheCompressorFramingWithoutTheMemoryLock(t *testing.T) {
	m := NewMemory()
	compressor := &lockProbeCompressor{m: m}
	m.SetCompressor(compressor)
	var once sync.Once
	m.SetSystemPromptFunc(func(context.Context) string {
		// The model changes while the session is built from its snapshot.
		once.Do(func() { m.SetContextLimits(50000, 5000) })
		return "ROM"
	})

	done := make(chan *Session, 1)
	go func() { done <- m.GetOrCreateSession(context.Background(), "built-across") }()
	select {
	case sess := <-done:
		sm, ok := sess.SegmentedMem.(*SegmentedMemory)
		require.True(t, ok, "the session has segmented memory")
		sm.mu.RLock()
		window, reserved, got := sm.tokenBudget.MaxTokens, sm.tokenBudget.ReservedTokens, sm.compressor
		sm.mu.RUnlock()
		assert.Equal(t, 50000, window, "the session took the window set while it was built")
		assert.Equal(t, 5000, reserved, "the session took the reservation set while it was built")
		assert.Same(t, compressor, got, "the session has the Memory's compressor")
		assert.GreaterOrEqual(t, compressor.lookups.Load(), int32(2), "the framing was resolved again for the session built across the change")
	case <-time.After(20 * time.Second):
		t.Fatal("GetOrCreateSession did not return: the compressor's framing was resolved while the Memory's lock was held")
	}
}

// sliceProvider is a value-type LLMProvider with a slice field: comparing two
// of them with == panics ("comparing uncomparable type").
type sliceProvider struct{ tags []string }

func (sliceProvider) Chat(context.Context, []Message, []shuttle.Tool) (*LLMResponse, error) {
	return &LLMResponse{Content: "ok"}, nil
}
func (sliceProvider) Name() string  { return "test" }
func (sliceProvider) Model() string { return "test-model" }

// Building an agent around a value-type provider must not compare providers:
// the compressor's served window is chosen without ==.
func TestNewAgent_AcceptsAnUncomparableValueProvider(t *testing.T) {
	cfg := DefaultConfig()
	cfg.PatternConfig = DefaultPatternConfig()
	cfg.PatternConfig.UseLLMClassifier = false
	// The compressor (and the window choice) is wired only with a prompt
	// registry.
	reg := prompts.NewFileRegistry("../../prompts")
	require.NoError(t, reg.Reload(context.Background()))
	var ag *Agent
	require.NotPanics(t, func() {
		ag = NewAgent(&mockBackend{}, sliceProvider{tags: []string{"a"}}, WithConfig(cfg), WithPrompts(reg))
	})
	assert.NotNil(t, ag.memory.compressor, "the test did not reach the compressor wiring")
}
