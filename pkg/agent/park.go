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

// HITL park-and-resume. A tool batch that needs a human decision ends the
// turn instead of holding it open: the pre-scan (maybeParkBatch) runs before
// anything in the batch executes, persists ONE grouped human request for the
// whole batch, and returns TurnParkedError. The turn's durable tail is then
// …, user, assistant(ToolCalls) with no tool rows for the parked batch.
// ResumeChat is the missing entry point that continues that turn without
// appending a user message: it completes (or refuses) the parked batch under
// the human's decision and re-enters the conversation loop.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	mcpadapter "github.com/teradata-labs/loom/pkg/mcp/adapter"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/session"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"github.com/teradata-labs/loom/pkg/taskctx"
	"github.com/teradata-labs/loom/pkg/types"
)

// hitlParkConfig is the park wiring an embedder installs via WithHITLPark.
type hitlParkConfig struct {
	store    shuttle.HumanRequestStore
	ttl      time.Duration
	notifier shuttle.Notifier
}

// defaultParkTTL bounds how long a parked request may wait for a decision
// when the embedder passes a non-positive ttl. A zero-expiry pending row is
// uninsertable and undecidable at the stores' guards, so "no expiry" is not
// offered.
const defaultParkTTL = 168 * time.Hour

// WithHITLPark enables park-and-resume for governed calls, contact_human and
// shuttle.ParkableQuestion tools.
// store persists the grouped request; ttl bounds how long a parked request
// may wait for a decision (non-positive → 168h); notifier emits the pending
// event. A nil store leaves park disabled and the legacy in-turn resolver
// path intact.
func WithHITLPark(store shuttle.HumanRequestStore, ttl time.Duration, notifier shuttle.Notifier) Option {
	return func(a *Agent) {
		if store == nil {
			return
		}
		if ttl <= 0 {
			ttl = defaultParkTTL
		}
		a.hitlPark = &hitlParkConfig{store: store, ttl: ttl, notifier: notifier}
	}
}

// TurnParkedError ends a turn that needs a human decision. The turn's tail in
// the session store is …, user, assistant(ToolCalls) — no tool rows for the
// parked batch. ResumeChat completes the pair set and continues the loop.
// Usage carries the parking LLM response's usage (the same last-response
// semantics Response.Usage has) so the embedder can complete its execution
// accounting.
type TurnParkedError struct {
	RequestID string
	SessionID string
	ExpiresAt time.Time
	// Usage is the parking call's own usage (the batch's assistant row carries
	// it). TurnUsage is the sum of every LLM call the turn made before it
	// parked — see Response.TurnUsage; a metering embedder reads this one.
	Usage     Usage
	TurnUsage Usage
	// TurnLLMCalls is the number of LLM calls TurnUsage sums (see
	// Response.TurnLLMCalls). 0 from a resume that parked again without a call.
	TurnLLMCalls int
}

func (e *TurnParkedError) Error() string {
	return fmt.Sprintf("turn parked awaiting human decision (request %s)", e.RequestID)
}

// SessionParkedError refuses a NEW user turn while a pending parked decision
// owns the session tail. Appending the turn would bury the parked batch and
// the decision could never be applied. Raised at the append point — the
// authoritative last moment — because the embedder's admission-time probe
// races the park row, which is written mid-turn.
type SessionParkedError struct {
	RequestID string
	SessionID string
	ExpiresAt time.Time
}

func (e *SessionParkedError) Error() string {
	return fmt.Sprintf("session is waiting for a human decision (request %s)", e.RequestID)
}

// Typed terminals for ResumeChat callers. These are terminal: the caller must
// finish the request's lifecycle and never retry the resume.
// ErrClaimNotConfirmed, declared below, is the exception — it is retryable.
var (
	// ErrNothingParked: the tail turn is fully complete — there is no batch to
	// finish and no loop to re-enter.
	ErrNothingParked = errors.New("nothing parked: the turn is already complete")
	// ErrNotParkedTail: a user message of a later turn follows the parked
	// batch — history moved on and the decision can no longer be applied.
	ErrNotParkedTail = errors.New("parked batch is no longer the session tail")
	// ErrStaleDecision: the decision's item IDs do not all appear in the tail
	// batch — it belongs to a batch that is no longer the tail.
	ErrStaleDecision = errors.New("decision does not match the parked batch")
	// ErrParkDisabled: ResumeChat was called on an agent with no park wiring.
	// Completing a rowless tail batch under a grant would bypass whatever
	// approval path that agent DOES have, so the entry point is closed.
	ErrParkDisabled = errors.New("park is not enabled on this agent")
	// ErrUnknownRequest: no pending parked request with that ID owns this
	// session. Covers a missing row, a row from another session, and a
	// non-parked request type — all indistinguishable to a caller by design.
	ErrUnknownRequest = errors.New("no pending parked request for this session")
	// ErrDecisionExpired: the row lapsed before the decision could be claimed.
	// Nothing ran, and the row is now closed as "timeout" — which the next
	// resume reads as an embedder-recorded refusal, so retrying DOES finish the
	// turn with refusal rows. Without a retry the batch stays rowless.
	ErrDecisionExpired = errors.New("parked request expired before the decision was applied")
)

// ErrClaimNotConfirmed: the decision could not be claimed and could not be
// confirmed as claimed by anyone else. RETRYABLE, unlike the terminals above —
// the row may still be pending, and nothing has been executed.
var ErrClaimNotConfirmed = errors.New("parked decision claim could not be confirmed")

// ParkDecision is the human's verdict for one parked batch.
//
// RequestID is the binding: ResumeChat loads that row and takes the batch's
// item IDs from ITS params — a decision can only ever describe the batch its
// request describes. ItemIDs is an OPTIONAL cross-check; when non-empty it
// must name exactly the row's items or the resume is refused. It is never the
// authority, because an empty or partial list would otherwise widen the
// decision to calls the human never saw.
//
// Reason is used VERBATIM as the refusal text on every synthesized denial
// (the caller composes it: "rejected by user: …"). Answers maps question-item
// ToolCall.IDs to answer text.
type ParkDecision struct {
	RequestID string
	ItemIDs   []string
	Approved  bool
	Reason    string
	Answers   map[string]string

	// Results maps resource-item ToolCall.IDs to the payload injected verbatim
	// as that call's successful result Data on an approved resume — the
	// embedder composes it from the awaited resource's terminal content
	// (resource-await park, park_resource.go). Ignored for approval/question
	// items. Like Answers, it rides the caller's payload in both flows; the
	// row's status still decides Approved.
	Results map[string]interface{}
}

// loadParkedRequest resolves the decision's request to a parked row that
// belongs to this session. Absence and mismatch collapse to one error: a
// caller holding a wrong ID learns nothing about other sessions' requests.
// Both a nil request and an error mean possibly-absent (the store interface's
// documented contract — the postgres store returns (nil, nil) for a miss).
//
// Two row states resume. A PENDING row is the standalone flow: ResumeChat is
// the decision channel and closes the row after applying. A DECIDED row
// (approved/rejected/timeout) is the embedder-recorded flow: the embedder's
// respond door decided the row first — under its own expiry CAS — and the
// resume applies that recorded verdict.
//
// The standalone flow CLAIMS the row before applying anything, so it is
// guarded against double application across agents and processes
// (claimParkedRequest). The embedder-recorded flow has no row left to claim,
// so its only guards are the per-Agent session lock and the tail walk (an
// applied batch has its tool rows, so a later replay lands in
// ErrNothingParked/ErrStaleDecision) — neither of which covers two Agent
// instances racing. That is the embedder's obligation.
func (a *Agent) loadParkedRequest(ctx context.Context, sessionID, requestID string) (hr *shuttle.HumanRequest, preDecided bool, err error) {
	if requestID == "" {
		return nil, false, ErrUnknownRequest
	}
	hr, gerr := a.hitlPark.store.Get(ctx, requestID)
	if gerr != nil || hr == nil {
		return nil, false, ErrUnknownRequest
	}
	if hr.SessionID != sessionID || hr.RequestType != "parked" {
		return nil, false, ErrUnknownRequest
	}
	switch hr.Status {
	case "pending":
		return hr, false, nil
	case "approved", "rejected", "timeout":
		return hr, true, nil
	case "responded":
		// The documented status for an input/decision request, and the natural
		// one for a QUESTION park — the human answered, which is that card's
		// whole verdict. Refusing it stranded the turn: the row is no longer
		// pending, so the tail guard used to admit a new turn that buried the
		// batch. On an APPROVAL card "responded" says nothing about approval,
		// so it stays refused rather than being read as consent.
		if hr.Kind == "question" {
			return hr, true, nil
		}
		return nil, false, ErrUnknownRequest
	default:
		return nil, false, ErrUnknownRequest
	}
}

// parkedItemIDs returns the request's item IDs — its params keys, which
// buildParkParams writes one per park item, keyed by ToolCall.ID.
func parkedItemIDs(hr *shuttle.HumanRequest) []string {
	out := make([]string, 0, len(hr.Params))
	for k := range hr.Params {
		out = append(out, k)
	}
	return out
}

