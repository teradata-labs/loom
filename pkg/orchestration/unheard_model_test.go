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
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
)

// A model of the children that a delegate state holds.
//
// One state, FORK, runs a child for each item of a list, heldScript.atOnce
// at a time. A child runs PRE, then GATED, whose tool `confirm` is the side
// effect that must not happen twice, and then stops at GATED's gate. A
// script says everything else that happens to the run:
//
//   - The lists that LIST writes, one after the other: a subset or another
//     order of the items, an empty list, new items.
//   - Which children stop in PRE on a word nothing routes, the first time.
//     FORK routes such a stop to REPLAN, which sends the walk to LIST: the
//     list changes while other children are held at their gates.
//   - How often AGAIN sends the walk back to LIST after FORK ended.
//   - What a person does at each park: approve, revise or reject, on the
//     same orchestrator or on another one from the checkpoint as a file
//     holds it (a cold resume).
//
// runHeldScript walks the script and checks, at every park and at the end:
//
//  1. `confirm` has run for a child at most once for each time the engine
//     started that child from its entry, plus once for each REVISE of its
//     gate. A child that is held, taken up or reported is not started.
//  2. Every stop at a gate is put to a person exactly once, with the answer
//     the child stopped with. The one exception is a child that the run
//     still held when it ended, which the engine says in a warning.
//  3. The run ends only when every child of the last list is DONE, or when
//     the person rejected.
//
// The engine runs the children of one entry at the same time, so a script
// does not fix which of them stops first. The checks do not depend on it.
type heldScript struct {
	// name says what the script is for; a generated one names its seed.
	name string
	// atOnce is FORK's max_parallel.
	atOnce int32
	// lists is what LIST writes, call by call; the last one is written again
	// after that.
	lists [][]string
	// relists is how often AGAIN sends the walk back to LIST.
	relists int
	// stuck names the children that stop in PRE on an unrouted word the
	// first time PRE runs for them.
	stuck map[string]bool
	// answers is what the person does at each park, in order. After the
	// last one: approve, on the same orchestrator.
	answers []heldAnswer
}

// heldAnswer is one decision of the person.
type heldAnswer struct {
	action loomv1.GateAction
	// cold resumes on a new orchestrator, from the checkpoint written and
	// read again.
	cold bool
}

func (s heldScript) String() string {
	stuck := make([]string, 0, len(s.stuck))
	for item := range s.stuck {
		stuck = append(stuck, item)
	}
	sort.Strings(stuck)
	answers := make([]string, 0, len(s.answers))
	for _, a := range s.answers {
		word := strings.ToLower(strings.TrimPrefix(a.action.String(), "GATE_ACTION_"))
		if a.cold {
			word += "(cold)"
		}
		answers = append(answers, word)
	}
	return fmt.Sprintf("%s: max_parallel %d, lists %v, relists %d, stuck %v, answers %v",
		s.name, s.atOnce, s.lists, s.relists, stuck, answers)
}

// heldTools is the ToolExecutor of a heldScript. It counts every call by
// "<tool>:<item>".
type heldTools struct {
	script heldScript
	meet   *meeting
	mu     sync.Mutex
	calls  map[string]int
}

func (h *heldTools) Execute(ctx context.Context, name string, params map[string]interface{}) (*shuttle.Result, error) {
	item, _ := params["item"].(string)
	h.mu.Lock()
	h.calls[name+":"+item]++
	call := h.calls[name+":"+item]
	h.mu.Unlock()
	said := ""
	switch name {
	case "list":
		list := h.script.lists[min(call, len(h.script.lists))-1]
		body, err := json.Marshal(map[string]any{"signal": "listed", "items": append([]string{}, list...)})
		if err != nil {
			return nil, err
		}
		said = string(body)
	case "pre":
		said = "go"
		if call == 1 {
			// The children of the first entry are in PRE together, so that
			// as many of them stop in that entry as the script allows.
			h.meet.arrive(ctx)
			if h.script.stuck[item] {
				said = "the fixture for " + item + " is missing\nstuck"
			}
		}
	case "confirm":
		said = fmt.Sprintf("%s call %d\nconfirmed", item, call)
	case "replan":
		said = "relist"
	case "again":
		said = "finish"
		if call <= h.script.relists {
			said = "relist"
		}
	}
	return &shuttle.Result{Success: true, Data: said}, nil
}

