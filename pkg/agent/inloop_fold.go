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

// In-loop full-collapse fold. When the context estimate crosses the start
// mark, the conversation loop appends ONE transient user message — the fold
// instruction — to the next call. The model answers with a JSON summary; the
// harness performs the collapse mechanically. The model's only contribution
// is the summary text: the fold range is the harness's (full collapse), the
// excision is the harness's, and the fold reply itself is never stored,
// streamed onward, or returned — from outside, the session just got shorter.
//
// The summariser is the agent itself, mid-state, on its own warm cache —
// testimony, not archaeology: no separate compressor call re-reading the
// region at full input rate, no lock released across a network call, no
// second prompt path. The compressor subsystem remains only as the failsafe
// (ReleasePressure), which runs when the provider refuses a send.
//
// What survives a collapse: prompt/ROM, the summary (L2), the last K turns of
// either role as text (call/result pairs stripped whole — both sides always),
// and the pending pair. Older user rows go with the rest. All tool
// calls and results outside the pending pair are excised: the summary has
// just harvested every conclusion, and what remains of old tool traffic is
// snapshot — re-fetchable, stale, and heavy.

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"go.uber.org/zap"
)

// foldPromptKey names the fold ask in the prompt registry (prompts/memory/
// compaction.yaml), where every prompt loom sends lives, so an embedder can
// change it without a rebuild.
const foldPromptKey = "memory.fold"

// defaultMaxFailedFoldRounds is how many fold rounds may fail in one turn before
// the in-loop fold stops arming for the rest of it, when the compression
// profile does not set max_failed_fold_rounds (SegmentedMemory.MaxFailedFoldRounds). A round fails when two replies
// in a row are not a usable summary. Each failed round costs two full-context
// calls and two loop passes, and before the cap the fold armed again at the
// next seam, so a model that never answers the ask spent about two of every
// three passes on it. One failed round is the evidence: the turn goes on
// unfolded, and a send the provider refuses as too long is still answered by
// ReleasePressure. A new turn arms again.
const defaultMaxFailedFoldRounds = 1

// MaxFailedFoldRounds is the turn's cap on failed fold rounds: the compression
// profile's max_failed_fold_rounds, else defaultMaxFailedFoldRounds. 0 means
// the fold never stops arming.
func (sm *SegmentedMemory) MaxFailedFoldRounds() int {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	if r := sm.compressionProfile.MaxFailedFoldRounds; r != nil {
		return *r
	}
	return defaultMaxFailedFoldRounds
}

// foldRoundsExhausted reports whether failed rounds reached the cap (never,
// when the cap is 0).
func foldRoundsExhausted(failed, limit int) bool { return limit > 0 && failed >= limit }

// foldInstruction is the fold ask as shipped: the transient message appended
// to the fold call, used when no registry is wired. It is never stored; the
// model's reply to it is consumed by the harness.
const foldInstruction = `<system-reminder>
Context maintenance: summarise the work so far. Reply with ONLY this JSON —
no other text, no tool calls:

{"summary": "<the state of the work>"}

Write for one reader: yourself, continuing this work with nothing but this
summary and your most recent turns. Everything you write should serve the
remaining work; everything that serves nothing ahead is dropped.

A session summary is already in context. It is the complete record of
everything before your recent turns, and what you write now REPLACES it.
Carry forward everything in it that still serves the work; whatever you omit
is gone for good. Fold the recent turns into it — do not summarise them alone.

Write the current state in the present tense — never the story of how it got
here. Keep, in this order: the operator's instructions and rulings, verbatim
where the wording carries force; decisions with their rationale; approaches
ruled out, each with its reason; constraints and facts discovered about this
environment (schemas, conventions, paths, gotchas); where the work stands —
done, in hand, next. Identifiers and paths as pointers — never file contents
or query results; anything re-fetchable is one cheap call away, and a stale
copy is worse than none.

Drop without trace: every superseded value (only the current version of any
fact may appear); corrected errors (the correction survives, the error does
not); raw results already reduced to a conclusion; exploration that led
nowhere unless it closed a door — then it is a ruled-out line with its
reason. Do not invent facts not present in the conversation.
</system-reminder>`

