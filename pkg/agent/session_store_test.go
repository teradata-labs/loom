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
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
)

func TestNewSessionStore(t *testing.T) {
	tmpfile := t.TempDir() + "/test.db"
	defer func() { _ = os.Remove(tmpfile) }()

	tracer := observability.NewNoOpTracer()
	store, err := NewSessionStore(tmpfile, tracer)
	if err != nil {
		t.Fatalf("Expected no error, got %v", err)
	}
	defer func() { _ = store.Close() }()

	if store == nil {
		t.Fatal("Expected non-nil store")
	}

	if store.db == nil {
		t.Error("Expected database to be initialized")
	}
}

func TestSessionStore_SaveAndLoad(t *testing.T) {
	tmpfile := t.TempDir() + "/test.db"
	defer func() { _ = os.Remove(tmpfile) }()

	tracer := observability.NewNoOpTracer()
	store, err := NewSessionStore(tmpfile, tracer)
	if err != nil {
		t.Fatalf("Expected no error, got %v", err)
	}
	defer func() { _ = store.Close() }()

	ctx := context.Background()

	// Create and save session
	session := &Session{
		ID:           "test-session",
		Messages:     []Message{{Role: "user", Content: "hello"}},
		Context:      map[string]interface{}{"key": "value"},
		CreatedAt:    time.Now(),
		UpdatedAt:    time.Now(),
		TotalCostUSD: 0.05,
		TotalTokens:  100,
	}

	err = store.SaveSession(ctx, session)
	if err != nil {
		t.Fatalf("Expected no error saving, got %v", err)
	}

	// Load session
	loaded, err := store.LoadSession(ctx, "test-session")
	if err != nil {
		t.Fatalf("Expected no error loading, got %v", err)
	}

	if loaded.ID != "test-session" {
		t.Errorf("Expected ID 'test-session', got %s", loaded.ID)
	}

	if loaded.TotalCostUSD != 0.05 {
		t.Errorf("Expected cost 0.05, got %f", loaded.TotalCostUSD)
	}

	if loaded.TotalTokens != 100 {
		t.Errorf("Expected 100 tokens, got %d", loaded.TotalTokens)
	}

	if val, ok := loaded.Context["key"].(string); !ok || val != "value" {
		t.Error("Expected context to be preserved")
	}
}

func TestSessionStore_SaveMessage(t *testing.T) {
	tmpfile := t.TempDir() + "/test.db"
	defer func() { _ = os.Remove(tmpfile) }()

	tracer := observability.NewNoOpTracer()
	store, err := NewSessionStore(tmpfile, tracer)
	if err != nil {
		t.Fatalf("Expected no error, got %v", err)
	}
	defer func() { _ = store.Close() }()

	ctx := context.Background()

	// Create session first
	session := &Session{
		ID:        "test-session",
		Messages:  []Message{},
		Context:   make(map[string]interface{}),
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
	}
	_ = store.SaveSession(ctx, session)

	// Save message
	msg := Message{
		Role:       "user",
		Content:    "test message",
		Timestamp:  time.Now(),
		TokenCount: 10,
		CostUSD:    0.001,
	}

	err = store.SaveMessage(ctx, "test-session", &msg, false)
	if err != nil {
		t.Fatalf("Expected no error, got %v", err)
	}

	// Load messages
	messages, err := store.LoadMessages(ctx, "test-session")
	if err != nil {
		t.Fatalf("Expected no error loading messages, got %v", err)
	}

	if len(messages) != 1 {
		t.Errorf("Expected 1 message, got %d", len(messages))
	}

	if messages[0].Content != "test message" {
		t.Errorf("Expected content 'test message', got %s", messages[0].Content)
	}

	if messages[0].TokenCount != 10 {
		t.Errorf("Expected 10 tokens, got %d", messages[0].TokenCount)
	}
}

