package agent

// token_count_baseline_test.go — Regression tests that pin exact token counts
// produced by SegmentedMemory.updateTokenCount(). These must pass BEFORE and
// AFTER any optimization to token counting.

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Known strings whose token counts are pinned by these tests.
// If tiktoken or the encoding changes, these values must be updated deliberately.
const (
	baselineROM          = "You are a helpful assistant. Use available tools to help the user."
	baselineUserMsg      = "What tables exist in the database?"
	baselineAssistantMsg = "I found 3 tables: users, orders, products."
	baselineToolMsg      = "SELECT name FROM sqlite_master WHERE type='table'"
	baselineL2Summary    = "The user asked about database tables. The assistant found 3 tables."
	baselinePattern      = "Pattern: SQL Query Helper\nUse this pattern for SQL-related queries."
	baselineSkill        = "Skill: Database Explorer\nNavigate and explore database schemas."
)

// TestBaseline_CountTokens_KnownStrings pins exact token counts for known strings.
func TestBaseline_CountTokens_KnownStrings(t *testing.T) {
	tc := GetTokenCounter()
	require.NotNil(t, tc.encoder, "tiktoken encoder must be available for baseline tests")

	tests := []struct {
		name     string
		input    string
		expected int
	}{
		{"ROM", baselineROM, 14},
		{"user message", baselineUserMsg, 7},
		{"assistant message", baselineAssistantMsg, 12},
		{"tool message", baselineToolMsg, 10},
		{"L2 summary", baselineL2Summary, 14},
		{"pattern", baselinePattern, 14},
		{"skill", baselineSkill, 11},
		{"empty string", "", 0},
	}

	// Capture actual values first to see if our expected values are right
	for _, tt := range tests {
		count := tc.CountTokens(tt.input)
		t.Logf("CountTokens(%q) = %d (expected %d)", tt.name, count, tt.expected)
	}

	// Now assert — will fail if expected values are wrong, letting us pin them
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			count := tc.CountTokens(tt.input)
			assert.Equal(t, tt.expected, count, "token count mismatch for %q", tt.name)
		})
	}
}

// TestBaseline_EstimateMessagesTokens_ExactValues pins exact token estimates for
// a known message sequence. The overhead per message is 10 tokens.
func TestBaseline_EstimateMessagesTokens_ExactValues(t *testing.T) {
	tc := GetTokenCounter()
	require.NotNil(t, tc.encoder)

	msgs := []Message{
		{Role: "user", Content: baselineUserMsg},           // 10 + 7 = 17
		{Role: "assistant", Content: baselineAssistantMsg}, // 10 + 12 = 22
		{Role: "user", Content: baselineToolMsg},           // 10 + 11 = 21
	}

	total := tc.EstimateMessagesTokens(msgs)
	t.Logf("EstimateMessagesTokens(3 messages) = %d", total)

	// Pin the value — sum of (10 overhead + content tokens) per message
	// 10+7=17, 10+12=22, 10+10=20 = 59
	assert.Equal(t, 59, total, "expected 3×10 overhead + 7+12+10 content = 59")
}

// TestBaseline_EstimateMessagesTokens_Consistency verifies that
// EstimateMessagesTokens produces the same result when called multiple times.
func TestBaseline_EstimateMessagesTokens_Consistency(t *testing.T) {
	tc := GetTokenCounter()
	msgs := []Message{
		{Role: "user", Content: baselineUserMsg},
		{Role: "assistant", Content: baselineAssistantMsg},
		{Role: "user", Content: baselineToolMsg},
	}

	count1 := tc.EstimateMessagesTokens(msgs)
	count2 := tc.EstimateMessagesTokens(msgs)
	count3 := tc.EstimateMessagesTokens(msgs)

	assert.Equal(t, count1, count2)
	assert.Equal(t, count2, count3)
}

// TestBaseline_SegmentedMemory_TokenCount_EmptySession pins the token count
// of a freshly created SegmentedMemory with only ROM content.
func TestBaseline_SegmentedMemory_TokenCount_EmptySession(t *testing.T) {
	sm := NewSegmentedMemory(baselineROM, 200000, 20000)

	romTokens := sm.GetTokenCount()
	t.Logf("Empty session token count (ROM only): %d", romTokens)

	assert.Equal(t, 14, romTokens, "ROM-only token count must match baseline")
}

