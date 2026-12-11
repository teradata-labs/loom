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
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/config"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"go.uber.org/zap"
)

// What a host allows the state machines an orchestrator runs.
//
// A machine's dir is where its agents' file tools and shell work
// (agent_dir, shuttle.ContextWithWorkDir) and where its children are
// placed. A machine's tool states run tools with parameters from the spec and
// no model in the loop. Both come from the workflow definition, and a
// definition can come from a remote caller: looms serve takes an inline
// pattern in ExecuteWorkflow and StreamWorkflow, runs saved workflows that
// the weaver's create_workflow writes, and runs schedules that an RPC
// creates. PatternPolicy is the host's word on both.

// PatternPolicy is what a host allows the state machines an orchestrator
// runs. The zero value is the safe one: a machine's dir must be under
// LOOM_DATA_DIR, its tool states, edge hooks and computed destinations may
// run no tool (RemoteTools is empty), and YOLO mode is withheld from every
// call they make. A host that hands the orchestrator a definition of the
// operator's own sets Operator; looms workflow run does this for the file
// named on its command line.
//
// Trust belongs to a definition, not to the orchestrator. Operator covers
// only the definitions the host hands to ExecutePattern and ResumeWorkflow,
// and the children written inline into them. A definition that the
// WorkflowResolver returns (a delegate state that names a workflow) is never
// the operator's, and neither is anything beneath it: a saved workflow can be
// written by a remote caller (the weaver's create_workflow and
// update_workflow write that folder). A host that runs definitions of both
// kinds uses one orchestrator for each kind, as pkg/server does for each
// request.
type PatternPolicy struct {
	// DirRoots are the folders a machine's dir, and the folder its agent
	// steps work in, must be in after symlinks are resolved. A relative dir
	// is under the first root. Empty means LOOM_DATA_DIR only. Every machine
	// is held to it, whatever its source.
	DirRoots []string

	// Operator says the definitions the host hands this orchestrator are the
	// operator's own, for example the file that looms workflow run reads. The
	// tool states of such a machine, and of a child written inline into it,
	// run every tool its agents have, under each agent's permission checker
	// as configured, YOLO included. A child found by name (WorkflowResolver)
	// is not covered, whatever this says. When it is false (the default), or
	// for a child found by name, the machine is taken to come from a remote
	// caller: its tool states, edge hooks and computed destinations may run
	// only the tools RemoteTools names, and each call is held to the lending
	// agent's permission checker with YOLO mode withheld
	// (shuttle.WithoutYOLO). Set it only for definitions that no remote
	// caller can write.
	Operator bool

	// RemoteTools are the tools that the tool states of a machine that is not
	// the operator's may run: a tool name, or a prefix that ends with "*".
	// Empty (the default) allows none. It is not read when Operator is set.
	RemoteTools []string

	// DirRootsRemedy and RemoteToolsRemedy end the two refusals: how the
	// operator changes each list on this host. Empty uses the defaults,
	// which name the PatternPolicy fields.
	DirRootsRemedy    string
	RemoteToolsRemedy string
}

// ErrDirNotAllowed is the refusal of a machine whose dir, or whose agent
// steps' folder, is not in a folder the host allows (PatternPolicy.DirRoots).
// The machine does not run. A host maps it to a permission refusal.
var ErrDirNotAllowed = errors.New("the folder is not in a folder this host allows workflows to use")

// ErrRemoteToolNotAllowed is the refusal of a remote machine that names a tool
// the host has not listed for remote tool states (PatternPolicy.RemoteTools).
// The machine does not run. A host maps it to a permission refusal.
var ErrRemoteToolNotAllowed = errors.New("a workflow from a remote caller may not run this tool in a tool state")

// DefaultDirRootsRemedy and DefaultRemoteToolsRemedy end the refusals when the
// host gives no remedy of its own.
const (
	DefaultDirRootsRemedy    = "the host allows the folders in orchestration.PatternPolicy.DirRoots (default: LOOM_DATA_DIR)"
	DefaultRemoteToolsRemedy = "the host lists the tools a remote workflow may run in orchestration.PatternPolicy.RemoteTools"
)

// SetPatternPolicy sets or updates what the host allows the state machines
// this orchestrator runs (see Config.PatternPolicy). A walk reads it when it
// starts or resumes.
func (o *Orchestrator) SetPatternPolicy(p PatternPolicy) {
	o.mu.Lock()
	o.policy = p
	o.mu.Unlock()
	p.warnUnresolvedRoots(o.logger)
}