func TestSessionStore_SaveToolExecution(t *testing.T) {
	tmpfile := t.TempDir() + "/test.db"
	defer func() { _ = os.Remove(tmpfile) }()

	tracer := observability.NewNoOpTracer()
	store, err := NewSessionStore(tmpfile, tracer)
	if err != nil {
		t.Fatalf("Expected no error, got %v", err)
	}
	defer func() { _ = store.Close() }()

	ctx := context.Background()

	// Create session first
	session := &Session{
		ID:        "test-session",
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
		Context:   make(map[string]interface{}),
	}
	_ = store.SaveSession(ctx, session)

	// Save tool execution
	exec := ToolExecution{
		ToolName: "execute_sql",
		Input:    map[string]interface{}{"query": "SELECT 1"},
		Result:   nil,
		Error:    nil,
	}

	err = store.SaveToolExecution(ctx, "test-session", exec)
	if err != nil {
		t.Fatalf("Expected no error, got %v", err)
	}
}

func TestSessionStore_SaveToolExecution_MCPFailures(t *testing.T) {
	tmpfile := t.TempDir() + "/test.db"
	defer func() { _ = os.Remove(tmpfile) }()

	tracer := observability.NewNoOpTracer()
	store, err := NewSessionStore(tmpfile, tracer)
	if err != nil {
		t.Fatalf("Expected no error, got %v", err)
	}
	defer func() { _ = store.Close() }()

	ctx := context.Background()

	// Create session first
	session := &Session{
		ID:        "test-session",
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
		Context:   make(map[string]interface{}),
	}
	_ = store.SaveSession(ctx, session)

	tests := []struct {
		name        string
		exec        ToolExecution
		expectError bool
		errorMsg    string
	}{
		{
			name: "Go error should be recorded",
			exec: ToolExecution{
				ToolName: "test_tool",
				Input:    map[string]interface{}{"query": "SELECT 1"},
				Result:   nil,
				Error:    &testError{msg: "connection failed"},
			},
			expectError: true,
			errorMsg:    "connection failed",
		},
		{
			name: "MCP tool failure should be recorded",
			exec: ToolExecution{
				ToolName: "teradata_sample_table",
				Input:    map[string]interface{}{"limit": "10"},
				Result: &shuttle.Result{
					Success: false,
					Error: &shuttle.Error{
						Code:    "MCP_CALL_FAILED",
						Message: "invalid arguments: [limit: Invalid type. Expected: integer, given: string]",
					},
				},
				Error: nil, // No Go error, but Result.Success = false
			},
			expectError: true,
			errorMsg:    "MCP_CALL_FAILED: invalid arguments",
		},
		{
			name: "Successful tool should have no error",
			exec: ToolExecution{
				ToolName: "teradata_list_databases",
				Input:    map[string]interface{}{},
				Result: &shuttle.Result{
					Success: true,
					Data:    "databases retrieved",
				},
				Error: nil,
			},
			expectError: false,
			errorMsg:    "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := store.SaveToolExecution(ctx, "test-session", tt.exec)
			if err != nil {
				t.Fatalf("Expected no error saving, got %v", err)
			}

			// Query database to verify error column
			query := `SELECT error FROM tool_executions WHERE tool_name = ? ORDER BY timestamp DESC LIMIT 1`
			row := store.db.QueryRowContext(ctx, query, tt.exec.ToolName)

			var errorMsg *string
			if err := row.Scan(&errorMsg); err != nil {
				t.Fatalf("Failed to query tool execution: %v", err)
			}

			if tt.expectError {
				if errorMsg == nil {
					t.Errorf("Expected error to be recorded, but error column is NULL")
				} else if tt.errorMsg != "" && len(*errorMsg) > 0 {
					// Check error message contains expected substring
					if !contains(*errorMsg, tt.errorMsg) {
						t.Errorf("Expected error to contain '%s', got '%s'", tt.errorMsg, *errorMsg)
					}
				}
			} else {
				if errorMsg != nil {
					t.Errorf("Expected no error, but got: %s", *errorMsg)
				}
			}
		})
	}
}

// Helper types for testing
type testError struct {
	msg string
}

func (e *testError) Error() string {
	return e.msg
}

func contains(s, substr string) bool {
	return len(s) >= len(substr) && (s == substr || len(s) > len(substr) && findSubstring(s, substr))
}

func findSubstring(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}