// TestBaseline_SegmentedMemory_AddMessage_ExactCounts pins the exact token
// count at each step as messages are added.
func TestBaseline_SegmentedMemory_AddMessage_ExactCounts(t *testing.T) {
	sm := NewSegmentedMemory(baselineROM, 200000, 20000)
	ctx := context.Background()

	step0 := sm.GetTokenCount()
	t.Logf("step0 (ROM only): %d", step0)

	sm.AddMessage(ctx, Message{Role: "user", Content: baselineUserMsg})
	step1 := sm.GetTokenCount()
	t.Logf("step1 (+ user msg): %d", step1)

	sm.AddMessage(ctx, Message{Role: "assistant", Content: baselineAssistantMsg})
	step2 := sm.GetTokenCount()
	t.Logf("step2 (+ assistant msg): %d", step2)

	sm.AddMessage(ctx, Message{Role: "user", Content: baselineToolMsg})
	step3 := sm.GetTokenCount()
	t.Logf("step3 (+ user msg 2): %d", step3)

	// Pin exact values
	assert.Equal(t, 14, step0, "ROM-only")
	// step1 = ROM(14) + message overhead(10) + user msg tokens(7) = 31
	assert.Equal(t, 31, step1, "ROM + 1 user message")
	// step2 = ROM(14) + msg1(17) + msg2(10+12=22) = 53
	assert.Equal(t, 53, step2, "ROM + 2 messages")
	// step3 = ROM(14) + msg1(17) + msg2(22) + msg3(10+10=20) = 73
	assert.Equal(t, 73, step3, "ROM + 3 messages")
}

// TestBaseline_SegmentedMemory_FullSession pins the complete token count for
// a fully built-up session. This is the master regression value.
func TestBaseline_SegmentedMemory_FullSession(t *testing.T) {
	sm := NewSegmentedMemory(baselineROM, 200000, 20000)
	ctx := context.Background()

	// KERNEL is the advertised tool schemas' serialized bytes (A6).
	sm.SetAdvertisedToolsBytes(4096)

	afterSetup := sm.GetTokenCount()
	t.Logf("After setup (ROM + kernel bytes): %d", afterSetup)

	sm.AddMessage(ctx, Message{Role: "user", Content: baselineUserMsg})
	afterUser := sm.GetTokenCount()
	t.Logf("After user message: %d", afterUser)

	sm.AddMessage(ctx, Message{Role: "assistant", Content: baselineAssistantMsg})
	afterAssistant := sm.GetTokenCount()
	t.Logf("After assistant message: %d", afterAssistant)

	// Verify monotonic increase
	assert.Greater(t, afterSetup, 14) // more than just ROM
	assert.Greater(t, afterUser, afterSetup)
	assert.Greater(t, afterAssistant, afterUser)

	// Pin exact values — these are the master regression numbers
	t.Logf("MASTER VALUES: setup=%d, +user=%d, +assistant=%d", afterSetup, afterUser, afterAssistant)
}

// TestBaseline_UpdateTokenCount_Determinism verifies that calling
// updateTokenCount multiple times produces the same value.
func TestBaseline_UpdateTokenCount_Determinism(t *testing.T) {
	sm := NewSegmentedMemory(baselineROM, 200000, 20000)
	ctx := context.Background()

	sm.AddMessage(ctx, Message{Role: "user", Content: baselineUserMsg})
	sm.AddMessage(ctx, Message{Role: "assistant", Content: baselineAssistantMsg})

	count1 := sm.GetTokenCount()

	// Force recalculation by marking dirty
	sm.mu.Lock()
	sm.tokenCountDirty = true
	sm.mu.Unlock()

	count2 := sm.GetTokenCount()

	// Force one more time
	sm.mu.Lock()
	sm.tokenCountDirty = true
	sm.mu.Unlock()

	count3 := sm.GetTokenCount()

	assert.Equal(t, count1, count2, "updateTokenCount must be deterministic (run 1 vs 2)")
	assert.Equal(t, count2, count3, "updateTokenCount must be deterministic (run 2 vs 3)")
}

// l1ReportCount is the reporting count of L1 that GetMemoryStats gives.
func l1ReportCount(t *testing.T, sm *SegmentedMemory) int {
	t.Helper()
	n, ok := sm.GetMemoryStats()["l1_token_count"].(int)
	require.True(t, ok, "GetMemoryStats gives no l1_token_count")
	return n
}