func (h *heldTools) called(key string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.calls[key]
}

func (h *heldTools) confirmed() map[string]int {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := map[string]int{}
	for key, n := range h.calls {
		if item, ok := strings.CutPrefix(key, "confirm:"); ok {
			out[item] = n
		}
	}
	return out
}

// heldStarts counts, for each child, how often the engine started it from
// its entry (RunObserver.ChildStarted). A child that is taken up where it
// stopped, or resumed from a checkpoint, is not started.
type heldStarts struct {
	prefix string
	mu     sync.Mutex
	starts map[string]int
}

func (s *heldStarts) ChildStarted(_ context.Context, _, _ string, child *loomv1.WorkflowPattern) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.starts[strings.TrimPrefix(child.GetWorkflowId(), s.prefix)]++
}

func (s *heldStarts) Transitioned(context.Context, string, string, string, string, map[string]string, float64) {
}

func (s *heldStarts) ChildEnded(context.Context, string, string, string, string, map[string]string) {}

func (s *heldStarts) of(item string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.starts[item]
}

// heldMachine is the machine of the model: relisting, with room for the
// moves of a long script and for every REVISE a script can give one gate.
func heldMachine(id string, atOnce int32) *loomv1.WorkflowPattern {
	p := relisting(id, atOnce)
	sm := p.GetStateMachine()
	sm.MaxTransitions = 10000
	child := sm.GetStates()["FORK"].GetDelegate().GetWorkflow().GetStateMachine()
	child.GetStates()["GATED"].GetHitlGate().MaxRevisions = 1000
	return p
}

