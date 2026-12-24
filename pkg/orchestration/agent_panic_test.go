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
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/communication"
	"github.com/teradata-labs/loom/pkg/llm"
	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// The executors under test run each agent on its own goroutine. A panic there
// that is not recovered ends the test binary, and with it every other test.
// So each test in this file runs its body in a child process (the pattern of
// pkg/luasandbox's TestCyclicHostDataIsBounded): a regression then fails one
// named test with the child's panic output, and the binary survives.

const panicChildEnv = "LOOM_ORCHESTRATION_PANIC_CHILD"

// inPanicChild reports whether the calling test is running in the child
// process. In the parent it re-runs the calling top-level test in a child,
// requires that the child passed, and returns false.
func inPanicChild(t *testing.T) bool {
	t.Helper()
	if os.Getenv(panicChildEnv) == "1" {
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+t.Name()+"$", "-test.v") // #nosec G204 -- re-runs this test binary
	cmd.Env = append(os.Environ(), panicChildEnv+"=1")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "the test must pass in its child process (exit status 2: the process did not survive a panic):\n%s", headAndTail(string(out), 3000))
	assert.Contains(t, string(out), "--- PASS: "+t.Name(), "the child must run the test body and pass")
	return false
}

// headAndTail keeps the start of a child's output (the panic value and the
// panicking frames) and its end (the exit status).
func headAndTail(s string, n int) string {
	if len(s) <= 2*n {
		return s
	}
	return s[:n] + "\n[...]\n" + s[len(s)-n:]
}

const (
	// panicValueMarker stands for user content in a panic value (a prompt).
	// It must reach no caller: not the error, not a result, not merged output.
	panicValueMarker = "prompt text held by the panic value"
	// panicValueToken stands for a credential in a panic value. It must reach
	// nothing at all, the log and the span included.
	panicValueToken = "not-a-real-token-0000"
)

// scriptedPanicValue is what the panicking provider panics with.
var scriptedPanicValue = fmt.Sprintf("scripted provider panic: %s; Authorization: Bearer %s", panicValueMarker, panicValueToken)

// panickingLLM panics in Chat. With afterCancel it first waits for the
// context to be cancelled, so the panic happens on the cancel path. With a
// limiter it makes its call through it, as the provider clients do, so the
// panic happens on the limiter's goroutine.
type panickingLLM struct {
	afterCancel bool
	entered     chan struct{} // closed when Chat is first entered; nil: no signal
	once        sync.Once
	limiter     *llm.RateLimiter
	calls       atomic.Int32 // Chat calls made
}

func (p *panickingLLM) Chat(ctx context.Context, _ []llmtypes.Message, _ []shuttle.Tool) (*llmtypes.LLMResponse, error) {
	p.calls.Add(1)
	if p.entered != nil {
		p.once.Do(func() { close(p.entered) })
	}
	if p.afterCancel {
		<-ctx.Done()
	}
	if p.limiter != nil {
		_, err := p.limiter.Do(ctx, func(context.Context) (interface{}, error) {
			panic(scriptedPanicValue)
		})
		return nil, err
	}
	panic(scriptedPanicValue)
}

// goexitLLM ends the goroutine that calls Chat with runtime.Goexit, which no
// recover sees. With a limiter it does so in a call made through it.
type goexitLLM struct {
	limiter *llm.RateLimiter
}

func (g *goexitLLM) Chat(ctx context.Context, _ []llmtypes.Message, _ []shuttle.Tool) (*llmtypes.LLMResponse, error) {
	if g.limiter != nil {
		_, err := g.limiter.Do(ctx, func(context.Context) (interface{}, error) {
			runtime.Goexit()
			return nil, nil
		})
		return nil, err
	}
	runtime.Goexit()
	return nil, nil
}

func (g *goexitLLM) Name() string  { return "goexit" }
func (g *goexitLLM) Model() string { return "goexit-model" }

// goexitEntries returns the log entries that report a goroutine that ended
// through runtime.Goexit.
func goexitEntries(logs *observer.ObservedLogs) []observer.LoggedEntry {
	return logs.Filter(func(e observer.LoggedEntry) bool {
		return strings.Contains(e.Message, "runtime.Goexit")
	}).All()
}

