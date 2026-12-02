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

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/eventlog"
	llmscheduler "github.com/teradata-labs/loom/pkg/llm/scheduler"
	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"github.com/teradata-labs/loom/pkg/storage/backend"
)

// resumeLLM plays a script of responses; a nil entry cancels the turn,
// standing in for the process dying during that LLM call.
type resumeLLM struct {
	mu     sync.Mutex
	script []*llmtypes.LLMResponse
	cancel context.CancelFunc
	calls  int
}

func (l *resumeLLM) Chat(ctx context.Context, _ []llmtypes.Message, _ []shuttle.Tool) (*llmtypes.LLMResponse, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	i := l.calls
	l.calls++
	if i < len(l.script) {
		if l.script[i] == nil {
			l.cancel()
			return nil, context.Canceled
		}
		return l.script[i], nil
	}
	return &llmtypes.LLMResponse{Content: "resumed reply"}, nil
}
func (l *resumeLLM) Name() string  { return "resume-test" }
func (l *resumeLLM) Model() string { return "resume-test-v1" }

type resumeProbeTool struct{ calls atomic.Int32 }

func (p *resumeProbeTool) Name() string        { return "probe" }
func (p *resumeProbeTool) Description() string { return "counts calls" }
func (p *resumeProbeTool) InputSchema() *shuttle.JSONSchema {
	return &shuttle.JSONSchema{Type: "object"}
}
func (p *resumeProbeTool) Backend() string { return "" }
func (p *resumeProbeTool) Execute(context.Context, map[string]interface{}) (*shuttle.Result, error) {
	p.calls.Add(1)
	return &shuttle.Result{Success: true, Data: "probed"}, nil
}

// resumeStores is a migrated SQLite storage backend shared by the "crashed"
// process and the server that resumes it.
type resumeStores struct {
	sessions agent.SessionStorage
	log      eventlog.EventLogStore
}

func newResumeStores(t *testing.T) resumeStores {
	t.Helper()
	sb, err := backend.NewSQLiteBackend(&loomv1.SQLiteStorageConfig{Path: filepath.Join(t.TempDir(), "loom.db")}, observability.NewNoOpTracer())
	require.NoError(t, err)
	t.Cleanup(func() { _ = sb.Close() })
	require.NoError(t, sb.Migrate(context.Background()))
	return resumeStores{sessions: sb.SessionStorage(), log: sb.EventLogStore()}
}

func (r resumeStores) agent(llm agent.LLMProvider, tool shuttle.Tool) *agent.Agent {
	// The LLM pattern classifier would consume a scripted response.
	cfg := agent.DefaultConfig()
	cfg.PatternConfig = agent.DefaultPatternConfig()
	cfg.PatternConfig.UseLLMClassifier = false
	ag := agent.NewAgent(nil, llm,
		agent.WithConfig(cfg),
		agent.WithName("resume-agent"),
		agent.WithMemory(agent.NewMemoryWithStore(r.sessions)),
		agent.WithEventLog(r.log),
	)
	if tool != nil {
		ag.RegisterTool(tool)
	}
	return ag
}

func (r resumeStores) server(t *testing.T, ag *agent.Agent) *MultiAgentServer {
	srv := NewMultiAgentServer(map[string]*agent.Agent{"resume-agent": ag}, r.sessions)
	srv.SetLogger(zaptest.NewLogger(t))
	return srv
}

// crashTurn runs one turn that requests the probe tool and then dies in the
// next LLM call.
func (r resumeStores) crashTurn(t *testing.T, sessionID string, probe *resumeProbeTool) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	llm := &resumeLLM{cancel: cancel, script: []*llmtypes.LLMResponse{
		{ToolCalls: []llmtypes.ToolCall{{ID: "call-1", Name: "probe", Input: map[string]interface{}{}}}},
		nil,
	}}
	_, err := r.agent(llm, probe).Chat(ctx, sessionID, "probe it")
	require.Error(t, err)
}