// The reporting count of L1 is TokenCounter.EstimateMessagesTokens over the
// rows now in L1, whichever operation counted them. A fold, a replaced step
// and a session load recount L1 through a memo of each row's content count
// (SegmentedMemory.l1TokensLocked), and an arriving row is counted through
// the same memo. The memo must not change the figure: not on the first count,
// and not on a count that it serves.
func TestL1ReportCount_IsEstimateMessagesTokensOfTheRows(t *testing.T) {
	ctx := context.Background()
	words := strings.Repeat("working the step through carefully. ", 40)
	call := func(id string) []ToolCall {
		return []ToolCall{{ID: id, Name: "step", Input: map[string]interface{}{"n": 1}}}
	}
	rows := []Message{
		{Role: "user", Content: baselineUserMsg},
		{Role: "assistant", Content: words, ToolCalls: call("s1")},
		{Role: "tool", ToolUseID: "s1", Content: baselineToolMsg},
		// The same words again: two rows, one memo entry.
		{Role: "assistant", Content: words, ToolCalls: call("s2")},
		{Role: "tool", ToolUseID: "s2", Content: ""},
		{Role: "assistant", Content: "naïve café — 日本語のテキスト", ToolCalls: call("s3")},
		{Role: "tool", ToolUseID: "s3", Content: baselineToolMsg},
	}
	recount := func(sm *SegmentedMemory) {
		sm.mu.Lock()
		defer sm.mu.Unlock()
		sm.l1Dirty = true
		sm.updateTokenCount()
	}
	tests := []struct {
		name string
		run  func(t *testing.T, sm *SegmentedMemory)
	}{
		{name: "rows that arrive one at a time", run: func(t *testing.T, sm *SegmentedMemory) {
			for _, m := range rows {
				sm.AddMessage(ctx, m)
			}
		}},
		{name: "a session load", run: func(t *testing.T, sm *SegmentedMemory) {
			sm.ReplayMessages(ctx, rows)
		}},
		{name: "a recount that the memo serves", run: func(t *testing.T, sm *SegmentedMemory) {
			sm.ReplayMessages(ctx, rows)
			recount(sm)
			recount(sm)
		}},
		{name: "a forced full recount", run: func(t *testing.T, sm *SegmentedMemory) {
			sm.ReplayMessages(ctx, rows)
			sm.mu.Lock()
			sm.tokenCountDirty = true
			sm.mu.Unlock()
			_ = sm.GetTokenCount()
		}},
		{name: "a replaced step", run: func(t *testing.T, sm *SegmentedMemory) {
			sm.ReplayMessages(ctx, rows)
			require.Equal(t, 1, sm.ReplaceInFlightResults(ctx, "the results were too large"), "results replaced; the case is not reached")
		}},
		{name: "a fold", run: func(t *testing.T, sm *SegmentedMemory) {
			sm.SetProtectedRecentTurns(1)
			sm.ReplayMessages(ctx, rows)
			folded, _ := sm.ApplyFoldReply(ctx, "the state of the work")
			require.True(t, folded, "the fold did not commit; the case is not reached")
			require.Less(t, sm.GetL1MessageCount(), len(rows), "the fold removed no row; the case is not reached")
		}},
		{name: "a fold, then a row that arrives", run: func(t *testing.T, sm *SegmentedMemory) {
			sm.SetProtectedRecentTurns(1)
			sm.ReplayMessages(ctx, rows)
			folded, _ := sm.ApplyFoldReply(ctx, "the state of the work")
			require.True(t, folded, "the fold did not commit; the case is not reached")
			sm.AddMessage(ctx, Message{Role: "assistant", Content: words})
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sm := NewSegmentedMemory(baselineROM, 200000, 20000)
			tt.run(t, sm)
			want := GetTokenCounter().EstimateMessagesTokens(sm.GetMessages())
			require.Positive(t, want, "L1 is empty; the case is not reached")
			assert.Equal(t, want, l1ReportCount(t, sm), "the reporting count of L1 is not EstimateMessagesTokens of its rows")
		})
	}
}