// requireOneGoexitReport checks that the ended goroutine was logged once at
// error level, naming the agent.
func requireOneGoexitReport(t *testing.T, logs *observer.ObservedLogs, agentID string) {
	t.Helper()
	reports := goexitEntries(logs)
	require.Len(t, reports, 1, "the ended goroutine must be logged exactly once")
	assert.Equal(t, zapcore.ErrorLevel, reports[0].Level, "an agent that ended without a result is logged at error level")
	fields := reports[0].ContextMap()
	assert.Equal(t, agentID, fields["agent_id"], "the log names the agent")
	assert.Contains(t, fields["stack"], "goexitLLM", "the stack shows where the goroutine was ended")
}

// requireGoexitSpan checks that the agent's branch span ended once, with
// error status that says how.
func requireGoexitSpan(t *testing.T, tracer *observability.MockTracer, name string) {
	t.Helper()
	spans := tracer.GetSpansByName(name)
	require.Len(t, spans, 1, "span %s must end exactly once", name)
	assert.Equal(t, observability.StatusError, spans[0].Status.Code, "span %s must have error status", name)
	assert.Equal(t, "goexit", spans[0].Attributes[observability.AttrErrorType], "span %s error type", name)
}

// testRateLimiter returns an enabled limiter that admits calls at once.
func testRateLimiter(t *testing.T) *llm.RateLimiter {
	t.Helper()
	rl := llm.NewRateLimiter(llm.RateLimiterConfig{
		Enabled:           true,
		RequestsPerSecond: 1000,
		BurstCapacity:     100,
		MinDelay:          time.Millisecond,
		Logger:            zap.NewNop(),
	})
	t.Cleanup(func() { _ = rl.Close() })
	return rl
}

func (p *panickingLLM) Name() string  { return "panicking" }
func (p *panickingLLM) Model() string { return "panicking-model" }

// heldLLM answers only after release closes; it returns the context's error
// if the context ends first.
type heldLLM struct {
	response string
	release  <-chan struct{}
}