// patternPolicy is a copy of the host's policy. policyFor reads it.
func (o *Orchestrator) patternPolicy() PatternPolicy {
	o.mu.RLock()
	defer o.mu.RUnlock()
	p := o.policy
	p.DirRoots = append([]string(nil), p.DirRoots...)
	p.RemoteTools = append([]string(nil), p.RemoteTools...)
	return p
}

// policyFor is the policy of the machine walked under ctx: the host's policy,
// with Operator cleared when the machine is a definition the WorkflowResolver
// returned or a child beneath one (foundByName). validate, agentDir and tools
// read it, so the trust a host gives a definition does not reach a saved
// workflow that the definition names.
func (o *Orchestrator) policyFor(ctx context.Context) PatternPolicy {
	p := o.patternPolicy()
	if foundByName(ctx) {
		p.Operator = false
	}
	return p
}

// byNameKey marks a context as walking a definition the WorkflowResolver
// returned, at any depth beneath it.
type byNameKey struct{}

// withFoundByName is ctx for the children of a definition found by name.
// childOf sets it when it resolves a delegate state's workflow name.
func withFoundByName(ctx context.Context) context.Context {
	return context.WithValue(ctx, byNameKey{}, true)
}

// foundByName reports whether ctx walks a definition found by name, or a child
// beneath one. policyFor reads it.
func foundByName(ctx context.Context) bool {
	v, _ := ctx.Value(byNameKey{}).(bool)
	return v
}

// roots are the allowed folders, absolute and with symlinks resolved. A root
// that cannot be resolved is left out (warnUnresolvedRoots logs it).
func (p PatternPolicy) roots() []string {
	out, _ := p.resolveRoots()
	return out
}

// resolveRoots resolves the allowed folders: the ones that resolve, and the
// error of each one that does not, by its configured text.
func (p PatternPolicy) resolveRoots() ([]string, map[string]error) {
	given := p.DirRoots
	if len(given) == 0 {
		given = []string{config.GetLoomDataDir()}
	}
	out := make([]string, 0, len(given))
	var failed map[string]error
	for _, root := range given {
		if strings.TrimSpace(root) == "" {
			continue
		}
		resolved, err := resolvePath(root)
		if err != nil {
			if failed == nil {
				failed = map[string]error{}
			}
			failed[root] = err
			continue
		}
		out = append(out, resolved)
	}
	return out, failed
}

// warnedRoots holds the allowed folders that warnUnresolvedRoots has logged
// in this process, each with the error it logged, so a folder is logged once.
// pkg/server builds an orchestrator for every ExecuteWorkflow and
// StreamWorkflow call; without this, a bad folder was logged per request.
var warnedRoots sync.Map

// warnUnresolvedRoots logs, at Warn, each allowed folder that cannot be
// resolved: the folder is left out, so a machine in it is refused, and the
// refusal alone does not say why. The remedy names the configuration key.
// NewOrchestrator and SetPatternPolicy call it for each policy they are
// given; a folder is logged once per process for each error it gives.
func (p PatternPolicy) warnUnresolvedRoots(logger *zap.Logger) {
	if logger == nil {
		return
	}
	_, failed := p.resolveRoots()
	roots := make([]string, 0, len(failed))
	for root := range failed {
		roots = append(roots, root)
	}
	sort.Strings(roots)
	for _, root := range roots {
		if _, logged := warnedRoots.LoadOrStore(root+"\x00"+failed[root].Error(), struct{}{}); logged {
			continue
		}
		logger.Warn("An allowed workflow folder cannot be resolved; workflows in it are refused",
			zap.String("dir_root", root), zap.String("remedy", p.dirRemedy()), zap.Error(failed[root]))
	}
}

// placeDir is where a machine whose spec says dir works: dir, under the first
// root when it is relative, with symlinks resolved. It must be in a root, or
// placeDir returns ErrDirNotAllowed. validate calls it before any state runs.
func (p PatternPolicy) placeDir(dir string) (string, error) {
	roots := p.roots()
	if !filepath.IsAbs(dir) {
		if !filepath.IsLocal(dir) {
			return "", fmt.Errorf("dir %q climbs out of the folder it is relative to: %w; %s", dir, ErrDirNotAllowed, p.dirRemedy())
		}
		if len(roots) == 0 {
			return "", fmt.Errorf("dir %q is relative and no allowed folder can be resolved: %w; %s", dir, ErrDirNotAllowed, p.dirRemedy())
		}
		dir = filepath.Join(roots[0], dir)
	}
	return p.allowDir("dir", dir)
}