func TestSessionStore_DeleteSession(t *testing.T) {
	tmpfile := t.TempDir() + "/test.db"
	defer func() { _ = os.Remove(tmpfile) }()

	tracer := observability.NewNoOpTracer()
	store, err := NewSessionStore(tmpfile, tracer)
	if err != nil {
		t.Fatalf("Expected no error, got %v", err)
	}
	defer func() { _ = store.Close() }()

	ctx := context.Background()

	// Create session
	session := &Session{
		ID:        "test-session",
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
		Context:   make(map[string]interface{}),
	}
	_ = store.SaveSession(ctx, session)

	// Verify it exists
	_, err = store.LoadSession(ctx, "test-session")
	if err != nil {
		t.Fatal("Expected session to exist")
	}

	// Delete it
	err = store.DeleteSession(ctx, "test-session")
	if err != nil {
		t.Fatalf("Expected no error deleting, got %v", err)
	}

	// Verify it's gone
	_, err = store.LoadSession(ctx, "test-session")
	if err == nil {
		t.Error("Expected error loading deleted session")
	}
}

func TestSessionStore_ListSessions(t *testing.T) {
	tmpfile := t.TempDir() + "/test.db"
	defer func() { _ = os.Remove(tmpfile) }()

	tracer := observability.NewNoOpTracer()
	store, err := NewSessionStore(tmpfile, tracer)
	if err != nil {
		t.Fatalf("Expected no error, got %v", err)
	}
	defer func() { _ = store.Close() }()

	ctx := context.Background()

	// Create multiple sessions
	for i := 0; i < 3; i++ {
		session := &Session{
			ID:        "session-" + string(rune('A'+i)),
			CreatedAt: time.Now(),
			UpdatedAt: time.Now(),
			Context:   make(map[string]interface{}),
		}
		_ = store.SaveSession(ctx, session)
	}

	sessions, err := store.ListSessions(ctx)
	if err != nil {
		t.Fatalf("Expected no error, got %v", err)
	}

	if len(sessions) != 3 {
		t.Errorf("Expected 3 sessions, got %d", len(sessions))
	}
}

func TestSessionStore_GetStats(t *testing.T) {
	tmpfile := t.TempDir() + "/test.db"
	defer func() { _ = os.Remove(tmpfile) }()

	tracer := observability.NewNoOpTracer()
	store, err := NewSessionStore(tmpfile, tracer)
	if err != nil {
		t.Fatalf("Expected no error, got %v", err)
	}
	defer func() { _ = store.Close() }()

	ctx := context.Background()

	// Create session with messages and tool executions
	session := &Session{
		ID:           "test-session",
		CreatedAt:    time.Now(),
		UpdatedAt:    time.Now(),
		Context:      make(map[string]interface{}),
		TotalCostUSD: 0.10,
		TotalTokens:  200,
	}
	_ = store.SaveSession(ctx, session)

	msg := Message{
		Role:      "user",
		Content:   "test",
		Timestamp: time.Now(),
	}
	_ = store.SaveMessage(ctx, "test-session", &msg, false)

	exec := ToolExecution{
		ToolName: "test_tool",
		Input:    map[string]interface{}{},
	}
	_ = store.SaveToolExecution(ctx, "test-session", exec)

	// Get stats
	stats, err := store.GetStats(ctx)
	if err != nil {
		t.Fatalf("Expected no error, got %v", err)
	}

	if stats.SessionCount != 1 {
		t.Errorf("Expected 1 session, got %d", stats.SessionCount)
	}

	if stats.MessageCount != 1 {
		t.Errorf("Expected 1 message, got %d", stats.MessageCount)
	}

	if stats.ToolExecutionCount != 1 {
		t.Errorf("Expected 1 tool execution, got %d", stats.ToolExecutionCount)
	}

	if stats.TotalCostUSD != 0.10 {
		t.Errorf("Expected cost 0.10, got %f", stats.TotalCostUSD)
	}

	if stats.TotalTokens != 200 {
		t.Errorf("Expected 200 tokens, got %d", stats.TotalTokens)
	}
}