func TestResumeSessionRPC_FinishesACrashedTurnWithoutRerunningTools(t *testing.T) {
	stores := newResumeStores(t)
	probe := &resumeProbeTool{}
	stores.crashTurn(t, "s-rpc", probe)
	require.EqualValues(t, 1, probe.calls.Load())

	// A restarted server: a new agent over the same stores.
	srv := stores.server(t, stores.agent(&resumeLLM{}, probe))
	resp, err := srv.ResumeSession(context.Background(), &loomv1.ResumeSessionRequest{SessionId: "s-rpc"})
	require.NoError(t, err)
	require.Equal(t, loomv1.ResumeSessionOutcome_RESUME_SESSION_OUTCOME_RESUMED, resp.GetOutcome())
	require.Equal(t, "resumed reply", resp.GetContent())
	require.EqualValues(t, 1, probe.calls.Load(), "resume ran the tool again")

	resp, err = srv.ResumeSession(context.Background(), &loomv1.ResumeSessionRequest{SessionId: "s-rpc"})
	require.NoError(t, err)
	require.Equal(t, loomv1.ResumeSessionOutcome_RESUME_SESSION_OUTCOME_NOTHING_TO_RESUME, resp.GetOutcome())
}

// interruptedBatch saves a session whose last turn asked for the probe tool
// and stopped before any tool row: the state a crash during the call leaves.
// With recorded set, the batch's LLM call and the call's intent are in the
// log (no result), which makes the call an execution gap.
func (r resumeStores) interruptedBatch(t *testing.T, sessionID string, recorded bool) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, r.sessions.SaveSession(ctx, &agent.Session{
		ID: sessionID, AgentID: "resume-agent", CreatedAt: time.Now(), UpdatedAt: time.Now(),
	}))
	require.NoError(t, r.sessions.SaveMessage(ctx, sessionID,
		&agent.Message{Role: "user", Content: "probe it", Timestamp: time.Now()}, true))
	calls := []llmtypes.ToolCall{{ID: "call-1", Name: "probe", Input: map[string]interface{}{}}}
	require.NoError(t, r.sessions.SaveMessage(ctx, sessionID,
		&agent.Message{Role: "assistant", ToolCalls: calls, Timestamp: time.Now()}, false))
	if !recorded {
		return
	}
	llmResult, err := json.Marshal(agent.LLMResponse{ToolCalls: calls})
	require.NoError(t, err)
	require.NoError(t, r.log.RecordResult(ctx, sessionID, 0, 0, eventlog.EventLLMCallResult, "", llmResult))
	require.NoError(t, r.log.RecordIntent(ctx, sessionID, 0, 0, eventlog.EventToolCallIntent, "call-1",
		[]byte(`{"tool_name":"probe","input":{}}`)))
}

func TestResumeSessionRPC_GapThenResolveThenResume(t *testing.T) {
	stores := newResumeStores(t)
	ctx := context.Background()
	stores.interruptedBatch(t, "s-gap", true)
	probe := &resumeProbeTool{}
	srv := stores.server(t, stores.agent(&resumeLLM{}, probe))

	resp, err := srv.ResumeSession(ctx, &loomv1.ResumeSessionRequest{SessionId: "s-gap"})
	require.NoError(t, err)
	require.Equal(t, loomv1.ResumeSessionOutcome_RESUME_SESSION_OUTCOME_EXECUTION_GAP, resp.GetOutcome())
	require.Equal(t, "probe", resp.GetGap().GetToolName())
	require.Zero(t, probe.calls.Load(), "a call with an unknown outcome was run")

	resolved, err := srv.ResolveExecutionGap(ctx, &loomv1.ResolveExecutionGapRequest{
		SessionId:  "s-gap",
		Outcome:    loomv1.ExecutionGapOutcome_EXECUTION_GAP_OUTCOME_SUCCEEDED,
		ResultJson: `{"rows": 3}`,
	})
	require.NoError(t, err)
	require.Equal(t, resp.GetGap().GetBatchPosition(), resolved.GetGap().GetBatchPosition())

	resp, err = srv.ResumeSession(ctx, &loomv1.ResumeSessionRequest{SessionId: "s-gap"})
	require.NoError(t, err)
	require.Equal(t, loomv1.ResumeSessionOutcome_RESUME_SESSION_OUTCOME_RESUMED, resp.GetOutcome())
	require.Zero(t, probe.calls.Load(), "the operator-resolved call was run")

	_, err = srv.ResolveExecutionGap(ctx, &loomv1.ResolveExecutionGapRequest{
		SessionId: "s-gap", Outcome: loomv1.ExecutionGapOutcome_EXECUTION_GAP_OUTCOME_FAILED,
	})
	require.Equal(t, codes.FailedPrecondition, status.Code(err), "no gap is left to resolve")
}