// verifyItemBinding checks that every request item still DESCRIBES the tail
// call it names: same tool, and same batch position when the descriptor
// carries one. The subset check upstream only proves the IDs exist in the
// batch — with per-response counter IDs two different batches can share IDs,
// and an old decision must never execute a new batch's calls by collision.
func verifyItemBinding(hr *shuttle.HumanRequest, batch Message) error {
	byID := make(map[string]int, len(batch.ToolCalls))
	for i, c := range batch.ToolCalls {
		byID[c.ID] = i
	}
	for id, raw := range hr.Params {
		desc, ok := raw.(map[string]interface{})
		if !ok {
			continue
		}
		idx, inBatch := byID[id]
		if !inBatch {
			continue // subset check upstream already refused if required
		}
		if tool, _ := desc["tool"].(string); tool != "" && tool != batch.ToolCalls[idx].Name {
			return ErrStaleDecision
		}
		switch seq := desc["seq"].(type) {
		case int:
			if seq != idx {
				return ErrStaleDecision
			}
		case float64: // JSON round-trip through a persistent store
			if int(seq) != idx {
				return ErrStaleDecision
			}
		}
		// The ARGUMENTS the human saw must be the arguments about to run.
		// Tool and seq alone can carry no information at all: in a Gemini
		// session stored before its calls had their own ids, ToolCall.ID IS
		// the function name, so for a single-call batch id, tool and seq
		// collapse into one fact and every same-tool batch looks identical.
		// A provider id that repeats across responses does the same.
		// Without this a spent decision — which still loads, since
		// the embedder-recorded flow accepts a decided row — re-binds to a
		// LATER batch of the same tool and executes arguments nobody approved.
		if !sameParkedParams(desc, batch.ToolCalls[idx]) {
			return ErrStaleDecision
		}
	}
	return nil
}

// sameParkedParams reports whether a request item's recorded params still
// describe the call it names. The descriptor holds either the bounded params
// map or, when that overflowed, the display digest — compare like with like.
// A descriptor carrying neither cannot vouch for anything and is refused.
func sameParkedParams(desc map[string]interface{}, call ToolCall) bool {
	switch recorded := desc["params"].(type) {
	case string:
		// Digest form (params_truncated): compare the same rendering.
		return recorded == shuttle.SummarizeCall(call.Name, call.Input)
	case map[string]interface{}:
		bounded, _ := shuttle.BoundParams(call.Input)
		a, aerr := json.Marshal(recorded)
		b, berr := json.Marshal(bounded)
		return aerr == nil && berr == nil && string(a) == string(b)
	default:
		return false
	}
}

// sameIDSet reports whether two id lists describe the same set.
func sameIDSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	seen := make(map[string]bool, len(a))
	for _, id := range a {
		seen[id] = true
	}
	for _, id := range b {
		if !seen[id] {
			return false
		}
	}
	return true
}

// resumeClaimKey is the response-data field carrying the claim token — the
// only thing that identifies WHICH resume closed the row.
const resumeClaimKey = "resume_claim"

// claimParkedRequest takes exclusive ownership of a still-pending decision
// before any of its batch executes, and reports whether this resume is the
// owner. Standalone flow only: a pre-decided row is already closed and has
// nothing left to claim.
func (a *Agent) claimParkedRequest(ctx context.Context, hr *shuttle.HumanRequest, decision ParkDecision, expired bool) error {
	if expired {
		// RespondToRequest cannot close a lapsed row — the store's expiry
		// guard is its own and no status payload lifts it — and ExpireRequest
		// carries no response data to stamp a claim with. Nothing executes on
		// this path (every call is refused), so the close only has to happen.
		if err := a.hitlPark.store.ExpireRequest(ctx, hr.ID, "system:expiry"); err != nil {
			// Nothing ran and the row may still be pending: retryable.
			return fmt.Errorf("closing lapsed parked request: %w: %v", ErrClaimNotConfirmed, err)
		}
		// ExpireRequest is a documented no-op returning nil on a row that is no
		// longer pending, and carries no response data to stamp a token into,
		// so this path CANNOT tell whether it won the close. Nothing executes
		// here — every call is refused — so two claimants cost duplicate
		// synthesized refusal rows, not duplicate side effects. The session
		// lock covers one Agent; a pooled embedder owns the rest.
		return nil
	}

	token := uuid.New().String()
	status := "rejected"
	if decision.Approved {
		status = "approved"
	}
	if err := a.hitlPark.store.RespondToRequest(ctx, hr.ID, status, decision.Reason, "human",
		map[string]interface{}{resumeClaimKey: token}); err != nil {
		// Nothing ran and the row may still be pending: retryable.
		return fmt.Errorf("claiming parked decision: %w: %v", ErrClaimNotConfirmed, err)
	}

	// Judge the write by reading the row back — never by its error, which is
	// nil both when the write landed and when the store refused it as a
	// deliberate no-op (already decided, or expired since we looked).
	after, gerr := a.hitlPark.store.Get(ctx, hr.ID)
	if gerr != nil || after == nil {
		return fmt.Errorf("verifying parked decision claim: %w", errors.Join(gerr, ErrClaimNotConfirmed))
	}

	if after.Status == "pending" {
		// Refused while still pending means the row lapsed between our expiry
		// check and this write. Close it the one way that works past expiry,
		// so the session is not left holding a decided-but-open row.
		if eerr := a.hitlPark.store.ExpireRequest(ctx, hr.ID, "system:expiry"); eerr != nil {
			zap.L().Error("parked request could not be closed; the session will refuse new turns until it is",
				zap.String("session_id", hr.SessionID),
				zap.String("request_id", hr.ID),
				zap.Error(eerr))
			return ErrClaimNotConfirmed
		}
		// The row is retired HERE, successfully — which puts it beyond the
		// lapsed-TTL reclaim, whose guard consults pending rows only. Settle
		// the task and memo now or nothing ever will (round-7's residual M2
		// leg): the expiry above is precisely a declaration that the parked
		// turn is finished without a resume.
		a.settleAbandonedParkTask(ctx, hr,
			"Human decision expired before it could be claimed; the turn was abandoned.")
		return ErrDecisionExpired
	}

	// "No longer pending" does NOT mean we are the one who closed it. Under
	// concurrent claims the store's conditional write admits exactly one and
	// silently no-ops the rest, and every loser then reads back a non-pending
	// row. Only the token says who won.
	if got, _ := after.ResponseData[resumeClaimKey].(string); got != token {
		return ErrUnknownRequest
	}
	return nil
}

// abandonParkedRequest terminally closes a row whose TURN can no longer be
// resumed. Without it the row stays pending and guardParkedTail refuses every
// later message on that session.
func (a *Agent) abandonParkedRequest(ctx context.Context, hr *shuttle.HumanRequest, cause error) {
	if err := a.hitlPark.store.ExpireRequest(ctx, hr.ID, "system:unresumable"); err != nil {
		zap.L().Error("unresumable parked request could not be closed; the session will refuse new turns until it is",
			zap.String("session_id", hr.SessionID),
			zap.String("request_id", hr.ID),
			zap.NamedError("cause", cause),
			zap.Error(err))
		return
	}
	// The turn is dead, so its parked handles will never be adopted. Give them
	// back or the collector sits in parkedHandles until the process ends — and
	// because ReleaseAll feeds the lease ledger, an orphaned collector leaves
	// the session marked a lease holder, pinning every LATER turn on it to the
	// RESOURCE_HOLDER scheduling class.
	a.ReleaseParkedHandles(hr.SessionID)

	// The turn is explicitly declared dead here, so its task must not stay
	// IN_PROGRESS — this function used to retire the ROW and orphan the TASK,
	// the same leak the lapsed-TTL path had (round-5 M2 named both).
	a.settleAbandonedParkTask(ctx, hr,
		"The turn that raised this request can no longer be resumed; it was abandoned.")

	zap.L().Warn("closed a parked request whose turn can no longer be resumed",
		zap.String("session_id", hr.SessionID),
		zap.String("request_id", hr.ID),
		zap.NamedError("cause", cause))
}

// settleAbandonedParkTask closes an abandoned park's implicit task and releases
// its memo entry — the shared tail of the two paths that declare a parked turn
// finished without a resume (a lapsed TTL, an unresumable row). CompleteForTurn's
// implicit-key guard keeps explicit tasks' lifecycles with their owners; a
// legacy row without a task id settles nothing, since the task cannot be found
// from here.
func (a *Agent) settleAbandonedParkTask(ctx context.Context, hr *shuttle.HumanRequest, reason string) {
	if hr.TaskID == "" {
		return
	}
	a.implicitTasks.AbortForTurn(ctx, hr.TaskID, reason)
	a.implicitTasks.ReleaseTaskMemo(hr.SessionID, hr.TaskID)
}

// lockSession serializes resumes of one session within this process, and
// returns the unlock func. One mutex per live session; not pruned, because a
// mutex is one pointer and sessions are bounded by the host's own lifetime.
func (a *Agent) lockSession(sessionID string) func() {
	a.sessionLocksMu.Lock()
	if a.sessionLocks == nil {
		a.sessionLocks = make(map[string]*sync.Mutex)
	}
	mu, ok := a.sessionLocks[sessionID]
	if !ok {
		mu = &sync.Mutex{}
		a.sessionLocks[sessionID] = mu
	}
	a.sessionLocksMu.Unlock()

	mu.Lock()
	return mu.Unlock
}

// guardPendingPark refuses only while the session holds a PENDING, unexpired
// parked request. It is the narrow half of guardParkedTail: ResumeSession needs
// just this, because its only hazard is minting a second request for a batch
// that is still waiting on a human. The decided-but-unapplied branch is not
// safe to reuse there — it matches any approved/rejected row inside its TTL
// without checking it binds to the current tail, so an old, fully applied park
// would block the crash-resume of an unrelated later turn.
func (a *Agent) guardPendingPark(ctx context.Context, sessionID string) error {
	if a.hitlPark == nil {
		return nil
	}
	reqs, err := a.hitlPark.store.ListBySession(ctx, sessionID)
	if err != nil {
		zap.L().Warn("parked-tail guard: listing session requests failed; admitting turn",
			zap.String("session_id", sessionID), zap.Error(err))
		return nil
	}
	return a.pendingParkIn(ctx, sessionID, reqs)
}