// runHeldScript walks s and returns what broke, or nil. It reports a broken
// check as an error and not through t, so that a caller can add the script
// and its seed.
func runHeldScript(t *testing.T, s heldScript) error {
	t.Helper()
	ctx := context.Background()
	const id = "model"
	first := 0
	if len(s.lists) > 0 {
		first = min(int(s.atOnce), len(s.lists[0]))
	}
	tools := &heldTools{script: s, meet: newMeeting(first), calls: map[string]int{}}
	starts := &heldStarts{prefix: id + "-FORK-", starts: map[string]int{}}
	core, logs := observer.New(zap.WarnLevel)
	host := func() *Orchestrator {
		return NewOrchestrator(Config{PatternPolicy: PatternPolicy{Operator: true}, Logger: zap.New(core),
			Tracer: observability.NewNoOpTracer(), ToolExecutor: tools, RunObserver: starts})
	}
	orch := host()

	revised := map[string]int{}
	reported := map[string]int{} // "<item> call <n>" -> times put to a person
	rejected := false
	// atMostOnce is check 1.
	atMostOnce := func(when string) error {
		for item, n := range tools.confirmed() {
			if allowed := starts.of(item) + revised[item]; n > allowed {
				return fmt.Errorf("%s: `confirm` ran %d times for %s, which the engine started %d times and a person revised %d times",
					when, n, item, starts.of(item), revised[item])
			}
		}
		return nil
	}

	result, err := orch.ExecutePattern(ctx, heldMachine(id, s.atOnce))
	for step := 0; err != nil; step++ {
		if step > 400 {
			return fmt.Errorf("the run parked more than 400 times")
		}
		var gone *GateRejected
		if errors.As(err, &gone) {
			if !rejected {
				return fmt.Errorf("park %d: the run was rejected, and no person rejected it: %w", step, err)
			}
			break
		}
		var parked *WorkflowSuspended
		if !errors.As(err, &parked) {
			return fmt.Errorf("park %d: the run failed: %w", step, err)
		}
		park := ParkOf(parked.Checkpoint)
		if park.Reason() != loomv1.SuspendReason_SUSPEND_REASON_GATE || park.Where() != "FORK › GATED" {
			return fmt.Errorf("park %d: the run parked at %s for %s; every park of the model is a child's gate", step+1, park.Where(), park.Reason())
		}
		item := strings.TrimPrefix(park.At.GetWorkflowId(), id+"-FORK-")
		shown := strings.TrimSuffix(strings.TrimSpace(park.At.GetPendingGate().GetStageOutput()), "\nconfirmed")
		when := fmt.Sprintf("park %d (%s, showing %q)", step+1, item, shown)
		if err := atMostOnce(when); err != nil {
			return err
		}
		// Check 2: the gate shows the answer of the child's last run of
		// `confirm`, and no stop is shown twice.
		if want := fmt.Sprintf("%s call %d", item, tools.called("confirm:"+item)); shown != want {
			return fmt.Errorf("%s: the gate does not show the answer the child stopped with, %q", when, want)
		}
		if reported[shown]++; reported[shown] > 1 {
			return fmt.Errorf("%s: this stop was put to a person before", when)
		}

		answer := heldAnswer{action: loomv1.GateAction_GATE_ACTION_APPROVE}
		if step < len(s.answers) {
			answer = s.answers[step]
		}
		decision := &loomv1.GateDecision{Action: answer.action}
		switch answer.action {
		case loomv1.GateAction_GATE_ACTION_REVISE:
			decision.Feedback = "check it again"
			revised[item]++
		case loomv1.GateAction_GATE_ACTION_REJECT:
			rejected = true
		}
		ckpt := parked.Checkpoint
		if answer.cold {
			ckpt, orch = cold(t, ckpt), host()
		}
		result, err = orch.ResumeWorkflow(ctx, heldMachine(id, s.atOnce), ckpt, decision)
	}
	if err := atMostOnce("at the end"); err != nil {
		return err
	}
	if rejected {
		return nil
	}

	// Check 2, at the end: every stop was put to a person, but the last
	// stop of a child that the run still held when it ended.
	dropped := map[string]bool{}
	for _, entry := range logs.FilterMessage(unheardDroppedText).All() {
		if item, ok := entry.ContextMap()["item"].(string); ok {
			dropped[item] = true
		}
	}
	for item, n := range tools.confirmed() {
		for call := 1; call <= n; call++ {
			stop := item + " call " + strconv.Itoa(call)
			if reported[stop] == 1 || (call == n && dropped[item]) {
				continue
			}
			return fmt.Errorf("at the end: the stop %q was put to nobody, and the engine did not say that it dropped it", stop)
		}
	}
	// Check 3: every child of the last list is DONE.
	var vars map[string]string
	if err := json.Unmarshal([]byte(result.GetMetadata()["vars"]), &vars); err != nil {
		return fmt.Errorf("at the end: the run's variables cannot be read: %w", err)
	}
	outcomes := parseOutcomes(vars[outcomesKeyFor("FORK")])
	last := s.lists[min(tools.called("list:"), len(s.lists))-1]
	for _, item := range last {
		if outcomes[item] != DoneTerminal {
			return fmt.Errorf("at the end: the run ended, and the child for %s, which the last list %v names, is %q and not DONE", item, last, outcomes[item])
		}
	}
	for name := range vars {
		if strings.HasPrefix(name, unheardPrefix) {
			return fmt.Errorf("at the end: the result still carries %s", name)
		}
	}
	return nil
}

// heldScriptOf is the script that seed generates: two to six children, any
// max_parallel up to their number, up to four more lists (a subset in any
// order, sometimes empty, sometimes with new items), and a person who
// mostly approves, sometimes revises, seldom rejects, and resumes cold about
// two times in five.
func heldScriptOf(seed int64) heldScript {
	rng := rand.New(rand.NewSource(seed)) // #nosec G404 -- a test's script, not a secret
	pool := []string{"a", "b", "c", "d", "e", "f", "g", "h"}
	n := 2 + rng.Intn(5)
	s := heldScript{name: fmt.Sprintf("seed %d", seed), atOnce: int32(1 + rng.Intn(n)), stuck: map[string]bool{}} // #nosec G115 -- at most six
	first := append([]string{}, pool[:n]...)
	rng.Shuffle(len(first), func(i, j int) { first[i], first[j] = first[j], first[i] })
	s.lists = append(s.lists, first)
	for more := rng.Intn(5); more > 0; more-- {
		var list []string
		if rng.Intn(6) > 0 {
			// The items so far, and sometimes one or two new ones.
			from := pool[:min(len(pool), n+rng.Intn(3))]
			for _, at := range rng.Perm(len(from)) {
				if rng.Intn(3) > 0 {
					list = append(list, from[at])
				}
			}
		}
		s.lists = append(s.lists, list)
	}
	s.relists = rng.Intn(len(s.lists) + 1)
	for _, item := range pool {
		if rng.Intn(4) == 0 {
			s.stuck[item] = true
		}
	}
	for parks := rng.Intn(40); parks > 0; parks-- {
		answer := heldAnswer{action: loomv1.GateAction_GATE_ACTION_APPROVE, cold: rng.Intn(5) < 2}
		switch roll := rng.Intn(100); {
		case roll < 10:
			answer.action = loomv1.GateAction_GATE_ACTION_REVISE
		case roll < 12:
			answer.action = loomv1.GateAction_GATE_ACTION_REJECT
		}
		s.answers = append(s.answers, answer)
	}
	return s
}

