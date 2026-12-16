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

// ContextCompilation (HLD §5): data structures hold no logic — ALL logic lives
// in the one algorithm here, run at every LLM call. Compile renders the context
// (offload is a pure render condition); releasePressure is the only mechanism
// that mutates context state (write-once flags + summary versions), entered
// only from the provider's context-too-long refusal.

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"hash"
	"maps"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"go.uber.org/zap"
)

// summaryState is L2 — the session summary: ONE cumulative text, persisted as
// version rows; the newest version is the summary (HLD §2, §5.4). labels is
// the join (labelJoin, default per WithLabelJoin's doc) of the labels of every
// message the summary replaced; it rides the summary message the compile
// emits, and the fold snapshot restores it after a restart.
type summaryState struct {
	n      int
	text   string
	labels map[string]string
}

// summaryRowOpen is the opening of the compiled summary row with heading as
// its first line. The row's text comes from the prompt registry
// (summaryRowHeadingKey, summaryRowCaveatKey; resolved by SetCompressor), so
// the estimate and the request log recognise the row by the opening this
// memory sends, not by a fixed string.
func summaryRowOpen(heading string) string {
	return "<system-reminder>\n" + heading + "\n\n"
}

// summaryRowPrefix is the opening of the summary row with the shipped
// heading: the row of a memory whose compressor has no registry entry, and
// the request log's default when no segmented memory is in play.
var summaryRowPrefix = summaryRowOpen(foldPromptFallbacks[summaryRowHeadingKey])

// summaryRowOpenLocked is the opening of this memory's summary row. Must
// hold lock.
func (sm *SegmentedMemory) summaryRowOpenLocked() string {
	if sm.summaryHeading == "" {
		return summaryRowPrefix
	}
	return summaryRowOpen(sm.summaryHeading)
}

// summaryRowCaveatLocked is the line after the summary in this memory's
// summary row. Must hold lock.
func (sm *SegmentedMemory) summaryRowCaveatLocked() string {
	if sm.summaryCaveat == "" {
		return foldPromptFallbacks[summaryRowCaveatKey]
	}
	return sm.summaryCaveat
}

// SummaryRowPrefix is the opening of the summary row this memory compiles.
// chatWithRetry passes it to the request log, which counts that row as the
// summary.
func (sm *SegmentedMemory) SummaryRowPrefix() string {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return sm.summaryRowOpenLocked()
}

// syntheticFailedResult is the normative text of HLD §5.2 step 7: a call with
// no matching result row gets a synthetic failed result emitted in its place —
// synthetic, never strip, because the signature is the re-run door.
const syntheticFailedResult = "[no result recorded — the call did not complete. Re-run it if needed.]"

// toolCallPair is one call and the result paired with it by
// pairToolResults: row is the index of the assistant row in the paired
// slice, call the call's index in its ToolCalls, and result the index of
// the tool row.
type toolCallPair struct{ row, call, result int }

// pairToolResults pairs each tool row of rows (in row order) with the call it
// answers: the first unanswered call with the row's ToolUseID in the nearest
// preceding assistant row that still has one. Tool-call IDs are not unique:
// Gemini uses the function name as the ID, so IDs repeat in a session, and
// Ollama before v0.12.10 sends none (an empty ID pairs with an empty ID, by
// position). Matching on the ID alone let one result answer, or fold, every
// call that shares its ID. A tool row with no unanswered call is unpaired.
// dropFoldedCalls, foldedSkillLoads and Memory.reFireOnRestore use it.
func pairToolResults(rows []Message) []toolCallPair {
	type open struct {
		row   int
		calls []int // unanswered call indices with one ID, in call order
	}
	pending := make(map[string][]*open) // ID -> assistant rows with unanswered calls of it, oldest first
	var pairs []toolCallPair
	for i := range rows {
		switch rows[i].Role {
		case "assistant":
			byID := make(map[string]*open)
			for j, c := range rows[i].ToolCalls {
				o := byID[c.ID]
				if o == nil {
					o = &open{row: i}
					byID[c.ID] = o
					pending[c.ID] = append(pending[c.ID], o)
				}
				o.calls = append(o.calls, j)
			}
		case "tool":
			id := rows[i].ToolUseID
			stack := pending[id]
			for len(stack) > 0 {
				o := stack[len(stack)-1]
				if len(o.calls) == 0 {
					stack = stack[:len(stack)-1]
					continue
				}
				pairs = append(pairs, toolCallPair{row: o.row, call: o.calls[0], result: i})
				o.calls = o.calls[1:]
				break
			}
			pending[id] = stack
		}
	}
	return pairs
}

// compileLocked is ContextCompilation §5.2 steps 1–7: KERNEL rides the provider
// tools parameter (its bytes are counted via kernelBytes); ROM; the summary's
// newest version as one system message; then L1 in seq order under the five
// render cases, with pair atomicity restored by synthetic failed results.
// Must hold lock.
func (sm *SegmentedMemory) compileLocked() []Message {
	// Fingerprinting hashes the whole context; it is only read when a
	// settled thinking row has a recorded fingerprint to compare against.
	out, _ := sm.compilePrefixLocked(sm.contextMessages, sm.currentTurnLocked(), len(sm.thinkingPrefix) > 0)
	return out
}

// compileMessagesLocked is compileLocked over msgs, rendered for turn t. The
// fold call compiles the settled context — everything before the pending pair
// — through it, rendered for the same turn as the call before it, so its
// bytes and breakpoints are that call's prefix. Must hold lock.
func (sm *SegmentedMemory) compileMessagesLocked(msgs []Message, t int64) []Message {
	out, _ := sm.compilePrefixLocked(msgs, t, len(sm.thinkingPrefix) > 0)
	return out
}

// compilePrefixLocked compiles msgs, rendered for turn t, and, when
// fingerprint is set, returns the fingerprint of the compiled list (see
// thinkingPrefix); without it no settled turn keeps its thinking blocks and
// the sum is zero. Must hold lock.
func (sm *SegmentedMemory) compilePrefixLocked(msgs []Message, t int64, fingerprint bool) ([]Message, [sha256.Size]byte) {
	out := make([]Message, 0, len(msgs)+2)

	// prefix fingerprints out as it grows: every append goes through push, so
	// prefix.Sum at any point is the fingerprint of everything before the next
	// message. It starts from the request identity — the model and the
	// advertised tool schemas — which the provider also checks a replayed
	// thinking block against, and which a tool or model change alters without
	// changing a message.
	var prefix hash.Hash
	if fingerprint {
		prefix = sha256.New()
		writeField(prefix, sm.requestModel)
		writeField(prefix, string(sm.requestToolsDigest[:]))
	}
	push := func(m Message) {
		out = append(out, m)
		if prefix != nil {
			writeMessageFingerprint(prefix, &out[len(out)-1])
		}
	}

	// Step 2: ROM. Its own cache breakpoint — the most stable prefix; survives a
	// fold, which only invalidates from the summary downward.
	if sm.romContent != "" {
		push(Message{Role: "system", Content: sm.romContent, CacheBreakpoint: true})
	}

	// Step 3: the summary's newest version — CONVERSATION content, not system.
	// The summary is the folded past, the model's own testimony; it renders as
	// a user-role reminder at the head of the conversation region (loom's
	// established harness-message pattern). Deliberately NO cache breakpoint
	// and no system role: a summary block in the system region consumed a
	// marker slot, and the client cap (4 minus the tool list) then dropped
	// till-NOW — the only marker that caches the session tail in a one-turn
	// (one-shot CLI) session, so every post-fold call re-billed its whole
	// tail as raw input. As a conversation message it is covered by the
	// lastStable/till-NOW markers like any other row, and a fold invalidates
	// from HERE down — ROM and the tool schemas stay cached across folds.
	if sm.summary.text != "" {
		push(Message{Role: "user",
			Content: sm.summaryRowOpenLocked() + sm.summary.text +
				"\n\n" + sm.summaryRowCaveatLocked() + "\n</system-reminder>",
			// Cloned: the compiled row must not alias the live summary's map
			// — a reader that mutates it would corrupt the summary itself.
			Labels: maps.Clone(sm.summary.labels)})
	}

	// Render cases + pair atomicity. Track the message cache breakpoint: the
	// last message before any CURRENT-TURN content that can re-render at
	// settle. An offload-exempt tool's current-turn result renders whole and
	// re-renders truncated once the turn settles, so caching it would
	// mismatch the next call's prefix. Non-exempt over-threshold rows render
	// their truncated §4.1 bytes from the first compile and never change;
	// they sit behind the same freeze conservatively.
	lastStable, frozen := len(out)-1, false
	// The turn's pinned reminders (turnNotes), each after the current-turn
	// rows that preceded it when it was sent. A reminder is gone once the turn
	// settles, so like (a) and (b) it freezes the message breakpoint: the next
	// turn can read the cache up to the row before the turn's first reminder.
	notes := sm.turnNotesLocked(t)
	seen := 0
	flushNotes := func(all bool) {
		for len(notes) > 0 && (all || notes[0].after <= seen) {
			push(Message{Role: "user", Content: notes[0].content, Turn: t})
			frozen = true
			notes = notes[1:]
		}
	}
	emit := func(m *Message) {
		if m.Turn == t {
			seen++
		}
		r := sm.renderLocked(m, t)
		// Cloned: the compiled row must not alias the live row's Labels — a
		// reader that mutates one (Session.GetMessages / GetMessagesForLLM)
		// would change live state, and the next fold would persist the edit.
		r.Labels = maps.Clone(r.Labels)
		if prefix != nil && m.Role == "assistant" && len(m.ThinkingBlocks) > 0 && r.ThinkingBlocks == nil &&
			sm.thinkingPrefixMatchesLocked(m, prefix) {
			// A settled turn keeps its thinking blocks while everything before
			// them renders as it did when the model wrote them (thinkingPrefix).
			r.ThinkingBlocks = m.ThinkingBlocks
		}
		push(r)
		// Advance only onto messages that can carry a wire cache marker: a
		// text-empty message (an assistant tool-call shell) gets no
		// cache_control from the provider clients, so parking the breakpoint
		// there silently uncaches the entire prefix for the rest of the turn.
		if !frozen && out[len(out)-1].Content != "" {
			lastStable = len(out) - 1
		}
	}
	for i := 0; i < len(msgs); i++ {
		m := msgs[i]
		emit(&m)

		if m.Role == "assistant" && len(m.ToolCalls) > 0 {
			// Consume this call batch's contiguous tool results, then emit a
			// synthetic failed result for every call left without one — never
			// strip the call: the signature is the re-run door (§5.2 step 7).
			// IDs may repeat in a batch (Gemini names a call by its
			// function), so results are counted per ID: one result
			// answers one call, the earliest, and the calls left over
			// are the last ones with that ID.
			missing := make(map[string]int, len(m.ToolCalls))
			for _, c := range m.ToolCalls {
				if c.ID != "" {
					missing[c.ID]++
				}
			}
			j := i + 1
			for j < len(msgs) && msgs[j].Role == "tool" {
				r := msgs[j]
				if missing[r.ToolUseID] > 0 {
					missing[r.ToolUseID]--
				}
				emit(&r)
				j++
			}
			unanswered := make([]bool, len(m.ToolCalls))
			for k := len(m.ToolCalls) - 1; k >= 0; k-- {
				if id := m.ToolCalls[k].ID; id != "" && missing[id] > 0 {
					unanswered[k] = true
					missing[id]--
				}
			}
			for k, c := range m.ToolCalls {
				if unanswered[k] {
					push(Message{
						Role:      "tool",
						ToolUseID: c.ID,
						Content:   syntheticFailedResult,
					})
					if !frozen {
						lastStable = len(out) - 1
					}
				}
			}
			i = j - 1
		}
		flushNotes(false)
	}
	flushNotes(true)

	// The message breakpoint (ROM/summary already carry their own).
	if lastStable >= 0 && !out[lastStable].CacheBreakpoint {
		out[lastStable].CacheBreakpoint = true
	}

	// The till-NOW breakpoint — the fourth marker, on the last markable
	// message. Within a turn the region past lastStable is byte-stable:
	// truncated renders are deterministic and arrivals append rather than
	// rewrite, so this marker is read back by every following call of the
	// same turn. At turn settle the region re-renders and the request falls
	// back to the lastStable marker — cross-turn behavior unchanged. Clients
	// that spend a marker on the tool list cap message markers at three,
	// which skips exactly this one.
	for i := len(out) - 1; i >= 0 && i != lastStable; i-- {
		if out[i].Content != "" {
			out[i].CacheBreakpoint = true
			break
		}
	}

	var sum [sha256.Size]byte
	if prefix != nil {
		prefix.Sum(sum[:0])
	}
	return out, sum
}