// foldAsk is the fold ask this agent sends: the registry's, or the one
// shipped when the registry has none.
func (a *Agent) foldAsk(ctx context.Context) string {
	if a.prompts != nil {
		if text, err := a.prompts.Get(ctx, foldPromptKey, nil); err == nil && strings.TrimSpace(text) != "" {
			return strings.TrimSpace(text)
		}
	}
	return foldInstruction
}

// NeedsFold reports whether the past has crossed the start mark. The summary
// is left out of the comparison: it is the floor the next fold stands on, not
// part of what a fold can shed, and counting it made every fold bring the next
// one closer as the summary grew. The pressure path keeps the summary in the
// estimate. Neither path counts the step in flight, which StepSendCount fits
// separately.
func (sm *SegmentedMemory) NeedsFold() bool {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if sm.reliefInFlight {
		return false
	}
	if sm.estimateOptLocked(true) < sm.startMarkLocked(0) {
		return false
	}
	// A fold that would remove nothing — every turn before the pending one is
	// among the last K kept — is a call that changes nothing, and would arm
	// again at the next seam.
	_, excised := sm.foldSplitLocked()
	return len(excised) > 0
}

// overUsableWindow reports whether the context estimate is above the usable
// window, with both figures. The usable window is the memory's (its window
// less the reply reservation), or ceiling when that is set and smaller:
// ceiling is the largest prompt the provider accepts (Agent.promptCeiling),
// which is below the memory's figure when the model is served or listed with
// a smaller window than the memory budgets against. With the automatic fold
// off nothing sheds before that line; the conversation loop logs the first
// send of a turn that passes it.
//
// The estimate is the tokenized count whenever it decides or is reported.
// estimateLocked tokenizes only near the memory's own start mark; far under
// it, it returns a byte bound that counts about twice the real tokens. With
// the memory at its 200,000 default and a ceiling of a few thousand, that
// bound would pass the ceiling at half the real window. So a figure over
// the line is counted again with the tokenizer before it is believed.
func (sm *SegmentedMemory) overUsableWindow(ceiling int) (estimate, usable int, over bool) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	estimate, usable = sm.estimateLocked(), sm.usableLocked()
	if ceiling > 0 && ceiling < usable {
		usable = ceiling
	}
	if usable <= 0 || estimate <= usable {
		return estimate, usable, false
	}
	estimate = sm.estimateTierLocked(false, true)
	return estimate, usable, estimate > usable
}

// estimate is the context estimate the pressure path compares with the
// window: the compiled context, summary included, without the step in flight.
// The conversation loop reads it when a fold arms (foldNotice), so the figure
// before a fold and the one ApplyFoldReply returns after it are the same
// measure.
func (sm *SegmentedMemory) estimate() int {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	return sm.estimateLocked()
}

// MetadataAutoCompaction is the Response.Metadata key that tells a host the
// turn compacted its context. It is set only on a turn in which a fold
// committed, so a host reads its presence as "the context was compacted". Its
// value is a map[string]interface{} with seven entries:
//
//   - "tokens_before" (int): the estimate when the first fold of the turn
//     armed, or before the relief pass when that was the first.
//   - "tokens_after" (int): the estimate after the last fold of the turn.
//   - "tokens_saved" (int): tokens_before less tokens_after, never below 0.
//   - "turns_folded" (bool): always true.
//   - "tool_results_stubbed" (bool): always false; a fold stubs no result.
//   - "folds_applied" (int): the folds that committed in the turn: each
//     in-loop fold, and each relief pass after a provider refusal that shed.
//   - "folds_unusable" (int): the fold replies of the turn that were not a
//     usable summary. Each was a billed call that folded nothing.
//
// The first five are the keys the end-of-turn auto-compaction of the
// nightly-20261117 build set, with the same meaning. A turn whose fold
// replies were all unusable, and in which no relief pass shed, has no key;
// the fold.unusable and fold.disarmed span events say what happened. A
// requested compaction (CompactSession) is not part of a turn and reports
// through its own CompactResult.
const MetadataAutoCompaction = "auto_compaction"

// foldNotice is what the folds of one turn did, for the host:
// runConversationLoop fills it, synthesizeFinalResponse adds a relief pass of
// the synthesis send to it, and the loop reports it on the response
// (Response.Metadata[MetadataAutoCompaction]). A fold that commits is counted
// and announced whatever path committed it: announce is the one place that
// does both.
type foldNotice struct {
	pendingBefore int  // the estimate when the latest fold armed
	before, after int  // first fold's armed estimate; last fold's estimate after it
	count         int  // folds committed this turn
	hasBefore     bool // before is set (the first committed fold)
	unusable      int  // fold replies of the turn that could not be used
}