func (h *heldLLM) Chat(ctx context.Context, _ []llmtypes.Message, _ []shuttle.Tool) (*llmtypes.LLMResponse, error) {
	select {
	case <-h.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return &llmtypes.LLMResponse{
		Content:    h.response,
		StopReason: "stop",
		Usage:      llmtypes.Usage{InputTokens: 10, OutputTokens: 20, TotalTokens: 30, CostUSD: 0.001},
	}, nil
}

func (h *heldLLM) Name() string  { return "held" }
func (h *heldLLM) Model() string { return "held-model" }

// observedOrchestrator returns an orchestrator whose log entries and spans
// the test can read. semaphoreSlots > 0 sets an LLM semaphore of that size.
func observedOrchestrator(semaphoreSlots int, opts ...zap.Option) (*Orchestrator, *observer.ObservedLogs, *observability.MockTracer, chan struct{}) {
	core, logs := observer.New(zapcore.DebugLevel)
	tracer := observability.NewMockTracer()
	var sem chan struct{}
	if semaphoreSlots > 0 {
		sem = make(chan struct{}, semaphoreSlots)
	}
	o := NewOrchestrator(Config{
		Logger:       zap.New(core, opts...),
		Tracer:       tracer,
		LLMSemaphore: sem,
	})
	return o, logs, tracer, sem
}

// panicEntries returns the log entries that report a recovered panic: the
// ones with a "panic" field.
func panicEntries(logs *observer.ObservedLogs) []observer.LoggedEntry {
	return logs.Filter(func(e observer.LoggedEntry) bool {
		_, ok := e.ContextMap()["panic"]
		return ok
	}).All()
}

// requireOnePanicReport checks that the panic was logged once at error level
// with its value (credential removed) and the stack of the panicking frame,
// and that no other entry holds the value.
func requireOnePanicReport(t *testing.T, logs *observer.ObservedLogs, wantFields map[string]string) {
	t.Helper()
	reports := panicEntries(logs)
	require.Len(t, reports, 1, "the panic must be logged exactly once")
	report := reports[0]
	fields := report.ContextMap()
	assert.Equal(t, zapcore.ErrorLevel, report.Level, "a panic is logged at error level")
	assert.Contains(t, fields["panic"], panicValueMarker, "the log keeps the panic value for the operator")
	assert.Contains(t, fields["stack"], "panickingLLM", "the stack must be the panicking goroutine's, taken before it unwound")
	for k, want := range wantFields {
		assert.Equal(t, want, fields[k], "log field %s", k)
	}
	for _, e := range logs.All() {
		line := fmt.Sprintf("%s %v", e.Message, e.ContextMap())
		assert.NotContains(t, line, panicValueToken, "a credential in the panic value must not reach the log: %s", e.Message)
		if _, isReport := e.ContextMap()["panic"]; !isReport {
			assert.NotContains(t, line, panicValueMarker, "only the panic report may hold the panic value: %s", e.Message)
		}
	}
}

// requirePanicSpan checks that the agent's branch span ended once, with error
// status, the stack and no credential.
func requirePanicSpan(t *testing.T, tracer *observability.MockTracer, name string) {
	t.Helper()
	spans := tracer.GetSpansByName(name)
	require.Len(t, spans, 1, "span %s must end exactly once", name)
	span := spans[0]
	assert.Equal(t, observability.StatusError, span.Status.Code, "span %s must have error status", name)
	assert.Equal(t, "panic", span.Attributes[observability.AttrErrorType], "span %s error type", name)
	assert.Contains(t, span.Attributes[observability.AttrErrorStack], "panickingLLM", "span %s must hold the panicking stack", name)
	assert.NotContains(t, fmt.Sprintf("%v %v", span.Attributes, span.Status), panicValueToken, "a credential in the panic value must not reach span %s", name)
}

// requireNoPanicValue checks that text a caller receives holds no part of the
// panic value.
func requireNoPanicValue(t *testing.T, what, text string) {
	t.Helper()
	assert.NotContains(t, text, panicValueMarker, "%s must not carry the panic value", what)
	assert.NotContains(t, text, panicValueToken, "%s must not carry the panic value", what)
}

// fanOutRun runs the given agents (id -> provider, in ids order) through one
// fan-out executor with the CONCATENATE merge.
type fanOutRun func(ctx context.Context, o *Orchestrator, ids []string) (*loomv1.WorkflowResult, error)

// fanOutPanicCases are the cases shared by the parallel and the fork-join
// executor, which treat a failed agent the same way: the run goes on, and it
// fails only when every agent failed. With a limiter the panicking providers
// make their call through it, and the run must end the same way.
func fanOutPanicCases(t *testing.T, run fanOutRun, branchSpan func(branch int) string, allFailed string, limiter *llm.RateLimiter) {
	t.Helper()

	register := func(o *Orchestrator, id string, llm agent.LLMProvider) {
		o.RegisterAgent(id, createMockAgent(t, id, llm))
	}

	t.Run("one agent panics and the others finish", func(t *testing.T) {
		// One semaphore slot: the agents after the panicking one can run only
		// if its slot came back.
		o, logs, tracer, sem := observedOrchestrator(1)
		register(o, "first", newMockLLMProvider("output of first"))
		register(o, "boom", &panickingLLM{limiter: limiter})
		register(o, "last", newMockLLMProvider("output of last"))

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		result, err := run(ctx, o, []string{"first", "boom", "last"})

		require.NoError(t, err, "one failed agent out of three must not fail the run")
		require.Len(t, result.AgentResults, 3, "every agent keeps its slot")
		assert.Equal(t, "output of first", result.AgentResults[0].Output, "agent before the panicking one")
		assert.Equal(t, "output of last", result.AgentResults[2].Output, "agent after the panicking one")

		failed := result.AgentResults[1]
		require.NotNil(t, failed, "the panicking agent must have a result")
		assert.Equal(t, "boom", failed.AgentId, "the failed result names its agent")
		assert.Contains(t, failed.Metadata["error"], "agent boom panicked", "the failure says a panic happened and names the agent")
		assert.Contains(t, failed.Output, "agent boom panicked", "the failed result's output is the error text")
		requireNoPanicValue(t, "the failed result's error", failed.Metadata["error"])
		requireNoPanicValue(t, "the failed result's output", failed.Output)
		requireNoPanicValue(t, "the merged output", result.MergedOutput)
		assert.Contains(t, result.MergedOutput, "output of last", "the merge still has the other agents")

		requireOnePanicReport(t, logs, map[string]string{"agent_id": "boom"})
		requirePanicSpan(t, tracer, branchSpan(2))
		assert.Empty(t, sem, "every LLM semaphore slot must be released")
	})

	t.Run("every agent panics", func(t *testing.T) {
		o, logs, _, sem := observedOrchestrator(2)
		register(o, "boom-a", &panickingLLM{limiter: limiter})
		register(o, "boom-b", &panickingLLM{limiter: limiter})

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		result, err := run(ctx, o, []string{"boom-a", "boom-b"})

		require.Error(t, err, "a run whose agents all failed must fail")
		assert.Nil(t, result, "a failed run has no result")
		assert.Contains(t, err.Error(), allFailed, "the run ends as it does when every agent returns an error")
		var panicked *agentPanicError
		assert.ErrorAs(t, err, &panicked, "the typed failure stays reachable through the run's error")
		assert.Contains(t, err.Error(), "agent boom-a panicked", "the error names the first agent")
		assert.Contains(t, err.Error(), "agent boom-b panicked", "the error names the second agent")
		requireNoPanicValue(t, "the run's error", err.Error())
		assert.Len(t, panicEntries(logs), 2, "each panic is logged once")
		assert.Empty(t, sem, "every LLM semaphore slot must be released")
	})

	if limiter != nil {
		// Behind the limiter a cancelled caller leaves Do with its context's
		// error before the call panics, so the agent fails with that error.
		// pkg/llm's TestRateLimiterCallPanicAfterTheCallerLeft covers it.
		return
	}

	t.Run("an agent panics while the context is being cancelled", func(t *testing.T) {
		o, logs, _, sem := observedOrchestrator(3)
		boom := &panickingLLM{afterCancel: true, entered: make(chan struct{})}
		never := make(chan struct{})
		register(o, "held-a", &heldLLM{response: "never sent", release: never})
		register(o, "boom", boom)
		register(o, "held-b", &heldLLM{response: "never sent", release: never})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			<-boom.entered
			cancel()
		}()

		type outcome struct {
			result *loomv1.WorkflowResult
			err    error
		}
		done := make(chan outcome, 1)
		go func() {
			result, err := run(ctx, o, []string{"held-a", "boom", "held-b"})
			done <- outcome{result, err}
		}()

		select {
		case got := <-done:
			// The executor returns only after every branch goroutine has
			// finished, so returning at all shows none is left waiting.
			require.Error(t, got.err, "a cancelled run whose agents all failed must fail")
			assert.Contains(t, got.err.Error(), "agent boom panicked", "the panicking agent is named")
			assert.Contains(t, got.err.Error(), context.Canceled.Error(), "the cancelled agents report the cancellation")
			requireNoPanicValue(t, "the run's error", got.err.Error())
		case <-time.After(30 * time.Second):
			t.Fatal("the run did not return after the cancel: a branch is still waiting")
		}
		requireOnePanicReport(t, logs, map[string]string{"agent_id": "boom"})
		assert.Empty(t, sem, "every LLM semaphore slot must be released")
	})
}