// Settled-turn thinking blocks (thinkingPrefix). Current models keep earlier
// turns' thinking blocks in context, so leaving them out of a settled turn
// changes the request from that turn's first assistant message on: the
// prompt cache misses there on the next message. They may only be sent while
// everything before them is unchanged, though: the provider checks that a
// replayed block follows the same system prompt, tools and messages it was
// written after (an edit is a 400 on enforced accounts), and loom does edit
// settled history — a fold replaces it with a summary. So AddMessage records, for each
// assistant message with thinking blocks, the fingerprint of the compiled
// context the model had just been sent, and compile keeps the blocks on a
// settled turn only while the context before them still fingerprints the
// same. The fingerprint starts from the model ID and a digest of the
// advertised tool schemas (SetRequestIdentity), so a tool-set change (lazy
// disclosure, a skill load, a circuit-breaker filter) or a model switch drops
// the blocks too; either already misses the prompt cache from the tool list
// on, so dropping them costs no cache. The turn's reminders (turnNotes) are
// compiled in place, so they are inside the fingerprint: a block written after
// a reminder is not replayed once the turn settles and the reminder is gone.

// recordThinkingPrefixLocked records the compiled-context fingerprint for an
// assistant message about to be appended. Must hold the write lock.
func (sm *SegmentedMemory) recordThinkingPrefixLocked(msg *Message) {
	if msg.Role != "assistant" || len(msg.ThinkingBlocks) == 0 {
		return
	}
	_, sum := sm.compilePrefixLocked(sm.contextMessages, sm.currentTurnLocked(), true)
	if sm.thinkingPrefix == nil {
		sm.thinkingPrefix = make(map[[sha256.Size]byte][sha256.Size]byte)
	}
	if len(sm.thinkingPrefix) > 4096 { // bound: entries for folded-away rows are never read again
		sm.thinkingPrefix = make(map[[sha256.Size]byte][sha256.Size]byte)
	}
	sm.thinkingPrefix[thinkingBlocksKey(msg.ThinkingBlocks)] = sum
}

// thinkingPrefixMatchesLocked reports whether m's thinking blocks were
// written after a context that fingerprints as prefix does now.
func (sm *SegmentedMemory) thinkingPrefixMatchesLocked(m *Message, prefix hash.Hash) bool {
	want, ok := sm.thinkingPrefix[thinkingBlocksKey(m.ThinkingBlocks)]
	if !ok {
		return false
	}
	var got [sha256.Size]byte
	prefix.Sum(got[:0])
	return got == want
}

// thinkingBlocksKey identifies an assistant message by its thinking blocks
// (signatures are unique per response).
func thinkingBlocksKey(blocks []ThinkingBlock) [sha256.Size]byte {
	h := sha256.New()
	for _, b := range blocks {
		writeField(h, b.Type)
		writeField(h, b.Thinking)
		writeField(h, b.Signature)
		writeField(h, b.Format)
	}
	var sum [sha256.Size]byte
	h.Sum(sum[:0])
	return sum
}

// writeMessageFingerprint writes every field of a compiled message that
// reaches the provider (not CacheBreakpoint, which changes call to call
// without changing the content).
func writeMessageFingerprint(h hash.Hash, m *Message) {
	writeField(h, m.Role)
	writeField(h, m.Content)
	for _, b := range m.ContentBlocks {
		writeField(h, b.Type)
		writeField(h, b.Text)
		if b.Image != nil {
			writeField(h, b.Image.Source.Type)
			writeField(h, b.Image.Source.MediaType)
			writeField(h, b.Image.Source.Data)
			writeField(h, b.Image.Source.URL)
		}
	}
	for _, b := range m.ThinkingBlocks {
		writeField(h, b.Type)
		writeField(h, b.Thinking)
		writeField(h, b.Signature)
		writeField(h, b.Format)
	}
	for _, c := range m.ToolCalls {
		writeField(h, c.ID)
		writeField(h, c.Name)
		input, _ := json.Marshal(c.Input) // map keys marshal sorted
		writeField(h, string(input))
	}
	writeField(h, m.ToolUseID)
	writeField(h, "\x1e") // message separator
}

// writeField writes s length-prefixed, so field boundaries cannot shift.
func writeField(h hash.Hash, s string) {
	h.Write([]byte(strconv.Itoa(len(s)) + ":"))
	h.Write([]byte(s))
}

// renderLocked applies the render cases — first matching case wins.
// Conversation is never stubbed, and compile applies no size bound of its own:
// a tool row renders with the bytes the row holds. Those bytes were bounded at
// arrival (appendMessage, §4.1): an over-threshold result entered as core +
// tail, and the stored row is the same bytes, so a session reloaded from the
// store renders exactly what the producing session did. (The calls an in-loop
// fold removed from a kept row are removed on reload too: dropFoldedCalls.)
//
// What compile guarantees is byte-stability: no row is ever rewritten in
// place, so a compiled prefix stays valid and the fold is the only thing that
// invalidates it.
func (sm *SegmentedMemory) renderLocked(m *Message, t int64) Message {
	if m.Role == "assistant" && len(m.ThinkingBlocks) > 0 && m.Turn < t {
		// Settled turns render without thinking blocks here (the fold
		// compressor's input). compileLocked puts them back while the prefix
		// they were written after is unchanged (thinkingPrefix).
		r := *m
		r.ThinkingBlocks = nil
		return r
	}
	// User turns carry their arrival time into the compiled view ONLY, so the
	// model keeps per-turn temporal grounding ("today", "this month") while the
	// stored, client-visible Content stays verbatim. Timestamp is write-once and
	// persisted as Unix seconds, so every compile — including after restart —
	// renders identical bytes: byte-stability and all cache breakpoints hold.
	// Rendered in UTC so a server timezone change across restart cannot alter
	// the bytes. Legacy rows without a Timestamp render unchanged.
	//
	// Multimodal turns need the stamp inside ContentBlocks too: providers build
	// the request exclusively from ContentBlocks when present (agent.go), so a
	// stamp on Content alone would never reach the model for an image turn. Stamp
	// the leading text block (deep-copying so the stored row is untouched); if a
	// turn somehow carries no text block, fall back to a stamp-only Content so
	// grounding is never silently dropped.
	if (m.Role == "user" || IsSyntheticWireUserRole(m.Role)) && !m.Timestamp.IsZero() {
		stamp := "[" + m.Timestamp.UTC().Format("Mon 2006-01-02 15:04 MST") + "] "
		r := *m
		r.Content = stamp + m.Content
		if len(m.ContentBlocks) > 0 {
			r.ContentBlocks = stampLeadingTextBlock(m.ContentBlocks, stamp)
		}
		return r
	}
	// Tool rows render as stored. Eviction (stub-in-place) was removed — see
	// releasePressure — so nothing rewrites a row at render time and history
	// behind the cache breakpoint is stable for the life of the session.
	return *m
}