func TestResumeSessionRPC_Refusals(t *testing.T) {
	stores := newResumeStores(t)
	ctx := context.Background()
	probe := &resumeProbeTool{}
	srv := stores.server(t, stores.agent(&resumeLLM{}, probe))

	_, err := srv.ResumeSession(ctx, &loomv1.ResumeSessionRequest{})
	require.Equal(t, codes.InvalidArgument, status.Code(err))

	_, err = srv.ResumeSession(ctx, &loomv1.ResumeSessionRequest{SessionId: "no-such-session"})
	require.Equal(t, codes.NotFound, status.Code(err))

	_, err = srv.ResolveExecutionGap(ctx, &loomv1.ResolveExecutionGapRequest{
		SessionId: "s", Outcome: loomv1.ExecutionGapOutcome_EXECUTION_GAP_OUTCOME_SUCCEEDED,
	})
	require.Equal(t, codes.InvalidArgument, status.Code(err), "SUCCEEDED without result_json")

	// A turn that ran with the log off cannot be resumed: nothing says
	// whether its call already ran.
	stores.interruptedBatch(t, "s-unlogged", false)
	_, err = srv.ResumeSession(ctx, &loomv1.ResumeSessionRequest{SessionId: "s-unlogged"})
	require.Equal(t, codes.FailedPrecondition, status.Code(err), "got %v", err)
	require.Zero(t, probe.calls.Load())
}

// slotProbeLLM notes whether the turn reached the provider with LLM
// slot-scheduling info, which only a turn-executing entry point installs.
type slotProbeLLM struct {
	resumeLLM
	sawSlot atomic.Bool
}

func (l *slotProbeLLM) Chat(ctx context.Context, msgs []llmtypes.Message, tools []shuttle.Tool) (*llmtypes.LLMResponse, error) {
	if llmscheduler.SlotInfoFrom(ctx) != nil {
		l.sawSlot.Store(true)
	}
	return l.resumeLLM.Chat(ctx, msgs, tools)
}

// Review round 2, B4: a resumed turn runs tools and LLM calls, so it counts
// against max_active_conversations like any other turn. With the ceiling
// reached it parks at the door without touching the agent, runs once a slot
// frees, and gives the slot back when it finishes.
func TestResumeSessionRPC_RespectsDoorCeiling(t *testing.T) {
	withDoorLimits(t, 1, 0)
	stores := newResumeStores(t)
	probe := &resumeProbeTool{}
	stores.crashTurn(t, "s-door", probe)
	llm := &resumeLLM{}
	srv := stores.server(t, stores.agent(llm, probe))
	ctx := context.Background()

	// Another conversation holds the only active slot.
	hold, err := llmscheduler.Door().Enter(ctx)
	require.NoError(t, err)

	type result struct {
		resp *loomv1.ResumeSessionResponse
		err  error
	}
	done := make(chan result, 1)
	go func() {
		resp, err := srv.ResumeSession(ctx, &loomv1.ResumeSessionRequest{SessionId: "s-door"})
		done <- result{resp, err}
	}()

	waitDoorQueued(t, 1)
	select {
	case <-done:
		t.Fatal("the resume ran past the max_active ceiling")
	case <-time.After(200 * time.Millisecond):
	}
	llm.mu.Lock()
	reached := llm.calls
	llm.mu.Unlock()
	require.Zero(t, reached, "a resume parked at the door reached the LLM")

	hold()
	select {
	case r := <-done:
		require.NoError(t, r.err)
		require.Equal(t, loomv1.ResumeSessionOutcome_RESUME_SESSION_OUTCOME_RESUMED, r.resp.GetOutcome())
	case <-time.After(10 * time.Second):
		t.Fatal("the resume never ran after the slot freed")
	}
	require.EqualValues(t, 1, probe.calls.Load(), "resume re-ran the tool")

	active, queued := llmscheduler.Door().DoorState()
	require.Zero(t, active, "the resume did not release its door slot")
	require.Zero(t, queued)
}

