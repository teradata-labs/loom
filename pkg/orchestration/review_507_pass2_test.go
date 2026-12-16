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
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
)

// dismiss("*") ends the conversations this run opened for its seats, and no
// other. A seat "dev" keyed by a suite and a seat "dev-lead" both run. The
// conversation r1-dev-x belongs to another run, whose id is r1-dev, and its
// seat x. Its id begins with the keyed seat's base "r1-dev-", so a match on
// that prefix ended it too.
func TestDismissAllMatchesTheRunsOwnSeatsExactly(t *testing.T) {
	t.Parallel()
	store := machineStore(t)
	dev := machineAgent(t, "dev", store, &hearingLLM{})
	lead := machineAgent(t, "dev-lead", store, &hearingLLM{})
	orch := NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zaptest.NewLogger(t), Tracer: observability.NewNoOpTracer()})
	orch.RegisterAgent("dev", dev)
	orch.RegisterAgent("dev-lead", lead)

	ctx := context.Background()
	require.NotNil(t, dev.CreateSession(ctx, "r1-dev-x", "r1-dev-x"), "open the other run's conversation")

	p := wrap(&loomv1.StateMachinePattern{EntryState: "DEV", States: map[string]*loomv1.WorkflowState{
		"DEV": {
			Body:  &loomv1.WorkflowState_Agent{Agent: &loomv1.AgentState{AgentId: "dev", SessionKeySuffix: "{suite}"}},
			Route: map[string]*loomv1.Transition{"done": to("LEAD")},
		},
		"LEAD": {
			Body: &loomv1.WorkflowState_Agent{Agent: &loomv1.AgentState{AgentId: "dev-lead"}},
			Route: map[string]*loomv1.Transition{"done": {
				Target: &loomv1.Transition_NextState{NextState: "END"}, Dismiss: []string{DismissAll},
			}},
		},
		"END": {Terminal: true},
	}})
	p.WorkflowId = "r1"

	_, err := orch.ExecutePattern(WithRunVars(ctx, map[string]string{"suite": "unit"}), p)
	require.NoError(t, err, "the run must finish")

	left := map[string]bool{}
	for _, s := range dev.ListSessions() {
		left[s.ID] = true
	}
	for _, s := range lead.ListSessions() {
		left[s.ID] = true
	}
	assert.False(t, left["r1-dev-unit"], "the run's keyed seat must be ended")
	assert.False(t, left["r1-dev-lead"], "the run's dev-lead seat must be ended")
	assert.True(t, left["r1-dev-x"], "a conversation of run r1-dev was ended by run r1")
}

// A list a seat writes as a JSON array of strings is read as those items. A
// seat writes a list this way most often, and the list state ran children
// named `["alpha"` and `"beta"]`.
func TestListState_AJSONArrayOfStringsIsReadAsItsItems(t *testing.T) {
	t.Parallel()
	tools := newListTools(`{"signal": "listed", "repos": ["alpha", "beta"]}`)
	runList(t, tools, listPattern(false))

	assert.Equal(t, []string{"alpha", "beta"}, tools.ran, "the children must be named by the array's strings")
}

// A list with an entry the engine cannot use stops the list state. It does
// not drop the entry and report the set as finished.
func TestListState_AnEntryWithNoItemStopsTheState(t *testing.T) {
	t.Parallel()
	tools := newListTools(`{"signal": "listed", "repos": [{"item": "alpha"}, {"name": "beta"}]}`)
	orch := NewOrchestrator(Config{
		PatternPolicy: PatternPolicy{Operator: true},
		Logger:        zaptest.NewLogger(t),
		Tracer:        observability.NewNoOpTracer(),
		ToolExecutor:  tools,
	})
	_, err := orch.ExecutePattern(context.Background(), listPattern(false))
	require.Error(t, err, "a list with an unusable entry must not run to done")
	assert.Empty(t, tools.ran, "no child may run from a list the engine could not read whole")
	assert.Empty(t, tools.judged, "the state after the list must not run as if the set finished")
}