// stampLeadingTextBlock returns a copy of blocks with stamp prepended to the
// first text block, so the arrival stamp reaches multimodal providers (which
// build the request from ContentBlocks). The input slice and its blocks are
// never mutated — only the compiled view is stamped. If no text block exists,
// blocks are returned unchanged; renderLocked's stamped Content is the fallback.
func stampLeadingTextBlock(blocks []ContentBlock, stamp string) []ContentBlock {
	for i := range blocks {
		if blocks[i].Type == "text" {
			out := make([]ContentBlock, len(blocks))
			copy(out, blocks)
			out[i].Text = stamp + out[i].Text
			return out
		}
	}
	return blocks
}

// harvestTails extracts the row's trailing [harvested: …] / [harvest failed …]
// line(s), prefixed by one space — the tails sit at the end of stored content,
// outside the preview, so the stub must carry them itself (HLD §5.5, §4.4).
func harvestTails(content string) string {
	var tails []string
	lines := strings.Split(strings.TrimRight(content, "\n"), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if strings.HasPrefix(line, "[harvested: ") || strings.HasPrefix(line, "[harvest failed for ") {
			tails = append([]string{line}, tails...)
			continue
		}
		break
	}
	if len(tails) == 0 {
		return ""
	}
	return " " + strings.Join(tails, " ")
}

// previewOf renders the §5.5 preview: the first 160 bytes of the content with
// every whitespace run collapsed to a single space, cut backward to a rune
// boundary (whole runes are appended, so no rune is ever split).
func previewOf(content string) string {
	return collapseTo(content, 160)
}

// collapseTo is previewOf's engine at an arbitrary byte cap: whitespace runs
// collapse to one space, whole runes only.
func collapseTo(content string, max int) string {
	var b strings.Builder
	lastSpace := false
	for _, r := range content {
		var s string
		if unicode.IsSpace(r) {
			if lastSpace {
				continue
			}
			lastSpace = true
			s = " "
		} else {
			lastSpace = false
			s = string(r)
		}
		if b.Len()+len(s) > max {
			break
		}
		b.WriteString(s)
	}
	return b.String()
}

// jsonSketch renders a one-level shape sketch of a parsed JSON value — sorted
// keys with value kinds, array lengths, nested sizes; never values. Sorted
// iteration keeps the sketch byte-stable (cache safety).
func jsonSketch(v interface{}) string {
	switch t := v.(type) {
	case map[string]interface{}:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for i, k := range keys {
			if i == 8 {
				parts = append(parts, "…")
				break
			}
			parts = append(parts, k+": "+jsonKind(t[k]))
		}
		return "{" + strings.Join(parts, ", ") + "}"
	case []interface{}:
		if len(t) == 0 {
			return "[0 items]"
		}
		return fmt.Sprintf("[%d items of %s]", len(t), jsonKind(t[0]))
	default:
		return jsonKind(v)
	}
}

// jsonKind names a JSON value's kind for the sketch.
func jsonKind(v interface{}) string {
	switch t := v.(type) {
	case string:
		return "str"
	case float64:
		return "num"
	case bool:
		return "bool"
	case nil:
		return "null"
	case []interface{}:
		return fmt.Sprintf("[%d items]", len(t))
	case map[string]interface{}:
		return fmt.Sprintf("{%d keys}", len(t))
	default:
		return "value"
	}
}

// --- estimate & target (HLD §5.1) -------------------------------------------

// msgFramingTokens is the per-message role/serialization overhead the provider
// adds around each message — a small fixed add.
const msgFramingTokens = 4

// cheapBytesPerToken is the divisor for estimateLocked's cheap tier. It is
// deliberately smaller than the real bytes-per-token of this system's content
// (~3.3), so the byte bound OVER-counts tokens: the cheap tier may tokenize a
// little early, but it never reports "under" when we are actually near the limit.
const cheapBytesPerToken = 2.0

// estimateLocked returns the token count of the compiled context (KERNEL + ROM +
// summary + L1 view). Two tiers, so the tokenizer runs only near the limit:
//   - cheap: a byte bound, no tokenization — if it is under the start mark we are
//     safely under and it is returned as is;
//   - accurate: near the limit only, the real tiktoken count (cached per rendered
//     message).
//
// Must hold lock.
func (sm *SegmentedMemory) estimateLocked() int { return sm.estimateOptLocked(false) }

// estimateOptLocked is estimateLocked with one option: skipSummary leaves the
// summary row out of the count. The fold trigger uses it — the summary is the
// floor the next fold stands on, not something a fold can shed. The pressure
// path never sets it: the summary counts there. Neither path counts the step
// in flight, which StepSendCount fits separately.
// Both tiers are scaled by the provider calibration factor, so the cheap
// tier's early exit compares like with like. Must hold lock.
func (sm *SegmentedMemory) estimateOptLocked(skipSummary bool) int {
	return sm.estimateTierLocked(skipSummary, false)
}

// estimateTierLocked is estimateOptLocked with the tier chosen by the
// caller: accurate skips the cheap tier's early exit and always tokenizes.
// The cheap tier is a deliberate over-count (cheapBytesPerToken), good
// enough to decide that the context is under the start mark and no more. A
// caller that compares the figure with another line, or reports it, asks
// for the accurate tier. Must hold lock.
func (sm *SegmentedMemory) estimateTierLocked(skipSummary, accurate bool) int {
	compiled := sm.compileLocked()
	f := sm.calibrationLocked()
	summaryOpen := sm.summaryRowOpenLocked()
	isSummary := func(i int) bool {
		return skipSummary && compiled[i].Role == "user" && strings.HasPrefix(compiled[i].Content, summaryOpen)
	}

	// The in-flight batch: tool results after the last assistant row. The
	// model has not consumed them and no fold may excise them, so no trigger
	// may count them — an estimate inflated by unshedable mass fires folds
	// that cannot commit (the collapse finds nothing removable), and the
	// pressure failsafe then churns the prefix on every call. The batch is
	// consumed by the model's next response, ages into excisable past, and
	// counts from then on. The batch is fitted to the provider's window
	// before the send (StepSendCount), not here.
	lastAssistant := -1
	for i := range compiled {
		if compiled[i].Role == "assistant" {
			lastAssistant = i
		}
	}
	inFlight := func(i int) bool {
		return compiled[i].Role == "tool" && i > lastAssistant
	}

	// Cheap tier — byte bound, no tokenization.
	bytes := sm.kernelBytes + len(sm.transientTail)
	for i := range compiled {
		if inFlight(i) || isSummary(i) {
			continue
		}
		bytes += len(compiled[i].Content)
		if len(compiled[i].ToolCalls) > 0 {
			if b, err := json.Marshal(compiled[i].ToolCalls); err == nil {
				bytes += len(b)
			}
		}
		for _, tb := range compiled[i].ThinkingBlocks {
			bytes += len(tb.Thinking) + len(tb.Signature)
		}
	}
	cheap := int(float64(bytes) / cheapBytesPerToken * f)
	if !accurate {
		if limit := sm.startMarkLocked(0); limit <= 0 || cheap < limit {
			return cheap
		}
	}

	// Accurate tier — near the limit, tokenize (cached per rendered message).
	tc := sm.tokenCounter
	if tc == nil {
		tc = GetTokenCounter()
	}
	tokens := tokenFigure(sm.kernelBytes)
	for i := range compiled {
		if inFlight(i) || isSummary(i) {
			continue
		}
		tokens += sm.msgTokensLocked(tc, &compiled[i])
	}
	if sm.transientTail != "" {
		tokens += sm.msgTokensLocked(tc, &Message{Role: "user", Content: sm.transientTail})
	}
	return int(float64(tokens) * f)
}

// accurateTokensLocked is the uncalibrated tiktoken count of KERNEL, every
// compiled message — the whole prompt as sent, in-flight batch, summary and
// pinned turn notes included — and the pending tail (SetTransientTail). Must
// hold lock.
func (sm *SegmentedMemory) accurateTokensLocked(compiled []Message) int {
	tc := sm.tokenCounter
	if tc == nil {
		tc = GetTokenCounter()
	}
	tokens := tokenFigure(sm.kernelBytes)
	for i := range compiled {
		tokens += sm.msgTokensLocked(tc, &compiled[i])
	}
	if sm.transientTail != "" {
		tokens += sm.msgTokensLocked(tc, &Message{Role: "user", Content: sm.transientTail})
	}
	return tokens
}

// Provider calibration. The estimate tokenizes with tiktoken, which counts
// Claude prompts ~25% low (production: 1.17M estimated, 1.46M billed), so
// relief fired late and its recovery pass under-shed. After each successful
// call the provider's own prompt count is compared with loom's count of the
// same compiled context, and the running ratio scales every estimate.
const (
	// calibrationMin: never scale below tiktoken — a provider that counts
	// fewer tokens must not make relief fire later than it did uncalibrated.
	calibrationMin = 1.0
	// calibrationMax bounds a skewed sample (e.g. image blocks the estimate
	// does not count) to relief firing earlier, never to a runaway factor.
	calibrationMax = 2.0
	// calibrationAlpha is the EWMA weight of each new sample.
	calibrationAlpha = 0.5
	// calibrationMinSampleTokens skips small prompts, where fixed provider
	// overhead (tool-use system text, framing) dominates the ratio.
	calibrationMinSampleTokens = 2000
	// claudeUnsampledStepCalibration scales a Claude model's step count
	// (StepSendCount) until the provider's first count is observed: the
	// undercount measured above, which is Claude's. The fold's marks sit below
	// the window by design and start at 1.0; the step count is held against
	// the provider's exact refusal line, where a known undercount passes a
	// step the provider refuses.
	claudeUnsampledStepCalibration = 1.25
)