// Review round 2, B4: the resumed turn carries the LLM slot identity and the
// server records a span for it, so it is visible in traces like a Weave turn.
func TestResumeSessionRPC_InstallsSlotInfoAndRecordsSpan(t *testing.T) {
	stores := newResumeStores(t)
	probe := &resumeProbeTool{}
	stores.crashTurn(t, "s-obs", probe)
	llm := &slotProbeLLM{}
	srv := stores.server(t, stores.agent(llm, probe))
	tracer := observability.NewMockTracer()
	srv.SetTracer(tracer)
	srv.SetTraceStore(time.Hour)

	resp, err := srv.ResumeSession(context.Background(), &loomv1.ResumeSessionRequest{SessionId: "s-obs"})
	require.NoError(t, err)
	require.Equal(t, loomv1.ResumeSessionOutcome_RESUME_SESSION_OUTCOME_RESUMED, resp.GetOutcome())
	require.True(t, llm.sawSlot.Load(), "the resumed turn reached the LLM without slot-scheduling info")

	span := tracer.GetSpanByName("server.ResumeSession")
	require.NotNil(t, span, "no server span for the resume")
	require.Equal(t, "s-obs", span.Attributes[observability.AttrSessionID])
	require.NotNil(t, srv.traceStoreLocal.GetTrace(span.TraceID), "the span was not recorded for GetTrace")
}

// A session leased by another process (a live turn or another replica's
// resume) is refused with Aborted, so the caller can retry later.
func TestResumeSessionRPC_BusySessionIsAborted(t *testing.T) {
	stores := newResumeStores(t)
	ctx := context.Background()
	stores.interruptedBatch(t, "s-busy", true)
	won, err := stores.log.AcquireSessionLease(ctx, "s-busy", "other-replica", time.Minute)
	require.NoError(t, err)
	require.True(t, won)

	srv := stores.server(t, stores.agent(&resumeLLM{}, &resumeProbeTool{}))
	_, err = srv.ResumeSession(ctx, &loomv1.ResumeSessionRequest{SessionId: "s-busy"})
	require.Equal(t, codes.Aborted, status.Code(err), "got %v", err)
}

// A lease error maps to ABORTED even when the error also carries a resume
// outcome. leaseLostError drops that outcome from the chain today; this pins
// the order of the checks so keeping the chain later cannot turn a lease-lost
// turn into an EXECUTION_GAP, PARKED or NOTHING_TO_RESUME response.
func TestResumeSessionResponse_LeaseErrorOutranksOutcome(t *testing.T) {
	gap := &agent.ExecutionGap{SessionID: "s", ToolName: "read", ToolUseID: "c1"}
	for name, err := range map[string]error{
		"lost with gap":            fmt.Errorf("%w: %w", agent.ErrSessionLeaseLost, gap),
		"busy with gap":            fmt.Errorf("%w: %w", agent.ErrSessionBusy, gap),
		"lost while parked":        fmt.Errorf("%w: %w", agent.ErrSessionLeaseLost, &agent.TurnParkedError{RequestID: "r1"}),
		"lost with nothing parked": fmt.Errorf("%w: %w", agent.ErrSessionLeaseLost, agent.ErrNothingParked),
	} {
		t.Run(name, func(t *testing.T) {
			resp, got := resumeSessionResponse(nil, err)
			require.Nil(t, resp)
			require.Equal(t, codes.Aborted, status.Code(got), "got %v", got)
		})
	}
}

// ResolveExecutionGap's refusals map through resumeStatus: a lease error
// outranks "no gap", which alone is FAILED_PRECONDITION.
func TestResumeStatus_LeaseErrorOutranksNoGap(t *testing.T) {
	require.Equal(t, codes.Aborted,
		status.Code(resumeStatus(fmt.Errorf("%w: %w", agent.ErrSessionLeaseLost, agent.ErrNoExecutionGap))))
	require.Equal(t, codes.FailedPrecondition,
		status.Code(resumeStatus(fmt.Errorf("session s: %w", agent.ErrNoExecutionGap))))
}

// A session the store cannot load yet is a retryable condition, not an
// internal error, for ResumeSession and ResolveExecutionGap.
func TestResumeStatus_SessionNotLoadedIsUnavailable(t *testing.T) {
	require.Equal(t, codes.Unavailable,
		status.Code(resumeStatus(fmt.Errorf("resume session s: %w", agent.ErrSessionNotLoaded))))
}

// outageSessions is a session store whose LoadSession and SessionExists fail
// while down, as an unreachable store does. Saves and creates pass through.
type outageSessions struct {
	agent.SessionStorage
	down atomic.Bool
}

func (s *outageSessions) LoadSession(ctx context.Context, id string) (*agent.Session, error) {
	if s.down.Load() {
		return nil, fmt.Errorf("dial tcp: connection refused")
	}
	return s.SessionStorage.LoadSession(ctx, id)
}