// pendingParkIn is guardPendingPark over requests the caller already listed, so
// a guard that needs the list for more than one check reads it once.
func (a *Agent) pendingParkIn(ctx context.Context, sessionID string, reqs []*shuttle.HumanRequest) error {
	now := time.Now()
	for _, r := range reqs {
		if r == nil || r.RequestType != "parked" || r.Status != "pending" {
			continue
		}
		// A LAPSED row no longer holds the session: nothing sweeps parked rows,
		// so matching on "pending" alone would let an undecided park refuse
		// every future turn permanently.
		if !r.ExpiresAt.IsZero() && now.After(r.ExpiresAt) {
			a.reclaimLapsedPark(ctx, r)
			continue
		}
		return &SessionParkedError{RequestID: r.ID, SessionID: sessionID, ExpiresAt: r.ExpiresAt}
	}
	return nil
}

// guardParkedTail refuses a new user turn while the session holds a PENDING
// parked request. Store errors fail open with a warn — the embedder's own
// admission probe is the primary gate; this guard closes its race with a park
// landing mid-turn, and must not turn a store hiccup into a dead session.
func (a *Agent) guardParkedTail(ctx context.Context, sessionID string, sess *Session) error {
	if a.hitlPark == nil {
		return nil
	}
	reqs, err := a.hitlPark.store.ListBySession(ctx, sessionID)
	if err != nil {
		zap.L().Warn("parked-tail guard: listing session requests failed; admitting turn",
			zap.String("session_id", sessionID), zap.Error(err))
		return nil
	}
	if err := a.pendingParkIn(ctx, sessionID, reqs); err != nil {
		return err
	}
	now := time.Now()

	// A DECIDED row does not hold the session by status — but the
	// embedder-recorded flow decides the row BEFORE calling ResumeChat, so
	// between those two moments the batch is still unapplied and matching on
	// "pending" alone would admit a new user turn that buries it. The decision
	// would then be silently discarded and the history would tell the model
	// the call never completed. Ask the TAIL instead: an assistant batch still
	// missing tool rows is an unapplied park, whatever the row says.
	if hr := unappliedParkedTail(sess); hr != nil {
		for _, r := range reqs {
			if r == nil || r.RequestType != "parked" || r.Status == "pending" {
				continue
			}
			// Only a VERDICT awaiting application holds the session. "timeout"
			// is a closure, not a verdict — it is what `looms hitl expire`
			// writes to retire a stranded park, and what an expiry sweep
			// writes. Holding on it would make the operator's one recovery
			// route do nothing, which is worse than the burial this guard
			// exists to prevent: nobody is coming to apply it.
			if r.Status != "approved" && r.Status != "rejected" && r.Status != "responded" {
				continue
			}
			if !r.ExpiresAt.IsZero() && now.After(r.ExpiresAt) {
				continue
			}
			return &SessionParkedError{RequestID: r.ID, SessionID: sessionID, ExpiresAt: r.ExpiresAt}
		}
	}
	return nil
}

// unappliedParkedTail reports the tail assistant batch when it still has calls
// with no tool row — the durable shape a park leaves behind. Returns nil when
// the tail is complete or there is no batch. Read-only.
func unappliedParkedTail(sess *Session) *Message {
	if sess == nil {
		return nil
	}
	batch, rowless, _, err := locateParkedBatch(sess, nil)
	if err != nil || len(rowless) == 0 {
		return nil
	}
	return &batch
}

// resumedTurnKey marks a context as continuing a turn that already ran the
// loop's entry work once, before it parked.
type resumedTurnKey struct{}

// contextWithResumedTurn marks ctx as a resume. Per-TURN entry work in
// runConversationLoop — graph-memory extraction of the user message —
// must not run twice for one turn just because the loop is entered twice.
func contextWithResumedTurn(ctx context.Context) context.Context {
	return context.WithValue(ctx, resumedTurnKey{}, true)
}

// isResumedTurn reports whether this loop entry is continuing a parked turn.
func isResumedTurn(ctx context.Context) bool {
	v, _ := ctx.Value(resumedTurnKey{}).(bool)
	return v
}

// parkHandles hands the unfinished turn's session handles to whoever resumes
// it in this process. A parked turn spans two Go calls, and releasing at the
// park would kill handles the SAME turn is still going to use after the
// human decides. One slot per session — guardParkedTail admits one parked
// turn at a time; a re-park by a resume replaces its own adopted collector.
func (a *Agent) parkHandles(sessionID string, c *mcpadapter.HandleCollector) {
	a.parkedHandlesMu.Lock()
	defer a.parkedHandlesMu.Unlock()
	if a.parkedHandles == nil {
		a.parkedHandles = make(map[string]*mcpadapter.HandleCollector)
	}
	a.parkedHandles[sessionID] = c
}

// adoptParkedHandles installs the parked turn's collector on ctx when one is
// waiting, so handles minted before the park stay live through the resume and
// are released once, at the end of the turn that actually finishes. With none
// waiting it plants a fresh collector — a resume in a fresh Agent (pooled
// embedder) or of a turn that minted no handles behaves exactly like chat().
func (a *Agent) adoptParkedHandles(ctx context.Context, sessionID string) (context.Context, *mcpadapter.HandleCollector) {
	a.parkedHandlesMu.Lock()
	c := a.parkedHandles[sessionID]
	delete(a.parkedHandles, sessionID)
	a.parkedHandlesMu.Unlock()

	if c == nil {
		return mcpadapter.WithHandleCollector(ctx)
	}
	return mcpadapter.ContextWithHandleCollector(ctx, c), c
}

// ReleaseParkedHandles is the pooled-embedder seam: an embedder whose Agent
// instances do not outlive the call adopts nothing at resume, so a parked
// collector would be unreachable and its handles would leak. Such an embedder
// calls this at each park terminal to keep handles call-scoped (the resumed
// turn re-mints on demand). Same-process embedders never call it and keep
// handle continuity across the gap. No-op when nothing is parked.
func (a *Agent) ReleaseParkedHandles(sessionID string) {
	a.parkedHandlesMu.Lock()
	c := a.parkedHandles[sessionID]
	delete(a.parkedHandles, sessionID)
	a.parkedHandlesMu.Unlock()
	if c != nil {
		a.leases.apply(sessionID, c.ReleaseAll(zap.L()), nil)
	}
}

// parkQuestionOf classifies a call as a park question: a registered
// contact_human (legacy; pq is nil) or a registered ParkableQuestion whose
// ParkQuestion says ok. Policy (Preflight) is the caller's concern.
func (a *Agent) parkQuestionOf(ctx Context, call ToolCall) (question string, pq shuttle.ParkableQuestion, ok bool) {
	if call.Name == "contact_human" {
		if _, found := a.tools.Get("contact_human"); !found {
			return "", nil, false
		}
		return extractHITLInfo(call.Input).Question, nil, true
	}
	t, found := a.tools.Get(call.Name)
	if !found {
		return "", nil, false
	}
	p, isPQ := t.(shuttle.ParkableQuestion)
	if !isPQ {
		return "", nil, false
	}
	spanCtx, span := ctx.Tracer().StartSpan(ctx, "agent.park_question")
	defer ctx.Tracer().EndSpan(span)
	span.SetAttribute("tool", call.Name)
	q, ok := p.ParkQuestion(spanCtx, call.Input)
	span.SetAttribute("parks", ok)
	return q, p, ok
}

// parkedAsQuestion reports whether a rowless call completes through answer
// synthesis on resume. The kind recorded on the park row is the authority: a
// ParkableQuestion's classification depends on its input and on tool state, so
// re-asking ParkQuestion could flip between park and resume and either run
// Execute under an approval nobody gave or discard the human's answer. A
// policy Deny is re-checked fresh and is never lifted: a denied call
// completes through the normal dispatch ceremony instead. A contact_human
// that is no longer registered also dispatches ("tool not found").
//
// Rows written before kinds were recorded carry none; for those only a
// registered contact_human is treated as a question, as before.
func (a *Agent) parkedAsQuestion(ctx Context, call ToolCall, kinds map[string]string) bool {
	switch kinds[call.ID] {
	case "question":
	case "":
		if call.Name != "contact_human" {
			return false
		}
	default:
		return false
	}
	if call.Name == "contact_human" {
		if _, found := a.tools.Get("contact_human"); !found {
			return false
		}
	}
	return a.executor.Preflight(ctx, call.Name, call.Input).Kind != shuttle.Deny
}

// parkedAnswerResult builds the result of a parked question from the human's
// non-empty answer. Execute never runs here: the question was asked and
// answered. A tool that is no longer registered yields a tool_not_found error
// result; one that is registered but no longer a ParkableQuestion yields
// internal_error. Both are visible to the model. The tool_not_found message
// matches dispatch's unknown-tool error, but dispatch returns a Go error with
// no result or code, and it first tries dynamic registration, which this
// check does not.
func (a *Agent) parkedAnswerResult(ctx Context, call ToolCall, answer string) *shuttle.Result {
	if call.Name == "contact_human" {
		return &shuttle.Result{
			Success: true,
			Data: map[string]interface{}{
				"response":     answer,
				"responded_by": "user",
				"status":       "responded",
			},
		}
	}
	t, found := a.tools.Get(call.Name)
	if !found {
		return &shuttle.Result{Success: false, Error: &shuttle.Error{
			Code:    "tool_not_found",
			Message: fmt.Sprintf("tool not found: %s", call.Name),
		}}
	}
	pq, _ := t.(shuttle.ParkableQuestion)
	if pq == nil {
		return &shuttle.Result{Success: false, Error: &shuttle.Error{
			Code:    "internal_error",
			Message: "tool is no longer available to build a result for the human's answer",
		}}
	}
	spanCtx, span := ctx.Tracer().StartSpan(ctx, "agent.park_answer_result")
	defer ctx.Tracer().EndSpan(span)
	span.SetAttribute("tool", call.Name)
	res := pq.ParkAnswerResult(spanCtx, call.Input, answer)
	if res == nil {
		res = &shuttle.Result{Success: false, Error: &shuttle.Error{
			Code:    "internal_error",
			Message: "tool returned no result for the answer",
		}}
	}
	return res
}