// parseList reads the two list forms the proto names, and a JSON array of
// strings. It refuses what it cannot read whole.
func TestParseList_ReadsEveryFormAndRefusesWhatItCannotUse(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		raw     string
		want    []string
		wantErr string
	}{
		{name: "comma list", raw: "a, b", want: []string{"a", "b"}},
		{name: "array of strings", raw: `["a","b"]`, want: []string{"a", "b"}},
		{name: "array of objects", raw: `[{"item":"a"},{"item":"b","dir":"x"}]`, want: []string{"a", "b"}},
		{name: "mixed array", raw: `["a",{"item":"b"}]`, want: []string{"a", "b"}},
		{name: "empty", raw: "", want: nil},
		{name: "empty array", raw: "[]", want: []string{}},
		{name: "object with no item", raw: `[{"item":"a"},{"name":"b"}]`, wantErr: `entry 2: the entry has no "item"`},
		{name: "empty string entry", raw: `["a"," "]`, wantErr: "entry 2: the item is empty"},
		{name: "number entry", raw: `["a",7]`, wantErr: "entry 2: an entry is a string or an object"},
		{name: "null entry", raw: `["a",null]`, wantErr: "entry 2: an entry is a string or an object"},
		{name: "not JSON", raw: `["a", b`, wantErr: "is not a JSON array"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := parseList(tc.raw)
			if tc.wantErr != "" {
				require.Error(t, err, "parseList(%q) must refuse", tc.raw)
				assert.ErrorContains(t, err, tc.wantErr, "the refusal must say what is wrong")
				assert.Nil(t, got, "a refused list gives no entries")
				return
			}
			require.NoError(t, err, "parseList(%q)", tc.raw)
			items := []string{}
			for _, en := range got {
				items = append(items, en.Item)
			}
			if tc.want == nil {
				assert.Empty(t, got, "an empty list has no entries")
				return
			}
			assert.Equal(t, tc.want, items, "the items of %q", tc.raw)
		})
	}
}

// varsKeeper keeps every vars map it is handed and reads them from another
// goroutine while the walk goes on, as a host's store may.
type varsKeeper struct {
	wg      sync.WaitGroup
	mu      sync.Mutex
	handled int
}

func (k *varsKeeper) keep(vars map[string]string) {
	k.mu.Lock()
	k.handled++
	k.mu.Unlock()
	k.wg.Add(1)
	go func() {
		defer k.wg.Done()
		for i := 0; i < 50; i++ {
			for key, v := range vars {
				_, _ = key, v
			}
			time.Sleep(time.Millisecond)
		}
	}()
}

func (k *varsKeeper) ChildStarted(context.Context, string, string, *loomv1.WorkflowPattern) {}
func (k *varsKeeper) Transitioned(_ context.Context, _, _, _, _ string, vars map[string]string, _ float64) {
	k.keep(vars)
}
func (k *varsKeeper) ChildEnded(_ context.Context, _, _, _, _ string, vars map[string]string) {
	k.keep(vars)
}

// An observer may keep the vars it is handed: each call gets its own copy,
// so the walk's later writes do not race with the observer's reads. Run with
// -race; the race detector fails the test on the live map.
func TestARunObserverMayKeepTheVarsItIsHanded(t *testing.T) {
	t.Parallel()
	keeper := &varsKeeper{}
	tools := newListTools(`{"signal": "listed", "repos": "alpha,beta,gamma"}`)
	p := listPattern(false)
	p.GetStateMachine().States["FAN"].GetDelegate().MaxParallel = 2
	orch := NewOrchestrator(Config{
		PatternPolicy: PatternPolicy{Operator: true},
		Logger:        zaptest.NewLogger(t),
		Tracer:        observability.NewNoOpTracer(),
		ToolExecutor:  tools,
		RunObserver:   keeper,
	})
	_, err := orch.ExecutePattern(context.Background(), p)
	require.NoError(t, err, "the run must finish")
	keeper.wg.Wait()
	keeper.mu.Lock()
	defer keeper.mu.Unlock()
	assert.Greater(t, keeper.handled, 3, "the observer must hear the moves and the children's ends")
}

// overlapTools orders two runs with one id, step by step. Each run lists one
// item, alpha; alpha's child walks PREP, REVIEW, CHECK. The first run's
// REVIEW waits for reviewGo and its CHECK waits for checkGo. The second
// run's list waits for listGo. inReview, listing and inCheck say that a run
// has come that far.
type overlapTools struct {
	mu                         sync.Mutex
	calls                      map[string]int
	reviewGo, listGo, checkGo  chan struct{}
	inReview, listing, inCheck chan struct{}
}