func TestSessionStore_ConcurrentWrites(t *testing.T) {
	tmpfile := t.TempDir() + "/test.db"
	defer func() { _ = os.Remove(tmpfile) }()

	tracer := observability.NewNoOpTracer()
	store, err := NewSessionStore(tmpfile, tracer)
	if err != nil {
		t.Fatalf("Expected no error, got %v", err)
	}
	defer func() { _ = store.Close() }()

	ctx := context.Background()

	// Create initial session
	session := &Session{
		ID:        "concurrent-session",
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
		Context:   make(map[string]interface{}),
	}
	_ = store.SaveSession(ctx, session)

	// Write messages concurrently
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			msg := Message{
				Role:      "user",
				Content:   "concurrent message",
				Timestamp: time.Now(),
			}
			_ = store.SaveMessage(ctx, "concurrent-session", &msg, false)
		}(i)
	}

	wg.Wait()

	// Verify all messages were saved
	messages, err := store.LoadMessages(ctx, "concurrent-session")
	if err != nil {
		t.Fatalf("Expected no error loading messages, got %v", err)
	}

	if len(messages) != 50 {
		t.Errorf("Expected 50 messages, got %d", len(messages))
	}
}

func TestMemory_WithStore_Integration(t *testing.T) {
	tmpfile := t.TempDir() + "/test.db"
	defer func() { _ = os.Remove(tmpfile) }()

	tracer := observability.NewNoOpTracer()
	store, err := NewSessionStore(tmpfile, tracer)
	if err != nil {
		t.Fatalf("Expected no error, got %v", err)
	}
	defer func() { _ = store.Close() }()

	mem := NewMemoryWithStore(store)

	// Create session
	ctx := context.Background()
	session := mem.GetOrCreateSession(ctx, "persistent-session")
	session.AddMessage(ctx, Message{Role: "user", Content: "test"})

	// Persist message
	err = mem.PersistMessage(ctx, "persistent-session", &session.Messages[0], false)
	if err != nil {
		t.Fatalf("Expected no error persisting message, got %v", err)
	}

	// Clear memory cache
	mem.ClearAll()

	// Session should be reloaded from store
	reloaded := mem.GetOrCreateSession(ctx, "persistent-session")
	if len(reloaded.Messages) != 1 {
		t.Errorf("Expected 1 message to be reloaded, got %d", len(reloaded.Messages))
	}

	if reloaded.Messages[0].Content != "test" {
		t.Error("Expected message content to be preserved")
	}
}

// TestSessionStore_ConcurrentLoadSession exercises the re-entrant RLock deadlock scenario.
// LoadSession acquires RLock then calls loadMessagesLocked (which must NOT re-acquire RLock).
// If the internal call used the public LoadMessages (which also acquires RLock), a writer
// waiting between the two acquisitions would cause a deadlock with Go's sync.RWMutex.
//
// This test runs 10 concurrent LoadSession goroutines against 10 concurrent SaveMessage
// goroutines to create write-contention that triggers the deadlock window.
func TestSessionStore_ConcurrentLoadSession(t *testing.T) {
	tmpfile := t.TempDir() + "/test.db"
	defer func() { _ = os.Remove(tmpfile) }()

	tracer := observability.NewNoOpTracer()
	store, err := NewSessionStore(tmpfile, tracer)
	if err != nil {
		t.Fatalf("Expected no error, got %v", err)
	}
	defer func() { _ = store.Close() }()

	ctx := context.Background()

	// Create session with some initial messages
	session := &Session{
		ID:        "deadlock-test-session",
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
		Context:   map[string]interface{}{"test": "deadlock"},
	}
	if err := store.SaveSession(ctx, session); err != nil {
		t.Fatalf("Failed to save session: %v", err)
	}

	// Seed a few messages so LoadSession has data to load
	for i := 0; i < 5; i++ {
		msg := Message{
			Role:      "user",
			Content:   fmt.Sprintf("seed message %d", i),
			Timestamp: time.Now(),
		}
		if err := store.SaveMessage(ctx, "deadlock-test-session", &msg, false); err != nil {
			t.Fatalf("Failed to seed message: %v", err)
		}
	}

	var wg sync.WaitGroup
	errs := make(chan error, 20)

	// 10 goroutines doing LoadSession (readers)
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			loaded, err := store.LoadSession(ctx, "deadlock-test-session")
			if err != nil {
				errs <- fmt.Errorf("LoadSession failed: %w", err)
				return
			}
			if loaded.ID != "deadlock-test-session" {
				errs <- fmt.Errorf("unexpected session ID: %s", loaded.ID)
				return
			}
			if len(loaded.Messages) < 5 {
				errs <- fmt.Errorf("expected at least 5 messages, got %d", len(loaded.Messages))
			}
		}()
	}

	// 10 goroutines doing SaveMessage (writers) to create contention
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			msg := Message{
				Role:      "assistant",
				Content:   fmt.Sprintf("concurrent write %d", id),
				Timestamp: time.Now(),
			}
			if err := store.SaveMessage(ctx, "deadlock-test-session", &msg, false); err != nil {
				errs <- fmt.Errorf("SaveMessage failed: %w", err)
			}
		}(i)
	}

	wg.Wait()
	close(errs)

	for err := range errs {
		t.Error(err)
	}

	// Verify final state: at least 15 messages (5 seed + 10 concurrent writes)
	messages, err := store.LoadMessages(ctx, "deadlock-test-session")
	if err != nil {
		t.Fatalf("Final LoadMessages failed: %v", err)
	}
	if len(messages) != 15 {
		t.Errorf("Expected 15 messages, got %d", len(messages))
	}
}