// parkItem is one batch call needing a human: an approval-gated call or a
// contact_human or ParkableQuestion question.
type parkItem struct {
	call     ToolCall
	seq      int
	kind     string // "approval" | "question" | "resource"
	question string
	uri      string // resource items only: the awaited resource
	// reason is the Ask's Reason for an approval item: every asking hook's
	// reason, joined by the admission chain. The approval delivers every one
	// of those hooks' grants, so the card must show all of them.
	reason string
}

// maybeParkBatch is the pre-scan: every call of the batch — contact_human
// and ParkableQuestion tools included — is preflighted; a Deny is never
// lifted (the call falls to the dispatch loop and denies as today), a
// contact_human or ParkableQuestion survives as a question item, an Ask as an
// approval item. With no items it returns nil and the
// serial dispatch loop runs exactly as today. With items it persists ONE
// grouped request and ends the turn with TurnParkedError.
//
// advertised is the tool list sent to the model for the provider call that
// produced llmResp. The request records its names, so the batch's calls see
// the same projection when they run after approval.
func (a *Agent) maybeParkBatch(ctx Context, sess *Session, llmResp *LLMResponse, turnUsage Usage, turnCalls int, advertised []shuttle.Tool) error {
	var items []parkItem
	for i, call := range llmResp.ToolCalls {
		d := a.executor.Preflight(ctx, call.Name, call.Input)
		if d.Kind == shuttle.Deny {
			continue
		}
		if q, _, ok := a.parkQuestionOf(ctx, call); ok {
			items = append(items, parkItem{call: call, seq: i, kind: "question", question: q})
			continue
		}
		if d.Kind == shuttle.Ask {
			items = append(items, parkItem{call: call, seq: i, kind: "approval", reason: d.Reason})
		}
	}
	return a.parkItems(ctx, sess, items, llmResp.Usage, turnUsage, turnCalls, advertised, true)
}

// classifyParkItems runs maybeParkBatch's per-call classification (Deny
// never lifted; a contact_human survives as a question item; an Ask as an
// approval item) over an arbitrary subset of calls, with each item's seq
// supplied by the parallel positions slice rather than assumed to be a fresh
// range index — required when the subset is not the full original batch
// (ResumeSession's never-attempted calls are a subset of a crashed batch
// whose other calls already resolved before the crash; verifyItemBinding
// requires seq to be each call's TRUE position in the original batch).
//
// positions[i] is calls[i]'s true index in the original batch. It is a slice
// and not a ToolCall.ID-keyed map on purpose: see locateParkedBatch's doc
// comment — empty and duplicated call IDs make such a map silently return one
// call's position for all of its colliding siblings.
func (a *Agent) classifyParkItems(ctx Context, calls []ToolCall, positions []int) []parkItem {
	var items []parkItem
	for idx, call := range calls {
		d := a.executor.Preflight(ctx, call.Name, call.Input)
		if d.Kind == shuttle.Deny {
			continue
		}
		if q, _, ok := a.parkQuestionOf(ctx, call); ok {
			items = append(items, parkItem{call: call, seq: positions[idx], kind: "question", question: q})
			continue
		}
		if d.Kind == shuttle.Ask {
			items = append(items, parkItem{call: call, seq: positions[idx], kind: "approval", reason: d.Reason})
		}
	}
	return items
}

// parkItems persists a HumanRequest covering items and ends the turn with a
// TurnParkedError. No-op (nil error) if items is empty. Shared by
// maybeParkBatch (the normal pre-dispatch scan) and ResumeSession's re-park
// path (classifying only the still-unresolved subset of a resumed batch).
//
// advertised is the projection of the provider call whose batch parks, and
// the request records its names. hasProjection false records no projection
// (ResumeSession knows none for a crashed batch), so the later ResumeChat
// takes the legacy path and a script engine fails closed instead of being
// handed the resume-time set.
func (a *Agent) parkItems(ctx Context, sess *Session, items []parkItem, usage, turnUsage Usage, turnCalls int, advertised []shuttle.Tool, hasProjection bool) error {
	if len(items) == 0 {
		return nil
	}
	// The card is keyed by ToolCall.ID, so an empty or duplicated ID makes the
	// binding unrepresentable: buildParkParams would collapse two calls into
	// ONE descriptor (the human approves one action, two run), and an empty ID
	// can never be matched back to its call. Sessions really do hold both
	// — Ollama can omit the id, and a Gemini batch stored before its calls
	// had their own ids holds the function name as the id of each parallel
	// call. Refuse to park; the batch then dispatches inline, where
	// an Ask with no resolver fails closed.
	if err := checkParkItemIDs(items); err != nil {
		zap.L().Warn("not parking a batch whose call IDs cannot bind a decision; dispatching inline",
			zap.String("session_id", sess.ID), zap.Error(err))
		return nil
	}

	// Record this turn's task NOW, on the HUMAN_REQUEST trigger.
	//
	// A turn whose first action needs a human decision returns from here before
	// dispatchOneCall ever runs, so its TOOL_CALL trigger never fires and the
	// turn recorded nothing at all — no task, and therefore no timeline for the
	// one turn shape a human is most likely to go looking for, because they were
	// the one asked to decide something in it. dispatchOneCall's TOOL_CALL
	// comment already assumes this trigger fires here; it simply never did.
	//
	// Before the Store call, not after: the park row is written under the turn's
	// ambient attribution, so the human request the person sees hangs off the
	// same task as the work around it. A store failure below fails the turn with
	// a task already recorded, which is accurate — the turn ended, and it ended
	// badly.
	//
	// A no-op when the turn already recorded a task (work-then-park): the
	// binding is filled and every trigger after the first short circuits.
	a.maybeRecordImplicitTask(ctx, loomv1.ImplicitTaskTrigger_IMPLICIT_TASK_TRIGGER_HUMAN_REQUEST)

	now := time.Now()
	params, truncated := buildParkParams(items)
	kind, question := parkKindAndQuestion(items)
	reqCtx := map[string]interface{}{"kind": "parked"}
	if hasProjection {
		reqCtx = parkedRequestContext(advertised)
	}
	hr := &shuttle.HumanRequest{
		ID:              uuid.New().String(),
		AgentID:         a.GetID(),
		SessionID:       sess.ID,
		Question:        question,
		Context:         reqCtx,
		RequestType:     "parked",
		Priority:        "normal",
		Kind:            kind,
		Summary:         parkSummary(items),
		Timeout:         a.hitlPark.ttl,
		CreatedAt:       now,
		ExpiresAt:       now.Add(a.hitlPark.ttl),
		Params:          params,
		ParamsTruncated: truncated,
		Status:          "pending",
	}
	if err := a.hitlPark.store.Store(ctx, hr); err != nil {
		// A park that isn't durable must not pretend to park.
		return fmt.Errorf("parking turn: persisting human request: %w", err)
	}
	if a.hitlPark.notifier != nil {
		_ = a.hitlPark.notifier.Notify(ctx, hr)
	}
	return &TurnParkedError{
		RequestID:    hr.ID,
		SessionID:    sess.ID,
		ExpiresAt:    hr.ExpiresAt,
		Usage:        usage,
		TurnUsage:    turnUsage,
		TurnLLMCalls: turnCalls,
	}
}

// parkedRequestContext is the Context of a parked request: its origin
// discriminator and the projection of the provider call whose batch parked.
// The projection is written on every park, not only when run_lua is
// registered: the resume (completeParkedBatch) restricts the whole batch's
// tool set to the recorded names and treats a missing record as a legacy row
// (no tools, no projection, and a warning), so skipping it would send every
// Lua-off resume down that path.
func parkedRequestContext(advertised []shuttle.Tool) map[string]interface{} {
	return map[string]interface{}{
		"kind":                   "parked",
		parkProjectionContextKey: toolNames(advertised),
	}
}

// parkKindAndQuestion renders the card's Kind and headline. A card renderer
// keys its shape off Kind, so a park whose items are ALL questions must not
// arrive as an approval prompt — the human would be asked to approve/reject
// where the model asked them something. A single question card carries the
// model's own question verbatim; anything mixed is an approval over the batch.
func parkKindAndQuestion(items []parkItem) (kind, question string) {
	questions := 0
	resources := 0
	for _, it := range items {
		if it.kind == "question" {
			questions++
		}
		if it.kind == "resource" {
			resources++
		}
	}
	// A resource card asks the human for nothing — it reports a wait. Only an
	// all-resource batch renders as one (the pre-scan and the post-dispatch
	// hold can never mix kinds in one row today; defensive all-or-approval).
	if resources == len(items) {
		return "resource", fmt.Sprintf("Waiting for %d background operation(s) to complete", len(items))
	}
	if questions == len(items) {
		if len(items) == 1 && items[0].question != "" {
			return "question", items[0].question
		}
		return "question", fmt.Sprintf("Answer %d pending question(s)", len(items))
	}
	return "approval", fmt.Sprintf("Approve %d pending action(s)?", len(items))
}