// allowDir resolves an absolute folder and checks that it is in a root.
// what names the folder in the refusal. placeDir and agentDir call it.
func (p PatternPolicy) allowDir(what, dir string) (string, error) {
	resolved, err := resolvePath(dir)
	if err != nil {
		return "", fmt.Errorf("%s %q cannot be resolved: %w", what, dir, err)
	}
	for _, root := range p.roots() {
		if within(root, resolved) {
			return resolved, nil
		}
	}
	return "", fmt.Errorf("%s %q (%s): %w; %s", what, dir, resolved, ErrDirNotAllowed, p.dirRemedy())
}

func (p PatternPolicy) dirRemedy() string {
	if p.DirRootsRemedy != "" {
		return p.DirRootsRemedy
	}
	return DefaultDirRootsRemedy
}

func (p PatternPolicy) toolsRemedy() string {
	if p.RemoteToolsRemedy != "" {
		return p.RemoteToolsRemedy
	}
	return DefaultRemoteToolsRemedy
}

// resolvePath is path made absolute and clean, with the symlinks of its
// longest existing part resolved. A folder that does not exist yet is judged
// by where its existing parent leads, so a link cannot take it out of a root
// before it is made.
func resolvePath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	abs = filepath.Clean(abs)
	rest := ""
	for dir := abs; ; dir = filepath.Dir(dir) {
		resolved, err := filepath.EvalSymlinks(dir)
		if err == nil {
			return filepath.Join(resolved, rest), nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return abs, nil
		}
		rest = filepath.Join(filepath.Base(dir), rest)
	}
}

// allowsRemote reports whether a remote machine may run tool name: the list
// names it, or a prefix of it that ends with "*".
func (p PatternPolicy) allowsRemote(name string) bool {
	for _, entry := range p.RemoteTools {
		entry = strings.TrimSpace(entry)
		if prefix, ok := strings.CutSuffix(entry, "*"); ok {
			if strings.HasPrefix(name, prefix) {
				return true
			}
		} else if entry == name {
			return true
		}
	}
	return false
}

// checkRemoteTools refuses a remote machine that names a tool the host has not
// listed, in a tool state, an edge hook or a computed destination. validate
// calls it before any state runs; an operator's machine passes.
func (p PatternPolicy) checkRemoteTools(sm *loomv1.StateMachinePattern) error {
	if p.Operator {
		return nil
	}
	names := make([]string, 0, len(sm.GetStates()))
	for name := range sm.GetStates() {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		st := sm.GetStates()[name]
		if t := st.GetTool(); t != nil && !p.allowsRemote(t.GetTool()) {
			return fmt.Errorf("state %q calls tool %q: %w; %s", name, t.GetTool(), ErrRemoteToolNotAllowed, p.toolsRemedy())
		}
		signals := make([]string, 0, len(st.GetRoute()))
		for signal := range st.GetRoute() {
			signals = append(signals, signal)
		}
		sort.Strings(signals)
		for _, signal := range signals {
			tr := st.GetRoute()[signal]
			for _, t := range []*loomv1.ToolState{tr.GetNextTool(), tr.GetHook()} {
				if t != nil && !p.allowsRemote(t.GetTool()) {
					return fmt.Errorf("state %q signal %q runs tool %q: %w; %s", name, signal, t.GetTool(), ErrRemoteToolNotAllowed, p.toolsRemedy())
				}
			}
		}
	}
	return nil
}