func (s *outageSessions) SessionExists(ctx context.Context, id string) (bool, error) {
	if s.down.Load() {
		return false, fmt.Errorf("dial tcp: connection refused")
	}
	return s.SessionStorage.SessionExists(ctx, id)
}

// outageCreatorSessions is outageSessions that also offers the store's
// CreateSessionIfAbsent (agent.SessionRowCreator), as loom's stores do.
type outageCreatorSessions struct{ *outageSessions }

func (s outageCreatorSessions) CreateSessionIfAbsent(ctx context.Context, session *agent.Session) (bool, error) {
	if s.down.Load() {
		return false, fmt.Errorf("dial tcp: connection refused")
	}
	return s.SessionStorage.(agent.SessionRowCreator).CreateSessionIfAbsent(ctx, session)
}

// With the execution log on, a turn takes the session lease, and the lease
// row needs the session row. A new session first seen during a store outage
// was a stand-in with no row, and only the lease holder retries the load, so
// after the store recovered every turn failed on the lease (E7). Once the
// store answers, the next turn now runs: the missing row is created before
// the lease is taken. A session that has a row keeps it: the turn runs on
// the stored history, and the stored row is not overwritten.
func TestChat_ExecutionLogSessionFirstSeenInAnOutageRecovers(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name    string
		stored  bool
		creator bool
	}{
		{"new session, store creates if absent", false, true},
		{"new session, store without the operation", false, false},
		{"stored session", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stores := newResumeStores(t)
			if tc.stored {
				require.NoError(t, stores.sessions.SaveSession(ctx, &agent.Session{
					ID: "s-outage", AgentID: "resume-agent", Name: "stored name",
					Context: map[string]interface{}{"kept": "yes"}, CreatedAt: time.Now(), UpdatedAt: time.Now(),
				}), "seed the stored row")
				require.NoError(t, stores.sessions.SaveMessage(ctx, "s-outage",
					&agent.Message{Role: "user", Content: "earlier question"}, true), "seed the stored history")
			}
			outage := &outageSessions{SessionStorage: stores.sessions}
			outage.down.Store(true)
			llm := &resumeLLM{script: []*llmtypes.LLMResponse{{Content: "answer one"}, {Content: "answer two"}}}
			var sessions agent.SessionStorage = outage
			if tc.creator {
				sessions = outageCreatorSessions{outage}
			}
			ag := resumeStores{sessions: sessions, log: stores.log}.agent(llm, nil)

			_, err := ag.Chat(ctx, "s-outage", "first")
			require.Error(t, err, "a turn during the outage fails")

			outage.down.Store(false)
			resp, err := ag.Chat(ctx, "s-outage", "after recovery")
			require.NoError(t, err, "the first turn after the store recovers runs")
			assert.Equal(t, "answer one", resp.Content, "the turn reached the model")

			got, err := stores.sessions.LoadSession(ctx, "s-outage")
			require.NoError(t, err, "the session row exists")
			require.NotNil(t, got, "the session row exists")
			var contents []string
			for _, m := range got.Messages {
				contents = append(contents, m.Content)
			}
			assert.Contains(t, contents, "after recovery", "the turn's message is stored")

			// Two more turns at once: the lease lets one drive the session;
			// the other runs after it or is refused as busy.
			var wg sync.WaitGroup
			errs := make([]error, 2)
			for i := range errs {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					_, errs[i] = ag.Chat(ctx, "s-outage", fmt.Sprintf("concurrent %d", i))
				}(i)
			}
			wg.Wait()
			ran := 0
			for _, err := range errs {
				if err == nil {
					ran++
					continue
				}
				assert.ErrorIs(t, err, agent.ErrSessionBusy, "a concurrent turn is refused only as busy")
			}
			assert.GreaterOrEqual(t, ran, 1, "one concurrent turn ran")
			if tc.stored {
				assert.Equal(t, "earlier question", contents[0], "the stored history is kept and comes first")
				assert.Equal(t, "yes", got.Context["kept"], "the stored row was not overwritten by the stand-in")
			}
		})
	}
}

// saveBlipSessions is a session store whose writes fail for a while, as a
// locked or briefly unreachable database does: the next failSaves calls of
// SaveSession fail, and CreateSessionIfAbsent fails while createDown is set.
// Reads pass through, so the load of a new session answers "not found".
type saveBlipSessions struct {
	agent.SessionStorage
	failSaves  atomic.Int32
	createDown atomic.Bool
}

var errSaveBlip = errors.New("database is locked")