// checkParkItemIDs rejects a batch whose park items cannot be named uniquely.
func checkParkItemIDs(items []parkItem) error {
	seen := make(map[string]bool, len(items))
	for _, it := range items {
		if it.call.ID == "" {
			return fmt.Errorf("tool call %q has no ID", it.call.Name)
		}
		if seen[it.call.ID] {
			return fmt.Errorf("tool call ID %q appears more than once", it.call.ID)
		}
		seen[it.call.ID] = true
	}
	return nil
}

// parkParamsMaxBytes bounds the whole grouped-request params map. Per-item
// bodies are bounded at shuttle's per-call 8 KB first; items are never
// dropped — an over-budget item degrades to its display digest.
const parkParamsMaxBytes = 65536

// buildParkParams renders one descriptor per item, keyed by the item's
// ToolCall.ID — the batch↔request binding the resume validates. An approval
// item's descriptor carries the Ask's joined reason under "reason", so the
// card names everything the approval's grants cover; the overflow digest below
// shrinks only "params" and never drops it.
func buildParkParams(items []parkItem) (map[string]interface{}, bool) {
	truncated := false
	out := make(map[string]interface{}, len(items))
	for _, it := range items {
		desc := map[string]interface{}{
			"seq":  it.seq,
			"kind": it.kind,
			"tool": it.call.Name,
		}
		bp, cut := shuttle.BoundParams(it.call.Input)
		if cut {
			truncated = true
			desc["params"] = shuttle.SummarizeCall(it.call.Name, it.call.Input)
			desc["params_truncated"] = true
		} else {
			desc["params"] = bp
		}
		if it.kind == "question" {
			desc["question"] = it.question
		}
		if it.kind == "resource" {
			desc["uri"] = it.uri
		}
		if it.kind == "approval" && it.reason != "" {
			desc["reason"] = it.reason
		}
		out[it.call.ID] = desc
	}
	if enc, err := json.Marshal(out); err == nil && len(enc) <= parkParamsMaxBytes {
		return out, truncated
	}
	// Whole-map overflow: degrade item bodies to digests in batch order until
	// the map fits. Items are never dropped — the card must show every action.
	for _, it := range items {
		desc, ok := out[it.call.ID].(map[string]interface{})
		if !ok {
			continue
		}
		if _, alreadyDigest := desc["params"].(string); alreadyDigest {
			continue
		}
		desc["params"] = shuttle.SummarizeCall(it.call.Name, it.call.Input)
		desc["params_truncated"] = true
		truncated = true
		if enc, err := json.Marshal(out); err == nil && len(enc) <= parkParamsMaxBytes {
			break
		}
	}
	return out, truncated
}

// parkSummary renders the ordered "tool: digest" list, bounded to the same
// 200-rune display cap the single-call resolver uses.
func parkSummary(items []parkItem) string {
	s := ""
	for i, it := range items {
		if i > 0 {
			s += "; "
		}
		s += shuttle.SummarizeCall(it.call.Name, it.call.Input)
	}
	r := []rune(s)
	if len(r) > 200 {
		return string(r[:200])
	}
	return s
}