// checkChildTools holds the children a machine delegates to, at every depth,
// to the remote-tool list before any state of the machine runs: a child
// written inline, and a child named by a delegate state as far as the
// WorkflowResolver can find it now. A child found by name, and everything
// beneath it, is remote (policyFor), so it is checked with Operator cleared;
// an inline child is checked with the policy of the machine it is written
// in. byName says sm is itself found by name, and chain is the names already
// followed down to it. A name the resolver cannot find now, or one that would
// close a cycle, is left to childOf: that child is checked when its state
// starts it, and is refused then. validate calls it after checkRemoteTools.
func (e *StateMachineExecutor) checkChildTools(ctx context.Context, sm *loomv1.StateMachinePattern, policy PatternPolicy, byName bool, chain []string) error {
	names := make([]string, 0, len(sm.GetStates()))
	for name, st := range sm.GetStates() {
		if st.GetDelegate() != nil {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	for _, name := range names {
		d := sm.GetStates()[name].GetDelegate()
		child, childByName, below, label := d.GetWorkflow(), byName, chain, "written into it"
		if child == nil {
			wf := d.GetWorkflowName()
			if wf == "" || slices.Contains(chain, wf) {
				continue
			}
			found, err := e.orchestrator.workflowNamed(withPolicyCheck(ctx), wf)
			if err != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return ctxErr
				}
				continue
			}
			child, childByName, below, label = found, true, append(append([]string(nil), chain...), wf), fmt.Sprintf("%q, found by name", wf)
		}
		machine := child.GetStateMachine()
		if machine == nil {
			continue
		}
		p := policy
		if childByName {
			p.Operator = false
		}
		if err := p.checkRemoteTools(machine); err != nil {
			return fmt.Errorf("state %q delegates to the workflow %s: %w", name, label, err)
		}
		if err := e.checkChildTools(ctx, machine, p, childByName, below); err != nil {
			return fmt.Errorf("state %q delegates to the workflow %s: %w", name, label, err)
		}
	}
	return nil
}

// policyCheckKey marks the context of a WorkflowResolver call that
// checkChildTools makes: the definition is read to be checked, not to be
// run. The child that runs is read again when its state is entered (childOf).
// No production code reads the mark, and it changes no resolver's answer.
// The named-child tests read it (forPolicyCheck, named_child_test.go) to
// tell the check's read from the read for a state that runs the child.
type policyCheckKey struct{}

// withPolicyCheck is ctx marked for a resolver call of the policy check.
// checkChildTools calls it.
func withPolicyCheck(ctx context.Context) context.Context {
	return context.WithValue(ctx, policyCheckKey{}, true)
}

// isPolicyRefusal reports whether err is the host's refusal of a machine
// (ErrDirNotAllowed or ErrRemoteToolNotAllowed), at any depth of wrapping.
// runDelegateState asks it of a child that could not be walked: such a
// child ends the walk with the refusal itself, matchable with errors.Is,
// and is not escalated or parked as a step that could not run.
func isPolicyRefusal(err error) bool {
	return errors.Is(err, ErrRemoteToolNotAllowed) || errors.Is(err, ErrDirNotAllowed)
}

// guard is the executor a machine's tool states run through. Unless the
// machine is the operator's, it refuses a tool the host has not listed, and
// holds each call to the lending agent's permission checker with YOLO mode
// withheld. tools calls it; for an operator's machine it returns exec as it
// is. logger hears each refusal at the call; nil logs nothing.
func (p PatternPolicy) guard(exec ToolExecutor, logger *zap.Logger) ToolExecutor {
	if p.Operator || exec == nil {
		return exec
	}
	if logger == nil {
		logger = zap.NewNop()
	}
	return &remoteTools{inner: exec, policy: p, logger: logger}
}

// remoteTools is the executor of the tool states of a machine that is not the
// operator's (guard).
type remoteTools struct {
	inner  ToolExecutor
	policy PatternPolicy
	logger *zap.Logger
}

// Execute runs a listed tool, with YOLO mode withheld from the permission
// check. validate already refused an unlisted tool; this is the check at the
// call, for a tool named by a computed destination's result or a resolver.
func (r *remoteTools) Execute(ctx context.Context, toolName string, params map[string]interface{}) (*shuttle.Result, error) {
	if !r.policy.allowsRemote(toolName) {
		err := fmt.Errorf("tool %q: %w; %s", toolName, ErrRemoteToolNotAllowed, r.policy.toolsRemedy())
		r.logger.Error("A workflow tool call was refused: the tool is not listed for workflows from a remote caller",
			zap.String("tool", toolName), zap.String("remedy", r.policy.toolsRemedy()), zap.Error(err))
		return nil, err
	}
	return r.inner.Execute(shuttle.WithoutYOLO(ctx), toolName, params)
}

// HasTool says what the wrapped executor says (toolLister); an executor that
// cannot say is taken to have the tool, as validateToolsKnown does.
func (r *remoteTools) HasTool(name string) bool {
	if lister, ok := r.inner.(toolLister); ok {
		return lister.HasTool(name)
	}
	return true
}