// heldRegressions are the scripts of the defects that were found, by a
// review or by the model. Each one failed before its fix.
var heldRegressions = []heldScript{
	{
		// The child for b stops at its gate beside the child for a, which
		// stops on an unrouted word. The next list names b behind three
		// children, two at a time: one of the first two stops before the
		// engine comes to b. The note was written from the children the
		// dispatch loop had reached, so b left it, and was later taken up
		// from its record: `confirm` ran twice for b, and its gate showed
		// the second answer.
		name:   "a held child that a new list names behind children that wait for a slot",
		atOnce: 2,
		lists:  [][]string{{"a", "b"}, {"x", "y", "z", "b"}},
		stuck:  map[string]bool{"a": true},
	},
}

// heldFoundSeeds are seeds whose scripts the model failed on before the note
// was given its two rules (unheardPrefix): of the seeds 1 to 3000, 71 failed
// then, each because `confirm` ran again for a child that was held. These
// twelve failed in two walks of all 3000. They are walked as regressions,
// and they are in the corpus of FuzzHeldChildren.
var heldFoundSeeds = []int64{128, 199, 211, 223, 236, 243, 288, 305, 320, 390, 466, 523}

// The defects that were found stay fixed.
func TestHeldChildrenRegressions(t *testing.T) {
	t.Parallel()
	scripts := append([]heldScript{}, heldRegressions...)
	for _, seed := range heldFoundSeeds {
		scripts = append(scripts, heldScriptOf(seed))
	}
	for _, s := range scripts {
		t.Run(s.name, func(t *testing.T) {
			t.Parallel()
			// The engine does not fix the order in which the children of one
			// entry stop, so the script is walked several times.
			for walk := 0; walk < 20; walk++ {
				if err := runHeldScript(t, s); err != nil {
					t.Fatalf("walk %d: %v\nthe script: %s", walk+1, err, s)
				}
			}
		})
	}
}

// heldModelSeeds is how many generated scripts TestHeldChildrenModel walks.
const heldModelSeeds = 3000

// The model holds for the scripts of the seeds 1 to heldModelSeeds. A
// failure names the seed: add it to heldRegressions as a script (print it
// with heldScriptOf(seed)) and to the seeds of FuzzHeldChildren.
func TestHeldChildrenModel(t *testing.T) {
	t.Parallel()
	const shards = 8
	for shard := 0; shard < shards; shard++ {
		t.Run(fmt.Sprintf("seeds %d mod %d", shard, shards), func(t *testing.T) {
			t.Parallel()
			for seed := int64(1 + shard); seed <= heldModelSeeds; seed += shards {
				s := heldScriptOf(seed)
				if err := runHeldScript(t, s); err != nil {
					t.Errorf("seed %d: %v\nthe script: %s", seed, err, s)
				}
			}
		})
	}
}

// FuzzHeldChildren walks the script of any seed. Its seed corpus runs with
// the unit tests; `go test -tags fts5 -fuzz '^FuzzHeldChildren$'
// ./pkg/orchestration` searches further.
func FuzzHeldChildren(f *testing.F) {
	for _, seed := range append([]int64{1, 2, 3, 5, 8, 13, 21, 34}, heldFoundSeeds...) {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, seed int64) {
		s := heldScriptOf(seed)
		if err := runHeldScript(t, s); err != nil {
			t.Fatalf("seed %d: %v\nthe script: %s", seed, err, s)
		}
	})
}
