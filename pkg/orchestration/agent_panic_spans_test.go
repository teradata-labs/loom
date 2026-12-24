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
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/observability"
	"go.uber.org/zap"
)

// spanLedger is a tracer that keeps account of every span: which were
// started and never ended, and which were ended more than once. MockTracer
// alone shows only the spans that ended.
type spanLedger struct {
	*observability.MockTracer
	mu   sync.Mutex
	open map[*observability.Span]struct{}
	ends map[*observability.Span]int
}

func newSpanLedger() *spanLedger {
	return &spanLedger{
		MockTracer: observability.NewMockTracer(),
		open:       make(map[*observability.Span]struct{}),
		ends:       make(map[*observability.Span]int),
	}
}

func (l *spanLedger) StartSpan(ctx context.Context, name string, opts ...observability.SpanOption) (context.Context, *observability.Span) {
	ctx, span := l.MockTracer.StartSpan(ctx, name, opts...)
	l.mu.Lock()
	l.open[span] = struct{}{}
	l.mu.Unlock()
	return ctx, span
}

func (l *spanLedger) EndSpan(span *observability.Span) {
	if span != nil {
		l.mu.Lock()
		delete(l.open, span)
		l.ends[span]++
		l.mu.Unlock()
	}
	l.MockTracer.EndSpan(span)
}

// openSpans returns the names of the spans that were started and not ended.
func (l *spanLedger) openSpans() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	names := make([]string, 0, len(l.open))
	for span := range l.open {
		names = append(names, span.Name)
	}
	sort.Strings(names)
	return names
}

// endedTwice returns the names of the spans that were ended more than once.
func (l *spanLedger) endedTwice() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var names []string
	for span, n := range l.ends {
		if n > 1 {
			names = append(names, span.Name)
		}
	}
	sort.Strings(names)
	return names
}

// ledgerOrchestrator returns an orchestrator that traces to a span ledger.
func ledgerOrchestrator() (*Orchestrator, *spanLedger) {
	ledger := newSpanLedger()
	return NewOrchestrator(Config{Logger: zap.NewNop(), Tracer: ledger}), ledger
}

// ledgerAgent is createMockAgent with the agent's own spans in the ledger
// too, so the account covers what the agent opens during its turn.
func ledgerAgent(name string, llm agent.LLMProvider, ledger *spanLedger) *agent.Agent {
	cfg := agent.DefaultConfig()
	cfg.PatternConfig = agent.DefaultPatternConfig()
	cfg.PatternConfig.UseLLMClassifier = false
	return agent.NewAgent(&mockBackend{}, llm, agent.WithName(name), agent.WithConfig(cfg), agent.WithTracer(ledger))
}

// A run goes on after one of its agents panicked, and its trace is exported
// like any other. Every span opened for the panicked agent, by the executor
// or by the agent itself, must have ended: a span that never ends never
// reaches the trace backend.
func TestAgentPanicLeavesNoSpanOpen(t *testing.T) {
	t.Parallel()
	if !inPanicChild(t) {
		return
	}
	const vote = "VOTE: yes\nCONFIDENCE: 0.9\nREASONING: scripted"

	tests := []struct {
		name      string
		innerSpan string // the span the executor opens around the panicking agent's chat
		response  string // what the agents that do not panic answer
		run       func(ctx context.Context, o *Orchestrator, ids []string) error
	}{
		{
			name:      "parallel",
			innerSpan: "parallel.agent.boom",
			response:  "output",
			run: func(ctx context.Context, o *Orchestrator, ids []string) error {
				b := o.Parallel()
				for _, id := range ids {
					b = b.WithTaskByID(id, "task for "+id)
				}
				_, err := b.WithMergeStrategy(loomv1.MergeStrategy_CONCATENATE).Execute(ctx)
				return err
			},
		},
		{
			name:      "fork-join",
			innerSpan: "fork_join.agent.boom",
			response:  "output",
			run: func(ctx context.Context, o *Orchestrator, ids []string) error {
				_, err := o.Fork("analyze").WithAgentIDs(ids...).Join(loomv1.MergeStrategy_CONCATENATE).Execute(ctx)
				return err
			},
		},
		{
			name:      "swarm with independent votes",
			innerSpan: "swarm.agent.boom",
			response:  vote,
			run: func(ctx context.Context, o *Orchestrator, ids []string) error {
				pattern := &loomv1.SwarmPattern{Question: "Ship it?", AgentIds: ids, Strategy: loomv1.VotingStrategy_MAJORITY}
				_, err := NewSwarmExecutor(o, pattern, "swarm-spans").Execute(ctx)
				if err == nil {
					return fmt.Errorf("a swarm with a panicked voter must fail")
				}
				return nil
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o, ledger := ledgerOrchestrator()
			o.RegisterAgent("first", ledgerAgent("first", newMockLLMProvider(tt.response), ledger))
			o.RegisterAgent("boom", ledgerAgent("boom", &panickingLLM{}, ledger))
			o.RegisterAgent("last", ledgerAgent("last", newMockLLMProvider(tt.response), ledger))

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			require.NoError(t, tt.run(ctx, o, []string{"first", "boom", "last"}), "the run must end as it does for a failed agent")

			assert.Empty(t, ledger.openSpans(), "no span may be left open after the run")
			assert.Empty(t, ledger.endedTwice(), "no span may be ended more than once")
			assert.Len(t, ledger.GetSpansByName(tt.innerSpan), 1, "the span around the panicked agent's chat must end once")
		})
	}
}

// With share_votes the swarm runs its voters on the caller's goroutine, and a
// voter's panic reaches the caller. The span around the voter's chat ends on
// that exit too.
func TestSwarmSharedVotePanicEndsTheVotersSpan(t *testing.T) {
	t.Parallel()
	if !inPanicChild(t) {
		return
	}
	o, ledger := ledgerOrchestrator()
	o.RegisterAgent("boom", createMockAgent(t, "boom", &panickingLLM{}))
	pattern := &loomv1.SwarmPattern{
		Question:   "Ship it?",
		AgentIds:   []string{"boom"},
		Strategy:   loomv1.VotingStrategy_MAJORITY,
		ShareVotes: true,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var recovered interface{}
	func() {
		defer func() { recovered = recover() }()
		_, _ = NewSwarmExecutor(o, pattern, "swarm-shared-spans").Execute(ctx)
	}()

	require.Equal(t, scriptedPanicValue, recovered, "a sequential vote leaves the panic to its caller")
	assert.Len(t, ledger.GetSpansByName("swarm.agent.boom"), 1, "the span around the panicked voter's chat must end once")
	assert.NotContains(t, ledger.openSpans(), "swarm.agent.boom", "the span around the panicked voter's chat must not stay open")
}
