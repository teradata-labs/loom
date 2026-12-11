// Copyright 2026 Teradata
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package agent

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
)

// gatedFolding is foldingStream that stops inside its gateAt-th call until
// release is closed, so a test can change the world while a turn is in
// flight. reached is closed when the call arrives.
type gatedFolding struct {
	f       *foldingStream
	gateAt  int
	reached chan struct{}
	release chan struct{}

	mu sync.Mutex
	n  int
}

func (g *gatedFolding) Name() string  { return g.f.Name() }
func (g *gatedFolding) Model() string { return g.f.Model() }

func (g *gatedFolding) Chat(ctx context.Context, msgs []Message, tools []shuttle.Tool) (*LLMResponse, error) {
	g.mu.Lock()
	g.n++
	gate := g.n == g.gateAt
	g.mu.Unlock()
	if gate {
		close(g.reached)
		select {
		case <-g.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return g.f.Chat(ctx, msgs, tools)
}

// foldAsks counts the fold asks the model has received.
func (g *gatedFolding) foldAsks() int {
	g.f.mu.Lock()
	defer g.f.mu.Unlock()
	n := 0
	for _, isFold := range g.f.foldAt {
		if isFold {
			n++
		}
	}
	return n
}

// A hot reload of the agent file builds a new agent and puts it in the
// registry; it does not touch the agent a running turn holds. So a turn that
// started before the reload ends with the switch it started with, and the
// next turn, on the agent the registry now gives, has the new value.
func TestAutoFoldSwitch_AHotReloadDoesNotChangeATurnInFlight(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	tmpDir := t.TempDir()
	store, err := NewSessionStore(filepath.Join(tmpDir, "sessions.db"), observability.NewNoOpTracer())
	require.NoError(t, err, "the session store did not open")
	t.Cleanup(func() { _ = store.Close() })
	// The turn stops inside its third provider call, long before its first
	// fold, which the twelve-step job reaches near step eight.
	model := &gatedFolding{f: &foldingStream{steps: 12}, gateAt: 3, reached: make(chan struct{}), release: make(chan struct{})}
	registry, err := NewRegistry(RegistryConfig{
		ConfigDir:    tmpDir,
		DBPath:       filepath.Join(tmpDir, "registry.db"),
		LLMProvider:  model,
		SessionStore: store,
		Logger:       zap.NewNop(),
	})
	require.NoError(t, err, "the registry was not made")
	t.Cleanup(func() { _ = registry.Close() })

	config := createTestAgentConfig("inflight")
	config.Llm.MaxContextTokens = 12000
	config.Llm.ReservedOutputTokens = 2000
	config.Behavior = &loomv1.BehaviorConfig{
		MaxIterations:     10,
		MaxTurns:          200,
		MaxToolExecutions: 100,
		Patterns:          &loomv1.PatternConfig{Enabled: false, UseLlmClassifier: false},
	}
	agentsDir := filepath.Join(tmpDir, "agents")
	require.NoError(t, os.MkdirAll(agentsDir, 0o750), "the agents directory was not made")
	path := filepath.Join(agentsDir, "inflight.yaml")
	require.NoError(t, SaveAgentConfig(config, path), "the agent file did not save")
	require.NoError(t, registry.LoadAgents(ctx), "the registry did not load the agent file")

	step := &shuttle.MockTool{
		MockName: "step",
		MockExecute: func(context.Context, map[string]interface{}) (*shuttle.Result, error) {
			return &shuttle.Result{Success: true, Data: "ok"}, nil
		},
	}
	before, err := registry.CreateAgent(ctx, "inflight")
	require.NoError(t, err, "the registry did not build the agent")
	before.RegisterTool(step)
	require.False(t, before.autoFoldOff(), "the agent started with the fold off; the test needs it on")

	// The turn starts with the fold on and stops inside a provider call.
	type result struct {
		resp *Response
		err  error
	}
	done := make(chan result, 1)
	go func() {
		resp, err := before.Chat(ctx, "s-inflight", "do the long job")
		done <- result{resp, err}
	}()
	select {
	case <-model.reached:
	case <-ctx.Done():
		t.Fatal("the turn never reached its third provider call")
	}
	require.Zero(t, model.foldAsks(), "the turn folded before the reload; the test does not reach the case")

	// The agent file turns the fold off, and the registry reloads it.
	config.Memory.MemoryCompression = &loomv1.MemoryCompressionConfig{DisableAutoFold: true}
	require.NoError(t, SaveAgentConfig(config, path), "the agent file did not save")
	require.NoError(t, registry.ReloadAgent(ctx, "inflight"), "the hot reload failed")
	after, err := registry.GetAgent(ctx, "inflight")
	require.NoError(t, err, "the reloaded agent is not in the registry")
	require.NotSame(t, before, after, "the reload did not build a new agent")
	assert.True(t, after.autoFoldOff(), "the agent the registry gives after the reload")
	assert.False(t, before.autoFoldOff(), "the reload changed the agent that the turn in flight holds")

	// The turn in flight goes on with the value it started with: it folds.
	close(model.release)
	var first result
	select {
	case first = <-done:
	case <-ctx.Done():
		t.Fatal("the turn in flight never ended")
	}
	require.NoError(t, first.err, "the turn in flight failed")
	require.Equal(t, "final answer", first.resp.Content, "the turn in flight did not end with the model's answer")
	asksInFlight := model.foldAsks()
	assert.Positive(t, asksInFlight, "the turn that started with the fold on did not fold after the reload")
	assert.Contains(t, first.resp.Metadata, MetadataAutoCompaction, "the turn in flight reports no fold")

	// The next turn runs on the reloaded agent, on a session past the mark:
	// no fold is asked for.
	after.RegisterTool(step)
	growPastTheMark(t, after, "s-inflight")
	second, err := after.Chat(ctx, "s-inflight", "next")
	require.NoError(t, err, "the turn after the reload failed")
	assert.Equal(t, "final answer", second.Content, "the turn after the reload did not end with the model's answer")
	assert.Equal(t, asksInFlight, model.foldAsks(), "the turn after the reload asked for a fold")
	assert.NotContains(t, second.Metadata, MetadataAutoCompaction, "the turn after the reload reports a fold")
}