// ResumeChat continues a parked turn: executes (or refuses) the parked batch
// under decision, then re-enters the conversation loop. It appends NO user
// message; the loop budget restarts (caps bound runaway model loops, not
// human patience). Response.ToolExecutions on a resumed turn covers the
// post-resume loop only — the parked batch's executions are authoritative in
// the persisted tool rows and tool-execution records.
func (a *Agent) ResumeChat(ctx context.Context, sessionID string, decision ParkDecision, progressCallback types.ProgressCallback) (_ *Response, retErr error) {
	if a.hitlPark == nil {
		return nil, ErrParkDisabled
	}

	ctx = session.WithSessionID(ctx, sessionID)

	// One resume at a time per session, PER AGENT INSTANCE. The tail walk
	// cannot be the double-application guard on its own: it reads the batch's
	// rowless calls BEFORE any of them execute, so two overlapping resumes of
	// one decision both see work to do and both do it.
	//
	// Scope matters here, and this lock is the weaker half. sessionLocks lives
	// on the Agent, so two Agents share nothing — and a pooled embedder builds
	// a fresh Agent per call (the pattern ReleaseParkedHandles exists for).
	// The standalone flow does not depend on it: claimParkedRequest below takes
	// the ROW, which holds across agents and processes. The embedder-recorded
	// flow has no row left to claim, so this lock is all it gets — meaning an
	// embedder that pools agents, or spreads resumes across processes, must
	// deliver an already-decided resume at most once itself.
	unlock := a.lockSession(sessionID)
	defer unlock()

	// A session with no row has nothing parked in it, and must get no row
	// from this: the lease row would reference a session that does not
	// exist. The refusal is read-only, as every refusal here is: it proves
	// nothing about the parked request's own row, which is left as it is.
	if store := a.memory.GetStore(); store != nil {
		// A store that cannot answer is not a "no": the resume goes on, and
		// is refused below with ErrSessionNotLoaded if the session cannot be
		// loaded either, with the decision left pending.
		exists, err := store.SessionExists(ctx, sessionID)
		if err != nil {
			zap.L().Warn("could not ask the store whether the session exists; the resume goes on",
				zap.String("session_id", sessionID), zap.Error(err))
		} else if !exists {
			return nil, ErrNothingParked
		}
	}

	// Across processes and agents, the session lease is what keeps a live
	// turn, a rewind or a crash resume from running alongside this one.
	ctx, releaseLease, err := a.holdSessionLease(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	defer releaseLease()
	defer func() { retErr = leaseLostError(ctx, retErr) }()

	startTime := time.Now()
	ctx, span := a.tracer.StartSpan(ctx, "agent.conversation.resume")
	defer a.tracer.EndSpan(span)
	span.SetAttribute(observability.AttrSessionID, sessionID)
	span.SetAttribute("resume.request_id", decision.RequestID)
	span.SetAttribute("resume.approved", decision.Approved)

	// The parked turn is still the current turn. NO user append — resuming is
	// not a new turn. NO graph extraction goroutine — there is no new user
	// message to extract from.

	if progressCallback != nil {
		ctx = ContextWithProgressCallback(ctx, progressCallback)
	}
	ctx = contextWithResumedTurn(ctx)

	// Re-establish the parked turn's task identity.
	//
	// A resume built its context with no binding, no turn index and no user
	// message, so everything written after the human's decision — the approved
	// tool's own row above all — landed with a NULL task_id. The row that fell
	// out of the record was the one a person had explicitly authorised, which is
	// the opposite of the ordering a timeline should have.
	//
	// The binding is attached HERE, before any further context derivation, so
	// the collector-bearing ctx the agentContext is later built from already
	// carries it — writers that capture a derived context read the attribution
	// through this binding the moment it is filled. It starts empty and is
	// filled only after every refusal gate below, the claim included. The turn
	// identity itself is recovered further down, once the session is loaded.
	ctx, taskBinding := taskctx.ContextWithBinding(ctx)

	// The request row — not the caller's payload — is the batch binding. Its
	// params keys ARE the items the human saw; a caller-supplied ItemIDs list
	// is honored only as a cross-check.
	hr, preDecided, err := a.loadParkedRequest(ctx, sessionID, decision.RequestID)
	if err != nil {
		span.AddEvent("resume.refused", map[string]interface{}{"reason": err.Error()})
		return nil, err
	}
	itemIDs := parkedItemIDs(hr)
	if len(decision.ItemIDs) > 0 && !sameIDSet(decision.ItemIDs, itemIDs) {
		span.AddEvent("resume.refused", map[string]interface{}{"reason": ErrStaleDecision.Error()})
		return nil, ErrStaleDecision
	}

	effective := decision
	expired := false
	if preDecided {
		// Embedder-recorded flow: the row IS the decision record — its status
		// overrides the caller's payload, so a mismatched payload can never
		// execute against a rejected row. Expiry was already judged by the
		// respond door's decide-time CAS; a decision recorded in time is not
		// re-judged at apply time, however much later the resume runs.
		effective.Approved = hr.Status == "approved"
		if !effective.Approved && effective.Reason == "" {
			if hr.Status == "timeout" {
				effective.Reason = "approval timed out"
			} else {
				effective.Reason = "rejected by user"
			}
		}
	} else {
		// Standalone flow: the decision arrives NOW, so apply time is decide
		// time — one that arrives past the row's expiry is applied as a
		// refusal whatever it says: the window the human was granted has
		// closed, and an approval must never execute on a lapsed
		// authorization.
		expired = !hr.ExpiresAt.IsZero() && time.Now().After(hr.ExpiresAt)
		if expired {
			effective.Approved = false
			if effective.Reason == "" {
				effective.Reason = "approval timed out"
			}
		}
	}
	span.SetAttribute("resume.expired", expired)
	span.SetAttribute("resume.pre_decided", preDecided)

	// The session is loaded only once the request has been validated: a bogus
	// or foreign RequestID must not create and persist a session row.
	sess := a.memory.ReloadPendingSession(ctx, sessionID, a.config.Name)
	if a.memory.isLoadPlaceholder(sess) {
		// The decision stays pending (nothing is closed): the parked turn is
		// in the store, which cannot be read yet.
		err := fmt.Errorf("resume parked turn in session %s: %w", sessionID, ErrSessionNotLoaded)
		span.RecordError(err)
		span.AddEvent("resume.refused", map[string]interface{}{"reason": "session_not_loaded"})
		return nil, err
	}

	// The parked turn's index and opening message, from the same tail rows
	// locateParkedBatch anchors on — so the two cannot disagree about which turn
	// is being resumed. The index is half the emitter's idempotency key:
	// recovering the SAME index is what makes the resume rebind to the task the
	// parked half recorded instead of describing a different turn.
	turnIndex, turnUserMessage := parkedTurnIdentity(sess)

	batch, rowless, positions, err := locateParkedBatch(sess, itemIDs)
	if err != nil {
		// Close the row ONLY on positive evidence that the turn is dead:
		// ErrNotParkedTail means a later turn's user row is physically present
		// after the batch, so the decision can never be applied.
		//
		// ErrNothingParked and ErrStaleDecision are absence of evidence, not
		// evidence of death, and closing on them destroys a valid approval. An
		// empty session yields ErrNothingParked, and an empty session is
		// reachable with the park perfectly intact:
		// GetOrCreateSessionWithAgent fails OPEN — on a load error it builds a
		// fresh empty session under the same ID — and LoadSession is
		// user-scoped (`WHERE id = ? AND user_id = ?`), so a transient store
		// error, or a resume whose ctx carries a different identity than the
		// session's owner, both land here. Expiring the row there erases the
		// human's decision record for good.
		//
		// Leaving a row pending is recoverable: guardParkedTail ignores lapsed
		// rows, so it stops holding the session at its TTL, and an operator can
		// close it with `looms hitl expire`. Erasing an approval is not.
		if !preDecided && errors.Is(err, ErrNotParkedTail) {
			a.abandonParkedRequest(ctx, hr, err)
		}
		span.AddEvent("resume.refused", map[string]interface{}{"reason": err.Error()})
		return nil, err
	}
	// Content binding, not ID binding alone: LLM-assigned call IDs can
	// collide across batches (per-response counters), so an old request's
	// item could name a NEW batch's call by accident. Each item's recorded
	// tool (and seq, when present) must match the tail call it names, or the
	// decision belongs to a different batch.
	if bindErr := verifyItemBinding(hr, batch); bindErr != nil {
		span.AddEvent("resume.refused", map[string]interface{}{"reason": bindErr.Error()})
		return nil, bindErr
	}

	// CLAIM the decision BEFORE executing anything, on the standalone flow
	// where the row is still pending and can therefore serve as the claim.
	// Closing afterwards is too late twice over: two resumes both get past
	// the tail walk and both execute, and a close that the store refuses —
	// because the row lapsed while the batch ran — returns nil, leaving the
	// row pending and the session refused at guardParkedTail forever.
	//
	// Claiming first also makes a parked batch at-most-once: a crash mid-batch
	// leaves the row closed and the remainder unrun, the safe direction for
	// actions a human gated. A pre-decided row is already closed by the
	// embedder's respond door; the session lock is its only guard.
	if !preDecided {
		if err := a.claimParkedRequest(ctx, hr, effective, expired); err != nil {
			span.AddEvent("resume.refused", map[string]interface{}{"reason": err.Error()})
			return nil, err
		}
	}

	// Restore the parked turn's DURABLE task identity, before any context this
	// turn derives. The park row carries the task it blocked (stamped at Store
	// time from the turn's attribution), and that row — not a fresh emission —
	// is the identity a resume should continue: re-minting through the
	// policy-gated HUMAN_REQUEST trigger re-derives what the park already
	// decided, and gets it wrong twice. A turn parked under a REAL claimed task
	// resumed under a fresh implicit one; and a policy that declines on the
	// resuming agent (mode off after a restart, cap spent, trigger excluded)
	// left the approved rows unattributed and the parked task open forever.
	// The emitter rebind below survives as the fallback for legacy rows written
	// before the task_id column existed.
	//
	// Seeding the binding is enough for the close as well: completeImplicitTask
	// closes through CompleteForTurn, whose implicit-key guard skips a task the
	// emitter did not mint — so restoring an explicit task's identity attributes
	// the resumed rows without stealing that task's lifecycle from its owner.
	if hr.TaskID != "" {
		// GetID reads a.id under a.mu. SetID is a live mutator and a resume
		// runs on a different goroutine than the park — the same race
		// b5c3684e fixed in the skill emitter and round 5 fixed in
		// maybeRecordImplicitTask. This capture site was missed by both.
		attr := taskctx.Attribution{
			TaskID:    hr.TaskID,
			SessionID: sessionID,
			AgentID:   a.GetID(),
		}
		taskBinding.Set(attr)
		ctx = taskctx.ContextWithAttribution(ctx, attr)
	}

	// Past this line the decision is ours and the turn is ours to finish.
	// Session-handle lifecycle: adopt the handles the parked half minted
	// (same-process embedders), so a handle the model is about to use is still
	// live. Adoption happens HERE, not at entry: it removes the collector from
	// the parked slot, so adopting before the decision is validated would let
	// a refused resume release the handles of a turn that is still parked.
	// A nested park re-parks them; any other exit releases them, closing out
	// the whole turn's handles exactly once. Pooled embedders adopt nothing
	// (fresh Agent) and drain each park's slot via ReleaseParkedHandles.
	ctx, handleCollector := a.adoptParkedHandles(ctx, sessionID)
	parkedAgain := false
	defer func() {
		if parkedAgain {
			return
		}
		a.leases.apply(sessionID, handleCollector.ReleaseAll(zap.L()), nil)
	}()
	a.seedLeaseHolding(ctx, sessionID)

	// Built HERE so it can only ever carry the collector-bearing ctx —
	// constructing it earlier and re-pointing .Context afterwards works only
	// as long as nothing in between reads it, which is not a property the next
	// person moving code through this function should have to preserve.
	agentCtx := &agentContext{
		Context:          ctx,
		session:          sess,
		tracer:           a.tracer,
		progressCallback: progressCallback,
		taskBinding:      taskBinding,
		turnIndex:        turnIndex,
		userMessage:      turnUserMessage,
	}

	// Fill the turn's binding before anything the decision produces is written —
	// completeParkedBatch below is the first writer.
	//
	// HUMAN_REQUEST is the honest trigger — a human decision is what resumed
	// this turn — and it is the same trigger the park fired, so the emitter's
	// key resolves to the task the parked half recorded: in-process through the
	// per-turn memo the park deliberately did not release, and after a restart
	// through CreateTaskIdempotent, which looks the key up before it creates.
	// Either way this binds rather than mints, so the rows on both sides of the
	// gap carry one task id.
	//
	// After every refusal gate, the CLAIM included: a resume that loses the
	// claim race, or is refused for a stale decision or moved-on history, must
	// not leave a task behind for a turn it never continued.
	//
	// Legacy fallback only: a park row that carries its task id has already
	// seeded the binding above (and maybeRecordImplicitTask would decline on a
	// filled binding anyway — this guard just says out loud that the durable id
	// is the primary path and the emitter is the fallback).
	if hr.TaskID == "" {
		a.maybeRecordImplicitTask(agentCtx, loomv1.ImplicitTaskTrigger_IMPLICIT_TASK_TRIGGER_HUMAN_REQUEST)
	}

	if len(rowless) > 0 {
		projection, hasProjection := parkedProjection(hr)
		if !hasProjection {
			zap.L().Warn("parked request records no tool projection; scripts in the batch will not run",
				zap.String("session_id", sessionID), zap.String("request_id", hr.ID))
		}
		a.completeParkedBatch(agentCtx, sess, batch, rowless, positions, effective, itemIDs, parkedItemKinds(hr), projection, hasProjection)
	}

	// A call of the resumed batch that ended the turn (EndsTurnKey) ends it
	// here, whether it ran now or before the park: the model is not asked for
	// anything more, and the turn's words are the ones said with the batch,
	// already stored on its row.
	var response *Response
	if ended := batchEndedBy(sess); ended != "" {
		response = &Response{
			Content: batch.Content,
			Metadata: map[string]interface{}{
				"turns":           0,
				"tool_executions": len(rowless),
				"ended_by":        ended,
			},
		}
	} else {
		response, err = a.runConversationLoop(agentCtx)
	}

	// The mirror of chat()'s deferred close, which a park skips: this is where
	// the turn finally ends, so this is where its recorded task closes and its
	// per-turn memo is released.
	//
	// A NESTED park is skipped for exactly the reason the first one was — the
	// turn is still unfinished, and the next resume rebinds through the memo.
	var parkedTerminal *TurnParkedError
	if !errors.As(err, &parkedTerminal) {
		defer a.completeImplicitTask(ctx, taskBinding, sessionID, int(turnIndex), implicitCloseReason(response, err), err != nil)
	}

	duration := time.Since(startTime)
	if err != nil {
		var parked *TurnParkedError
		if errors.As(err, &parked) {
			// A nested park is a clean exit, not a failure (same contract as
			// chat()). The turn is still unfinished — its handles park with
			// it rather than being released out from under the next resume.
			parkedAgain = true
			a.parkHandles(sessionID, handleCollector)
			span.AddEvent("conversation.parked", map[string]interface{}{
				"request_id":  parked.RequestID,
				"duration_ms": duration.Milliseconds(),
			})
			if perr := a.memory.PersistSession(ctx, sess); perr != nil {
				zap.L().Warn("Failed to persist session at park",
					zap.String("session_id", sessionID), zap.Error(perr))
			}
			return nil, parked
		}
		span.Status = observability.Status{Code: observability.StatusError, Message: err.Error()}
		span.AddEvent("conversation.failed", map[string]interface{}{
			"error":       err.Error(),
			"duration_ms": duration.Milliseconds(),
		})
		if progressCallback != nil {
			progressCallback(ProgressEvent{
				Stage:     StageFailed,
				Progress:  0,
				Message:   fmt.Sprintf("Execution failed: %v", err),
				Timestamp: time.Now(),
			})
		}
		a.persistAfterFailure(ctx, sess, span)
		return nil, fmt.Errorf("conversation loop failed: %w", err)
	}

	// A turn a tool ended has no final call: its words and its cost were
	// stored with the call that ended it, and that step was pruned when its
	// rows proved durable. It writes no reply row, so no cost is moved, and
	// the finished-turn prune waits for a turn with a reply row.
	replyPersisted := false
	if _, ended := response.Metadata["ended_by"]; !ended {
		row := response.rowUsage() // the final call's usage, with what the turn left unbilled
		// The closing row of a resumed turn keeps what the closing row of an
		// uninterrupted turn keeps (Chat): the thinking text of the reply it
		// was made from, and why the provider ended it.
		stopReason, _ := response.Metadata["stop_reason"].(string)
		_, replyPersisted = a.appendMessage(ctx, sess, Message{
			Role:              "assistant",
			Content:           response.Content,
			Thinking:          response.Thinking,
			StopReason:        stopReason,
			AgentID:           a.GetID(),
			Timestamp:         time.Now(),
			TokenCount:        row.TotalTokens,
			CostUSD:           row.CostUSD,
			InputTokens:       row.InputTokens,
			OutputTokens:      row.OutputTokens,
			CacheReadTokens:   row.CacheReadInputTokens,
			CacheCreateTokens: row.CacheCreationInputTokens,

			CacheCreate1hTokens: row.CacheCreation1hInputTokens,
			CacheCreate5mTokens: row.CacheCreation5mInputTokens,
			ThinkingTokens:      row.ThinkingTokens,
			Effort:              row.Effort,
		}, false)
		if !replyPersisted {
			a.moveRefusedRowCost(ctx, sess, row, span)
		}
	}
	a.pruneFinishedTurn(ctx, sess.ID, replyPersisted)

	if err := a.memory.PersistSession(ctx, sess); err != nil {
		zap.L().Warn("Failed to persist session",
			zap.String("session_id", sessionID), zap.Error(err))
		span.RecordError(err)
	}

	span.SetAttribute("conversation.duration_ms", duration.Milliseconds())
	span.Status = observability.Status{Code: observability.StatusOK}
	a.recordConversationMetrics(sessionID, response, duration)
	return response, nil
}

// reclaimLapsedPark settles the bookkeeping a lapsed park abandoned. The park
// deliberately skipped the turn's close AND the memo release — the resume was
// going to do both — but a lapsed row can never be resumed (the claim requires
// expires_at in the future), so without this each park-then-lapse cycle left a
// task stuck IN_PROGRESS forever and one memo entry leaked per cycle inside a
// live session. This runs at the one place that already decides a lapsed park
// no longer holds the session.
//
// Order matters: the row is EXPIRED first, so the reclamation is one-shot —
// the guard only consults pending rows, and "timeout" is the same closure the
// operator CLI writes. Each step fails open with a warn, matching the guard's
// own ethos: bookkeeping must not cost the user their session.
func (a *Agent) reclaimLapsedPark(ctx context.Context, r *shuttle.HumanRequest) {
	if err := a.hitlPark.store.ExpireRequest(ctx, r.ID, "system:lapsed-park-reclaim"); err != nil {
		zap.L().Warn("lapsed-park reclaim: could not expire the row; will retry on the next turn",
			zap.String("request_id", r.ID), zap.Error(err))
		return
	}
	a.settleAbandonedParkTask(ctx, r,
		"Human decision expired unanswered; the turn was abandoned.")
}

// rawSessionMessages returns the session's L1 rows in append order.
//
// It reaches past types.Session.GetMessages on purpose: that one delegates to
// GetMessagesForLLM when segmented memory is configured, which RENDERS the
// context window (folding, pair synthesis). The tail walk must see the rows
// as appended — a synthesized pair would read as a tool row that no call
// actually produced. SegmentedMemory's own GetMessages is that raw view.
func rawSessionMessages(sess *Session) []Message {
	if sess.SegmentedMem != nil {
		if sm, ok := sess.SegmentedMem.(*SegmentedMemory); ok && sm != nil {
			return sm.GetMessages()
		}
	}
	return sess.GetMessages()
}

// parkedTurnIdentity recovers the turn number and opening user message of the
// turn that parked, so a resume can describe the same turn its parked half did.
//
// The turn number comes from the tail assistant batch — the same row
// locateParkedBatch anchors on, walked the same way, so the two cannot disagree
// about which turn is being resumed.
//
// The user message is the FIRST user row of that turn, not the last. The loop
// appends further user-turn rows WITHIN a turn (sidecar drain, empty-response
// nudge, hygiene fixup, synthesis prompt; persisted under synthetic roles, see
// IsSyntheticWireUserRole), all stamped with the same turn; the
// request that opened the turn is the one a board row should be named after.
//
// A session with no assistant batch yields turn 0 and no message. Nothing acts
// on that: the callers' guards refuse such a resume before the identity is used.
func parkedTurnIdentity(sess *Session) (turnIndex int64, userMessage string) {
	msgs := rawSessionMessages(sess)

	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "assistant" && len(msgs[i].ToolCalls) > 0 {
			turnIndex = msgs[i].Turn
			break
		}
	}
	for _, m := range msgs {
		if m.Role == "user" && m.Turn == turnIndex {
			return turnIndex, m.Content
		}
	}
	return turnIndex, ""
}