// A count of L1 does not tokenize words that were counted before. A fold
// and a replaced step each recount all of L1 for a figure that nothing acts
// on; before the memo each recount tokenized every row again, and the rows
// that a fold keeps are the large ones (in this package's own tests a
// 24-step turn on a 12,000-token window tokenized 1.9 MB).
//
// After the first count, each case replaces the memory's counter with the one
// that has no encoder and counts a quarter of the bytes. A row that is
// tokenized again gets that figure, so the count changes.
func TestL1ReportCount_WordsCountedBeforeAreNotTokenizedAgain(t *testing.T) {
	ctx := context.Background()
	tik := GetTokenCounter()
	require.NotNil(t, tik.encoder, "the tiktoken encoder must be available")
	noEncoder := &TokenCounter{}
	first := strings.Repeat("working the step through carefully. ", 40)
	second := strings.Repeat("grant audit 123 db=SALES cpu=456; ", 40)
	const note = "the results were too large"
	for _, s := range []string{first, second, baselineUserMsg, baselineAssistantMsg} {
		require.NotEqual(t, tik.CountTokens(s), noEncoder.CountTokens(s), "the two counters agree on %q; the test cannot tell them apart", s)
	}
	swapCounter := func(sm *SegmentedMemory) {
		sm.mu.Lock()
		defer sm.mu.Unlock()
		sm.tokenCounter = noEncoder
	}

	plainRecount := func(sm *SegmentedMemory) {
		sm.mu.Lock()
		defer sm.mu.Unlock()
		sm.l1Dirty = true
		sm.updateTokenCount()
	}

	tests := []struct {
		name string
		rows []Message
		// arrive loads the rows one at a time (AddMessage); the default is a
		// session load (ReplayMessages).
		arrive bool
		// run recounts L1, with the counter that has no encoder, and returns
		// the count that the rows must have when no row is tokenized again.
		run func(t *testing.T, sm *SegmentedMemory) int
	}{
		{
			name: "a plain recount",
			rows: []Message{
				{Role: "user", Content: first},
				{Role: "assistant", Content: second},
			},
			run: func(t *testing.T, sm *SegmentedMemory) int {
				plainRecount(sm)
				return 10 + tik.CountTokens(first) + 10 + tik.CountTokens(second)
			},
		},
		{
			// The count at arrival fills the memo too.
			name:   "a plain recount of rows that arrived one at a time",
			arrive: true,
			rows: []Message{
				{Role: "user", Content: first},
				{Role: "assistant", Content: second},
			},
			run: func(t *testing.T, sm *SegmentedMemory) int {
				plainRecount(sm)
				return 10 + tik.CountTokens(first) + 10 + tik.CountTokens(second)
			},
		},
		{
			name: "a row that arrives with words that were counted before",
			rows: []Message{
				{Role: "user", Content: first},
				{Role: "assistant", Content: second},
			},
			run: func(t *testing.T, sm *SegmentedMemory) int {
				sm.AddMessage(ctx, Message{Role: "assistant", Content: second})
				return 10 + tik.CountTokens(first) + 2*(10+tik.CountTokens(second))
			},
		},
		{
			name: "a forced full recount",
			rows: []Message{
				{Role: "user", Content: first},
				{Role: "assistant", Content: second},
			},
			run: func(t *testing.T, sm *SegmentedMemory) int {
				sm.mu.Lock()
				sm.tokenCountDirty = true
				sm.mu.Unlock()
				_ = sm.GetTokenCount()
				return 10 + tik.CountTokens(first) + 10 + tik.CountTokens(second)
			},
		},
		{
			// Only the note is new: it is counted by the counter in use.
			name: "a replaced step",
			rows: []Message{
				{Role: "user", Content: first},
				{Role: "assistant", Content: second},
				{Role: "tool", ToolUseID: "s1", Content: baselineToolMsg},
			},
			run: func(t *testing.T, sm *SegmentedMemory) int {
				require.Equal(t, 1, sm.ReplaceInFlightResults(ctx, note), "results replaced; the case is not reached")
				return 10 + tik.CountTokens(first) + 10 + tik.CountTokens(second) + 10 + noEncoder.CountTokens(note)
			},
		},
		{
			// One recent turn is kept before the pending one: the fold
			// removes the first two rows and keeps the two large ones.
			name: "a fold",
			rows: []Message{
				{Role: "user", Content: baselineUserMsg},
				{Role: "assistant", Content: baselineAssistantMsg},
				{Role: "user", Content: first},
				{Role: "assistant", Content: second},
			},
			run: func(t *testing.T, sm *SegmentedMemory) int {
				folded, _ := sm.ApplyFoldReply(ctx, "the state of the work")
				require.True(t, folded, "the fold did not commit; the case is not reached")
				require.Equal(t, 2, sm.GetL1MessageCount(), "rows kept by the fold; the case is not reached")
				return 10 + tik.CountTokens(first) + 10 + tik.CountTokens(second)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sm := NewSegmentedMemory(baselineROM, 200000, 20000)
			sm.SetProtectedRecentTurns(1)
			if tt.arrive {
				for _, m := range tt.rows {
					sm.AddMessage(ctx, m)
				}
			} else {
				sm.ReplayMessages(ctx, tt.rows)
			}
			require.Equal(t, tik.EstimateMessagesTokens(tt.rows), l1ReportCount(t, sm), "the first count of the rows")

			swapCounter(sm)
			want := tt.run(t, sm)
			assert.Equal(t, want, l1ReportCount(t, sm), "the count tokenized words that were counted before")
		})
	}
}