// unsampledStepCalibration is the factor a step count runs at before the
// provider's first count is observed: the measured undercount for the models
// it was measured on (Claude, on any provider), and 1.0 for every other, where
// tiktoken is the provider's own tokenizer or no undercount is known.
func unsampledStepCalibration(provider, model string) float64 {
	if provider == "anthropic" || strings.Contains(strings.ToLower(model), "claude") {
		return claudeUnsampledStepCalibration
	}
	return 1.0
}

// calibrationLocked returns the current estimate scale factor. Must hold lock.
func (sm *SegmentedMemory) calibrationLocked() float64 {
	if sm.estimateCalibration < calibrationMin {
		return calibrationMin
	}
	return sm.estimateCalibration
}

// EstimateCalibration returns the factor the estimate is currently scaled by.
func (sm *SegmentedMemory) EstimateCalibration() float64 {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return sm.calibrationLocked()
}

// ObservePromptTokens feeds one provider-reported prompt size (input + cache
// read + cache write — the whole prompt, see types.Usage) into the calibration.
// Call it right after a successful send, before anything is appended, so the
// compiled context is the one that was sent.
func (sm *SegmentedMemory) ObservePromptTokens(actual int) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if actual <= 0 {
		return
	}
	counted := sm.accurateTokensLocked(sm.compileLocked())
	if counted < calibrationMinSampleTokens {
		return
	}
	ratio := min(max(float64(actual)/float64(counted), calibrationMin), calibrationMax)
	if sm.estimateCalibration == 0 {
		// The first sample is the calibration: averaging it with 1.0 would
		// leave the factor below a measured undercount for the next sends.
		sm.estimateCalibration = ratio
	} else {
		f := sm.calibrationLocked()
		sm.estimateCalibration = min(max(f+calibrationAlpha*(ratio-f), calibrationMin), calibrationMax)
	}
	zap.L().Debug("relief: estimate calibration",
		zap.String("session_id", sm.sessionID),
		zap.Int("provider_prompt_tokens", actual),
		zap.Int("counted_tokens", counted),
		zap.Float64("sample_ratio", ratio),
		zap.Float64("factor", sm.estimateCalibration))
}

// msgTokensLocked returns one compiled message's token count, memoising the
// (large) content tokenization by its rendered string. Tool-call bytes are small
// and counted each time. Must hold lock.
func (sm *SegmentedMemory) msgTokensLocked(tc *TokenCounter, m *Message) int {
	n, ok := sm.msgTokenCache[m.Content]
	if !ok {
		n = tc.CountTokens(m.Content)
		if sm.msgTokenCache == nil {
			sm.msgTokenCache = make(map[string]int)
		}
		if len(sm.msgTokenCache) > 8192 { // bound: drop wholesale rather than grow unbounded
			sm.msgTokenCache = make(map[string]int)
		}
		sm.msgTokenCache[m.Content] = n
	}
	for _, tb := range m.ThinkingBlocks {
		// Thinking rides the wire in-turn: text tokenized, signature ~4B/token.
		n += tc.CountTokens(tb.Thinking) + len(tb.Signature)/4
	}
	if len(m.ToolCalls) > 0 {
		if b, err := json.Marshal(m.ToolCalls); err == nil {
			n += tc.CountTokens(string(b))
		}
	}
	return n + msgFramingTokens
}

// Pressure water marks, both a percentage of usable context — the window minus
// the output reservation, the space the prompt may actually occupy on the
// wire — one base so start and release are directly comparable (HLD §5.1):
//   - START (HWM): begin relief when the estimate reaches this. Comes from the
//     profile's CriticalThresholdPercent (default 90).
//   - RELEASE (LWM): shed down to this. Comes from the profile's
//     WarningThresholdPercent (default 60). The HWM−LWM gap is the hysteresis
//     band — 30 points at the defaults — so relief fires about half as often
//     as a 15-point band would, each pass shedding more. The 10% below HWM is
//     headroom for the estimate's error.
//
// The defaults below stand in when a profile carries no valid pair.
const (
	defaultPressureStartPercent   = 90 // HWM: trigger relief
	defaultPressureReleasePercent = 60 // LWM: shed target
)

// pressureRecoveryPenalty lowers both water marks (percentage points) for the
// one recovery pass after a provider refusal. A refusal means loom's estimate
// under-counted — the normal marks did not shed enough — so retry with the bar
// 20 points lower (start 70% / release 40% at the defaults) to force the
// deeper shed the estimate would not otherwise trigger.
const pressureRecoveryPenalty = 20

// usableLocked is the prompt's real ceiling: the window minus the output
// reservation. The provider refuses any request whose prompt exceeds it, so
// the water marks are percentages of this, never of the full window — a mark
// above usable would sit beyond the refusal line and never fire. Must hold
// lock.
func (sm *SegmentedMemory) usableLocked() int {
	return sm.tokenBudget.MaxTokens - sm.tokenBudget.ReservedTokens
}

// applyPenalty lowers a mark percentage for the recovery pass, floored at 1.
// Without the floor a configured profile with a release mark under the penalty
// (validation allows warning=10) yields a NEGATIVE target on the recovery pass:
// the pass's exit test is `estimate <= target`, which no estimate can satisfy,
// so it runs every rung of the ladder — folding the whole of L1 into the
// summary after a single provider refusal.
func applyPenalty(pct, penalty int) int {
	if p := pct - penalty; p >= 1 {
		return p
	}
	return 1
}

// marksLocked resolves the water marks from the compression profile:
// HWM ← CriticalThresholdPercent, LWM ← WarningThresholdPercent. A missing or
// inverted pair falls back to the 90/60 defaults, so a hand-built profile can
// never zero the marks. Must hold lock.
func (sm *SegmentedMemory) marksLocked() (start, release int) {
	start = sm.compressionProfile.CriticalThresholdPercent
	release = sm.compressionProfile.WarningThresholdPercent
	if release <= 0 || release >= start || start > 100 {
		return defaultPressureStartPercent, defaultPressureReleasePercent
	}
	return start, release
}

// startMarkLocked is G, the start mark: fold when the estimate reaches it. G is
// the profile's critical threshold percent of the usable window — the window
// less the reply reservation, which is where the provider refuses. The share
// left above G is room for what the trigger does not count but the fold call
// still sends: the summary, the batch in flight, the fold instruction, and the
// estimate's error. A user moves G with critical_threshold_percent, or with
// max_context_tokens. penalty (percentage points) lowers the mark for the
// recovery pass. Must hold lock.
func (sm *SegmentedMemory) startMarkLocked(penalty int) int {
	start, _ := sm.marksLocked()
	return applyPenalty(start, penalty) * sm.usableLocked() / 100
}

// releaseMarkLocked is the LWM: shed down to it — the profile's warning
// threshold percent of the usable window. penalty lowers it in step with
// startMarkLocked so the recovery pass sheds deeper. Must hold lock.
func (sm *SegmentedMemory) releaseMarkLocked(penalty int) int {
	_, release := sm.marksLocked()
	return applyPenalty(release, penalty) * sm.usableLocked() / 100
}

// pressureFigures returns what ReleasePressure reports after a pass, the
// estimate and the release mark lowered by penalty, without shedding
// anything. The conversation loop calls it when the automatic fold is off
// (Config.DisableAutoFold) and the provider refuses a prompt as too long, so
// the context_exhausted error carries the same two figures as with the fold on.
func (sm *SegmentedMemory) pressureFigures(penalty int) (estimate, target int) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	return sm.estimateLocked(), sm.releaseMarkLocked(penalty)
}

// --- releasePressure (HLD §5.2) ----------------------------------------------