// fanOutGoexitCases are the cases shared by the parallel and the fork-join
// executor for an agent whose goroutine ends through runtime.Goexit. The
// goroutine returns nothing and recover does not see it; the agent must
// still have a failed result, as for any failed agent.
func fanOutGoexitCases(t *testing.T, run fanOutRun, branchSpan func(branch int) string, allFailed string) {
	t.Helper()

	for _, limiterOn := range []bool{false, true} {
		t.Run(fmt.Sprintf("one agent ends its goroutine and the others finish/limiter on=%t", limiterOn), func(t *testing.T) {
			var limiter *llm.RateLimiter
			if limiterOn {
				limiter = testRateLimiter(t)
			}
			o, logs, tracer, sem := observedOrchestrator(1)
			o.RegisterAgent("first", createMockAgent(t, "first", newMockLLMProvider("output of first")))
			o.RegisterAgent("gone", createMockAgent(t, "gone", &goexitLLM{limiter: limiter}))
			o.RegisterAgent("last", createMockAgent(t, "last", newMockLLMProvider("output of last")))

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			result, err := run(ctx, o, []string{"first", "gone", "last"})

			require.NoError(t, err, "one failed agent out of three must not fail the run")
			require.Len(t, result.AgentResults, 3, "every agent keeps its slot")
			assert.Equal(t, "output of first", result.AgentResults[0].Output, "agent before the ended one")
			assert.Equal(t, "output of last", result.AgentResults[2].Output, "agent after the ended one")

			failed := result.AgentResults[1]
			require.NotNil(t, failed, "the agent whose goroutine ended must have a result")
			assert.Equal(t, "gone", failed.AgentId, "the failed result names its agent")
			assert.Contains(t, failed.Metadata["error"], "agent gone ended without a result", "the failure says the agent ended without a result")
			assert.Contains(t, failed.Output, "agent gone ended without a result", "the failed result's output is the error text")
			assert.Contains(t, result.MergedOutput, "output of last", "the merge still has the other agents")

			requireOneGoexitReport(t, logs, "gone")
			requireGoexitSpan(t, tracer, branchSpan(2))
			assert.Empty(t, sem, "every LLM semaphore slot must be released")
		})
	}

	t.Run("every agent ends its goroutine", func(t *testing.T) {
		o, logs, _, sem := observedOrchestrator(2)
		o.RegisterAgent("gone-a", createMockAgent(t, "gone-a", &goexitLLM{}))
		o.RegisterAgent("gone-b", createMockAgent(t, "gone-b", &goexitLLM{}))

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		result, err := run(ctx, o, []string{"gone-a", "gone-b"})

		require.Error(t, err, "a run whose agents all failed must fail")
		assert.Nil(t, result, "a failed run has no result")
		assert.Contains(t, err.Error(), allFailed, "the run ends as it does when every agent returns an error")
		assert.Contains(t, err.Error(), "agent gone-a ended without a result", "the error names the first agent")
		assert.Contains(t, err.Error(), "agent gone-b ended without a result", "the error names the second agent")
		assert.Len(t, goexitEntries(logs), 2, "each ended goroutine is logged once")
		assert.Empty(t, sem, "every LLM semaphore slot must be released")
	})
}