// What a session has cost is the sum of what its messages cost — every one,
// folded or not — and nothing of another session's.
func TestSessionStore_SessionCostIsTheSumOfItsMessages(t *testing.T) {
	store, err := NewSessionStore(t.TempDir()+"/test.db", observability.NewNoOpTracer())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	ctx := context.Background()
	for _, id := range []string{"mine", "other"} {
		_ = store.SaveSession(ctx, &Session{ID: id, Context: map[string]interface{}{}, CreatedAt: time.Now(), UpdatedAt: time.Now()})
	}
	for _, m := range []struct {
		session string
		cost    float64
		folded  bool
	}{{"mine", 0.25, false}, {"mine", 0.5, true}, {"mine", 0, false}, {"other", 4, false}} {
		msg := Message{Role: "assistant", Content: "x", Timestamp: time.Now(), CostUSD: m.cost, Folded: m.folded}
		if err := store.SaveMessage(ctx, m.session, &msg, false); err != nil {
			t.Fatal(err)
		}
	}
	got, err := store.SessionCost(ctx, "mine")
	if err != nil || got != 0.75 {
		t.Fatalf("the session cost $%.2f (%v), want $0.75", got, err)
	}
	if got, err := store.SessionCost(ctx, "nobody"); err != nil || got != 0 {
		t.Fatalf("a session with no messages cost $%.2f (%v)", got, err)
	}
}

// CreateSessionIfAbsent inserts a missing row and leaves an existing row as
// it is: a stand-in is never saved over a stored session (E7).
func TestSessionStore_CreateSessionIfAbsent(t *testing.T) {
	ctx := context.Background()
	store, err := NewSessionStore(filepath.Join(t.TempDir(), "s.db"), observability.NewNoOpTracer())
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	created, err := store.CreateSessionIfAbsent(ctx, &Session{ID: "s-new", AgentID: "a", CreatedAt: time.Now(), UpdatedAt: time.Now()})
	require.NoError(t, err, "a missing row is created")
	assert.True(t, created, "the row was inserted")
	exists, err := store.SessionExists(ctx, "s-new")
	require.NoError(t, err)
	assert.True(t, exists, "the row exists")

	require.NoError(t, store.SaveSession(ctx, &Session{ID: "s-kept", AgentID: "a", Name: "kept",
		Context: map[string]interface{}{"k": "v"}, TotalCostUSD: 1.5, CreatedAt: time.Now(), UpdatedAt: time.Now()}))
	created, err = store.CreateSessionIfAbsent(ctx, &Session{ID: "s-kept", AgentID: "other", Context: map[string]interface{}{}, CreatedAt: time.Now(), UpdatedAt: time.Now()})
	require.NoError(t, err, "an existing row is not an error")
	assert.False(t, created, "nothing was inserted")
	got, err := store.LoadSession(ctx, "s-kept")
	require.NoError(t, err)
	assert.Equal(t, "kept", got.Name, "the name is unchanged")
	assert.Equal(t, "a", got.AgentID, "the agent is unchanged")
	assert.Equal(t, "v", got.Context["k"], "the context is unchanged")
	assert.InDelta(t, 1.5, got.TotalCostUSD, 1e-9, "the cost is unchanged")
}