func (s *saveBlipSessions) SaveSession(ctx context.Context, session *agent.Session) error {
	if s.failSaves.Add(-1) >= 0 {
		return errSaveBlip
	}
	return s.SessionStorage.SaveSession(ctx, session)
}

// saveBlipCreatorSessions is saveBlipSessions that also offers the store's
// CreateSessionIfAbsent (agent.SessionRowCreator), as loom's stores do.
type saveBlipCreatorSessions struct{ *saveBlipSessions }

func (s saveBlipCreatorSessions) CreateSessionIfAbsent(ctx context.Context, session *agent.Session) (bool, error) {
	if s.createDown.Load() {
		return false, errSaveBlip
	}
	return s.SessionStorage.(agent.SessionRowCreator).CreateSessionIfAbsent(ctx, session)
}

// With the execution log on, the first save of a new session creates the row
// that the session lease references. When that save failed, the session was
// cached with no row and nothing recorded it: every later turn failed with
// "FOREIGN KEY constraint failed" on the lease until a restart, and nothing
// was logged (pre-PR review R2). The session is now marked, and the turn
// creates its row before it takes the lease.
func TestChat_ExecutionLogNewSessionRecoversFromAFailedFirstSave(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		// creator: the store offers CreateSessionIfAbsent.
		creator bool
		// failSaves is how many SaveSession calls fail from the start.
		failSaves int32
		// createDown: CreateSessionIfAbsent also fails during turn 1.
		createDown bool
		// turn1Fails: turn 1 cannot get its row and is refused.
		turn1Fails bool
	}{
		{name: "one failed save, store creates if absent", creator: true, failSaves: 1},
		{name: "every write fails during turn 1, store creates if absent", creator: true, failSaves: 1, createDown: true, turn1Fails: true},
		{name: "one failed save, store without the operation", failSaves: 1},
		{name: "two failed saves, store without the operation", failSaves: 2, turn1Fails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stores := newResumeStores(t)
			blip := &saveBlipSessions{SessionStorage: stores.sessions}
			blip.failSaves.Store(tc.failSaves)
			blip.createDown.Store(tc.createDown)
			var sessions agent.SessionStorage = blip
			if tc.creator {
				sessions = saveBlipCreatorSessions{blip}
			}
			llm := &resumeLLM{script: []*llmtypes.LLMResponse{{Content: "answer one"}, {Content: "answer two"}, {Content: "answer three"}}}
			ag := resumeStores{sessions: sessions, log: stores.log}.agent(llm, nil)

			_, err := ag.Chat(ctx, "s-blip", "first")
			if tc.turn1Fails {
				require.Error(t, err, "turn 1 has no session row and is refused")
				assert.NotErrorIs(t, err, agent.ErrSessionBusy, "turn 1 is not refused as busy")
			} else {
				require.NoError(t, err, "turn 1 runs: the row is created before the lease")
			}

			// The store is healthy again.
			blip.createDown.Store(false)
			blip.failSaves.Store(0)
			resp, err := ag.Chat(ctx, "s-blip", "second")
			require.NoError(t, err, "the turn after the failed save runs")
			require.NotEmpty(t, resp.Content, "the turn reached the model")
			_, err = ag.Chat(ctx, "s-blip", "third")
			require.NoError(t, err, "a later turn runs too")

			got, err := stores.sessions.LoadSession(ctx, "s-blip")
			require.NoError(t, err, "the session row exists")
			require.NotNil(t, got, "the session row exists")
			var contents []string
			for _, m := range got.Messages {
				contents = append(contents, m.Content)
			}
			assert.Contains(t, contents, "second", "the message of the turn after the failed save is stored")
			assert.Contains(t, contents, "third", "the message of the later turn is stored")
			if !tc.turn1Fails {
				assert.Contains(t, contents, "first", "turn 1's message is stored")
			}
			assert.Equal(t, "resume-agent", got.AgentID, "the row belongs to the agent")
		})
	}
}