// armed records the estimate as a fold arms. Only a fold that commits uses
// it: a reply that cannot be used arms again with a new estimate.
func (n *foldNotice) armed(estimate int) { n.pendingBefore = estimate }

// applied records a committed fold and the estimate after it. With several
// folds in a turn, before stays the first fold's and after becomes the last
// fold's.
func (n *foldNotice) applied(estimate int) {
	if !n.hasBefore {
		n.before, n.hasBefore = n.pendingBefore, true
	}
	n.after = estimate
	n.count++
}

// unusableReply records one fold reply that was not a usable summary. The
// loop calls it where it adds the fold.unusable span event.
func (n *foldNotice) unusableReply() { n.unusable++ }

// announce records a fold that committed (applied) and tells the host at
// once: one ProgressEvent with Stage StageContextFold on the turn's progress
// callback, which StreamWeave sends as EXECUTION_STAGE_CONTEXT_FOLD. The
// loop calls it for an in-loop fold and for a relief pass that shed, and
// synthesizeFinalResponse for a relief pass of the synthesis send. ctx must
// be the turn's own context, not the quiet one of a fold call. progress is
// the figure of the stage the turn is in, so a progress indicator does not
// move.
func (n *foldNotice) announce(ctx Context, progress int32, estimate int) {
	n.applied(estimate)
	emitProgress(ctx, StageContextFold, progress, foldProgressMessage(n.count, estimate), "")
}

// foldProgressMessage is the Message of the progress event for the n-th fold
// committed in a turn, with the estimate after it.
func foldProgressMessage(n, estimate int) string {
	return fmt.Sprintf("Context folded (fold %d of this turn, about %d tokens after)", n, estimate)
}

// record puts the folds on resp under MetadataAutoCompaction: the seven
// entries that constant documents. A turn with no committed fold adds
// nothing.
func (n *foldNotice) record(resp *Response) {
	if n.count == 0 || resp == nil {
		return
	}
	if resp.Metadata == nil {
		resp.Metadata = map[string]interface{}{}
	}
	resp.Metadata[MetadataAutoCompaction] = map[string]interface{}{
		"tokens_before":        n.before,
		"tokens_after":         n.after,
		"tokens_saved":         max(n.before-n.after, 0),
		"turns_folded":         true,
		"tool_results_stubbed": false,
		"folds_applied":        n.count,
		"folds_unusable":       n.unusable,
	}
}

// parseFoldReply extracts the summary from the model's fold reply. Lenient:
// it takes the outermost JSON object in the text and reads its summary field,
// so a model that wraps the JSON in prose still lands.
func parseFoldReply(text string) (string, bool) {
	start := strings.Index(text, "{")
	end := strings.LastIndex(text, "}")
	if start < 0 || end <= start {
		return "", false
	}
	var v struct {
		Summary string `json:"summary"`
	}
	if err := json.Unmarshal([]byte(text[start:end+1]), &v); err != nil {
		return "", false
	}
	v.Summary = strings.TrimSpace(v.Summary)
	if v.Summary == "" {
		return "", false
	}
	return v.Summary, true
}