// WriteAtomically makes the session writes inside it one unit: all of them
// are stored when the function returns nil, and none when it returns an
// error or panics. After each outcome the store lock is free: the next
// operation answers. A reader on another goroutine that starts while the
// transaction is open sees none of its rows, or all of them once it
// committed; it never sees a part.
func TestSessionStore_WriteAtomicallyStoresAllOrNothing(t *testing.T) {
	errStop := fmt.Errorf("stop")
	tests := []struct {
		name string
		// end is how the function ends, after it wrote a session, two rows
		// and a summary.
		end func() error
		// wantErr is the error WriteAtomically must return; panics is
		// whether the function panics instead.
		wantErr  error
		panics   bool
		wantRows int
	}{
		{name: "the function returns nil", end: func() error { return nil }, wantRows: 2},
		{name: "the function returns an error", end: func() error { return errStop }, wantErr: errStop},
		{name: "the function panics", end: func() error { panic("the write panicked") }, panics: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			store, err := NewSessionStore(filepath.Join(t.TempDir(), "s.db"), observability.NewNoOpTracer())
			require.NoError(t, err, "open the store")
			t.Cleanup(func() { _ = store.Close() })

			// The reader starts when the transaction has written its rows.
			wrote := make(chan struct{})
			seen := make(chan int, 1)
			go func() {
				<-wrote
				rows, rerr := store.ListMessagesBySeqRange(ctx, "s", 0, 1<<62)
				if rerr != nil {
					seen <- -1
					return
				}
				seen <- len(rows)
			}()
			write := func(ctx context.Context) error {
				created, err := store.CreateSessionIfAbsent(ctx, &Session{ID: "s", AgentID: "a", CreatedAt: time.Now(), UpdatedAt: time.Now()})
				if err != nil || !created {
					return fmt.Errorf("claim the session: created=%v: %w", created, err)
				}
				first := &Message{Role: "user", Content: "one"}
				if err := store.SaveMessage(ctx, "s", first, true); err != nil {
					return err
				}
				if err := store.SaveMessage(ctx, "s", &Message{Role: "assistant", Content: "two"}, false); err != nil {
					return err
				}
				var seq int64
				if _, err := fmt.Sscan(first.ID, &seq); err != nil {
					return fmt.Errorf("the first row has no id: %w", err)
				}
				// A call inside the transaction joins it: these writes are
				// committed or rolled back with the ones above.
				if err := store.WriteAtomically(ctx, func(ctx context.Context) error {
					if err := store.FoldMessages(ctx, "s", []int64{seq}, 1, "summary"); err != nil {
						return err
					}
					return store.SaveSession(ctx, &Session{ID: "s", AgentID: "a", Name: "saved", CreatedAt: time.Now(), UpdatedAt: time.Now()})
				}); err != nil {
					return err
				}
				close(wrote)
				return tt.end()
			}
			if tt.panics {
				require.Panics(t, func() { _ = store.WriteAtomically(ctx, write) }, "the panic must reach the caller")
			} else {
				err = store.WriteAtomically(ctx, write)
				if tt.wantErr != nil {
					require.ErrorIs(t, err, tt.wantErr, "the function's error must be returned")
				} else {
					require.NoError(t, err, "the transaction must commit")
				}
			}

			assert.Contains(t, []int{0, tt.wantRows}, <-seen, "a reader that started during the transaction sees none of its rows, or all of them after a commit")
			want := map[string]int{"sessions": 0, "messages": 0, "memory_snapshots": 0, "tool_executions": 0}
			if tt.wantRows > 0 {
				want = map[string]int{"sessions": 1, "messages": tt.wantRows, "memory_snapshots": 1, "tool_executions": 0}
			}
			assert.Equal(t, want, storedRowsOf(t, store, "s"), "what the store holds after the transaction")
			exists, err := store.SessionExists(ctx, "s")
			require.NoError(t, err, "the store must answer after the transaction")
			assert.Equal(t, tt.wantRows > 0, exists, "the session exists only after a commit")
			if tt.wantRows > 0 {
				got, err := store.LoadSession(ctx, "s")
				require.NoError(t, err, "load the committed session")
				require.NotNil(t, got, "the committed session loads")
				assert.Equal(t, "saved", got.Name, "the save inside the transaction is stored")
			}
		})
	}
}