// Without the execution log no lease needs the session row, but the message
// rows reference it. A new session whose first save failed had no row for the
// whole turn: each message save of that turn failed the foreign key with only
// a warning, the save at the end of the turn created the row, and the turn's
// messages were never stored (pre-PR review round 2, R12). The turn now
// creates the row before its first message save, in the step that the
// execution-log path runs before the lease.
func TestChat_NoExecutionLogKeepsTheMessagesOfATurnWhoseFirstSaveFailed(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		// creator: the store offers CreateSessionIfAbsent.
		creator bool
		// createDown: CreateSessionIfAbsent also fails during turn 1, so the
		// row cannot be created before the turn's messages.
		createDown bool
	}{
		{name: "store creates if absent", creator: true},
		{name: "store without the operation"},
		{name: "the row cannot be created during turn 1: the turn runs and says so", creator: true, createDown: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stores := newResumeStores(t)
			blip := &saveBlipSessions{SessionStorage: stores.sessions}
			blip.failSaves.Store(1)
			blip.createDown.Store(tc.createDown)
			var sessions agent.SessionStorage = blip
			if tc.creator {
				sessions = saveBlipCreatorSessions{blip}
			}
			core, logs := observer.New(zapcore.ErrorLevel)
			mem := agent.NewMemoryWithStore(sessions)
			mem.SetLogger(zap.New(core))
			cfg := agent.DefaultConfig()
			cfg.PatternConfig = agent.DefaultPatternConfig()
			cfg.PatternConfig.UseLLMClassifier = false
			llm := &resumeLLM{script: []*llmtypes.LLMResponse{{Content: "answer one"}, {Content: "answer two"}}}
			ag := agent.NewAgent(nil, llm, agent.WithConfig(cfg), agent.WithName("resume-agent"), agent.WithMemory(mem))

			_, err := ag.Chat(ctx, "s-noexec", "first")
			require.NoError(t, err, "turn 1 runs: without the execution log a missing row does not refuse the turn")
			blip.createDown.Store(false)
			_, err = ag.Chat(ctx, "s-noexec", "second")
			require.NoError(t, err, "turn 2 runs")

			got, err := stores.sessions.LoadSession(ctx, "s-noexec")
			require.NoError(t, err, "the session row exists")
			require.NotNil(t, got, "the session row exists")
			var stored []string
			for _, m := range got.Messages {
				stored = append(stored, m.Role+":"+m.Content)
			}
			notStored := logs.FilterMessageSnippet("the messages of this turn will not be stored")
			if tc.createDown {
				assert.Equal(t, []string{"user:second", "assistant:answer two"}, stored, "turn 1 had no row, so only turn 2 is stored")
				require.Equal(t, 1, notStored.Len(), "one error line must say that turn 1's messages are not stored")
				assert.Equal(t, "s-noexec", notStored.All()[0].ContextMap()["session_id"], "the line must name the session")
				return
			}
			assert.Equal(t, []string{"user:first", "assistant:answer one", "user:second", "assistant:answer two"}, stored,
				"the stored messages must be those of both turns")
			assert.Zero(t, notStored.Len(), "no line may say the messages are not stored")
		})
	}
}

// leaseOnlyAgent is the agent with the session lease held on the execution
// log's store and no execution log (agent.WithSessionLeases): every turn
// takes the lease, and nothing is recorded. The error-level lines of its
// memory are returned.
func (r resumeStores) leaseOnlyAgent(llm agent.LLMProvider) (*agent.Agent, *observer.ObservedLogs) {
	cfg := agent.DefaultConfig()
	cfg.PatternConfig = agent.DefaultPatternConfig()
	cfg.PatternConfig.UseLLMClassifier = false
	core, logs := observer.New(zapcore.ErrorLevel)
	mem := agent.NewMemoryWithStore(r.sessions)
	mem.SetLogger(zap.New(core))
	ag := agent.NewAgent(nil, llm,
		agent.WithConfig(cfg),
		agent.WithName("resume-agent"),
		agent.WithMemory(mem),
		agent.WithSessionLeases(r.log),
	)
	return ag, logs
}