// ApplyFoldReply performs the full collapse with the model's summary. The
// range is the harness's: everything settled. Returns whether the collapse
// committed and the post-collapse estimate.
func (sm *SegmentedMemory) ApplyFoldReply(ctx context.Context, summary string) (bool, int) {
	summary = strings.TrimSpace(summary)
	if summary == "" {
		return false, 0 // a fold without a summary is amnesia
	}
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if sm.reliefInFlight {
		return false, 0
	}

	kept, excised := sm.foldSplitLocked()
	if len(excised) == 0 {
		return false, 0
	}

	var seqs []int64
	for i := range excised {
		if seq, err := strconv.ParseInt(excised[i].ID, 10, 64); err == nil {
			seqs = append(seqs, seq)
		}
	}

	newlyFolded, newText := sm.noteFoldedSkillsLocked(excised, kept, summary)

	n1 := sm.summary.n + 1
	if sm.sessionStore != nil && sm.sessionID != "" {
		if err := sm.sessionStore.FoldMessages(ctx, sm.sessionID, seqs, n1, newText); err != nil {
			zap.L().Error("inloopFold: persist failed",
				zap.String("session_id", sm.sessionID), zap.Error(err))
			return false, 0
		}
	}
	if sm.skillDeactivation != nil {
		for _, name := range newlyFolded {
			sm.skillDeactivation(sm.sessionID, name)
		}
	}

	sm.summary = summaryState{n: n1, text: newText}
	sm.contextMessages = kept
	// The pending pair is kept whole, on top of a past that is now a summary:
	// its thinking block was made on the past that is gone.
	sm.dropThinkingLocked()
	sm.l1Dirty = true
	sm.updateTokenCount()
	sm.tokenCountDirty = false

	estimate := sm.estimateLocked()
	zap.L().Info("inloopFold: full collapse committed",
		zap.String("session_id", sm.sessionID),
		zap.Int("rows_excised", len(excised)),
		zap.Int("rows_kept", len(kept)),
		zap.Int("estimate_tokens", estimate),
		zap.Int("summary_bytes", len(newText)),
		zap.Int("version", n1))
	return true, estimate
}

// DropThinking removes every thinking block the context holds.
//
// A block is replay material for the request that follows the one it was made
// on, and it is signed over what preceded it: the system prompt, the tool list
// and every message before it. Once any of that has changed the block belongs
// to a conversation that no longer exists, and a provider that checks the
// binding refuses the whole request. The harness makes two such changes
// itself, and drops the blocks when it does: a fold rewrites the messages, so
// a committed fold drops the blocks of the rows it keeps (dropThinkingLocked),
// and a tool list or model that changed between two calls of a turn drops the
// blocks of that turn before the next call is sent (SetRequestIdentity). The
// system prompt is not among them: it is set when the session's memory is
// built and does not change during a turn. DropThinking is for a change the
// harness did not see — a gateway that rewrites the request, a binding rule
// the provider adds — where the provider's refusal is the only witness
// (chatWithRetry). The rows keep their words and their tool calls: only the
// reasoning that led to them goes, and the model reasons again from what it
// reads. The window estimate is taken from the compile, so it follows.
func (sm *SegmentedMemory) DropThinking() {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	sm.dropThinkingLocked()
	sm.thinkingDropReason = thinkingDropRefused
}

// Why the thinking blocks of the turn in flight were dropped, as the
// llm.thinking_suppressed span event reports it (Agent.foldedTurnCtx).
const (
	thinkingDropFold     = "fold"
	thinkingDropIdentity = "tools_or_model_changed"
	thinkingDropRefused  = "provider_refusal"
)

// dropThinkingLocked removes every thinking block the context holds. A block
// is signed over what preceded it when the model made it, and a provider that
// checks the binding (claude-fable-5) refuses a request that replays it on
// anything else. A committed fold rewrites what precedes the rows it keeps, so
// it drops their blocks. The rows keep their words and their tool calls, and
// the window estimate is taken from the compile, so it follows. The turn is
// recorded (foldedTurn): the rows of the turn in flight now call tools without
// a block, which one provider form does not accept with thinking on
// (FoldedThisTurn). Must hold lock.
func (sm *SegmentedMemory) dropThinkingLocked() {
	for i := range sm.contextMessages {
		sm.contextMessages[i].ThinkingBlocks = nil
	}
	sm.foldedTurn = sm.currentTurnLocked()
	sm.thinkingDropReason = thinkingDropFold
}

// dropTurnThinkingLocked removes the thinking blocks of the turn in flight
// and reports whether it held any. It is the drop for a tool list or model
// that changed between two calls of the turn (SetRequestIdentity): the turn's
// blocks are the only ones compile replays without comparing what they were
// written under. Earlier turns' blocks are left in memory for the fingerprint
// to decide (thinkingPrefix). The turn is recorded as dropThinkingLocked
// records it, and only when a block went, so a turn that had none keeps
// thinking on. Must hold lock.
func (sm *SegmentedMemory) dropTurnThinkingLocked() bool {
	t := sm.currentTurnLocked()
	dropped := false
	for i := range sm.contextMessages {
		m := &sm.contextMessages[i]
		if m.Turn >= t && len(m.ThinkingBlocks) > 0 {
			m.ThinkingBlocks = nil
			dropped = true
		}
	}
	if dropped {
		sm.foldedTurn = t
		sm.thinkingDropReason = thinkingDropIdentity
	}
	return dropped
}