// ReleasePressure is the pressure ladder, run once after the provider refuses a
// send as too long. It SELF-GATES on loom's own accounting: if the estimate is under the start mark
// (HWM, §5.1) there is no pressure and it is a no-op. Otherwise it sheds to the
// release mark (LWM) via the escalating fold ladder below — recompiling and
// re-estimating after each op, returning the instant the estimate reaches the
// mark. The estimate is scaled by the provider calibration
// (ObservePromptTokens). Returns whether it shed and the post-pass
// {estimate, target}.
//
// penalty (percentage points) lowers both marks. It is 0 for the normal compile
// pass; on the one recovery pass after a provider refusal it is
// pressureRecoveryPenalty, so a shed the normal gate would skip is forced — the
// only place the provider's refusal touches relief.
func (sm *SegmentedMemory) ReleasePressure(ctx context.Context, penalty int) (shed bool, estimate, target int) {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	// One pass at a time: fold releases the lock across its compressor call,
	// so without this guard a second caller could enter mid-pass and run an
	// interleaved ladder. The conversation loop is sequential today; the flag
	// makes that a guarantee instead of a call-graph accident.
	if sm.reliefInFlight {
		return false, sm.estimateLocked(), sm.releaseMarkLocked(penalty)
	}

	sm.compressorFailedThisPass = false

	startEstimate := sm.estimateLocked()
	if startEstimate < sm.startMarkLocked(penalty) {
		return false, 0, 0 // under the start mark — no pressure to release
	}
	// The per-op lines log only post-op estimates; without the starting point
	// two consecutive passes read as one op inflating the estimate.
	zap.L().Info("releasePressure: start",
		zap.String("session_id", sm.sessionID),
		zap.Int64("turn", sm.currentTurnLocked()),
		zap.Int("estimate_tokens", startEstimate),
		zap.Int("start_tokens", sm.startMarkLocked(penalty)),
		zap.Int("target_tokens", sm.releaseMarkLocked(penalty)),
		zap.Int("penalty", penalty))

	sm.reliefInFlight = true
	defer func() { sm.reliefInFlight = false }()

	var appliedOps []string
	defer func() {
		end := estimate
		if end < 0 {
			end = startEstimate
		}
		zap.L().Info("releasePressure: complete",
			zap.String("session_id", sm.sessionID),
			zap.Int64("turn", sm.currentTurnLocked()),
			zap.Bool("shed", shed),
			zap.Int("start_estimate_tokens", startEstimate),
			zap.Int("end_estimate_tokens", end),
			zap.Int("tokens_saved", startEstimate-end),
			zap.Int("target_tokens", target),
			zap.Strings("operations", appliedOps))
	}()

	t := sm.currentTurnLocked()
	k := int64(sm.protectedTurnsLocked())
	target = sm.releaseMarkLocked(penalty)
	estimate = -1

	// Escalation is a halving ladder (§5.2): keep the newest K turns, then K/2,
	// K/4 … down to 1 — shed the minimum needed and preserve as much recent
	// context as possible, instead of an all-or-nothing K-then-1 cliff. K is
	// config (protectedRecentTurns, default 16); halving is the mechanism. Each
	// op recompiles and the pass returns the instant the estimate reaches target.
	//
	// The fold is the only shedding op. Eviction — stubbing an already-cached
	// tool result in place — was removed: rewriting history behind the cache
	// breakpoint discards the whole cached conversation region, so a stub worth
	// a few KB of reads cost a full-context rewrite at the write price, which is
	// 12.5x the read price it saved. Measured on the 30K window sweep: 9 of 12
	// prefix invalidations in one run were evictions, ~180K tokens of rewrite,
	// and every windowed arm cost more than not shedding at all.
	type reliefOp struct {
		name     string
		boundary int64
		run      func(context.Context, int64) bool
	}
	var rungs []int64
	seen := map[int64]bool{}
	for step := k; step >= 1; step /= 2 {
		if b := t - step; !seen[b] {
			seen[b] = true
			rungs = append(rungs, b)
		}
	}
	ops := make([]reliefOp, 0, len(rungs)+1)
	for _, b := range rungs {
		ops = append(ops, reliefOp{"fold", b, sm.foldBoundedLocked})
	}
	ops = append(ops, reliefOp{"fold", t, sm.foldBoundedLocked})
	for _, op := range ops {
		if !op.run(ctx, op.boundary) {
			// An operation that changed nothing (its rows were already flagged
			// by an earlier pressure event) passes to the next.
			continue
		}
		estimate = sm.estimateLocked()
		appliedOps = append(appliedOps, op.name)
		zap.L().Info("releasePressure: operation complete",
			zap.String("session_id", sm.sessionID),
			zap.String("operation", op.name),
			zap.Int64("boundary_turn", op.boundary),
			zap.Int("estimate_tokens", estimate),
			zap.Int("target_tokens", target))
		if estimate <= target {
			return true, estimate, target
		}
	}

	if estimate < 0 {
		// The pass ran but shed nothing (every region was already flagged) —
		// compute once for the caller and say so honestly: a false return
		// spares the caller a pointless recompile and resend.
		return false, sm.estimateLocked(), target
	}
	return true, estimate, target
}

// foldInputHeadLocked is the start of the compressor input: the current
// summary under its heading, and the focus of a requested compaction after its
// preface. foldLocked builds the input from it; foldStepLocked measures it.
// Must hold lock.
func (sm *SegmentedMemory) foldInputHeadLocked(ctx context.Context) []Message {
	var head []Message
	if sm.summary.text != "" {
		head = append(head, Message{Role: "system", Content: foldPromptText(ctx, sm.compressor, foldPromptSummaryHeading) + "\n" + sm.summary.text})
	}
	if sm.compactFocus != "" {
		head = append(head, Message{Role: "system", Content: foldPromptText(ctx, sm.compressor, foldPromptFocusPreface) + " " + sm.compactFocus})
	}
	return head
}

// foldInputRowLocked is one region row as the compressor gets it: the row as
// rendered at turn t, with its msg: address for citation. Must hold lock.
func (sm *SegmentedMemory) foldInputRowLocked(m *Message, t int64) Message {
	r := sm.renderLocked(m, t)
	if r.ID != "" {
		r.Content = "msg:" + r.ID + " " + r.Content
	}
	return r
}

// foldInputTokens is the byte bound of a compressor input, in tokens: the
// estimate's cheap tier (cheapBytesPerToken), which over-counts, so an input
// it puts under a budget is under it.
func foldInputTokens(input []Message) int {
	bytes := 0
	for i := range input {
		bytes += len(input[i].Content) + msgFramingTokens*int(cheapBytesPerToken)
		if len(input[i].ToolCalls) > 0 {
			if b, err := json.Marshal(input[i].ToolCalls); err == nil {
				bytes += len(b)
			}
		}
	}
	return int(float64(bytes) / cheapBytesPerToken)
}

// foldBoundedLocked folds every turn up to b, as foldLocked does, but never
// gives the compressor an input larger than the usable window. The region of
// a requested compaction, or of a relief rung, can be larger than that
// window: the session went over its window, or the window was cut. The bound
// is the smaller of the agent's usable window and the compressor's own input
// window (CompressorWindow). foldBoundedLocked then folds in
// chunks: the oldest turns that fit, then the next turns on top of that
// summary, up to b. Each chunk is an ordinary fold with its own summary
// version. No stored row changes. Compact and ReleasePressure call it.
// Returns whether anything was folded; a chunk that fails stops the walk, and
// the chunks before it stay folded. Must hold lock.
func (sm *SegmentedMemory) foldBoundedLocked(ctx context.Context, b int64) bool {
	folded := false
	for {
		if err := ctx.Err(); err != nil {
			return folded
		}
		step, chunked := sm.foldStepLocked(ctx, b)
		if chunked {
			zap.L().Info("fold: the region is larger than the compressor input bound; folding it in chunks",
				zap.String("session_id", sm.sessionID),
				zap.Int64("boundary_turn", b),
				zap.Int64("chunk_boundary_turn", step))
		}
		if !sm.foldLocked(ctx, step) {
			return folded
		}
		folded = true
		if step >= b {
			return true
		}
	}
}

// foldInputBudgetLocked is the largest compressor input a fold may send: the
// agent's usable window, or the compressor's own input window when it reports
// a smaller one (a dedicated compressor model). Must hold lock.
func (sm *SegmentedMemory) foldInputBudgetLocked() int {
	budget := sm.usableLocked()
	if w, ok := sm.compressor.(CompressorWindow); ok {
		if cw := w.InputWindowTokens(); cw > 0 && (budget <= 0 || cw < budget) {
			budget = cw
		}
	}
	return budget
}

// foldStepLocked is the boundary of the next fold toward b: b itself when
// its compressor input fits the fold input budget (foldInputBudgetLocked), else the newest earlier turn
// whose input fits (chunked is then true). When not even the oldest turn
// fits, it is the oldest turn: one turn is the smallest fold there is. A
// boundary in the current turn is never split, because the current turn's
// region is capped by foldLocked. Must hold lock.
func (sm *SegmentedMemory) foldStepLocked(ctx context.Context, b int64) (step int64, chunked bool) {
	t := sm.currentTurnLocked()
	budget := sm.foldInputBudgetLocked()
	if budget <= 0 || len(sm.contextMessages) == 0 {
		return b, false
	}
	head := foldInputTokens(sm.foldInputHeadLocked(ctx))
	// The whole region first, counted generously (every row up to b, the
	// pending pair of the current turn included): the common case is one
	// fold call.
	whole := head
	for i := range sm.contextMessages {
		if sm.contextMessages[i].Turn > b {
			break
		}
		whole += foldInputTokens([]Message{sm.foldInputRowLocked(&sm.contextMessages[i], t)})
	}
	if whole <= budget {
		return b, false
	}
	used := head
	oldest := sm.contextMessages[0].Turn
	fits := int64(0)
	for i := 0; i < len(sm.contextMessages); {
		turn := sm.contextMessages[i].Turn
		if turn > b || turn >= t {
			break
		}
		j := i
		turnTokens := 0
		for j < len(sm.contextMessages) && sm.contextMessages[j].Turn == turn {
			row := sm.foldInputRowLocked(&sm.contextMessages[j], t)
			turnTokens += foldInputTokens([]Message{row})
			j++
		}
		if used+turnTokens > budget {
			break
		}
		used += turnTokens
		fits = turn
		i = j
	}
	switch {
	case fits >= b:
		return b, false
	case fits == 0 && oldest >= b:
		// The current turn, or a region of one turn: fold as asked.
		return b, false
	case fits == 0 && oldest >= t:
		// Only the current turn is left: its region is capped by foldLocked.
		return b, false
	case fits == 0:
		return oldest, true
	default:
		return fits, true
	}
}