// The session lease is held for every turn when a lease store is attached,
// with or without the execution log (agent.WithSessionLeases), and the lease
// row references the session row. So the cases the execution-log tests above
// cover hold with a lease store alone: a session with no row gets its row
// before the lease is taken, and when the row cannot be created the turn is
// refused with an error that names the missing row, not with the foreign key
// failure of the lease statement.
func TestChat_SessionLeaseWithoutExecutionLog_AMissingSessionRow(t *testing.T) {
	ctx := context.Background()
	storedContents := func(t *testing.T, stores resumeStores, id string) []string {
		t.Helper()
		got, err := stores.sessions.LoadSession(ctx, id)
		require.NoError(t, err, "the session row exists")
		require.NotNil(t, got, "the session row exists")
		var contents []string
		for _, m := range got.Messages {
			contents = append(contents, m.Role+":"+m.Content)
		}
		return contents
	}

	t.Run("a new session first seen in an outage recovers", func(t *testing.T) {
		stores := newResumeStores(t)
		outage := &outageSessions{SessionStorage: stores.sessions}
		outage.down.Store(true)
		llm := &resumeLLM{script: []*llmtypes.LLMResponse{{Content: "answer one"}}}
		ag, _ := resumeStores{sessions: outageCreatorSessions{outage}, log: stores.log}.leaseOnlyAgent(llm)

		_, err := ag.Chat(ctx, "s-lease-outage", "first")
		require.Error(t, err, "a turn during the outage fails")

		outage.down.Store(false)
		resp, err := ag.Chat(ctx, "s-lease-outage", "after recovery")
		require.NoError(t, err, "the first turn after the store recovers runs: the row is created before the lease")
		assert.Equal(t, "answer one", resp.Content, "the turn reached the model")
		assert.Equal(t, []string{"user:after recovery", "assistant:answer one"}, storedContents(t, stores, "s-lease-outage"),
			"the turn's messages are stored")
	})

	t.Run("one failed first save: the row is created before the lease", func(t *testing.T) {
		stores := newResumeStores(t)
		blip := &saveBlipSessions{SessionStorage: stores.sessions}
		blip.failSaves.Store(1)
		llm := &resumeLLM{script: []*llmtypes.LLMResponse{{Content: "answer one"}, {Content: "answer two"}}}
		ag, logs := resumeStores{sessions: saveBlipCreatorSessions{blip}, log: stores.log}.leaseOnlyAgent(llm)

		_, err := ag.Chat(ctx, "s-lease-blip", "first")
		require.NoError(t, err, "turn 1 runs: the row is created before the lease")
		_, err = ag.Chat(ctx, "s-lease-blip", "second")
		require.NoError(t, err, "turn 2 runs")
		assert.Equal(t, []string{"user:first", "assistant:answer one", "user:second", "assistant:answer two"},
			storedContents(t, stores, "s-lease-blip"), "the stored messages must be those of both turns")
		assert.Zero(t, logs.FilterMessageSnippet("could not create the missing row").Len(),
			"no line may say that the row could not be created")
	})

	t.Run("the row cannot be created: the turn is refused and the error names the row", func(t *testing.T) {
		stores := newResumeStores(t)
		blip := &saveBlipSessions{SessionStorage: stores.sessions}
		blip.failSaves.Store(1)
		blip.createDown.Store(true)
		llm := &resumeLLM{script: []*llmtypes.LLMResponse{{Content: "answer one"}, {Content: "answer two"}}}
		ag, logs := resumeStores{sessions: saveBlipCreatorSessions{blip}, log: stores.log}.leaseOnlyAgent(llm)

		_, err := ag.Chat(ctx, "s-lease-norow", "first")
		require.Error(t, err, "turn 1 has no session row and is refused")
		assert.ErrorIs(t, err, errSaveBlip, "the error must carry the store's own failure")
		assert.ErrorContains(t, err, "creating the row of session s-lease-norow", "the error must name the missing row")
		assert.NotContains(t, err.Error(), "FOREIGN KEY", "the turn must be refused before the lease statement fails on its reference")
		assert.NotErrorIs(t, err, agent.ErrSessionBusy, "turn 1 is not refused as busy")
		assert.Equal(t, 0, llm.calls, "a refused turn must not reach the model")
		refused := logs.FilterMessageSnippet("could not create the missing row of a session; the session lease will fail")
		require.Equal(t, 1, refused.Len(), "one error line must say why the lease will fail")
		assert.Equal(t, "s-lease-norow", refused.All()[0].ContextMap()["session_id"], "the line must name the session")
		assert.Zero(t, logs.FilterMessageSnippet("the messages of this turn will not be stored").Len(),
			"with a lease store the turn does not run without its row")

		// The store accepts writes again.
		blip.createDown.Store(false)
		blip.failSaves.Store(0)
		_, err = ag.Chat(ctx, "s-lease-norow", "second")
		require.NoError(t, err, "the turn after the failed writes runs")
		_, err = ag.Chat(ctx, "s-lease-norow", "third")
		require.NoError(t, err, "a later turn runs too")
		assert.Equal(t, []string{"user:second", "assistant:answer one", "user:third", "assistant:answer two"},
			storedContents(t, stores, "s-lease-norow"), "the stored messages must be those of the turns that ran")
	})
}