// FoldedThisTurn reports whether thinking blocks were dropped during the turn
// in flight: by a committed fold, by a tool list or model that changed
// between two of its calls, or after a provider's refusal. The conversation
// loop calls it before each send (Agent.foldedTurnCtx): the pending step is
// then kept without its block, and the enabled+budget thinking form refuses a
// tool-calling message that has no block while thinking is on. A later turn
// starts with thinking on again.
func (sm *SegmentedMemory) FoldedThisTurn() bool {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return sm.foldedTurn != 0 && sm.foldedTurn == sm.currentTurnLocked()
}

// ThinkingDropReason is why the blocks of the turn in flight were dropped
// (FoldedThisTurn): "fold", "tools_or_model_changed" or "provider_refusal".
func (sm *SegmentedMemory) ThinkingDropReason() string {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return sm.thinkingDropReason
}

// foldSplitLocked is the in-loop fold's cut of the context: what a full fold
// keeps and what it excises. Kept: the pending pair — the last assistant row and
// everything after it, untouchable — and the last k turns before it, as text:
// a turn is a user message or an assistant row with words in it, and tool
// traffic is never one. Everything else is excised, the user's older messages
// with it: the summary stands in for all of it, carrying the operator's
// instructions verbatim where their wording carries force.
//
// k counts turns of either role, never user turns alone. Within one user turn
// there are many steps; counted in user turns, a long one-shot turn kept every
// step it had taken, and the floor a fold left rose with every step. Kept
// whatever their age, the user's messages — a pasted file, a log — could never
// be folded at all. Must hold lock.
func (sm *SegmentedMemory) foldSplitLocked() (kept, excised []Message) {
	k := sm.protectedTurnsLocked()

	// The pending pair: the last assistant row and everything after it are
	// untouchable — the in-flight region.
	pendingFrom := -1
	for i := range sm.contextMessages {
		if sm.contextMessages[i].Role == "assistant" {
			pendingFrom = i
		}
	}
	// Before the first assistant row the pending turn is the user's request
	// itself: it starts at the last user message, and no fold removes it.
	if pendingFrom < 0 {
		for i := len(sm.contextMessages) - 1; i >= 0; i-- {
			if sm.contextMessages[i].Role == "user" {
				pendingFrom = i
				break
			}
		}
	}
	// The last k turns before the pending one, counted back from it: a user
	// message, or an assistant row with words in it. A row that only called
	// tools is tool traffic, and goes with it.
	recent := map[int]bool{}
	for i, n := pendingFrom-1, 0; i >= 0 && n < k; i-- {
		m := &sm.contextMessages[i]
		if m.Role == "user" || (m.Role == "assistant" && strings.TrimSpace(m.Content) != "") {
			recent[i] = true
			n++
		}
	}

	// The kept window opens at the oldest kept turn. A row the model reads as
	// a user message — a loaded skill's body above all — stays with the turns
	// around it: the skill is still active, and its body is how to use it.
	windowFrom := pendingFrom
	for i := range recent {
		if i < windowFrom {
			windowFrom = i
		}
	}

	kept = make([]Message, 0, len(sm.contextMessages))
	excised = make([]Message, 0, len(sm.contextMessages))
	for i := range sm.contextMessages {
		m := sm.contextMessages[i]
		switch {
		case pendingFrom >= 0 && i >= pendingFrom:
			kept = append(kept, m) // pending pair and after
		case recent[i] && m.Role == "user":
			kept = append(kept, m)
		case i >= windowFrom && IsSyntheticWireUserRole(m.Role):
			kept = append(kept, m)
		case recent[i]:
			// Recent steps: the assistant THREAD survives, its tool traffic
			// does not. Pairs are stripped whole — the calls leave here, the
			// results leave via the excised branch below.
			// The row itself stays unflagged (its text must survive reload)
			// and its stored copy keeps the calls; its RESULTS are excised and
			// stored folded. On reload, dropFoldedCalls (memory.go) removes
			// each call whose result is stored folded, so the reload sends
			// what this memory sends. Only a call with no stored result gets
			// the compile's synthetic "did not complete" result.
			mm := m
			mm.ToolCalls = nil
			kept = append(kept, mm)
		default:
			excised = append(excised, m)
		}
	}
	return kept, excised
}