// A task of a parallel run whose goroutine ends through runtime.Goexit is a
// failed task. Before, its result slot stayed nil and the merge panicked.
func TestParallelAgentGoexitIsThatTasksFailure(t *testing.T) {
	t.Parallel()
	if !inPanicChild(t) {
		return
	}
	run := func(ctx context.Context, o *Orchestrator, ids []string) (*loomv1.WorkflowResult, error) {
		b := o.Parallel()
		for _, id := range ids {
			b = b.WithTaskByID(id, "task for "+id)
		}
		return b.WithMergeStrategy(loomv1.MergeStrategy_CONCATENATE).Execute(ctx)
	}
	fanOutGoexitCases(t, run, func(n int) string { return fmt.Sprintf("parallel.task.%d", n) }, "all tasks failed")
}

// A branch of a fork-join run whose goroutine ends through runtime.Goexit is
// a failed branch.
func TestForkJoinAgentGoexitIsThatBranchsFailure(t *testing.T) {
	t.Parallel()
	if !inPanicChild(t) {
		return
	}
	run := func(ctx context.Context, o *Orchestrator, ids []string) (*loomv1.WorkflowResult, error) {
		return o.Fork("analyze").WithAgentIDs(ids...).Join(loomv1.MergeStrategy_CONCATENATE).Execute(ctx)
	}
	fanOutGoexitCases(t, run, func(n int) string { return fmt.Sprintf("fork_join.branch.%d", n) }, "all agents failed")
}