// foldLocked folds every folded=false row with turn ≤ b into summary version
// n+1 (HLD §5.4): pairs fold whole; compressor input = current summary + the
// region as rendered (tool results as bounded at arrival); the version insert
// and the region's folded flags commit in one transaction; the new version and
// flags are mirrored into memory in the same step; skills whose manage_skills load pair
// lies inside the region are deactivated. Returns whether anything changed.
//
// Lock contract: held at entry and exit, RELEASED across the compressor's LLM
// call (prepare → compress → validate+commit). The snapshot version check
// after re-locking keeps the commit correct if a concurrent mutator ever
// appears.
func (sm *SegmentedMemory) foldLocked(ctx context.Context, b int64) bool {
	// Region: the seq-ordered prefix with turn ≤ b, pair-adjusted so a call
	// and its result are never split across the boundary.
	count := 0
	for count < len(sm.contextMessages) && sm.contextMessages[count].Turn <= b {
		count++
	}
	if b >= sm.currentTurnLocked() {
		// Rung 0: the region may reach into the current turn, but never the
		// pending pair — cap it before the last assistant message (exclusive:
		// the call signature must survive with its results). For b < t the cap
		// is formally a no-op: the prefix ends before any turn-t row.
		lastAssistant := -1
		for i := range sm.contextMessages {
			if sm.contextMessages[i].Role == "assistant" {
				lastAssistant = i
			}
		}
		if lastAssistant < 0 {
			count = 0
		} else if count > lastAssistant {
			count = lastAssistant
		}
	}
	count = sm.adjustCompressionBoundary(count)
	if count <= 0 {
		return false
	}

	// Partition the prefix: the current turn's user-role rows — the ticket
	// and any skill-body sidecar — are the run's INPUT and never fold. They
	// cannot be re-derived from anything else in the session; a summary is a
	// paraphrase of the axioms, not the axioms. They stay in L1 verbatim and
	// re-enter the compile untouched. For b < t the predicate never fires:
	// settled turns fold whole, user rows included.
	tNow := sm.currentTurnLocked()
	foldRegion := make([]Message, 0, count)
	protected := make([]Message, 0, 2)
	for i := 0; i < count; i++ {
		if sm.contextMessages[i].Turn == tNow &&
			(sm.contextMessages[i].Role == "user" || IsSyntheticWireUserRole(sm.contextMessages[i].Role)) {
			protected = append(protected, sm.contextMessages[i])
			continue
		}
		foldRegion = append(foldRegion, sm.contextMessages[i])
	}
	if len(foldRegion) == 0 {
		return false
	}
	region := foldRegion

	// The covered span, from the folded rows' persisted seqs.
	var loSeq, hiSeq int64
	var seqs []int64
	for i := range region {
		if seq, err := strconv.ParseInt(region[i].ID, 10, 64); err == nil {
			if loSeq == 0 || seq < loSeq {
				loSeq = seq
			}
			if seq > hiSeq {
				hiSeq = seq
			}
			seqs = append(seqs, seq)
		}
	}

	// Compressor input: the current summary text + the region as rendered —
	// each tool result as it was bounded at arrival, so it summarizes what the
	// model was sent, never a whole payload — with msg: addresses visible for
	// citation (§5.4.2/4). Built under the lock,
	// as value copies: nothing the unlocked compress phase touches aliases
	// shared state.
	t := sm.currentTurnLocked()
	input := sm.foldInputHeadLocked(ctx)
	for i := range region {
		input = append(input, sm.foldInputRowLocked(&region[i], t))
	}

	// The prepare snapshot: the summary version this fold builds on and the
	// region's identity, checked after the unlocked compress phase.
	n0 := sm.summary.n
	lastRegionID := sm.contextMessages[count-1].ID

	// Compressor = the same model as the agent, or better; its output is
	// version n+1 whole (superseded, not merged). Fold is rare and its output
	// is the session's whole memory, so the call gets 120s, not the old 5s.
	// The LOCK IS RELEASED across the call: the compressor is a pure function
	// of the snapshot built above, and holding the write lock through a
	// network call would serialize every reader behind it for the duration.
	// The compressor is REQUIRED: a fold without a real summary is task
	// amnesia when a summary was possible. A compressor that is absent or
	// still failing after retries drops the region and says so in one line,
	// which sheds the space without claiming a summary it does not have: the
	// summary gains one line naming the span and its first user ask. Lossy and
	// honest, and the fold is the only rung there is, so a session with no
	// compressor would otherwise meet the window with no rung left.
	fallback := false
	askCompressor := sm.compressor != nil && sm.compressor.IsEnabled()
	if askCompressor && sm.compressorFailedThisPass {
		// The compressor already failed this pass; another region is another
		// three attempts against the same fault. Drop with the marker instead.
		askCompressor = false
		zap.L().Warn("releasePressure: fold dropping the region unsummarised — the compressor already failed in this pass",
			zap.String("session_id", sm.sessionID),
			zap.Int64("boundary_turn", b))
	}
	newText := ""
	const compressAttempts = 3
	for attempt := 1; askCompressor && attempt <= compressAttempts; attempt++ {
		sm.mu.Unlock()
		compressCtx, cancel := context.WithTimeout(ctx, 120*time.Second)
		// The re-lock is DEFERRED, not sequential. ReleasePressure holds a
		// `defer sm.mu.Unlock()` for the whole pass, so if the compressor
		// panicked while the lock was released, that deferred unlock would run
		// against an unlocked mutex — a fatal runtime throw that recover()
		// cannot catch, turning a recoverable provider fault into a process
		// crash. Re-taking the lock on the way out keeps the pass's invariant
		// true however the call exits.
		compressed, err := func() (string, error) {
			defer sm.mu.Lock()
			defer cancel()
			return sm.compressor.CompressMessages(compressCtx, input)
		}()

		// Validate the snapshot before committing on top of it. Every L1
		// appender runs on the conversation-loop thread, which is blocked
		// inside this pass — so a mismatch is not an expected path but the
		// guard that keeps this true by enforcement, not by call graph: if a
		// concurrent mutator ever appears, the fold degrades to one discarded
		// compressor call instead of a lost update.
		if sm.summary.n != n0 || count > len(sm.contextMessages) ||
			sm.contextMessages[count-1].ID != lastRegionID {
			zap.L().Warn("releasePressure: fold snapshot invalidated during compress — discarding",
				zap.String("session_id", sm.sessionID),
				zap.Int64("boundary_turn", b),
				zap.Int("summary_version_at_prepare", n0),
				zap.Int("summary_version_now", sm.summary.n))
			return false
		}

		if err == nil && strings.TrimSpace(compressed) != "" {
			newText = strings.TrimSpace(compressed)
			// The first line states the covered span (§5.4.4) — enforced here
			// when the compressor omitted it OR echoed a stale line: a span
			// whose upper bound is below hiSeq under-claims this fold's
			// coverage, and coverage is never silently lost.
			if !coversThrough(newText, hiSeq) {
				newText = fmt.Sprintf("covers msg:%d-%d\n", loSeq, hiSeq) + newText
			}
			break
		}
		zap.L().Warn("releasePressure: compressor attempt failed",
			zap.String("session_id", sm.sessionID),
			zap.Int64("boundary_turn", b),
			zap.Int("attempt", attempt),
			zap.Error(err))
	}
	if newText == "" {
		if sm.foldRequireSummary {
			sm.foldAbortedNoSummary = true
			zap.L().Warn("fold aborted: no summary was produced and this fold may not drop its region",
				zap.String("session_id", sm.sessionID),
				zap.Int64("boundary_turn", b))
			return false
		}
		if askCompressor {
			// Remember it for the rest of the pass: the next region would pay
			// the same attempts against the same fault.
			sm.compressorFailedThisPass = true
			zap.L().Error("releasePressure: compressor failed after retries; the region is dropped unsummarised",
				zap.String("session_id", sm.sessionID),
				zap.Int64("boundary_turn", b))
		}
		fallback = true
		line := fmt.Sprintf("also covers msg:%d-%d (unsummarized): %s", loSeq, hiSeq, firstUserLine(region))
		if sm.summary.text == "" {
			newText = line
		} else {
			newText = sm.summary.text + "\n" + line
		}
	}

	newlyFolded, newText := sm.noteFoldedSkillsLocked(region, sm.contextMessages[count:], newText)

	n1 := sm.summary.n + 1

	// The replaced messages' labels ride the summary (WithMessageLabeler):
	// joined over the region in context order, on top of the summary's own
	// labels, so a label survives every fold that drops its message. The join
	// persists in the fold snapshot, so a restored summary carries its labels
	// too.
	joined := sm.joinLabelsLocked(sm.summary.labels, region)

	// One transaction: the version insert and the region's folded flags
	// (§5.4.6). A failed insert fails the step — never a fold that evaporates
	// on reload. The summary's labels ride the snapshot only on stores that
	// implement the optional LabeledFoldStorage interface (WithMessageLabeler);
	// on a plain store the loss is logged and spanned, never silent.
	if sm.sessionStore != nil && sm.sessionID != "" {
		var err error
		if lbs, ok := sm.sessionStore.(LabeledFoldStorage); ok {
			err = lbs.FoldMessagesWithLabels(ctx, sm.sessionID, seqs, n1, newText, joined)
		} else {
			err = sm.sessionStore.FoldMessages(ctx, sm.sessionID, seqs, n1, newText)
			if err == nil && len(joined) > 0 {
				sm.reportFoldLabelsDropped(ctx, "releasePressure", n1, joined)
			}
		}
		if err != nil {
			zap.L().Error("releasePressure: fold persist failed",
				zap.String("session_id", sm.sessionID),
				zap.Int64("boundary_turn", b),
				zap.Int("version", n1),
				zap.Error(err))
			sm.compactPersistErr = err
			return false
		}
	}

	// Deactivate every skill whose manage_skills load pair lies inside the
	// region (HLD §4.5) — its tools leave KERNEL at the next compile;
	// re-loading the skill is the door back.
	if sm.skillDeactivation != nil {
		for _, name := range newlyFolded {
			sm.skillDeactivation(sm.sessionID, name)
		}
	}

	// Mirror into memory in the same step: install the new version and drop
	// the folded region from L1 — the recompile that follows must see
	// post-stage state without a re-read (folded rows are filtered at the
	// database read on reload).
	sm.summary = summaryState{n: n1, text: newText, labels: joined}
	remaining := make([]Message, 0, len(protected)+len(sm.contextMessages)-count)
	remaining = append(remaining, protected...)
	remaining = append(remaining, sm.contextMessages[count:]...)
	sm.contextMessages = remaining
	// What stays was made on the region that just left (dropThinkingLocked).
	sm.dropThinkingLocked()
	sm.l1Dirty = true
	sm.updateTokenCount()
	sm.tokenCountDirty = false

	zap.L().Info("releasePressure: fold",
		zap.String("session_id", sm.sessionID),
		zap.Int64("boundary_turn", b),
		zap.Int("rows_folded", len(region)),
		zap.Int("rows_protected", len(protected)),
		zap.Int64("seq_lo", loSeq),
		zap.Int64("seq_hi", hiSeq),
		zap.Int("version", n1),
		zap.Int("output_bytes", len(newText)),
		zap.Bool("unsummarised", fallback))
	return true
}