// InFlightResults counts the results of the step in flight: the tool rows
// after the last assistant row.
func (sm *SegmentedMemory) InFlightResults() int {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	last := -1
	for i := range sm.contextMessages {
		if sm.contextMessages[i].Role == "assistant" {
			last = i
		}
	}
	if last < 0 {
		return 0
	}
	n := 0
	for i := last + 1; i < len(sm.contextMessages); i++ {
		if sm.contextMessages[i].Role == "tool" {
			n++
		}
	}
	return n
}

// StepSendCount is the size of the next send while a step is in flight,
// against ceiling. It counts in two tiers, as the estimate does. The cheap
// tier counts the settled context by the estimate, summary included — the
// fold holds it under G — and the step's results plus extraBytes (what the
// send adds past memory) high, at cheapBytesPerToken bytes a token; at or
// under ceiling the send certainly fits and that count is returned. Over it,
// the memory is counted with the tokenizer and extraBytes at tokenFigure, so
// a step is replaced only when it really does not fit. Both tiers are scaled
// by the provider calibration, or by unsampled (unsampledStepCalibration for
// the provider and model) until the provider's first count has been observed.
func (sm *SegmentedMemory) StepSendCount(extraBytes, ceiling int, unsampled float64) int {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	lastAssistant := -1
	for i := range sm.contextMessages {
		if sm.contextMessages[i].Role == "assistant" {
			lastAssistant = i
		}
	}
	bytes := extraBytes
	for i := lastAssistant + 1; i < len(sm.contextMessages); i++ {
		if sm.contextMessages[i].Role == "tool" {
			bytes += len(sm.contextMessages[i].Content)
		}
	}
	f := sm.calibrationLocked()
	if sm.estimateCalibration == 0 && unsampled > f {
		f = unsampled
	}
	cheap := sm.estimateLocked() + int(float64(bytes)/cheapBytesPerToken*f)
	if ceiling <= 0 || cheap <= ceiling {
		return cheap
	}
	return int(float64(sm.accurateTokensLocked(sm.compileLocked())+tokenFigure(extraBytes)) * f)
}

// ReservedOutputTokens is the reply reservation this memory's window was set
// with — the effective one, max_tokens included, as the agent's builder
// resolved it.
func (sm *SegmentedMemory) ReservedOutputTokens() int {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	return sm.tokenBudget.ReservedTokens
}

// ReplaceInFlightResults replaces the results of the step in flight — every
// tool row after the last assistant row — with note, keeping each row's tool
// call id so every call still has its result. It is the answer to a step whose
// results together are too large for the context: the model is told what
// happened and re-plans, instead of the turn ending. The stored rows are
// rewritten too, so a reload sends what the model was sent; a store that
// cannot rewrite leaves its rows as they were, and says so once. Returns how
// many results were replaced.
func (sm *SegmentedMemory) ReplaceInFlightResults(ctx context.Context, note string) int {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	lastAssistant := -1
	for i := range sm.contextMessages {
		if sm.contextMessages[i].Role == "assistant" {
			lastAssistant = i
		}
	}
	if lastAssistant < 0 {
		return 0
	}
	var seqs []int64
	n := 0
	for i := lastAssistant + 1; i < len(sm.contextMessages); i++ {
		m := &sm.contextMessages[i]
		if m.Role != "tool" {
			continue
		}
		m.Content = note
		m.ToolResult = nil
		n++
		if seq, err := strconv.ParseInt(m.ID, 10, 64); err == nil {
			seqs = append(seqs, seq)
		}
	}
	if n == 0 {
		return 0
	}
	if sm.sessionStore != nil && sm.sessionID != "" && len(seqs) > 0 {
		if rw, ok := sm.sessionStore.(ResultRewriter); ok {
			if err := rw.RewriteToolResults(ctx, sm.sessionID, seqs, note); err != nil {
				zap.L().Warn("step results replaced in memory; the store could not rewrite them",
					zap.String("session_id", sm.sessionID), zap.Int("rows", len(seqs)), zap.Error(err))
			}
		} else {
			warnOnce("ResultRewriter", "the store cannot rewrite tool rows; a step replaced for being too large reloads as it was stored")
		}
	}
	sm.l1Dirty = true
	sm.updateTokenCount()
	sm.tokenCountDirty = false
	return n
}