// batchEndedBy names the call of the parked batch whose stored result ended
// the turn (EndsTurnKey), or "" when none did. Only the rows after the batch
// are read, so a row of an earlier turn that reused a call id (some providers
// reuse them) is never taken for this batch's. A call that ran before the park
// counts as one that runs on resume.
func batchEndedBy(sess *Session) string {
	msgs := rawSessionMessages(sess)
	k := -1
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "assistant" && len(msgs[i].ToolCalls) > 0 {
			k = i
			break
		}
	}
	if k < 0 {
		return ""
	}
	names := make(map[string]string, len(msgs[k].ToolCalls))
	for _, c := range msgs[k].ToolCalls {
		names[c.ID] = c.Name
	}
	for _, m := range msgs[k+1:] {
		if m.Role != "tool" || m.ToolResult == nil || m.ToolResult.Metadata == nil {
			continue
		}
		name, ok := names[m.ToolUseID]
		if !ok {
			continue
		}
		if ends, _ := m.ToolResult.Metadata[EndsTurnKey].(bool); ends {
			return name
		}
	}
	return ""
}

// locateParkedBatch finds the tail tool batch and validates the decision
// against it. The walk is turn-aware: the loop itself appends user-turn rows
// WITHIN a turn (sidecar drain, empty-response nudge, hygiene fixup,
// synthesis prompt; persisted under synthetic roles, see
// IsSyntheticWireUserRole), all stamped with the current turn; only a user
// row of a LATER turn — the sole turn-incrementing append — means history moved on.
//
// The third return value is parallel to the second: positions[i] is
// rowless[i]'s TRUE index in the returned batch's ToolCalls. Callers MUST use
// it and must never re-derive a call's batch position from ToolCall.ID —
// sessions really do hold IDs that cannot serve as a key. Ollama can omit
// the id entirely, and a Gemini batch stored before its calls had their own
// ids holds the function name as the id of each parallel call
// (see parkItems' own comment and verifyItemBinding). A map keyed by
// ToolCall.ID collapses every colliding or empty-id call onto whichever one
// was written last, so every one of them reads back the SAME wrong index —
// which silently backfills one call's recorded result onto another, or records
// a live call's execution event at a position belonging to a sibling. This
// function already walks the batch in true order to find the rowless calls, so
// it is the one place that can hand out the real index for free.
func locateParkedBatch(sess *Session, itemIDs []string) (Message, []ToolCall, []int, error) {
	msgs := rawSessionMessages(sess)

	k := -1
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "assistant" && len(msgs[i].ToolCalls) > 0 {
			k = i
			break
		}
	}
	if k < 0 {
		return Message{}, nil, nil, ErrNothingParked
	}
	parkedTurn := msgs[k].Turn

	// rowCount[id] is how many tool rows follow the batch for that ToolUseID.
	// A count, not a set: two calls can share an ID (a Gemini batch stored
	// before its calls had their own ids holds the function name for parallel
	// calls to one tool) and a provider can omit it entirely
	// (Ollama), so "an ID has a row" cannot say WHICH call the row belongs to.
	rowCount := make(map[string]int)
	finalReply := false
	for _, m := range msgs[k+1:] {
		switch m.Role {
		case "user":
			if m.Turn > parkedTurn {
				return Message{}, nil, nil, ErrNotParkedTail
			}
			// Same-turn user rows are in-turn machinery — skip.
		case "tool":
			// Empty IDs are counted too: every non-call tool row carries a real
			// ID, so an empty-ID row can only belong to an empty-ID call.
			rowCount[m.ToolUseID]++
		case "assistant":
			if len(m.ToolCalls) == 0 {
				finalReply = true
			}
		}
	}

	callIDs := make(map[string]bool, len(msgs[k].ToolCalls))
	for _, c := range msgs[k].ToolCalls {
		callIDs[c.ID] = true
	}
	for _, id := range itemIDs {
		if !callIDs[id] {
			return Message{}, nil, nil, ErrStaleDecision
		}
	}

	// A final assistant reply means the turn ALREADY ended and the user has
	// its answer — whether or not every call left a row. The loop can finish a
	// turn with rowless calls (the MaxToolExecutions break stops dispatching
	// without appending rows), and those calls were deliberately skipped:
	// executing them now, under a grant, would run tool bodies the finished
	// turn declined to run.
	if finalReply {
		return Message{}, nil, nil, ErrNothingParked
	}

	// Match rows to calls positionally within each ID. Rows are appended in
	// dispatch order and dispatch is serial, so the first rowCount[id] calls
	// carrying an ID are the ones that have rows. Matching by ID alone would
	// mark every call of a duplicated ID done as soon as one row landed, and
	// would never mark an empty-ID call done at all.
	//
	// Limit: if one call's row write is lost (appendMessage is fail-open) while
	// a later call with the same ID lands its row, the surviving row is credited
	// to the earlier call. The execution-event log still holds the lost call's
	// intent/result, which is what ResumeSession reconciles against.
	var rowless []ToolCall
	var positions []int
	for i, c := range msgs[k].ToolCalls {
		if rowCount[c.ID] > 0 {
			rowCount[c.ID]--
			continue
		}
		rowless = append(rowless, c)
		positions = append(positions, i)
	}
	// Every row present but NO final reply: the batch was applied and the
	// turn died before its continuation (LLM outage, crash). Nothing to
	// complete — but this is not "already complete": the loop must re-enter
	// so the model sees the results and produces the turn's answer. Refusing
	// here would strand the turn's answer permanently.
	return msgs[k], rowless, positions, nil
}