// firstUserLine returns the first line of the region's first user message, so
// a dropped region still names what it was about.
func firstUserLine(region []Message) string {
	for i := range region {
		if region[i].Role != "user" || region[i].Content == "" {
			continue
		}
		line := region[i].Content
		if j := strings.IndexByte(line, '\n'); j >= 0 {
			line = line[:j]
		}
		line = strings.TrimSpace(line)
		return collapseTo(line, 120)
	}
	return "(no user message in the region)"
}

// coversThrough reports whether text opens with a "covers msg:A-B" line whose
// upper bound reaches hiSeq — i.e. the span line genuinely claims this fold's
// coverage, not a stale echo of a previous version's line.
func coversThrough(text string, hiSeq int64) bool {
	first := text
	if i := strings.IndexByte(first, '\n'); i >= 0 {
		first = first[:i]
	}
	rest, ok := strings.CutPrefix(first, "covers msg:")
	if !ok {
		return false
	}
	parts := strings.SplitN(strings.TrimSpace(rest), "-", 2)
	if len(parts) != 2 {
		return false
	}
	fields := strings.Fields(parts[1])
	if len(fields) == 0 {
		return false
	}
	hi, err := strconv.ParseInt(fields[0], 10, 64)
	return err == nil && hi >= hiSeq
}

// foldedSkillLoads returns the names of skills whose manage_skills load pair —
// the load call paired with a "Skill loaded: " confirmation — lies inside the
// region AND belongs to a settled turn.
//
// A load pair from the CURRENT turn is skipped. Rung 0 folds the current turn,
// so without this a turn that loaded a skill and then hit the window would
// have that skill deactivated mid-turn: its tools leave the kernel while the
// protected skill-body row — the instructions telling the model to use them —
// stays in context. The model is then told how to drive tools it no longer
// has. The load pair's text still folds away; the activation it created
// outlives it, and the ordinary settled-turn fold deactivates it later.
func foldedSkillLoads(region []Message, currentTurn int64) []string {
	var names []string
	seen := make(map[string]bool)
	for _, p := range pairToolResults(region) {
		call, res := region[p.row].ToolCalls[p.call], &region[p.result]
		if region[p.row].Turn == currentTurn || res.Turn == currentTurn {
			continue
		}
		name := skillLoadName(call)
		if name == "" || seen[name] || !strings.HasPrefix(res.Content, "Skill loaded: ") {
			continue
		}
		seen[name] = true
		names = append(names, name)
	}
	return names
}

// skillLoadName is the skill a manage_skills load call names, or "" for any
// other call. foldedSkillLoads and Memory.reFireOnRestore use it.
func skillLoadName(c ToolCall) string {
	if c.Name != "manage_skills" {
		return ""
	}
	if action, _ := c.Input["action"].(string); action != "load" {
		return ""
	}
	name, _ := c.Input["name"].(string)
	return name
}

// defaultProtectedRecentTurns is K when nothing sets it (16, unchanged). For the
// in-loop fold it is the recent turns kept before the pending one, user
// messages and assistant steps alike (foldSplitLocked). For the pressure
// ladder behind it, it is the top rung; the ladder folds at K, K/2, K/4 … 1
// (§5.2).
const defaultProtectedRecentTurns = 16

// protectedTurnsLocked is K: what the agent's Config set
// (SetProtectedRecentTurns), else the compression profile's
// protected_recent_turns, else the default. Must hold lock.
func (sm *SegmentedMemory) protectedTurnsLocked() int {
	if sm.protectedRecentTurns > 0 {
		return sm.protectedRecentTurns
	}
	if sm.compressionProfile.ProtectedRecentTurns > 0 {
		return sm.compressionProfile.ProtectedRecentTurns
	}
	return defaultProtectedRecentTurns
}

// SetProtectedRecentTurns configures K (config ProtectedRecentTurns, §9).
func (sm *SegmentedMemory) SetProtectedRecentTurns(k int) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if k > 0 {
		sm.protectedRecentTurns = k
	}
}

// SetAdvertisedToolsBytes records the serialized bytes of the advertised tool
// schemas — the provider tools parameter as built (HLD §2, blueprint A6). The
// schemas' bytes are part of the compiled artifact and therefore of the
// estimate; nothing acts on the derived token count.
func (sm *SegmentedMemory) SetAdvertisedToolsBytes(bytes int) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if bytes < 0 {
		bytes = 0
	}
	sm.kernelBytes = bytes
	sm.recountKernel()
	sm.kernelDirty = false
	sm.updateTokenCount()
	sm.tokenCountDirty = false
}

// noteFoldedSkillsLocked is what a fold does about skills (§4.5): it returns the
// skills whose manage_skills load pair lies in the folded region, and the
// summary text with the full set of folded skills pinned at its end, so the
// model sees which capability went out with the folded conversation and can
// reload it. Tracking the set as state keeps the note alive when a later fold
// paraphrases the summary.
//
// A skill whose load pair also appears in what stays was reloaded and is
// current: it is neither deactivated nor noted, and a note an earlier fold
// left for it is dropped. Deactivation is by name, so without this a fold of
// an old load pair kills a reload from the very turn that asked for it. Must
// hold lock.
func (sm *SegmentedMemory) noteFoldedSkillsLocked(region, stays []Message, text string) ([]string, string) {
	stillLoaded := make(map[string]bool)
	// Pass 0, not the current turn: this asks which skills are loaded in live
	// context, and a reload made this turn is the most live activation there is.
	for _, name := range foldedSkillLoads(stays, 0) {
		stillLoaded[name] = true
		delete(sm.foldedSkills, name)
	}
	var newlyFolded []string
	for _, name := range foldedSkillLoads(region, sm.currentTurnLocked()) {
		if !stillLoaded[name] {
			newlyFolded = append(newlyFolded, name)
		}
	}
	if len(newlyFolded) > 0 && sm.foldedSkills == nil {
		sm.foldedSkills = make(map[string]bool)
	}
	for _, name := range newlyFolded {
		sm.foldedSkills[name] = true
	}
	if len(sm.foldedSkills) > 0 {
		names := make([]string, 0, len(sm.foldedSkills))
		for n := range sm.foldedSkills {
			names = append(names, n)
		}
		sort.Strings(names)
		text = strings.TrimRight(text, "\n") +
			fmt.Sprintf("\n\n[Folded active skill(s): %s — reload with manage_skills if still in use.]",
				strings.Join(names, ", "))
	}
	return newlyFolded, text
}

// TurnReminder is one note the agent sends on a provider call as harness
// state: the graph memory recall note, a soft budget reminder, a repeat-call
// hint, the tool-change note.
//
// Kind names a status reminder whose text changes from call to call (the
// tool budget's count, the turn budget's count). A turn sends at most
// one reminder of each kind, the first: a later call can't replace it, since
// the turn's request only grows (PinTurnNotes), and sending each new value
// would stack contradictory copies. An empty Kind is an event note (a repeat
// hint, a tool-set delta), new information each time; it is skipped only when
// the same text was already pinned since the turn's last new row, which is the
// resend of a refused call. The same text on a later step is a new event (a
// tool added again after relief removed it) and is sent again.
type TurnReminder struct {
	Kind string
	Text string
}

// Reminder kinds the agent sends at most once per turn (TurnReminder.Kind).
const (
	ReminderGraphMemory = "graph_memory"
	ReminderToolBudget  = "tool_budget"
	ReminderTurnBudget  = "turn_budget"
)

// key is what makes two reminders the same: the kind, or for an event note
// its text. A kind is matched against the whole turn, an event note only
// against the notes pinned since the last new row (unsentRemindersLocked).
func (r TurnReminder) key() string {
	if r.Kind != "" {
		return "kind:" + r.Kind
	}
	return "text:" + r.Text
}

// unsentRemindersLocked returns the reminders of rs, trimmed, that turn t
// has not sent yet, each key once: a status kind sent anywhere in the turn is
// skipped, an event note only when a note pinned since the last new row
// (same arrivals) carries the same text. Must hold lock.
func (sm *SegmentedMemory) unsentRemindersLocked(t int64, rs []TurnReminder) []TurnReminder {
	sent := make(map[string]bool)
	for _, n := range sm.turnNotesLocked(t) {
		for _, k := range n.keys {
			if strings.HasPrefix(k, "kind:") || n.arrivals == sm.arrivals {
				sent[k] = true
			}
		}
	}
	var out []TurnReminder
	for _, r := range rs {
		r.Text = strings.TrimSpace(r.Text)
		if r.Text == "" || sent[r.key()] {
			continue
		}
		sent[r.key()] = true
		out = append(out, r)
	}
	return out
}