// A voter whose goroutine ends through runtime.Goexit fails the vote, as any
// failed voter does. Before, the swarm decided with one vote fewer.
func TestSwarmAgentGoexitFailsTheVote(t *testing.T) {
	t.Parallel()
	if !inPanicChild(t) {
		return
	}
	const vote = "VOTE: yes\nCONFIDENCE: 0.9\nREASONING: scripted"
	o, logs, tracer, _ := observedOrchestrator(0)
	o.RegisterAgent("first", createMockAgent(t, "first", newMockLLMProvider(vote)))
	o.RegisterAgent("gone", createMockAgent(t, "gone", &goexitLLM{}))
	o.RegisterAgent("last", createMockAgent(t, "last", newMockLLMProvider(vote)))
	pattern := &loomv1.SwarmPattern{
		Question: "Ship it?",
		AgentIds: []string{"first", "gone", "last"},
		Strategy: loomv1.VotingStrategy_MAJORITY,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	result, err := NewSwarmExecutor(o, pattern, "swarm-goexit").Execute(ctx)

	require.Error(t, err, "a voter that ended without a vote fails the vote; got a decision from %d results", len(result.GetAgentResults()))
	assert.Nil(t, result, "a failed vote has no result")
	assert.Contains(t, err.Error(), "voting execution failed", "the run ends as it does when a voter returns an error")
	assert.Contains(t, err.Error(), "agent gone ended without a result", "the error says the agent ended without a result")
	requireOneGoexitReport(t, logs, "gone")
	requireGoexitSpan(t, tracer, "swarm.vote.2")
}

// A panic in one task of a parallel run is that task's failure.
func TestParallelAgentPanicIsThatTasksFailure(t *testing.T) {
	t.Parallel()
	if !inPanicChild(t) {
		return
	}
	run := func(ctx context.Context, o *Orchestrator, ids []string) (*loomv1.WorkflowResult, error) {
		b := o.Parallel()
		for _, id := range ids {
			b = b.WithTaskByID(id, "task for "+id)
		}
		return b.WithMergeStrategy(loomv1.MergeStrategy_CONCATENATE).Execute(ctx)
	}
	fanOutPanicCases(t, run, func(n int) string { return fmt.Sprintf("parallel.task.%d", n) }, "all tasks failed", nil)
}

// With the LLM rate limiter on, the provider call runs on the limiter's
// goroutine. A parallel run must end the same way as with the limiter off.
func TestParallelAgentPanicBehindTheRateLimiterIsThatTasksFailure(t *testing.T) {
	t.Parallel()
	if !inPanicChild(t) {
		return
	}
	run := func(ctx context.Context, o *Orchestrator, ids []string) (*loomv1.WorkflowResult, error) {
		b := o.Parallel()
		for _, id := range ids {
			b = b.WithTaskByID(id, "task for "+id)
		}
		return b.WithMergeStrategy(loomv1.MergeStrategy_CONCATENATE).Execute(ctx)
	}
	fanOutPanicCases(t, run, func(n int) string { return fmt.Sprintf("parallel.task.%d", n) }, "all tasks failed", testRateLimiter(t))
}

// A pipeline runs its agents on the caller's goroutine and does not recover
// their panics: the caller does. That must hold with the LLM rate limiter on
// as it does with it off, with the same panic value.
func TestPipelineAgentPanicReachesTheCallerWithTheRateLimiterOnOrOff(t *testing.T) {
	t.Parallel()
	if !inPanicChild(t) {
		return
	}
	for _, limiterOn := range []bool{false, true} {
		t.Run(fmt.Sprintf("limiter on=%t", limiterOn), func(t *testing.T) {
			var limiter *llm.RateLimiter
			if limiterOn {
				limiter = testRateLimiter(t)
			}
			o, logs, _, _ := observedOrchestrator(0)
			boom := &panickingLLM{limiter: limiter}
			o.RegisterAgent("boom", createMockAgent(t, "boom", boom))
			pattern := &loomv1.PipelinePattern{
				InitialPrompt: "start",
				Stages:        []*loomv1.PipelineStage{{AgentId: "boom", PromptTemplate: "do the work"}},
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()

			var result *loomv1.WorkflowResult
			var err error
			var recovered interface{}
			func() {
				defer func() { recovered = recover() }()
				result, err = NewPipelineExecutor(o, pattern, "pipeline-panic").Execute(ctx)
			}()

			require.NotNil(t, recovered, "the panic must reach the caller's goroutine, not come back as (%v, %v)", result, err)
			assert.Equal(t, scriptedPanicValue, recovered, "the caller recovers the value the provider panicked with")
			assert.Equal(t, int32(1), boom.calls.Load(), "the agent does not call a provider that panicked again")
			assert.Empty(t, panicEntries(logs), "a sequential pattern leaves the panic to its caller")
		})
	}
}

// A panic in one branch of a fork-join run is that branch's failure.
func TestForkJoinAgentPanicIsThatBranchsFailure(t *testing.T) {
	t.Parallel()
	if !inPanicChild(t) {
		return
	}
	run := func(ctx context.Context, o *Orchestrator, ids []string) (*loomv1.WorkflowResult, error) {
		return o.Fork("analyze").WithAgentIDs(ids...).Join(loomv1.MergeStrategy_CONCATENATE).Execute(ctx)
	}
	fanOutPanicCases(t, run, func(n int) string { return fmt.Sprintf("fork_join.branch.%d", n) }, "all agents failed", nil)
}

// A swarm's independent vote fails when one voter fails. A voter that panics
// is such a failure; the other voters still finish.
func TestSwarmAgentPanicFailsTheVote(t *testing.T) {
	t.Parallel()
	if !inPanicChild(t) {
		return
	}
	const vote = "VOTE: yes\nCONFIDENCE: 0.9\nREASONING: scripted"

	t.Run("one voter panics", func(t *testing.T) {
		o, logs, tracer, _ := observedOrchestrator(0)
		o.RegisterAgent("first", createMockAgent(t, "first", newMockLLMProvider(vote)))
		o.RegisterAgent("boom", createMockAgent(t, "boom", &panickingLLM{}))
		o.RegisterAgent("last", createMockAgent(t, "last", newMockLLMProvider(vote)))
		pattern := &loomv1.SwarmPattern{
			Question: "Ship it?",
			AgentIds: []string{"first", "boom", "last"},
			Strategy: loomv1.VotingStrategy_MAJORITY,
		}

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		result, err := NewSwarmExecutor(o, pattern, "swarm-panic").Execute(ctx)

		require.Error(t, err, "a failed voter fails the vote")
		assert.Nil(t, result, "a failed vote has no result")
		assert.Contains(t, err.Error(), "voting execution failed", "the run ends as it does when a voter returns an error")
		var panicked *agentPanicError
		assert.ErrorAs(t, err, &panicked, "the typed failure stays reachable through the run's error")
		assert.Contains(t, err.Error(), "agent boom panicked", "the error says a panic happened and names the agent")
		requireNoPanicValue(t, "the run's error", err.Error())
		requireOnePanicReport(t, logs, map[string]string{"agent_id": "boom"})
		requirePanicSpan(t, tracer, "swarm.vote.2")
		assert.Len(t, tracer.GetSpansByName("swarm.vote.1"), 1, "the first voter finished")
		assert.Len(t, tracer.GetSpansByName("swarm.vote.3"), 1, "the last voter finished")
	})

	t.Run("a voter panics while the context is being cancelled", func(t *testing.T) {
		o, logs, _, _ := observedOrchestrator(0)
		boom := &panickingLLM{afterCancel: true, entered: make(chan struct{})}
		o.RegisterAgent("held", createMockAgent(t, "held", &heldLLM{response: vote, release: make(chan struct{})}))
		o.RegisterAgent("boom", createMockAgent(t, "boom", boom))
		pattern := &loomv1.SwarmPattern{
			Question: "Ship it?",
			AgentIds: []string{"held", "boom"},
			Strategy: loomv1.VotingStrategy_MAJORITY,
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			<-boom.entered
			cancel()
		}()

		done := make(chan error, 1)
		go func() {
			_, err := NewSwarmExecutor(o, pattern, "swarm-panic-cancel").Execute(ctx)
			done <- err
		}()

		select {
		case err := <-done:
			require.Error(t, err, "a cancelled vote fails")
			requireNoPanicValue(t, "the run's error", err.Error())
		case <-time.After(30 * time.Second):
			t.Fatal("the vote did not return after the cancel: a voter is still waiting")
		}
		requireOnePanicReport(t, logs, map[string]string{"agent_id": "boom"})
	})
}

// The iterative pipeline's restart listener runs on its own goroutine for the
// whole run. A panic there ends the listener only: the run goes on without
// restart coordination, as it does when the subscription fails.
func TestIterativeRestartListenerPanicEndsOnlyTheListener(t *testing.T) {
	t.Parallel()
	if !inPanicChild(t) {
		return
	}
	const topic = "workflow.restart.panic-test"

	// setup starts a one-stage iterative run whose stage waits for release,
	// and returns once the listener is subscribed.
	setup := func(t *testing.T, opts ...zap.Option) (bus *communication.MessageBus, logs *observer.ObservedLogs, release chan struct{}, done chan error) {
		t.Helper()
		o, logs, _, _ := observedOrchestrator(0, opts...)
		bus = communication.NewMessageBus(communication.NewMemoryStore(5*time.Minute), nil, observability.NewNoOpTracer(), zap.NewNop())
		release = make(chan struct{})
		o.RegisterAgent("stage1", createMockAgent(t, "stage1", &heldLLM{response: "stage output", release: release}))
		pattern := &loomv1.IterativeWorkflowPattern{
			Pipeline: &loomv1.PipelinePattern{
				InitialPrompt: "start",
				Stages:        []*loomv1.PipelineStage{{AgentId: "stage1", PromptTemplate: "do the work"}},
			},
			MaxIterations: 2,
			RestartPolicy: &loomv1.RestartPolicy{Enabled: true},
			RestartTopic:  topic,
		}
		done = make(chan error, 1)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		t.Cleanup(cancel)
		go func() {
			_, err := NewIterativePipelineExecutor(o, pattern, bus, "iterative-panic").Execute(ctx)
			done <- err
		}()
		require.Eventually(t, func() bool {
			return len(bus.GetSubscriptionsByAgent("workflow-orchestrator")) == 1
		}, 10*time.Second, 5*time.Millisecond, "the restart listener must subscribe")
		return bus, logs, release, done
	}

	finish := func(t *testing.T, release chan struct{}, done chan error) {
		t.Helper()
		close(release)
		select {
		case err := <-done:
			require.NoError(t, err, "the run must finish without its restart listener")
		case <-time.After(30 * time.Second):
			t.Fatal("the run did not finish: it is waiting for its restart listener")
		}
	}

	t.Run("a host log hook panics in the listener", func(t *testing.T) {
		// The listener logs a restart request it cannot decode. The hook
		// stands for any host code the listener calls (logger, bus, tracer).
		const undecodable = "Failed to decode restart request"
		hookFired := make(chan struct{})
		var once sync.Once
		hook := zap.Hooks(func(e zapcore.Entry) error {
			if e.Message == undecodable {
				once.Do(func() { close(hookFired) })
				panic(scriptedPanicValue)
			}
			return nil
		})
		bus, logs, release, done := setup(t, hook)

		_, _, err := bus.Publish(context.Background(), topic, &loomv1.BusMessage{
			Id:        "not-a-restart-request",
			Topic:     topic,
			FromAgent: "stage1",
			Payload:   &loomv1.MessagePayload{Data: &loomv1.MessagePayload_Value{Value: []byte("{not json")}},
		})
		require.NoError(t, err, "publishing the undecodable request")
		select {
		case <-hookFired:
		case <-time.After(10 * time.Second):
			t.Fatal("the listener did not reach the panicking hook; the test would prove nothing")
		}

		finish(t, release, done)

		reports := panicEntries(logs)
		require.Len(t, reports, 1, "the listener's panic must be logged exactly once")
		assert.Equal(t, zapcore.ErrorLevel, reports[0].Level, "a panic is logged at error level")
		fields := reports[0].ContextMap()
		assert.Equal(t, "iterative-panic", fields["workflow_id"], "the report names the run")
		assert.Contains(t, fields["panic"], panicValueMarker, "the log keeps the panic value for the operator")
		assert.NotContains(t, fmt.Sprint(fields), panicValueToken, "a credential in the panic value must not reach the log")
		assert.Contains(t, fields["stack"], "subscribeToRestarts", "the stack must be the listener's")
		assert.Empty(t, bus.GetSubscriptionsByAgent("workflow-orchestrator"), "the listener's subscription must be removed")
	})

	t.Run("the bus closes the listener's channel", func(t *testing.T) {
		// Seen on Windows CI: a closed subscription channel yields a nil
		// message, which the listener dereferenced. Only survival is checked
		// here, so the case stays valid when the listener handles a closed
		// channel without panicking.
		bus, _, release, done := setup(t)
		require.NoError(t, bus.Close(), "closing the bus")
		finish(t, release, done)
	})
}