func newOverlapTools() *overlapTools {
	return &overlapTools{
		calls:    map[string]int{},
		reviewGo: make(chan struct{}), listGo: make(chan struct{}), checkGo: make(chan struct{}),
		inReview: make(chan struct{}), listing: make(chan struct{}), inCheck: make(chan struct{}),
	}
}

func (o *overlapTools) Execute(_ context.Context, name string, _ map[string]interface{}) (*shuttle.Result, error) {
	o.mu.Lock()
	o.calls[name]++
	n := o.calls[name]
	o.mu.Unlock()
	switch name {
	case "list_repos":
		if n == 2 {
			close(o.listing)
			<-o.listGo
		}
		return &shuttle.Result{Success: true, Data: `{"signal": "listed", "repos": "alpha"}`}, nil
	case "review":
		if n == 1 {
			close(o.inReview)
			<-o.reviewGo
		}
	case "check":
		if n == 1 {
			close(o.inCheck)
			<-o.checkGo
		}
	}
	return &shuttle.Result{Success: true, Data: name + " done\nok"}, nil
}

// overlapPattern lists items and runs a child per item that walks PREP,
// REVIEW and CHECK.
func overlapPattern() *loomv1.WorkflowPattern {
	step := func(tool, next string) *loomv1.WorkflowState {
		return &loomv1.WorkflowState{
			Body:  &loomv1.WorkflowState_Tool{Tool: &loomv1.ToolState{Tool: tool}},
			Vocab: []string{"ok"},
			Route: map[string]*loomv1.Transition{"ok": to(next)},
		}
	}
	child := wrap(&loomv1.StateMachinePattern{EntryState: "PREP", States: map[string]*loomv1.WorkflowState{
		"PREP": step("prep", "REVIEW"), "REVIEW": step("review", "CHECK"), "CHECK": step("check", "CLEAR"),
		"CLEAR": {Terminal: true},
	}})
	p := fanPattern("")
	p.GetStateMachine().States["FAN"].GetDelegate().Workflow = child
	p.GetStateMachine().States["FAN"].GetDelegate().DirTemplate = ""
	return p
}

// Two runs with one workflow id on one orchestrator (the scheduler's RESUME
// mode, with skip_if_running off) each walk every step of every child. The
// second run's child must not take up the first run's child where the first
// one stands, which skips the steps before it.
func TestTwoRunsWithOneIDOnOneOrchestratorEachWalkTheirChildren(t *testing.T) {
	t.Parallel()
	tools := newOverlapTools()
	orch := NewOrchestrator(Config{
		PatternPolicy: PatternPolicy{Operator: true},
		Logger:        zaptest.NewLogger(t),
		Tracer:        observability.NewNoOpTracer(),
		ToolExecutor:  tools,
	})

	errs := make([]error, 2)
	var wg sync.WaitGroup
	run := func(i int) {
		defer wg.Done()
		_, errs[i] = orch.ExecutePattern(context.Background(), overlapPattern())
	}
	wg.Add(2)
	go run(0)
	<-tools.inReview // the first run's alpha is in REVIEW
	go run(1)
	<-tools.listing // the second run started fresh and is listing
	close(tools.reviewGo)
	<-tools.inCheck // the first run's alpha moved to CHECK
	close(tools.listGo)
	// The second run's alpha does not wait on the first run. Let it finish
	// before the first run's CHECK goes on.
	deadline := time.After(10 * time.Second)
	for {
		tools.mu.Lock()
		checks := tools.calls["check"]
		tools.mu.Unlock()
		if checks >= 2 {
			break
		}
		select {
		case <-deadline:
			t.Fatal("the second run's child did not reach CHECK")
		case <-time.After(5 * time.Millisecond):
		}
	}
	close(tools.checkGo)
	wg.Wait()

	require.NoError(t, errs[0], "the first run must finish")
	require.NoError(t, errs[1], "the second run must finish")
	tools.mu.Lock()
	defer tools.mu.Unlock()
	assert.Equal(t, 2, tools.calls["prep"], "each run's child must run PREP")
	assert.Equal(t, 2, tools.calls["review"], "each run's child must run REVIEW")
	assert.Equal(t, 2, tools.calls["check"], "each run's child must run CHECK")
}