func reminderTexts(rs []TurnReminder) []string {
	texts := make([]string, len(rs))
	for i, r := range rs {
		texts[i] = r.Text
	}
	return texts
}

// SetTransientTail records the reminders the agent is about to send on its
// next provider call and has not pinned yet (PinTurnNotes). Reminders this
// turn already sent are compiled, or are not sent again (TurnReminder), so
// they are left out here. The pending reminder counts in the relief estimate
// like the advertised tool schemas do. Set it before ReleasePressure;
// PinTurnNotes clears it at the send.
func (sm *SegmentedMemory) SetTransientTail(reminders ...TurnReminder) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	pending := sm.unsentRemindersLocked(sm.currentTurnLocked(), reminders)
	sm.transientTail = systemReminderContent(reminderTexts(pending)...)
}

// turnNote is one reminder message sent on a provider call of turn (PinTurnNotes).
type turnNote struct {
	turn    int64
	after   int      // current-turn rows that preceded it when it was sent
	keys    []string // its reminders' keys (TurnReminder.key), so a later call skips them
	content string   // the <system-reminder> message (systemReminderContent)
	// arrivals is SegmentedMemory.arrivals when it was sent: a call with no
	// new row since (a resend) doesn't send its event notes again.
	arrivals uint64
}

// PinTurnNotes records the reminders the agent is about to send on a
// provider call. Reminders the turn already sent are skipped (TurnReminder:
// a status kind once per turn, an event note once per step), and the rest
// become one <system-reminder> user message that compile emits at this
// position for the rest of the turn.
//
// The reminder can't be a tail that each call appends and the next one
// drops: the model's thinking blocks of this turn were written after it, and
// the provider rejects a replayed block whose preceding messages changed
// (preserved thinking: "a thinking block stays valid only while everything
// you sent before it is unchanged"). Pinned in place, the request only grows
// within the turn. When the next turn starts the notes are no longer
// compiled, and the thinking fingerprint (thinkingPrefix) keeps the blocks
// written after them from being replayed.
//
// It also clears the pending tail (SetTransientTail): once pinned, the notes
// are counted as compiled messages.
func (sm *SegmentedMemory) PinTurnNotes(reminders ...TurnReminder) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	sm.transientTail = ""
	t := sm.currentTurnLocked()
	sm.turnNotes = sm.turnNotesLocked(t)
	fresh := sm.unsentRemindersLocked(t, reminders)
	if len(fresh) == 0 {
		return
	}
	after := 0
	for i := range sm.contextMessages {
		if sm.contextMessages[i].Turn == t {
			after++
		}
	}
	keys := make([]string, len(fresh))
	for i, r := range fresh {
		keys[i] = r.key()
	}
	sm.turnNotes = append(sm.turnNotes, turnNote{
		turn:     t,
		after:    after,
		keys:     keys,
		content:  systemReminderContent(reminderTexts(fresh)...),
		arrivals: sm.arrivals,
	})
}

// turnNotesLocked returns the pinned notes of turn t, in the order they were
// sent; notes of other turns are never compiled again. Must hold lock.
func (sm *SegmentedMemory) turnNotesLocked(t int64) []turnNote {
	var kept []turnNote
	for _, n := range sm.turnNotes {
		if n.turn == t {
			kept = append(kept, n)
		}
	}
	return kept
}

// SetRequestIdentity records what the provider call is made with besides the
// compiled messages: the model ID and a digest of the advertised tool schemas
// (advertisedToolsDigest). Settled thinking blocks are replayed only while it
// is the one they were written under (thinkingPrefix).
func (sm *SegmentedMemory) SetRequestIdentity(model string, toolsDigest [sha256.Size]byte) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	sm.requestModel = model
	sm.requestToolsDigest = toolsDigest
}

// SetSkillDeactivationHook wires the skills orchestrator's deactivation path,
// used when fold flags a region containing a manage_skills load pair.
func (sm *SegmentedMemory) SetSkillDeactivationHook(fn func(sessionID, skillName string)) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	sm.skillDeactivation = fn
}

// SetMessageLabeler wires the per-message labeler (WithMessageLabeler): fn
// runs at the arrival seam and on the restore replay, and its result is
// stored on the message entering L1.
func (sm *SegmentedMemory) SetMessageLabeler(fn func(*Message) map[string]string) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	sm.messageLabeler = fn
}

// SetLabelJoin wires the join used when a fold's summary replaces labelled
// messages. Nil restores the default (per key, every distinct value sorted
// and escape-comma-joined: backslash and comma escaped, so a consumer decodes
// a joined value by splitting on unescaped commas and unescaping each part —
// SplitJoinedLabel). A join must not modify its inputs.
func (sm *SegmentedMemory) SetLabelJoin(fn func(a, b map[string]string) map[string]string) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	sm.labelJoin = fn
}

// setSummary installs a restored summary version (reload, HLD §8).
func (sm *SegmentedMemory) setSummary(n int, text string, labels map[string]string) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	sm.summary = summaryState{n: n, text: text, labels: labels}
	sm.cachedL2Tokens = sm.tokenCounter.CountTokens(text)
	sm.updateTokenCount()
	sm.tokenCountDirty = false
}

// defaultLabelJoin is WithLabelJoin's default: for each key present in either
// map, every distinct value is kept, sorted and joined into the key's single
// output value. Values are opaque — nothing inside a value is a separator.
// The output encodes the set so it decodes unambiguously: each value with
// backslash and comma escaped, the values comma-joined (decodeLabelParts is
// the inverse). The first argument is this join's own previous output, so its
// values are decoded before the union — repeated folds stay one flat sorted
// set; the second argument carries raw message values, which are taken
// atomically. Nil maps join as empty maps. It always returns a freshly built
// map — never one of its inputs.
func defaultLabelJoin(a, b map[string]string) map[string]string {
	vals := make(map[string]map[string]bool, len(a)+len(b))
	add := func(k, v string) {
		set := vals[k]
		if set == nil {
			set = make(map[string]bool)
			vals[k] = set
		}
		set[v] = true
	}
	for k, v := range a {
		for _, part := range decodeLabelParts(v) {
			add(k, part)
		}
	}
	for k, v := range b {
		add(k, v)
	}
	if len(vals) == 0 {
		return nil
	}
	out := make(map[string]string, len(vals))
	for k, set := range vals {
		parts := make([]string, 0, len(set))
		for p := range set {
			parts = append(parts, p)
		}
		sort.Strings(parts)
		out[k] = encodeLabelParts(parts)
	}
	return out
}

// encodeLabelParts renders one key's distinct values as the default join's
// output: each value with backslash and comma escaped, the values
// comma-joined in the given order.
func encodeLabelParts(parts []string) string {
	enc := make([]string, len(parts))
	for i, p := range parts {
		p = strings.ReplaceAll(p, `\`, `\\`)
		p = strings.ReplaceAll(p, `,`, `\,`)
		enc[i] = p
	}
	return strings.Join(enc, ",")
}

// decodeLabelParts splits a value the default join wrote back into the
// distinct values it holds: split on unescaped commas, then unescape each
// part. A plain value without backslashes or commas round-trips to itself.
func decodeLabelParts(v string) []string {
	var parts []string
	var cur strings.Builder
	for i := 0; i < len(v); i++ {
		switch c := v[i]; {
		case c == '\\' && i+1 < len(v):
			i++
			cur.WriteByte(v[i]) // \X stands for X: the escaped char itself
		case c == ',':
			parts = append(parts, cur.String())
			cur.Reset()
		default:
			cur.WriteByte(c)
		}
	}
	return append(parts, cur.String())
}

// SplitJoinedLabel decodes one joined label value the default label join
// (WithLabelJoin) wrote, back into the distinct values it holds: split on
// unescaped commas, then unescape each part (a part's `\,` is a comma, `\\`
// a backslash). A plain value without backslashes or commas round-trips to
// itself. Consumers of a stored summary's label values call this instead of
// splitting on "," — a raw split mangles every value that contains a comma.
func SplitJoinedLabel(v string) []string {
	return decodeLabelParts(v)
}

// reportFoldLabelsDropped makes a plain store's dropped summary labels
// visible: the fold succeeded, but a restore will come back without them
// (LabeledFoldStorage). path names the fold path that hit it (releasePressure
// or inloopFold).
func (sm *SegmentedMemory) reportFoldLabelsDropped(ctx context.Context, path string, n int, joined map[string]string) {
	zap.L().Warn(path+": store does not persist fold summary labels",
		zap.String("session_id", sm.sessionID),
		zap.Int("version", n),
		zap.Int("label_keys", len(joined)))
	_, span := sm.tracer.StartSpan(ctx, "memory.fold_labels_dropped")
	span.SetAttribute("labels_persisted", "false")
	span.SetAttribute("label_keys", len(joined))
	sm.tracer.EndSpan(span)
}

// joinLabelsLocked folds a label-map sequence into one with the configured
// join (defaultLabelJoin when none is set), in the given order — the caller
// passes the replaced region in context order. Unlabelled messages are
// skipped. The base is cloned first: a join must never receive the live
// summary map, so a fold whose persist fails leaves it untouched, and no
// result aliases an input. Must hold lock.
func (sm *SegmentedMemory) joinLabelsLocked(base map[string]string, msgs []Message) map[string]string {
	join := sm.labelJoin
	if join == nil {
		join = defaultLabelJoin
	}
	out := maps.Clone(base)
	for i := range msgs {
		if len(msgs[i].Labels) == 0 {
			continue
		}
		out = join(out, msgs[i].Labels)
	}
	return out
}