// completeParkedBatch finishes the parked batch's tool_use↔tool_result pairs
// in original batch order. Rejected: every rowless call gets a synthesized
// permission_denied carrying the human's reason — no tool bodies run,
// allow-classified calls included (block-all covers the refusal). Approved:
// question items synthesize the human's answer as the contact_human result
// (or the ParkableQuestion tool's ParkAnswerResult);
// every other call executes through the normal dispatch ceremony.
//
// itemIDs are the calls the human's card actually described. ONLY those run
// under the AskGrant: an approval answers the question it was asked, so a
// call that was not on the card cannot borrow it. Calls outside the set
// dispatch ungranted, so an ask that appeared while the turn waited — a host
// gate that trips on budget, quota, or time of day — parks or fails closed
// exactly as it would in a fresh turn instead of being silently admitted.
//
// positions is parallel to rowless and comes from locateParkedBatch: it
// carries each rowless call's TRUE index in batch.ToolCalls, which is what
// every execution-event row must be correlated by. See locateParkedBatch's
// doc comment for why this is NOT derivable from ToolCall.ID.
//
// projection is the tool names the park recorded for the requesting provider
// call. Calls see the resume-time advertised set narrowed to it, so nothing
// registered while the batch waited, and nothing recovery had removed from
// the requesting call, becomes visible to a script. Without a recorded
// projection (hasProjection false) calls get none and a script engine fails
// closed.
func (a *Agent) completeParkedBatch(ctx Context, sess *Session, batch Message, rowless []ToolCall, positions []int, decision ParkDecision, itemIDs []string, kinds map[string]string, projection []string, hasProjection bool) {
	maxPerTurn := a.config.MaxIterations
	if maxPerTurn <= 0 {
		maxPerTurn = 10
	}
	resumeExecCount := 0
	var resumeExecs []ToolExecution
	tools := a.advertisedTools(sess)
	if hasProjection {
		tools = restrictToProjection(tools, projection)
	} else {
		tools = nil
	}
	var recovery *recoveryOrchestrator
	_, span := ctx.Tracer().StartSpan(ctx, "agent.resume_batch")
	defer ctx.Tracer().EndSpan(span)
	if a.config.EnableSelfHealing {
		recovery = newRecoveryOrchestrator(a.config.RecoveryConfig, span)
	}
	st := &batchState{
		span:               span,
		turnCount:          0,
		batchLen:           len(batch.ToolCalls),
		maxPerTurn:         maxPerTurn,
		toolExecutionCount: &resumeExecCount,
		allToolExecutions:  &resumeExecs,
		tools:              &tools,
		recovery:           recovery,
		turnDedup:          make(map[string]*shuttle.Result),
		noProjection:       !hasProjection,
	}
	// The loop recorded each call at its index in the LLM response; the saved
	// batch can hold fewer calls (query_tool_result is dropped), so a call's
	// events sit at eventPositions[position], not at position.
	var eventPositions []int
	st.stepIndex, eventPositions, st.stepErr = a.batchEventStep(ctx, sess.ID, batch)
	if st.stepErr != nil {
		zap.L().Warn("could not resolve the execution-event step for a parked batch; its calls will not run",
			zap.String("session_id", sess.ID), zap.Error(st.stepErr))
	}

	// The grant lives only on this derived context — step 4's loop re-entry
	// runs on the original ctx, so a NEW ask in the continuation parks again
	// instead of inheriting the old approval.
	grantCtx := &agentContext{
		Context:          shuttle.ContextWithAskGrant(ctx, &shuttle.AskGrant{Approved: true}),
		session:          sess,
		tracer:           ctx.Tracer(),
		progressCallback: ctx.ProgressCallback(),
	}
	// The grant context is a DERIVED context, so it must not lose the turn's
	// task identity on the way. The ambient attribution rides the embedded
	// context.Context and would survive on its own, but the per-turn fields live
	// on the concrete agentContext: without them the approved call's own
	// TOOL_CALL trigger sees no binding and declines, which matters in the one
	// configuration where the HUMAN_REQUEST rebind above did not fire (an
	// operator who excluded that trigger but kept TOOL_CALL).
	if tc, ok := ctx.(taskTurnContext); ok {
		grantCtx.taskBinding = tc.TaskBinding()
		grantCtx.turnIndex = tc.TurnIndex()
		grantCtx.userMessage = tc.UserMessage()
	}
	granted := make(map[string]bool, len(itemIDs))
	for _, id := range itemIDs {
		granted[id] = true
	}

	for j, call := range rowless {
		eventPos := positions[j]
		if eventPositions != nil {
			eventPos = eventPositions[eventPos]
		}
		switch {
		case kinds[call.ID] == "resource":
			// The call's tool body already RAN when the turn parked — every
			// resource arm synthesizes, none dispatches, whatever the decision
			// payload claims (re-execution would double a job start).
			a.completeResourceItem(ctx, sess, call, decision, st)
		case !decision.Approved:
			reason := decision.Reason
			if reason == "" {
				reason = "rejected by user"
			}
			a.synthesizeParkedResult(ctx, sess, call, &shuttle.Result{
				Success: false,
				Error:   &shuttle.Error{Code: "permission_denied", Message: reason, Retryable: false},
			}, st)
		case a.parkedAsQuestion(ctx, call, kinds):
			answer, ok := decision.Answers[call.ID]
			if !ok || answer == "" {
				a.synthesizeParkedResult(ctx, sess, call, &shuttle.Result{
					Success: false,
					Error:   &shuttle.Error{Code: "MISSING_ANSWER", Message: "no answer was provided for this question", Retryable: false},
				}, st)
				continue
			}
			a.synthesizeParkedResult(ctx, sess, call, a.parkedAnswerResult(ctx, call, answer), st)
		case granted[call.ID]:
			a.dispatchOneCall(grantCtx, sess, call, eventPos, st)
		default:
			a.dispatchOneCall(ctx, sess, call, eventPos, st)
		}
	}

	// Drain buffered text_body sidecars AFTER every tool_result of the batch
	// is in place — the same pairing rule the loop's drain protects.
	for _, sidecar := range st.pendingSidecars {
		a.appendMessage(ctx, sess, sidecar, false)
	}

	// Error-triggered lesson recall, mirroring the conversation loop's drain.
	// dispatchOneCall fills st.errTexts on both paths, so without this a
	// resumed batch's failures would collect lesson evidence and silently
	// drop it — the drift sharing the dispatch body exists to prevent.
	// A batch that ended the turn has no retry to deliver a lesson to, as in
	// the loop: the test is the one ResumeChat ends the turn on, a call that
	// ran now (st.endedBy) or before the park (batchEndedBy).
	if len(st.errTexts) > 0 && st.endedBy == "" && batchEndedBy(sess) == "" {
		a.injectErrorLessons(ctx, sess, st.errTexts)
	}
}

// synthesizeParkedResult appends a decision-synthesized result as the call's
// tool row with the normal persistence and progress ceremony, without running
// any tool body.
func (a *Agent) synthesizeParkedResult(ctx Context, sess *Session, call ToolCall, res *shuttle.Result, st *batchState) {
	execution := ToolExecution{
		ToolName: call.Name,
		Input:    call.Input,
		Result:   res,
	}
	// A deny must ride every deny, audited or not (shuttle.AdmissionResult.
	// PersistedDecision). These rows never pass through Executor.Execute, so
	// nothing else stamps them — and a NULL verdict here is miscounted by the
	// analytics fallback that keys on admission_decision IS NULL.
	if res != nil && !res.Success && res.Error != nil && res.Error.Code == "permission_denied" {
		execution.AdmissionDecision = "deny"
	}
	*st.allToolExecutions = append(*st.allToolExecutions, execution)
	emitToolCompleted(ctx, 60, call, res, nil)
	if persistErr := a.memory.PersistToolExecution(ctx, sess.ID, execution); persistErr != nil {
		zap.L().Warn("Failed to persist synthesized tool execution",
			zap.String("session_id", sess.ID),
			zap.String("tool", call.Name),
			zap.Error(persistErr))
	}
	a.appendMessage(ctx, sess, Message{
		Role:       "tool",
		Content:    a.formatToolResult(ctx, sess.ID, call.Name, res, nil),
		ToolUseID:  call.ID,
		ToolResult: res,
		AgentID:    a.GetID(),
		Timestamp:  time.Now(),
	}, false)
}
