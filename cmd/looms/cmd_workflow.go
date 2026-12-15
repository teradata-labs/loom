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
package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/checkpoint"
	"github.com/teradata-labs/loom/pkg/communication"
	loomconfig "github.com/teradata-labs/loom/pkg/config"
	"github.com/teradata-labs/loom/pkg/eventlog"
	"github.com/teradata-labs/loom/pkg/llm/anthropic"
	"github.com/teradata-labs/loom/pkg/llm/azureopenai"
	"github.com/teradata-labs/loom/pkg/llm/bedrock"
	"github.com/teradata-labs/loom/pkg/llm/bedrockmantle"
	"github.com/teradata-labs/loom/pkg/llm/gemini"
	"github.com/teradata-labs/loom/pkg/llm/huggingface"
	"github.com/teradata-labs/loom/pkg/llm/mistral"
	"github.com/teradata-labs/loom/pkg/llm/ollama"
	"github.com/teradata-labs/loom/pkg/llm/openai"
	"github.com/teradata-labs/loom/pkg/llm/vercelgateway"
	"github.com/teradata-labs/loom/pkg/mcp/manager"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/orchestration"
	"github.com/teradata-labs/loom/pkg/shuttle/builtin"
	"github.com/teradata-labs/loom/pkg/storage/backend"
	"github.com/teradata-labs/loom/pkg/types"
	"github.com/teradata-labs/loom/pkg/visualization"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"google.golang.org/protobuf/proto"
	"gopkg.in/yaml.v3"
)

var (
	workflowDir       string
	workflowAgents    []string
	workflowDryRun    bool
	workflowTimeout   int
	workflowSuspendTo string
	resumeApprove     bool
	resumeReject      bool
	resumeRevise      string
	resumeWorkflowID  string
	resumeTakeOver    bool
	workflowUser      string
	workflowTrustFlag bool
	// workflowWaitTimers is --wait-timers of run and of resume: the command
	// sleeps through a state machine's wait states.
	workflowWaitTimers bool
)

// workflowCmd represents the workflow command
var workflowCmd = &cobra.Command{
	Use:   "workflow",
	Short: "Manage and execute workflow orchestrations",
	Long: `Manage workflow orchestrations for multi-agent coordination.

Workflows are defined in YAML files using Kubernetes-style structure.
They support 8 orchestration patterns:
- debate: Structured debates with multiple rounds
- fork-join: Parallel execution with merged results
- pipeline: Sequential stages with data flow
- parallel: Independent tasks executed concurrently
- conditional: Dynamic routing based on conditions
- iterative: Pipeline with autonomous restart on failure
- swarm: Collective decision-making through voting
- state-machine: States that route on the signal each state ends with

Examples:
  # Validate a workflow file
  looms workflow validate architecture-debate.yaml

  # Execute a workflow
  looms workflow run code-review.yaml

  # List available workflows
  looms workflow list examples/workflows

  # Dry-run (validate without executing)
  looms workflow run --dry-run feature-pipeline.yaml`,
}

// validateCmd validates a workflow YAML file
var validateCmd = &cobra.Command{
	Use:   "validate <file>",
	Short: "Validate a workflow YAML file",
	Long: `Validate a workflow YAML file for syntax and structure.

Checks:
- YAML syntax
- Required fields (apiVersion, kind, metadata.name, spec.type)
- Pattern-specific fields
- Nested workflow patterns (for conditional branches)
- For a state machine: every check the engine makes before any state runs
  that needs only the definition (the manager seat, the entry state, the
  routes, the gates, the terminal state, the ids of children), and the
  workflows its delegate states name, as far as they are in the
  saved-workflows folder ($LOOM_DATA_DIR/workflows)

For a state machine the output names, in one line, what was not checked
because it needs the host: agents, event logs, tools and folders.
'looms workflow run' checks those before any state runs.

Exit codes:
  0 - Workflow is valid
  1 - Validation failed`,
	Args: cobra.ExactArgs(1),
	Run:  runValidate,
}

// runCmd executes a workflow
var runCmd = &cobra.Command{
	Use:   "run <file>",
	Short: "Execute a workflow from YAML file",
	Long: `Execute a workflow orchestration from YAML file.

The workflow must reference agents that are available in the system.
Agent IDs in the YAML must match registered agents or be created dynamically.

Flags:
  --threads   Comma-separated list of thread IDs to register (optional)
  --dry-run   Validate workflow without executing
  --timeout   Execution timeout in seconds (default: 3600)
  --trust     Run a file in the saved-workflows folder as your own
  --wait-timers  Sleep through a state machine's wait states

A state machine's wait state (wait) waits for a time. Without --wait-timers
the run parks there: the command prints until when the run waits and the
command that resumes it, and ends. No command of looms takes such a run up by
itself. With --wait-timers the command sleeps in the wait state until its
time and goes on. A wait that ends at or after --timeout is not slept into:
the run parks at it, as it does without the flag.

Only the file named here is trusted: its tool states use the tools of its
agents as configured. A file in the saved-workflows folder
($LOOM_DATA_DIR/workflows), which a remote caller of looms serve can write
through the weaver, is not trusted unless --trust is given. A saved workflow
that a delegate state names is never trusted. A workflow that is not trusted
may run only the tools in workflows.remote_tool_state_tools in a tool state.

Examples:
  # Execute workflow with default threads
  looms workflow run architecture-debate.yaml

  # Execute with specific threads
  looms workflow run --threads=architect,pragmatist code-review.yaml

  # Validate without executing
  looms workflow run --dry-run feature-pipeline.yaml`,
	Args: cobra.ExactArgs(1),
	Run:  runWorkflow,
}

// resumeCmd resumes a workflow that stopped with a checkpoint: at a HITL
// gate, or, for a state machine, at any park.
var resumeCmd = &cobra.Command{
	Use:   "resume <workflow-file> [checkpoint-file]",
	Short: "Resume a workflow that suspended at a HITL gate, or a state machine that parked",
	Long: `Resume a workflow that suspended at a human-in-the-loop gate, or a
state machine that parked.

When a stage declares a hitl_gate and no interactive prompt is available,
'looms workflow run' writes a durable checkpoint file and exits. Review the
gated output, then resume with exactly one decision flag:

  --approve            continue to the next stage
  --revise "feedback"  restart the gate's revise target stage with feedback
  --reject             end the workflow without executing later stages

A state machine also parks on a cost ceiling, a transition bound, a signal
that nothing routes, a step that could not run, a wait for a time, and a
child run that parked. 'looms workflow run' prints the state, the reason and
the commands that take the run up, each with what it does for that reason.
The decisions for each reason are in docs/reference/workflow-state-machine.md
("Resume").

A state machine that parked at a wait state (wait) is the one run that is
resumed with no decision flag:

  (no flag)   go on when the time has passed; before that the command
              refuses, says when the run may go on, and changes nothing
  --approve   go on now, also before the time
  --reject    end the run
  --revise    refused: a wait has no answer to revise

With --wait-timers and no decision flag, the command sleeps until the time
of the wait the run is parked at and then goes on, when that time is inside
--timeout; when it is not, the command refuses at once and changes nothing.
It holds no claim on the run while it sleeps, so another command can still
approve or reject the run; it claims the run when it wakes, and is refused
when the run was ended or taken up meanwhile. --take-over does not go with
such a sleep: the command is refused before it sleeps.
The resumed run also sleeps through the wait states it enters after that, as
'looms workflow run --wait-timers' does. The sleep counts toward --timeout.

For a pipeline or an iterative workflow, the workflow file must be IDENTICAL
to the one the run started with: the checkpoint records a fingerprint of the
definition and refuses to resume a changed workflow. A state-machine
checkpoint records no fingerprint. It records the state the run stands in, and
the resume goes on under the definition as it is now; it is refused only when
that state is no longer in the definition. Check the file yourself before you
resume a state machine.

The workflow file is trusted as it is for 'looms workflow run': not when it is
in the saved-workflows folder, unless --trust is given.

If the checkpoint file no longer exists (e.g. resuming on a different
machine, or after the local file was lost), pass --workflow-id with the ID
printed at suspend time instead of a file path. The checkpoint is then read
from the configured storage backend. Give either the file or --workflow-id,
never both; with Postgres, --user names the tenant that owns the checkpoint.

Once the resumed workflow completes or is rejected, its stored checkpoint is
deleted, so the workflow ID cannot be resumed again. A resume that fails or
suspends at another gate leaves the checkpoint in place.

A state machine's checkpoint is resumed once. When its run ends, a note that
the run finished is stored in the place of the checkpoint. A checkpoint that is
older than the one stored for its run, or whose run has finished, is refused
for every decision: a resume of it would run the steps after it again. The
error names the command to use. A pipeline's or an iterative workflow's
checkpoint file is not checked in this way.

A resume of a state machine claims its run: before anything runs, the command
writes its claim to the checkpoint stored for the run, in one transaction with
that check. While the claim holds, a second resume of the checkpoint is
refused for every decision ("another command is resuming this run", with the
host, the process and the times of the claim). The claim holds until this
command's deadline (--timeout; with --timeout 0 it has no end). It ends
sooner when the run parks again or finishes, and the command releases it when
the run fails, and when the command is interrupted (Ctrl-C, or a request to
end): the run stops and the claim is taken off. A second interrupt ends the
process at once. A command that was killed releases nothing: the run can be
resumed when the claim has ended, or at once with --take-over. The claim
needs the checkpoint to be in the storage backend; a run whose checkpoint was
never stored there is not claimed, and neither is a pipeline or an iterative
workflow.

Examples:
  looms workflow resume create-table.yaml create-table.checkpoint.pb --approve
  looms workflow resume create-table.yaml create-table.checkpoint.pb --revise "Use MULTISET and add COMPRESS"
  looms workflow resume create-table.yaml create-table.checkpoint.pb --reject
  looms workflow resume create-table.yaml --workflow-id pipeline-3f2b9c1e --approve`,
	Args: cobra.RangeArgs(1, 2),
	Run:  runResume,
}

// listCmd lists available workflow files
var listCmd = &cobra.Command{
	Use:   "list [directory]",
	Short: "List available workflow files",
	Long: `List workflow YAML files in a directory.

Scans for files with .yaml or .yml extension and validates
that they contain workflow definitions (apiVersion: loom/v1, kind: Workflow).

If no directory is specified, searches:
  1. ./workflows
  2. ./examples/workflows
  3. $LOOM_DATA_DIR/workflows

Examples:
  # List workflows in current directory
  looms workflow list .

  # List workflows in specific directory
  looms workflow list examples/workflows

  # List workflows in default locations
  looms workflow list`,
	Args: cobra.MaximumNArgs(1),
	Run:  runList,
}

func init() {
	// Add workflow command to root
	rootCmd.AddCommand(workflowCmd)

	// Add subcommands
	workflowCmd.AddCommand(validateCmd)
	workflowCmd.AddCommand(runCmd)
	workflowCmd.AddCommand(resumeCmd)
	workflowCmd.AddCommand(listCmd)

	// Flags for run command
	runCmd.Flags().StringSliceVar(&workflowAgents, "threads", []string{}, "Comma-separated thread IDs to register")
	runCmd.Flags().BoolVar(&workflowDryRun, "dry-run", false, "Validate without executing")
	runCmd.Flags().IntVar(&workflowTimeout, "timeout", 3600, "Execution timeout in seconds")
	runCmd.Flags().StringVar(&workflowSuspendTo, "suspend-to", "", "Write the HITL gate checkpoint to this file on suspension (default: <workflow>.checkpoint.pb; also disables interactive gate prompts)")
	runCmd.Flags().StringVar(&workflowUser, "user", "", workflowUserFlagHelp)
	runCmd.Flags().BoolVar(&workflowTrustFlag, "trust", false, workflowTrustFlagHelp)
	runCmd.Flags().BoolVar(&workflowWaitTimers, "wait-timers", false, workflowWaitTimersFlagHelp)

	// Flags for resume command
	resumeCmd.Flags().BoolVar(&resumeApprove, "approve", false, "Approve the pending gate and continue; for a state machine that parked, take the run up (at a wait state: go on now, also before the time)")
	resumeCmd.Flags().BoolVar(&resumeReject, "reject", false, "Reject the pending gate, or the parked run, and end the workflow")
	resumeCmd.Flags().StringVar(&resumeRevise, "revise", "", "Request a revision with this feedback; for a state machine that parked, run the state again with it (refused at a wait state)")
	resumeCmd.Flags().StringVar(&resumeWorkflowID, "workflow-id", "", "Resume the checkpoint stored under this workflow ID in the storage backend, instead of a checkpoint file")
	resumeCmd.Flags().IntVar(&workflowTimeout, "timeout", 3600, "Execution timeout in seconds; for a state machine also how long this command's claim on the run holds (0: no timeout, and a claim with no end)")
	resumeCmd.Flags().StringVar(&workflowSuspendTo, "suspend-to", "", "Write the next HITL gate checkpoint to this file if the run suspends again")
	resumeCmd.Flags().BoolVar(&resumeTakeOver, "take-over", false, resumeTakeOverFlagHelp)
	resumeCmd.Flags().StringVar(&workflowUser, "user", "", workflowUserFlagHelp)
	resumeCmd.Flags().BoolVar(&workflowTrustFlag, "trust", false, workflowTrustFlagHelp)
	resumeCmd.Flags().BoolVar(&workflowWaitTimers, "wait-timers", false, workflowWaitTimersFlagHelp)

	// Flags for list command
	listCmd.Flags().StringVarP(&workflowDir, "dir", "d", "", "Directory to search (default: auto-detect)")
}

// runValidate validates a workflow file
func runValidate(cmd *cobra.Command, args []string) {
	filePath := args[0]

	// Load and validate workflow
	pattern, err := orchestration.LoadWorkflowFromYAML(filePath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "❌ Validation failed: %v\n", err)
		os.Exit(1)
	}

	// The loader has made every check of a state machine that needs only its
	// definition. The workflows it names are read from the saved-workflows
	// folder here; what needs a host is named in one line.
	notChecked, err := checkWithoutHost(context.Background(), pattern, savedWorkflowsDir())
	if err != nil {
		fmt.Fprintf(os.Stderr, "❌ Validation failed: %v\n", err)
		os.Exit(1)
	}

	// Print success
	fmt.Printf("✅ Workflow is valid: %s\n", filePath)
	fmt.Printf("   Pattern type: %T\n", pattern.Pattern)

	// Show pattern details
	printPatternSummary(pattern)
	if notChecked != "" {
		fmt.Println(notChecked)
	}
}

// namedWorkflowCheckTimeout bounds the read of the saved workflows that a
// state machine names, in `looms workflow validate` and a dry run.
const namedWorkflowCheckTimeout = 30 * time.Second

// checkWithoutHost makes the checks of a state machine that `looms workflow
// validate` and `looms workflow run --dry-run` can make with no agents, no
// tools and no storage, beyond the loader's own: it reads the workflows the
// machine's delegate states name from savedDir, the folder a run finds them
// in, and refuses a name that reaches itself and a named workflow the loader
// refuses (orchestration.CheckNamedWorkflows). The read parses YAML files in
// that folder by bare name and runs nothing. It returns one line that says
// what was not checked, because it needs the host; the line is empty for a
// pattern that is not a state machine.
func checkWithoutHost(ctx context.Context, pattern *loomv1.WorkflowPattern, savedDir string) (string, error) {
	sm := pattern.GetStateMachine()
	if sm == nil {
		return "", nil
	}
	ctx, cancel := context.WithTimeout(ctx, namedWorkflowCheckTimeout)
	defer cancel()
	named, err := orchestration.CheckNamedWorkflows(ctx, sm, orchestration.WorkflowsIn(savedDir), func(err error) bool {
		return errors.Is(err, orchestration.ErrWorkflowNotFound)
	})
	if err != nil {
		return "", err
	}
	line := "   Not checked, because it needs the host (`looms workflow run` checks it before any state runs): " +
		"that each agent exists and has an event log, that each tool exists and is allowed, and `dir` against workflows.dir_roots."
	switch {
	case len(named.Found) == 0 && len(named.NotFound) == 0:
		line += " The machine names no child workflow."
	case len(named.NotFound) == 0:
		line += fmt.Sprintf(" Named child workflows read from %s and checked: %s.", savedDir, strings.Join(named.Found, ", "))
	case len(named.Found) == 0:
		line += fmt.Sprintf(" Named child workflows not found in %s, so not checked: %s.", savedDir, strings.Join(named.NotFound, ", "))
	default:
		line += fmt.Sprintf(" Named child workflows read from %s and checked: %s; not found there, so not checked: %s.",
			savedDir, strings.Join(named.Found, ", "), strings.Join(named.NotFound, ", "))
	}
	return line, nil
}

// savedWorkflowsDir is the folder of saved workflows: where a delegate
// state's named workflow is found (startOrchestrator's WorkflowResolver), and
// where the weaver's create_workflow and update_workflow write, which a
// remote caller of looms serve can reach.
func savedWorkflowsDir() string {
	return filepath.Join(loomconfig.GetLoomDataDir(), "workflows")
}

// workflowFileTrusted reports whether the workflow file named on the command
// line is the operator's own (orchestration.PatternPolicy.Operator). It is,
// unless it is in savedDir, the saved-workflows folder that a remote caller
// can write: such a file is the operator's only with --trust (trust).
// Symlinks are resolved on both sides before they are compared, and a folder
// is compared by identity (os.SameFile), so a link, or a path spelled in
// another case on a case-insensitive disk, does not move the file out of the
// folder. runWorkflow and runResume call it. A saved workflow that a delegate
// state names is never trusted; the engine sees to that.
func workflowFileTrusted(path, savedDir string, trust bool) (bool, error) {
	if trust {
		return true, nil
	}
	file, err := filepath.Abs(path)
	if err != nil {
		return false, fmt.Errorf("cannot resolve the workflow file %q: %w", path, err)
	}
	if file, err = filepath.EvalSymlinks(file); err != nil {
		return false, fmt.Errorf("cannot resolve the workflow file %q: %w", path, err)
	}
	saved, err := os.Stat(savedDir)
	if errors.Is(err, os.ErrNotExist) {
		// No saved-workflows folder: no file is in it.
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("cannot read the saved-workflows folder %q: %w", savedDir, err)
	}
	for dir := filepath.Dir(file); ; dir = filepath.Dir(dir) {
		if info, err := os.Stat(dir); err == nil && os.SameFile(info, saved) {
			return false, nil
		}
		if parent := filepath.Dir(dir); parent == dir {
			return true, nil
		}
	}
}

// workflowTrust is workflowFileTrusted for the command's file and --trust,
// with a line that says so when the file is not trusted. It returns the
// error of a file whose place cannot be judged: such a file is not run.
// executeWorkflow and workflowRuntime.resume call it.
func workflowTrust(path string) (bool, error) {
	trusted, err := workflowFileTrusted(path, savedWorkflowsDir(), workflowTrustFlag)
	if err != nil {
		return false, err
	}
	if !trusted {
		fmt.Printf("   Trust: remote. The file is in the saved-workflows folder (%s), which a remote caller can write,\n"+
			"   so its tool states may run only the tools in workflows.remote_tool_state_tools. Pass --trust to run it as your own.\n",
			savedWorkflowsDir())
	}
	return trusted, nil
}

// printedFailure is a failure of `looms workflow run` or `looms workflow
// resume` that the command has already printed on stderr, in its own words.
// exitOnWorkflowFailure ends the process for it and prints nothing more.
// errors.Is and errors.As reach the cause.
type printedFailure struct{ cause error }

func (p *printedFailure) Error() string { return p.cause.Error() }
func (p *printedFailure) Unwrap() error { return p.cause }

// printFailure prints a failure of a workflow command on stderr and returns
// it as a printedFailure. format takes cause as its one argument.
func printFailure(format string, cause error) error {
	fmt.Fprintf(os.Stderr, format, cause)
	return &printedFailure{cause: cause}
}

// exitOnWorkflowFailure is the one place where `looms workflow run` and
// `looms workflow resume` end the process with status 1. runWorkflow and
// runResume call it with what executeWorkflow and resumeWorkflow returned,
// so every deferred call of those functions has run by then: the runtime's
// Close, which shuts the tracer down and so exports the spans of the run,
// syncs the logger and closes the stores. A call of os.Exit inside them
// skipped Close, and a run that failed exported no span.
//
// It prints err as "❌ <err>" unless the command has printed it
// (printedFailure). It returns when err is nil.
func exitOnWorkflowFailure(err error) {
	if err == nil {
		return
	}
	var printed *printedFailure
	if !errors.As(err, &printed) {
		fmt.Fprintf(os.Stderr, "❌ %v\n", err)
	}
	os.Exit(1)
}

// runWorkflow is the handler of `looms workflow run`.
func runWorkflow(cmd *cobra.Command, args []string) {
	exitOnWorkflowFailure(executeWorkflow(args[0]))
}

// executeWorkflow is `looms workflow run` for the file at filePath. It
// returns the failure of the command and does not end the process, so that
// its runtime is closed on every way out; runWorkflow ends the process.
func executeWorkflow(filePath string) error {
	// Load workflow
	pattern, err := orchestration.LoadWorkflowFromYAML(filePath)
	if err != nil {
		return printFailure("❌ Failed to load workflow: %v\n", err)
	}

	fmt.Printf("📄 Loaded workflow: %s\n", filePath)
	printPatternSummary(pattern)

	// Dry-run mode
	if workflowDryRun {
		notChecked, err := checkWithoutHost(context.Background(), pattern, savedWorkflowsDir())
		if err != nil {
			return printFailure("❌ Dry-run failed: %v\n", err)
		}
		fmt.Println("\n✅ Dry-run successful (workflow not executed)")
		if notChecked != "" {
			fmt.Println(notChecked)
		}
		return nil
	}
	trusted, err := workflowTrust(filePath)
	if err != nil {
		return err
	}

	// Interactive gate prompting only makes sense on a TTY without an
	// explicit suspend target; otherwise HITL gates suspend to a checkpoint.
	rt, err := setupWorkflowRuntime(pattern, workflowSuspendTo == "" && stdinIsTTY(), trusted)
	if err != nil {
		return err
	}
	defer rt.Close()

	// Execute workflow
	fmt.Println("\n⚡ Executing workflow...")
	startTime := time.Now()

	ctx := context.Background()
	if workflowTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(workflowTimeout)*time.Second)
		defer cancel()
	}

	result, err := rt.orchestrator.ExecutePattern(rt.runContext(ctx), pattern)
	return handleWorkflowOutcome(rt, filePath, result, err, time.Since(startTime))
}

// runResume is the handler of `looms workflow resume`: it resumes a workflow
// suspended at a HITL gate, or a state machine that parked for any reason.
func runResume(cmd *cobra.Command, args []string) {
	workflowPath := args[0]
	var checkpointFile string
	if len(args) > 1 {
		checkpointFile = args[1]
	}
	exitOnWorkflowFailure(resumeWorkflow(workflowPath, checkpointFile))
}

// resumeWorkflow is `looms workflow resume` for the workflow file and, when
// it is given, the checkpoint file. It returns the failure of the command
// and does not end the process, so that its runtime is closed on every way
// out; runResume ends the process.
func resumeWorkflow(workflowPath, checkpointFile string) error {
	decision, err := buildResumeDecision()
	if err != nil {
		return err
	}
	if err := validateResumeSource(checkpointFile, resumeWorkflowID); err != nil {
		return err
	}

	pattern, err := orchestration.LoadWorkflowFromYAML(workflowPath)
	if err != nil {
		return printFailure("❌ Failed to load workflow: %v\n", err)
	}

	// Only the base runtime here: a rejection needs no LLM provider or agents,
	// so the orchestrator is started after the reject check in resume.
	rt, err := newWorkflowRuntime()
	if err != nil {
		return err
	}
	defer rt.Close()

	return rt.resume(workflowPath, pattern, checkpointFile, resumeWorkflowID, decision)
}

// resume is `looms workflow resume` once its flags and its workflow file are
// read: it loads the checkpoint, applies decision to it and prints the
// outcome. A nil decision is a command with no decision flag: a run that
// waits for a time goes on when its time has passed, and every other resume
// is refused (resumeDecisionFor). resumeWorkflow calls it, and runResume
// ends the process with status 1 on an error. A test calls it on a runtime
// that has a scripted model (newLLM).
//
// The checkpoint comes from checkpointFile or, when workflowID is set, from
// the storage backend (validateResumeSource has checked that one of the two
// is given). A workflow's ID cannot be derived from a file path (it is either
// set in the YAML or minted at run time), so the two are never guessed from
// each other.
//
// An error is a failure before the run was taken up (the checkpoint could not
// be loaded, its tenant does not match --user, it is not the newest of its
// run or another command holds the run (takeUpRun), or the orchestrator could
// not start), or the failure of a run that was taken up, which
// handleWorkflowOutcome has printed (a printedFailure). It does not end the
// process: the caller closes the runtime first.
//
// For a state machine whose checkpoint is in a store that can claim, the
// command holds a claim on the run from takeUpRun until it returns. The claim
// ends at the command's own deadline (now plus --timeout; no end with
// --timeout 0), and the run's context ends at that same instant, so the
// claim never ends while this command may still start a step. The record
// that a park or a finished run stores has no claim; on every other way out
// the deferred releaseRunClaim takes the claim off the stored record.
func (rt *workflowRuntime) resume(workflowPath string, pattern *loomv1.WorkflowPattern, checkpointFile, workflowID string, decision *loomv1.GateDecision) error {
	var ckpt *loomv1.WorkflowCheckpoint
	var err error
	if workflowID != "" {
		ckpt, err = loadStoredCheckpoint(context.Background(), rt.openCheckpoints, workflowID)
	} else {
		ckpt, err = readCheckpointFile(checkpointFile)
	}
	if err != nil {
		return fmt.Errorf("failed to load checkpoint: %w", err)
	}
	if err := adoptCheckpointTenant(ckpt); err != nil {
		return err
	}

	// The command's clock: the claim's times and the wait's time are read
	// from it.
	clock, sleep := rt.now, rt.sleep
	if clock == nil {
		clock = time.Now
	}
	if sleep == nil {
		sleep = time.Sleep
	}
	timeout := time.Duration(workflowTimeout) * time.Second // 0: no timeout
	// endFor is the end of a claim made at atMs with left of --timeout
	// still to go: 0, a claim with no end, when the command has no timeout.
	endFor := func(atMs int64, left time.Duration) int64 {
		if timeout <= 0 {
			return 0
		}
		return atMs + left.Milliseconds()
	}
	startMs := clock().UnixMilli()

	// First a look at the stored record of the run, which writes nothing: a
	// checkpoint that is not the newest of its run is refused before any
	// decision is applied, a rejection included (a resume of it would run
	// the steps after it again, and a rejection of it would end the record
	// of a run that went on), and so is a run that another command holds.
	// The refusal comes before the command decides or sleeps.
	if err := lookAtRun(context.Background(), rt.openCheckpoints, workflowPath, ckpt, newResumeClaim(startMs, endFor(startMs, timeout)), resumeTakeOver); err != nil {
		return err
	}

	// A run that waits for a time goes on with no decision flag when its
	// time has passed, and is refused before that. The refusal comes before
	// anything is printed, started or claimed, and changes nothing.
	//
	// With --wait-timers and no decision flag, the command first sleeps
	// until the time of the wait the run is parked at, when that time is
	// inside --timeout. It holds no claim while it sleeps: a person can
	// still approve or reject the run from another terminal.
	slept, err := sleepThroughParkedWait(ckpt, decision, workflowWaitTimers, resumeTakeOver, timeout, clock, sleep)
	if err != nil {
		rt.logger.Warn("Resume with --wait-timers refused before the run was taken up",
			zap.String("workflow_id", ckpt.GetWorkflowId()), zap.Duration("slept", slept), zap.Error(err))
		return err
	}
	if slept > 0 {
		rt.logger.Info("Slept in the command through the wait the run is parked at",
			zap.String("workflow_id", ckpt.GetWorkflowId()), zap.Duration("slept", slept))
	}
	now := clock()
	decision, err = resumeDecisionFor(ckpt, decision, now)
	if err != nil {
		return err
	}

	// The run is claimed when the command takes it up: after the decision is
	// settled and after any sleep, before anything of the run starts. The
	// claim is the check that counts. While the command slept, or since its
	// look, another command may have rejected the run, taken it up, or be
	// running its steps; and of two commands that woke at the same instant
	// exactly one gets the claim.
	//
	// The claim ends at the command's deadline: now plus --timeout, less
	// what the command slept for a wait (the sleep counts toward
	// --timeout). sleepThroughParkedWait has refused a wait that leaves
	// nothing of it.
	deadlineMs := endFor(now.UnixMilli(), timeout-slept)
	claim := newResumeClaim(now.UnixMilli(), deadlineMs)
	claimed, err := takeUpRun(context.Background(), rt.openCheckpoints, workflowPath, ckpt, claim, resumeTakeOver)
	if err != nil {
		if slept > 0 {
			rt.logger.Warn("Resume refused after the command slept: the run was ended or taken up meanwhile",
				zap.String("workflow_id", ckpt.GetWorkflowId()), zap.Duration("slept", slept), zap.Error(err))
		}
		return err
	}
	if claimed {
		rt.logger.Info("Claimed the workflow's run for this resume",
			zap.String("workflow_id", ckpt.GetWorkflowId()),
			zap.String("claimant", claim.GetClaimant()),
			zap.Int64("claimed_at_ms", claim.GetClaimedAtMs()),
			zap.Int64("expires_at_ms", claim.GetExpiresAtMs()),
			zap.Bool("take_over", resumeTakeOver))
		defer releaseRunClaim(context.Background(), rt.openCheckpoints, rt.logger, ckpt, claim)
	}

	fmt.Printf("📄 Resuming workflow: %s\n", workflowPath)
	printPatternSummary(pattern)
	fmt.Println(resumeNotice(ckpt, decision.Action))
	if wait, waits := orchestration.TimerParkOf(ckpt); waits {
		fmt.Println(waitResumeNotice(wait, decision.Action, now))
	}

	if decision.Action == loomv1.GateAction_GATE_ACTION_REJECT {
		finishStoredCheckpoint(context.Background(), rt.openCheckpoints, rt.logger, ckpt)
		fmt.Println(rejectedNotice(ckpt))
		return nil
	}

	trusted, err := workflowTrust(workflowPath)
	if err != nil {
		return err
	}
	if err := rt.startOrchestrator(pattern, false, trusted); err != nil {
		return err
	}

	fmt.Println("\n⚡ Resuming workflow...")
	startTime := time.Now()

	ctx := context.Background()
	switch {
	case claimed && deadlineMs != 0:
		// The claim ends at deadlineMs, so the run ends there too: the
		// timeout of a claimed run counts from the claim, less a sleep
		// for a wait, and not from here.
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, time.UnixMilli(deadlineMs))
		defer cancel()
	case workflowTimeout > 0:
		// A run that is not claimed keeps its timer from here; a sleep for
		// a wait is taken off it.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout-slept)
		defer cancel()
	}

	if claimed {
		// An interrupt (Ctrl-C) or a request to end (SIGTERM) ends the run's
		// context, so that the run stops and the command returns: the
		// deferred release then takes the claim off. Without this the
		// process would end at once and leave a claim that holds until its
		// end, and the next resume would need --take-over. After the first
		// signal the handler is removed: a second one ends the process at
		// once, as it does for every other command, and that leaves the
		// claim.
		var stopSignals context.CancelFunc
		ctx, stopSignals = signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
		defer stopSignals()
		go func(ctx context.Context) {
			<-ctx.Done()
			stopSignals()
		}(ctx)
	}

	result, err := rt.orchestrator.ResumeWorkflow(rt.runContext(ctx), pattern, ckpt, decision)
	if resumeFinished(err) {
		finishStoredCheckpoint(context.Background(), rt.openCheckpoints, rt.logger, ckpt)
	}
	return handleWorkflowOutcome(rt, workflowPath, result, err, time.Since(startTime))
}

// errOneResumeDecision is the refusal of a resume that was given no decision
// flag, or more than one.
var errOneResumeDecision = errors.New("exactly one of --approve, --revise \"feedback\", or --reject is required")

// buildResumeDecision maps the resume flags to a GateDecision. More than one
// of --approve / --revise / --reject is refused here. None of them gives a
// nil decision and no error: which park takes a resume with no decision is
// known only when the checkpoint is read, and resumeDecisionFor settles it
// then (a run that waits for a time; every other park is refused with
// errOneResumeDecision).
func buildResumeDecision() (*loomv1.GateDecision, error) {
	set := 0
	if resumeApprove {
		set++
	}
	if resumeReject {
		set++
	}
	if resumeRevise != "" {
		set++
	}
	if set > 1 {
		return nil, errOneResumeDecision
	}
	if set == 0 {
		return nil, nil
	}
	switch {
	case resumeApprove:
		return &loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_APPROVE}, nil
	case resumeReject:
		return &loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_REJECT}, nil
	default:
		return &loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_REVISE, Feedback: resumeRevise}, nil
	}
}

// handleWorkflowOutcome prints the result of a run/resume, handling HITL
// suspension (write checkpoint + resume instructions) and rejection.
//
// It returns nil for a run that completed, parked or was rejected. For a run
// that failed, and for a park whose checkpoint could not be written, it
// prints the failure and returns it as a printedFailure. It does not end the
// process: the spans of the run are exported when the caller closes the
// runtime, and exitOnWorkflowFailure ends the process after that.
func handleWorkflowOutcome(rt *workflowRuntime, workflowPath string, result *loomv1.WorkflowResult, err error, duration time.Duration) error {
	var suspended *orchestration.WorkflowSuspended
	if errors.As(err, &suspended) {
		return writeCheckpointAndPrintGate(rt, workflowPath, suspended.Checkpoint)
	}
	var rejected *orchestration.GateRejected
	if errors.As(err, &rejected) {
		// Where names what was rejected: a stage gate, a state's gate, or a
		// state machine's park and its reason.
		fmt.Printf("\n🛑 Workflow rejected at %s.\n", rejected.Where())
		if rejected.Feedback != "" {
			fmt.Printf("   Feedback: %s\n", rejected.Feedback)
		}
		return nil
	}
	if err != nil {
		return printFailure("\n❌ Execution failed: %v\n", err)
	}
	printWorkflowResult(result, duration)
	return nil
}

// resumeTakeOverFlagHelp is the --take-over help text of resume. It says what
// the flag costs when it is used on a command that is not dead.
const resumeTakeOverFlagHelp = "Resume a state machine although another command's claim on its run still holds, and replace that claim with this command's. Use it only when the other command was killed: if it is still alive, the steps after the park run twice"

// workflowTrustFlagHelp is the --trust help text shared by run and resume.
const workflowTrustFlagHelp = "Run the workflow file as your own even though it is in the saved-workflows folder ($LOOM_DATA_DIR/workflows), which a remote caller can write. A saved workflow that a delegate state names is never trusted"

// workflowWaitTimersFlagHelp is the --wait-timers help text shared by run and
// resume.
const workflowWaitTimersFlagHelp = "Sleep in the command through a state machine's wait states until their time, instead of parking the run at each. A wait that ends at or after --timeout is not slept into: the run parks at it. A process that ends during a sleep keeps no checkpoint of it"

// workflowUserFlagHelp is the --user help text shared by run and resume.
const workflowUserFlagHelp = "Tenant user ID that owns the workflow checkpoint in the storage backend (postgres: required for run and for resume --workflow-id; a resume from a checkpoint file uses the tenant the file records)"

// workflowStorageTimeout bounds opening the storage backend and each
// checkpoint call to it. pgxdriver.NewPool pings before it returns, so an
// unreachable Postgres host would otherwise stall the command for over a
// minute. A var so tests can shorten it.
var workflowStorageTimeout = 10 * time.Second

// errCheckpointTenantRequired is returned when the storage backend is
// postgres and no --user names the tenant. Postgres row-level security needs a
// real tenant, and guessing one would read or write another user's rows.
var errCheckpointTenantRequired = errors.New("the storage backend is postgres: --user is required (it selects the tenant whose workflow checkpoints are read and written)")

// workflowCheckpointUserID resolves the tenant that owns checkpoints in the
// storage backend: the explicit --user; on postgres, --user is required (the
// same rule as `looms hitl`, openHITLStore); on SQLite, types.DefaultUserID
// when --user is not given. SQLite differs from `looms hitl` in one way:
// openHITLStore ignores --user on SQLite because the SQLite human-request
// store has no user column, while SQLite checkpoints are scoped by --user.
func workflowCheckpointUserID() (string, error) {
	if workflowUser != "" {
		return workflowUser, nil
	}
	if storageIsPostgres() {
		return "", errCheckpointTenantRequired
	}
	return types.DefaultUserID, nil
}

// storageIsPostgres reports whether the workflow commands store checkpoints in
// Postgres, where row-level security makes the tenant a real identity.
func storageIsPostgres() bool {
	return config != nil && config.Storage.Backend == "postgres"
}

// checkpointTenant resolves the tenant to read or write a checkpoint as. A
// checkpoint that records its owner (ckpt.TenantUserId, set when the CLI stored
// it) is used under that owner, so finishing it from the checkpoint file
// removes the stored copy whichever --user the resume command carries.
// Otherwise the tenant comes from --user as workflowCheckpointUserID describes.
func checkpointTenant(recorded string) (string, error) {
	if recorded != "" {
		return recorded, nil
	}
	return workflowCheckpointUserID()
}

// adoptCheckpointTenant makes a resume run as the tenant ckpt records, so every
// checkpoint of one workflow stays under one tenant. Without it, a resume that
// omits --user and suspends again would store the next checkpoint under another
// tenant (the orchestrator builds that checkpoint without one), and finishing
// the workflow would delete only the later copy.
//
// With no --user the recorded tenant becomes the resume's --user, which the
// next save, the printed resume commands and the final delete then all use. A
// --user that names a different tenant is an error: two tenants for one
// workflow is never what the operator meant. A checkpoint that records no
// tenant (written by an earlier version, or by a run with no storage backend)
// leaves --user as given.
//
// On postgres, types.DefaultUserID is never adopted. A SQLite run with no
// --user records that name as a fallback, not as an owner, and adopting it
// would have the CLI read, write and delete Postgres rows as a tenant nobody
// chose: the guess errCheckpointTenantRequired exists to prevent. Only an
// explicit --user default-user resumes as that tenant.
func adoptCheckpointTenant(ckpt *loomv1.WorkflowCheckpoint) error {
	recorded := ckpt.GetTenantUserId()
	switch {
	case recorded == "", recorded == workflowUser:
		return nil
	case recorded == types.DefaultUserID && storageIsPostgres():
		return fmt.Errorf("the checkpoint records tenant %q, the name a SQLite run uses when --user is not given, and the storage backend is postgres: pass --user %s to resume as that tenant", recorded, recorded)
	case workflowUser == "":
		workflowUser = recorded
		return nil
	default:
		return fmt.Errorf("--user %q does not match the tenant %q recorded in the checkpoint; omit --user or pass --user %s", workflowUser, recorded, recorded)
	}
}

// checkpointHandle is an open CheckpointStore and the context its calls must
// carry (the tenant, and the deadline of the open).
type checkpointHandle struct {
	store checkpoint.CheckpointStore
	ctx   context.Context
	close func()
}

// openCheckpointStoreFunc opens the workflow checkpoint store on demand. The
// workflow commands call it only when a checkpoint is saved, looked up by
// workflow ID, or consumed, so a run that never suspends and a resume from a
// checkpoint file never touch the storage backend until then.
type openCheckpointStoreFunc func(ctx context.Context, userID string) (*checkpointHandle, error)

// openCheckpointStore opens the configured storage backend, the same way
// `looms hitl` does (openHITLStore): it does not run migrations, which belong
// to `looms serve` and `looms upgrade`, so a CLI invocation never changes a
// shared database's schema. userID is the tenant the store's calls run as; the
// caller resolves it (checkpointTenant) before opening, so a postgres config
// without a tenant fails before any network call.
func openCheckpointStore(ctx context.Context, tracer observability.Tracer, userID string) (*checkpointHandle, error) {
	sb, err := backend.NewStorageBackend(ctx, config.BuildProtoStorageConfig(), tracer)
	if err != nil {
		return nil, fmt.Errorf("failed to open storage backend: %w", err)
	}
	csp, ok := sb.(backend.CheckpointStoreProvider)
	if !ok || csp.CheckpointStore() == nil {
		_ = sb.Close()
		return nil, errors.New("the configured storage backend does not support workflow checkpoints")
	}
	return &checkpointHandle{
		store: csp.CheckpointStore(),
		ctx:   types.ContextWithUserID(ctx, userID),
		close: func() { _ = sb.Close() },
	}, nil
}

// withCheckpointStore resolves the tenant (recordedTenant, else --user), opens
// the store, runs fn against it, and closes it, all within
// workflowStorageTimeout. The tenant is resolved before the open, so a postgres
// config without one fails without a network call.
func withCheckpointStore(ctx context.Context, open openCheckpointStoreFunc, recordedTenant string, fn func(ctx context.Context, store checkpoint.CheckpointStore) error) error {
	userID, err := checkpointTenant(recordedTenant)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, workflowStorageTimeout)
	defer cancel()
	h, err := open(ctx, userID)
	if err != nil {
		return err
	}
	defer h.close()
	return fn(h.ctx, h.store)
}

// persistCheckpoint saves ckpt to the local file at path, and additionally to
// the storage backend's CheckpointStore when open can provide one. Both are
// written (not either/or): the file keeps the same-machine resume path
// unchanged, and the store makes ckpt recoverable by workflow ID if the file
// is later unavailable (different machine, wiped container). The store write
// is best-effort: a failure there is logged, not fatal, since the file write
// already made the checkpoint durable for the file resume path. storedInBackend
// reports whether the store write landed, so the caller only offers a
// store-based resume when one is possible. A nil open means no store.
//
// A stored checkpoint is keyed by workflow ID within the tenant, so a second
// suspended run with the same workflow_id (a fixed one in the YAML) replaces
// the first run's stored checkpoint.
//
// logger must be the caller's own *zap.Logger (e.g. rt.logger), not the
// global zap.L() — the `looms workflow` commands never call
// zap.ReplaceGlobals (only cmd_serve.go does), so zap.L() resolves to a Nop
// logger here and would silently discard this warning.
func persistCheckpoint(ctx context.Context, open openCheckpointStoreFunc, logger *zap.Logger, path string, ckpt *loomv1.WorkflowCheckpoint) (storedInBackend bool, err error) {
	// Record the owning tenant in the checkpoint, in the file too, so a resume
	// from the file deletes the stored copy under this tenant instead of
	// whatever --user that resume command happens to carry. With no tenant
	// (postgres without --user) nothing is stored, so nothing is recorded.
	tenant := ""
	if open != nil {
		if userID, terr := workflowCheckpointUserID(); terr == nil {
			tenant = userID
		}
	}
	ckpt = proto.Clone(ckpt).(*loomv1.WorkflowCheckpoint)
	ckpt.TenantUserId = tenant
	// A checkpoint that is written is one that no command has taken up yet.
	// The engine builds every checkpoint new and sets no claim; this keeps
	// that true here whatever the caller passes, so that the record of a
	// park never carries the claim of the command that parked it.
	ckpt.ResumeClaim = nil

	data, err := proto.Marshal(ckpt)
	if err != nil {
		return false, fmt.Errorf("failed to marshal checkpoint: %w", err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return false, fmt.Errorf("failed to write checkpoint %s: %w", path, err)
	}
	if open == nil {
		return false, nil
	}

	err = withCheckpointStore(ctx, open, tenant, func(ctx context.Context, store checkpoint.CheckpointStore) error {
		return store.SaveCheckpoint(ctx, ckpt)
	})
	if err != nil {
		logger.Warn("not persisting workflow checkpoint to storage backend; local file still written (if the storage database has never been migrated, 'looms upgrade' applies the migrations)",
			zap.String("workflow_id", ckpt.GetWorkflowId()), zap.Error(err))
		return false, nil
	}
	return true, nil
}

// readCheckpointFile reads a checkpoint written by persistCheckpoint.
func readCheckpointFile(path string) (*loomv1.WorkflowCheckpoint, error) {
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, fmt.Errorf("failed to read checkpoint file %s: %w", path, err)
	}
	ckpt := &loomv1.WorkflowCheckpoint{}
	if err := proto.Unmarshal(data, ckpt); err != nil {
		return nil, fmt.Errorf("invalid checkpoint file: %w", err)
	}
	return ckpt, nil
}

// loadStoredCheckpoint reads the tenant's checkpoint for workflowID from the
// storage backend. This is the recovery path for a resume where the original
// checkpoint file no longer exists.
func loadStoredCheckpoint(ctx context.Context, open openCheckpointStoreFunc, workflowID string) (*loomv1.WorkflowCheckpoint, error) {
	var ckpt *loomv1.WorkflowCheckpoint
	err := withCheckpointStore(ctx, open, "", func(ctx context.Context, store checkpoint.CheckpointStore) error {
		var err error
		ckpt, err = store.LoadCheckpoint(ctx, workflowID)
		return err
	})
	if err != nil {
		return nil, err
	}
	if ckpt == nil {
		return nil, fmt.Errorf("no checkpoint found for workflow ID %q in the storage backend (checkpoints are scoped to the --user tenant that saved them)", workflowID)
	}
	return ckpt, nil
}

// consumeStoredCheckpoint deletes the stored copy of ckpt once its workflow has
// finished, so the same ID cannot be resumed a second time. The copy is deleted
// under the tenant recorded in ckpt when there is one, else under --user. It is
// best-effort: the workflow already ran, so a failure is logged and the stored
// copy stays resumable.
//
// A checkpoint with no recorded tenant (written by an earlier version, or by a
// run that stored nothing) falls back to --user. On postgres without --user
// that cannot name a tenant, which is logged rather than skipped silently
// because a stored copy may exist. On SQLite the fallback is default-user,
// which deletes nothing when the run used another --user.
func consumeStoredCheckpoint(ctx context.Context, open openCheckpointStoreFunc, logger *zap.Logger, ckpt *loomv1.WorkflowCheckpoint) {
	workflowID := ckpt.GetWorkflowId()
	if open == nil || workflowID == "" {
		return
	}
	err := withCheckpointStore(ctx, open, ckpt.GetTenantUserId(), func(ctx context.Context, store checkpoint.CheckpointStore) error {
		return store.DeleteCheckpoint(ctx, workflowID)
	})
	if err != nil {
		logger.Warn("failed to delete the stored workflow checkpoint; it can still be resumed with --workflow-id (pass --user with the tenant that ran the workflow to delete it)",
			zap.String("workflow_id", workflowID), zap.Error(err))
	}
}

// validateResumeSource requires exactly one place to read the checkpoint
// from: a checkpoint file, or --workflow-id for the storage backend. The two
// are never inferred from each other, so a mistyped file path cannot be
// mistaken for a workflow ID and a stray file cannot shadow a stored one.
func validateResumeSource(checkpointFile, workflowID string) error {
	if (checkpointFile == "") == (workflowID == "") {
		return fmt.Errorf("give exactly one of a checkpoint file or --workflow-id")
	}
	return nil
}

// resumeFinished reports whether a resume ended the workflow: it completed,
// or the gate was rejected. A failure leaves the workflow resumable, and a
// WorkflowSuspended saves its own newer checkpoint under the same ID.
func resumeFinished(err error) bool {
	if err == nil {
		return true
	}
	var rejected *orchestration.GateRejected
	return errors.As(err, &rejected)
}

// writeCheckpointAndPrintGate persists a suspension checkpoint and prints why
// the run stopped, with the commands that take it up (renderSuspension): a
// stage gate for a pipeline or an iterative workflow, any park for a state
// machine. A checkpoint that could not be written is printed and returned as
// a printedFailure; handleWorkflowOutcome calls it.
func writeCheckpointAndPrintGate(rt *workflowRuntime, workflowPath string, ckpt *loomv1.WorkflowCheckpoint) error {
	path := workflowSuspendTo
	if path == "" {
		base := strings.TrimSuffix(filepath.Base(workflowPath), filepath.Ext(workflowPath))
		path = base + ".checkpoint.pb"
	}
	storedInBackend, err := persistCheckpoint(context.Background(), rt.openCheckpoints, rt.logger, path, ckpt)
	if err != nil {
		return printFailure("❌ Failed to persist checkpoint: %v\n", err)
	}
	warnGateTimeoutNotEnforced(rt.logger, ckpt)

	// --user is part of every command when the run had one: a resume that
	// leaves it out would look for the stored copy under another tenant.
	fmt.Print(renderSuspension(ckpt, resumeTarget{
		workflowPath:   workflowPath,
		checkpointPath: path,
		user:           workflowUser,
		stored:         storedInBackend,
	}))
	return nil
}

// warnGateTimeoutNotEnforced logs a warning when the gate a run parked at
// names timeout_seconds. writeCheckpointAndPrintGate calls it for every
// park, of a state machine, a pipeline or an iterative workflow.
//
// This command keeps the checkpoint, so it is the host that would enforce
// the gate's timeout, and it does not: nothing reads the checkpoint until a
// person runs `looms workflow resume`, and that command applies the decision
// it is given whenever it is run. Without the line, a gate with
// `timeout_seconds: 60` and `on_timeout: approve` waits with no sign that
// the two keys do nothing here.
func warnGateTimeoutNotEnforced(logger *zap.Logger, ckpt *loomv1.WorkflowCheckpoint) {
	park := orchestration.ParkOf(ckpt)
	seconds := park.At.GetPendingGate().GetTimeoutSeconds()
	if seconds <= 0 || logger == nil {
		return
	}
	logger.Warn("The gate names timeout_seconds, and looms workflow does not enforce it on a parked gate: the run waits until it is resumed, and on_timeout is not applied",
		zap.String("workflow_id", ckpt.GetWorkflowId()),
		zap.String("parked_at", park.Where()),
		zap.Int32("timeout_seconds", seconds))
}

// gateTimeoutNotice is the line the terminal prompt prints for a gate that
// names timeout_seconds. The engine bounds the context it gives the prompt
// with that timeout, and the prompt reads stdin without it, so the prompt
// waits for an answer however long it takes. An empty string for a gate
// with no timeout.
func gateTimeoutNotice(req *loomv1.HITLGateRequest) string {
	if req.GetTimeoutSeconds() <= 0 {
		return ""
	}
	return fmt.Sprintf("Note: this gate names timeout_seconds: %d. This prompt does not time out, and on_timeout is not applied: it waits for your answer.\n",
		req.GetTimeoutSeconds())
}

// printWorkflowResult prints a completed workflow's results (shared by run
// and resume).
func printWorkflowResult(result *loomv1.WorkflowResult, duration time.Duration) {
	fmt.Println("\n" + strings.Repeat("=", 80))
	fmt.Println("✅ WORKFLOW COMPLETED")
	fmt.Println(strings.Repeat("=", 80))
	fmt.Printf("\nDuration: %.2fs\n", duration.Seconds())
	fmt.Printf("Total cost: $%.4f\n", result.Cost.TotalCostUsd)
	fmt.Printf("Total tokens: %d\n", result.Cost.TotalTokens)
	fmt.Printf("LLM calls: %d\n\n", result.Cost.LlmCalls)

	// Print detailed results based on pattern type
	if debateResult := result.GetDebateResult(); debateResult != nil {
		printDebateResults(result, debateResult)
	} else {
		// Print merged output for non-debate patterns
		fmt.Println("📊 Result:")
		fmt.Println(strings.Repeat("-", 80))
		fmt.Println(result.MergedOutput)
		fmt.Println(strings.Repeat("-", 80))
	}
}

// stdinIsTTY reports whether stdin is an interactive terminal.
func stdinIsTTY() bool {
	fi, err := os.Stdin.Stat()
	if err != nil {
		return false
	}
	return (fi.Mode() & os.ModeCharDevice) != 0
}

// terminalGateHandler decides HITL gates interactively on the terminal.
type terminalGateHandler struct{}

// RequestDecision prompts the user on stdin for a gate decision. It does not
// read its context: a gate's timeout_seconds does not end the prompt, and
// the prompt says so (gateTimeoutNotice).
func (terminalGateHandler) RequestDecision(_ context.Context, req *loomv1.HITLGateRequest) (*loomv1.GateDecision, error) {
	fmt.Println("\n" + strings.Repeat("=", 80))
	fmt.Println("⏸  HUMAN REVIEW REQUIRED")
	fmt.Println(strings.Repeat("=", 80))
	fmt.Printf("\nStage %d (%s) asks:\n\n%s\n", req.StageNumber, req.StageAgentId, req.Question)
	output := req.StageOutput
	if len(output) > 4000 {
		output = output[:4000] + "\n... (truncated)"
	}
	fmt.Println("\n--- Output under review " + strings.Repeat("-", 55))
	fmt.Println(output)
	fmt.Println(strings.Repeat("-", 80))
	fmt.Print(gateTimeoutNotice(req))

	reader := bufio.NewReader(os.Stdin)
	for {
		fmt.Print("\nDecision — [a]pprove / [r]evise / re[j]ect / [s]uspend to checkpoint: ")
		line, err := reader.ReadString('\n')
		if err != nil {
			return nil, fmt.Errorf("failed to read decision: %w", err)
		}
		switch strings.ToLower(strings.TrimSpace(line)) {
		case "a", "approve":
			return &loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_APPROVE, DecidedBy: "terminal"}, nil
		case "j", "reject":
			return &loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_REJECT, DecidedBy: "terminal"}, nil
		case "s", "suspend":
			return nil, orchestration.ErrSuspendWorkflow
		case "r", "revise":
			fmt.Print("Revision feedback: ")
			feedback, err := reader.ReadString('\n')
			if err != nil {
				return nil, fmt.Errorf("failed to read feedback: %w", err)
			}
			feedback = strings.TrimSpace(feedback)
			if feedback == "" {
				fmt.Println("Feedback is required for a revision.")
				continue
			}
			return &loomv1.GateDecision{Action: loomv1.GateAction_GATE_ACTION_REVISE, Feedback: feedback, DecidedBy: "terminal"}, nil
		default:
			fmt.Println("Please answer a, r, j, or s.")
		}
	}
}

// workflowRuntime bundles the orchestrator and everything it depends on for a
// CLI workflow execution, plus the teardown for those dependencies.
type workflowRuntime struct {
	orchestrator *orchestration.Orchestrator // nil until startOrchestrator runs
	registry     *agent.Registry             // nil until startOrchestrator runs
	logger       *zap.Logger
	tracer       observability.Tracer
	// openCheckpoints opens the checkpoint store on demand; see
	// openCheckpointStoreFunc.
	openCheckpoints openCheckpointStoreFunc
	closers         []func()
	// newLLM creates the run's LLM provider and names it. nil means
	// createLLMProvider (the looms config); a test sets a scripted one.
	newLLM func() (agent.LLMProvider, string)
	// now and sleep are the clock of `looms workflow resume --wait-timers`
	// for the wait a run is parked at (sleepThroughParkedWait). nil means
	// time.Now and time.Sleep; a test gives its own.
	now   func() time.Time
	sleep func(time.Duration)
	// tenant is the user the run's agents work as, set when their sessions
	// are in postgres (see startOrchestrator); "" adds none (runContext).
	tenant string
}

// runContext is the context a run or a resume executes under: ctx with the
// run's tenant, when startOrchestrator set one.
func (rt *workflowRuntime) runContext(ctx context.Context) context.Context {
	if rt.tenant == "" {
		return ctx
	}
	return types.ContextWithUserID(ctx, rt.tenant)
}

// Close waits for the agents' background decision shadows, then tears down
// runtime dependencies in reverse construction order. The wait comes first
// because the shadow store is one of the closers.
func (rt *workflowRuntime) Close() {
	if rt.registry != nil {
		rt.registry.WaitDecisionShadows()
	}
	for i := len(rt.closers) - 1; i >= 0; i-- {
		rt.closers[i]()
	}
}

// setupWorkflowRuntime creates the LLM provider, observability, stores, agent
// registry, communication infrastructure, and orchestrator for the pattern,
// then creates and registers every referenced agent with the standard
// auto-injected tools. When promptGates is true, HITL gates are decided
// interactively on the terminal; otherwise they suspend with a checkpoint.
func setupWorkflowRuntime(pattern *loomv1.WorkflowPattern, promptGates, trusted bool) (*workflowRuntime, error) {
	rt, err := newWorkflowRuntime()
	if err != nil {
		return nil, err
	}
	if err := rt.startOrchestrator(pattern, promptGates, trusted); err != nil {
		rt.Close()
		return nil, err
	}
	return rt, nil
}

// newWorkflowRuntime builds the part of the runtime every workflow command
// needs: the logger, the tracer, and the opener for the checkpoint store. It
// creates no LLM provider and no agents and opens no storage backend, so a
// command that only reads a checkpoint file (resume --reject) can stop here.
func newWorkflowRuntime() (*workflowRuntime, error) {
	rt := &workflowRuntime{}
	ok := false
	defer func() {
		if !ok {
			rt.Close()
		}
	}()

	// Create production logger with INFO level (stack traces only for ERROR level)
	zapConfig := zap.NewProductionConfig()
	zapConfig.Level = zap.NewAtomicLevelAt(zap.InfoLevel)
	logger, err := zapConfig.Build(zap.AddStacktrace(zap.ErrorLevel))
	if err != nil {
		return nil, fmt.Errorf("failed to create logger: %w", err)
	}
	rt.logger = logger
	rt.closers = append(rt.closers, func() { _ = logger.Sync() })

	// Create tracer based on observability mode (matches cmd_serve.go logic)
	var tracer observability.Tracer

	applyOTLPEnvOverride(&config.Observability, logger)

	if config.Observability.Enabled {
		mode := config.Observability.Mode
		if mode == "" {
			if config.Observability.OTLPEndpoint != "" {
				mode = "otel"
			} else if config.Observability.HawkEndpoint != "" {
				mode = "service"
			} else {
				mode = "embedded"
			}
		}

		switch mode {
		case "embedded":
			logger.Info("Observability enabled with embedded storage",
				zap.String("storage_type", config.Observability.StorageType),
				zap.String("sqlite_path", config.Observability.SQLitePath))

			storageType := config.Observability.StorageType
			if storageType == "" {
				storageType = "memory"
			}

			flushInterval := 5 * time.Second // Shorter flush for workflows
			if config.Observability.FlushInterval != "" {
				if duration, err := time.ParseDuration(config.Observability.FlushInterval); err == nil {
					flushInterval = duration
				}
			}

			embeddedTracer, err := observability.NewEmbeddedTracer(&observability.EmbeddedConfig{
				StorageType:   storageType,
				SQLitePath:    config.Observability.SQLitePath,
				FlushInterval: flushInterval,
				Logger:        logger,
			})
			if err != nil {
				logger.Warn("Failed to create embedded tracer, using no-op tracer", zap.Error(err))
				tracer = observability.NewNoOpTracer()
			} else {
				tracer = embeddedTracer
				rt.closers = append(rt.closers, func() {
					if err := embeddedTracer.Close(); err != nil {
						logger.Warn("Failed to close embedded tracer", zap.Error(err))
					}
				})
			}

		case "service":
			hawkTracer, err := observability.NewHawkTracer(observability.HawkConfig{
				Endpoint: config.Observability.HawkEndpoint,
				APIKey:   config.Observability.HawkAPIKey,
			})
			if err != nil {
				logger.Warn("Failed to create Hawk tracer, using no-op tracer", zap.Error(err))
				tracer = observability.NewNoOpTracer()
			} else {
				tracer = hawkTracer
				logger.Info("Observability enabled for workflow", zap.String("endpoint", config.Observability.HawkEndpoint))
				// The Hawk tracer keeps spans in a buffer and sends them on
				// a timer; its Close sends what the buffer still holds.
				// Without this closer, a command that ended before the next
				// tick lost those spans, on every exit. Close has no
				// deadline of its own: against an endpoint that refuses the
				// connection it tries four times, about seven seconds in
				// all. NewHawkTracer returns an interface in a build without
				// the tag hawk and the tracer itself with it, so the closer
				// is found through the interface in both.
				if closer, ok := observability.Tracer(hawkTracer).(interface{ Close() error }); ok {
					rt.closers = append(rt.closers, func() {
						if err := closer.Close(); err != nil {
							logger.Warn("Failed to close Hawk tracer: its last spans may not have been sent", zap.Error(err))
						}
					})
				}
			}

		case "otel":
			logger.Info("Observability enabled with OTLP export",
				zap.String("endpoint", config.Observability.OTLPEndpoint))
			otelTracer, err := observability.NewOTelTracer(observability.OTelConfig{
				Endpoint:       config.Observability.OTLPEndpoint,
				Headers:        config.Observability.OTLPHeaders,
				Insecure:       config.Observability.OTLPInsecure,
				ServiceName:    otlpServiceName("looms-workflow"),
				ServiceVersion: rootCmd.Version,
				Privacy: observability.PrivacyConfig{
					RedactCredentials: true,
					RedactPII:         true,
				},
				SpanFilter: observability.SpanFilterConfig{
					IncludePrefixes: config.Observability.OTLPIncludeSpans,
				},
			})
			if err != nil {
				logger.Warn("Failed to create OTLP tracer, using no-op tracer", zap.Error(err))
				tracer = observability.NewNoOpTracer()
			} else {
				tracer = otelTracer
				rt.closers = append(rt.closers, func() {
					ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
					defer cancel()
					if err := otelTracer.Shutdown(ctx); err != nil {
						logger.Warn("Failed to shut down OTLP tracer", zap.Error(err))
					}
				})
			}

		default:
			tracer = observability.NewNoOpTracer()
		}
	} else {
		tracer = observability.NewNoOpTracer()
	}

	rt.tracer = tracer
	rt.openCheckpoints = func(ctx context.Context, userID string) (*checkpointHandle, error) {
		return openCheckpointStore(ctx, tracer, userID)
	}

	ok = true
	return rt, nil
}

// sqliteBackendAt is whether the storage backend built from cfg is the SQLite
// file at dbPath. Both are open by the time it is asked, so both files exist.
func sqliteBackendAt(cfg *loomv1.StorageConfig, dbPath string) bool {
	if cfg.GetBackend() != loomv1.StorageBackendType_STORAGE_BACKEND_TYPE_SQLITE {
		return false
	}
	backendPath := cfg.GetSqlite().GetPath()
	if backendPath == "" {
		backendPath = filepath.Join(loomconfig.GetLoomDataDir(), "loom.db")
	}
	a, errA := os.Stat(backendPath)
	b, errB := os.Stat(dbPath)
	return errA == nil && errB == nil && os.SameFile(a, b)
}

// workflowRegistryConfig is rc with the server-level settings of cfg that
// `looms serve` also gives its registry: MaxTokens, the server's
// llm.max_tokens, which an agent with no max_tokens of its own sends and
// reserves (agent.WithServerMaxTokens). startOrchestrator calls it, so a
// workflow agent's step check reserves what its client sends.
func workflowRegistryConfig(rc agent.RegistryConfig, cfg *Config) agent.RegistryConfig {
	if cfg != nil {
		rc.MaxTokens = cfg.LLM.MaxTokens
	}
	return rc
}

// startOrchestrator creates the LLM provider, session store, agent registry,
// communication infrastructure and orchestrator for the pattern, then creates
// and registers every referenced agent with the standard auto-injected tools.
// Everything it opens is added to rt.closers, so rt.Close releases it.
//
// A state machine also gets what it needs to run (see needsEventLog): an
// execution log on every agent, the agents' tools for its tool states
// (orchestration.AgentTools), and the saved workflows in
// $LOOM_DATA_DIR/workflows for its delegate states that name one.
//
// trusted marks pattern as the operator's own (workflowFileTrusted): its tool
// states keep the agents' tools as configured. A saved workflow that one of
// its delegate states names is held to workflows.remote_tool_state_tools
// whatever trusted says.
func (rt *workflowRuntime) startOrchestrator(pattern *loomv1.WorkflowPattern, promptGates, trusted bool) error {
	logger, tracer := rt.logger, rt.tracer

	// Initialize LLM provider. With no provider the error comes back, and
	// the process does not end here: the runtime is open by now (the resume
	// path), and its caller closes it.
	var llmProvider agent.LLMProvider
	var providerName string
	if rt.newLLM != nil {
		llmProvider, providerName = rt.newLLM()
	} else {
		var err error
		if llmProvider, providerName, err = configuredLLMProvider(logger); err != nil {
			return err
		}
	}
	fmt.Printf("\n🤖 LLM Provider: %s\n", providerName)
	fmt.Printf("   Model: %s\n\n", llmProvider.Model())

	dbPath := config.Database.Path
	if dbPath == "" {
		dbPath = filepath.Join(loomconfig.GetLoomDataDir(), "loom.db")
	}

	// The storage backend `looms serve` uses. It keeps the decision layer's
	// shadow rows and, when the run needs one, the execution log, whose store
	// holds the session lease (the lock that keeps a workflow turn and a
	// served turn on one session from running together). Without the log the
	// lease is opt-in (session_lease.enabled).
	storageConfig := config.BuildProtoStorageConfig()
	// openWorkflowBackend, not backend.NewStorageBackend: a backend that
	// cannot be opened must come back as a nil interface, or the `!= nil`
	// checks below pass a nil *SQLiteBackend on and its first call panics.
	storageBackend, sbErr := openWorkflowBackend(context.Background(), storageConfig, tracer)
	var migErr error
	if sbErr != nil {
		logger.Warn("Storage backend unavailable; decision shadow rows will not be persisted", zap.Error(sbErr))
	} else {
		rt.closers = append(rt.closers, func() { _ = storageBackend.Close() })
		// Migrate as `looms serve` does: a schema behind this binary makes
		// every shadow insert and every execution-log write fail.
		if migErr = storageBackend.Migrate(context.Background()); migErr != nil {
			logger.Warn("Storage migration failed; decision shadow rows may not be persisted", zap.Error(migErr))
		}
	}

	executionLog, err := workflowExecutionLog(pattern, storageBackend, errors.Join(sbErr, migErr))
	if err != nil {
		return err
	}

	// Session store, and the session lease. The lease row references the
	// session's row, so the two must be in one database.
	//
	// With an execution log (every state machine, and every run when
	// execution_log.enabled is set) the sessions are the storage backend's, as
	// in `looms serve`, and the log's store holds the lease (agent.WithEventLog).
	//
	// Without one the sessions are in the SQLite file at dbPath, and the lease
	// is opt-in (session_lease.enabled, workflowLeaseStore): it is held only
	// when the setting is on and the storage backend is that same file. With
	// the setting off the turns take no lock, as on `looms serve`. Asked for
	// and not to be had, the workflow still runs, unlocked, and says so.
	var sessionStore agent.SessionStorage
	var sessionLeases eventlog.SessionLeaseStore
	if executionLog != nil {
		sessionStore = storageBackend.SessionStorage()
		if storageIsPostgres() {
			// Postgres row-level security needs a real tenant on every
			// session write; it is the same tenant the checkpoints use.
			tenant, tErr := workflowCheckpointUserID()
			if tErr != nil {
				return fmt.Errorf("a run with the execution log on stores its sessions in postgres: %w", tErr)
			}
			rt.tenant = tenant
		}
		logger.Info("Execution log enabled for this workflow run",
			zap.Bool("state_machine", pattern.GetStateMachine() != nil),
			zap.Bool("execution_log_enabled", config.ExecutionLog.Enabled))
	} else {
		sqliteSessions, err := agent.NewSessionStore(dbPath, tracer)
		if err != nil {
			return fmt.Errorf("failed to create session store: %w", err)
		}
		rt.closers = append(rt.closers, func() { _ = sqliteSessions.Close() })
		sessionStore = sqliteSessions
		var leaseErr error
		if sessionLeases, leaseErr = workflowLeaseStore(context.Background(), config, storageConfig, storageBackend, dbPath); leaseErr != nil {
			logger.Warn("session_lease.enabled is set, but the session lease is not available; turns run unlocked", zap.Error(leaseErr))
		}
	}

	// Initialize MCP manager if MCP servers are configured
	var mcpMgr *mcpManager
	if len(config.MCP.Servers) > 0 {
		logger.Info("Initializing MCP servers for workflow", zap.Int("count", len(config.MCP.Servers)))
		mcpMgr, err = initializeMCPManager(config, logger)
		if err != nil {
			logger.Warn("Failed to initialize MCP manager", zap.Error(err))
			logger.Warn("Agents will not have access to MCP tools")
		} else {
			logger.Info("MCP manager initialized successfully", zap.Int("servers_started", len(config.MCP.Servers)))
		}
	}

	// Determine config directory for agent YAMLs
	configDir := loomconfig.GetLoomDataDir()

	// Create agent registry to load agent configurations with MCP tools
	var mcpManager *manager.Manager
	if mcpMgr != nil {
		mcpManager = mcpMgr.GetManager()
	}

	registry, err := agent.NewRegistry(workflowRegistryConfig(agent.RegistryConfig{
		ConfigDir:         configDir,
		DBPath:            dbPath,
		MCPManager:        mcpManager,
		LLMProvider:       llmProvider,
		Logger:            logger,
		Tracer:            tracer,
		SessionStore:      sessionStore,
		EventLogStore:     executionLog,
		SessionLeaseStore: sessionLeases,
	}, config))
	if err != nil {
		return fmt.Errorf("failed to create agent registry: %w", err)
	}
	rt.registry = registry

	// Decision-layer shadow store: shadow rows from workflow runs land where
	// `loom decision report` reads.
	if storageBackend != nil {
		if dsp, ok := storageBackend.(backend.DecisionShadowProvider); ok {
			registry.SetDecisionShadowStore(dsp.DecisionShadowStore())
		}
	}

	// Initialize MessageBus and SharedMemory for workflow communication
	// This enables autonomous agent coordination in iterative workflows
	memoryStore := communication.NewMemoryStore(5 * time.Minute)
	messageBus := communication.NewMessageBus(memoryStore, nil, tracer, logger)
	sharedMemory, err := communication.NewSharedMemoryStore(tracer, logger)
	if err != nil {
		return fmt.Errorf("failed to create shared memory: %w", err)
	}
	logger.Info("Initialized communication infrastructure",
		zap.Bool("message_bus", true),
		zap.Bool("shared_memory", true))

	// Create LLM concurrency semaphore to prevent rate limiting
	llmConcurrencyLimit := 2
	llmSemaphore := make(chan struct{}, llmConcurrencyLimit)
	logger.Info("LLM concurrency limit configured for workflow execution",
		zap.Int("limit", llmConcurrencyLimit))

	workflowPrompts, err := createPromptRegistry(config, logger)
	if err != nil {
		return fmt.Errorf("failed to create prompt registry: %w", err)
	}

	// HITL gates: prompt on the terminal when interactive, otherwise leave
	// the handler nil so gates suspend with a durable checkpoint.
	var hitlHandler orchestration.HITLHandler
	if promptGates {
		hitlHandler = terminalGateHandler{}
	}

	// Create orchestrator with registry and communication infrastructure
	orchestrator := orchestration.NewOrchestrator(orchestration.Config{
		Registry:     registry,
		Logger:       logger,
		Tracer:       tracer,
		LLMProvider:  llmProvider,
		MessageBus:   messageBus,
		SharedMemory: sharedMemory,
		LLMSemaphore: llmSemaphore,
		HITLHandler:  hitlHandler,
		// --wait-timers: the walk sleeps in a wait state until its time. The
		// run's context, which --timeout bounds, ends the sleep.
		WaitInProcess: workflowWaitTimers,
		// A delegate state that names a workflow finds it among the saved
		// workflows, as ExecuteWorkflow's workflow_ref does in looms serve.
		WorkflowResolver: orchestration.WorkflowsIn(registry.WorkflowsDir()),
		EventLogRemedy:   cliEventLogRemedy,
		// The engine's text comes from prompts.source when it is set, as in
		// looms serve; otherwise from the Go defaults.
		Prompts: workflowPrompts,
		// The file named on the command line keeps the agents' tools as
		// configured when it is the operator's own (trusted); a saved
		// workflow it names by a delegate state never does. Every dir is
		// held to workflows.dir_roots, as on looms serve.
		PatternPolicy: runPolicy(config.Workflows, viper.ConfigFileUsed(), trusted),
	})
	// Tool states, edge hooks and computed destinations run with the tools of
	// the workflow's own agents, under each agent's admission chain. This
	// command sets no chain and no permission checker on its agents: the
	// registry config above has neither, and tools.hooks and
	// tools.permissions are not read here.
	orchestrator.SetToolExecutor(orchestration.AgentTools(orchestrator))

	// Load all agent configs from the directory first
	ctx := context.Background()
	fmt.Println("🔧 Loading agents from registry...")
	if err := registry.LoadAgents(ctx); err != nil {
		return fmt.Errorf("failed to load agents: %w", err)
	}

	// Extract agent IDs from workflow
	agentIDs := orchestration.ExtractAgentIDs(pattern)

	// Check if this is an iterative workflow with restart enabled
	isIterativeWithRestart := false
	if iterative := pattern.GetIterative(); iterative != nil {
		if iterative.RestartPolicy != nil && iterative.RestartPolicy.Enabled {
			isIterativeWithRestart = true
			logger.Info("Iterative workflow with restart policy detected",
				zap.Int32("max_iterations", iterative.MaxIterations),
				zap.String("restart_topic", iterative.RestartTopic))
		}
	}

	// Create and register each agent needed for the workflow
	fmt.Println("🔧 Creating and registering agents:")
	for _, agentID := range agentIDs {
		// Create agent (builds from config and initializes tools including MCP)
		logger.Info("Creating agent", zap.String("agent", agentID))
		ag, err := registry.CreateAgent(ctx, agentID)
		if err != nil {
			return fmt.Errorf("failed to create agent %s: %w", agentID, err)
		}

		// Start the agent (marks as running)
		if err := registry.StartAgent(ctx, agentID); err != nil {
			return fmt.Errorf("failed to start agent %s: %w", agentID, err)
		}

		// Auto-inject restart coordination tool for iterative workflows
		if isIterativeWithRestart {
			restartTool := builtin.NewPublishRestartTool(messageBus, agentID)
			ag.RegisterTool(restartTool)
			logger.Info("Injected restart coordination tool",
				zap.String("agent", agentID),
				zap.String("tool", restartTool.Name()))
		}

		// Auto-inject presentation tools for all workflow agents
		// These tools enable agents to query and visualize workflow data
		topNTool := builtin.NewTopNQueryTool(sharedMemory, agentID)
		ag.RegisterTool(topNTool)

		groupByTool := builtin.NewGroupByQueryTool(sharedMemory, agentID)
		ag.RegisterTool(groupByTool)

		vizTool := visualization.NewVisualizationTool()
		ag.RegisterTool(vizTool)

		// Auto-inject file_write tool so agents can save reports/results
		fileWriteTool := builtin.NewFileWriteTool("")
		ag.RegisterTool(fileWriteTool)

		// Auto-inject shared memory tools for hybrid context passing (v3.13+)
		// Agents can read full stage outputs from SharedMemory when truncated context isn't enough
		sharedMemReadTool := builtin.NewSharedMemoryReadTool(sharedMemory, agentID)
		ag.RegisterTool(sharedMemReadTool)

		sharedMemWriteTool := builtin.NewSharedMemoryWriteTool(sharedMemory, agentID)
		ag.RegisterTool(sharedMemWriteTool)

		// Auto-inject pub-sub tools for broadcast communication
		// Note: subscribe/receive_broadcast removed - workflow agents auto-subscribed and messages auto-injected
		publishTool := builtin.NewPublishTool(messageBus, agentID)
		ag.RegisterTool(publishTool)

		logger.Info("Injected presentation and communication tools",
			zap.String("agent", agentID),
			zap.Int("presentation_tools", 4),
			zap.Int("communication_tools", 3))

		orchestrator.RegisterAgent(agentID, ag)
		toolCount := ag.ToolCount()
		if toolCount > 0 {
			fmt.Printf("   - %s (%d tools)\n", agentID, toolCount)
		} else {
			fmt.Printf("   - %s\n", agentID)
		}
	}

	rt.orchestrator = orchestrator
	return nil
}

// needsEventLog reports whether a workflow run needs an execution log on its
// agents: always for a state machine, which refuses an agent without one
// (orchestration.ErrNoEventLog), and for every run when execution_log.enabled
// is set, the key `looms serve` reads for the same log.
func needsEventLog(pattern *loomv1.WorkflowPattern) bool {
	return pattern.GetStateMachine() != nil || (config != nil && config.ExecutionLog.Enabled)
}

// workflowExecutionLog is the execution log the run's agents record, or nil
// when the run does not need one (needsEventLog). storageErr is why the
// storage backend could not be opened or migrated, or nil. A run that needs
// the log and cannot have it is an error that names the cause, before any
// agent is built.
func workflowExecutionLog(pattern *loomv1.WorkflowPattern, sb backend.StorageBackend, storageErr error) (eventlog.EventLogStore, error) {
	if !needsEventLog(pattern) {
		return nil, nil
	}
	why := "execution_log.enabled is set"
	if pattern.GetStateMachine() != nil {
		why = "a state-machine workflow runs one turn at a time per session, and that needs the execution log"
	}
	if storageErr != nil {
		return nil, fmt.Errorf("%s, but the storage backend is not usable (check the storage section of looms.yaml): %w", why, storageErr)
	}
	elp, ok := sb.(backend.EventLogProvider)
	if !ok || elp.EventLogStore() == nil {
		return nil, fmt.Errorf("%s, but the storage backend %q does not provide an execution log", why, config.Storage.Backend)
	}
	return elp.EventLogStore(), nil
}

// cliEventLogRemedy ends an ErrNoEventLog refusal on `looms workflow run`.
// This command gives every agent it builds the storage backend's execution
// log, so an agent without one did not come from this command's registry.
const cliEventLogRemedy = "looms workflow run gives every agent it builds from $LOOM_DATA_DIR/agents the storage backend's execution log; an agent without one was not built by this command"

// printDebateResults prints detailed debate results with thinking, tool usage, and model info.
func printDebateResults(result *loomv1.WorkflowResult, debateResult *loomv1.DebateResult) {
	fmt.Println("🎭 Debate Results:")
	fmt.Println(strings.Repeat("=", 80))

	// Print each round
	for _, round := range debateResult.Rounds {
		fmt.Printf("\n## Round %d\n\n", round.RoundNumber)

		for _, pos := range round.Positions {
			fmt.Printf("### %s\n", pos.AgentId)

			// Show model info
			if pos.Model != "" {
				fmt.Printf("**Model:** %s", pos.Model)
				if pos.Provider != "" {
					fmt.Printf(" (%s)", pos.Provider)
				}
				fmt.Printf("\n")
			}

			fmt.Printf("**Confidence:** %.0f%%\n\n", pos.Confidence*100)

			// Show tool usage
			if pos.ToolCallCount > 0 {
				fmt.Printf("**Tools Used** (%d calls): %s\n\n",
					pos.ToolCallCount,
					strings.Join(pos.ToolsUsed, ", "))
			}

			// Show thinking process if available
			if pos.Thinking != "" {
				fmt.Printf("**Reasoning:**\n```\n%s\n```\n\n", pos.Thinking)
			}

			fmt.Printf("**Position:** %s\n\n", pos.Position)

			if len(pos.Arguments) > 0 {
				fmt.Printf("**Arguments:**\n")
				for i, arg := range pos.Arguments {
					fmt.Printf("%d. %s\n", i+1, arg)
				}
				fmt.Printf("\n")
			}
		}

		if round.Synthesis != "" {
			fmt.Printf("**Round Synthesis:**\n%s\n\n", round.Synthesis)
		}

		if round.ConsensusReached {
			fmt.Println("✅ Consensus reached in this round!")
		}

		fmt.Println(strings.Repeat("-", 80))
	}

	// Print final consensus
	fmt.Println("\n## Final Consensus")
	fmt.Println()
	fmt.Println(debateResult.Consensus)
	fmt.Println()

	if debateResult.ConsensusAchieved {
		fmt.Println("✅ Full consensus achieved")
	} else {
		fmt.Println("⚠️  No full consensus - showing best synthesis")
	}

	if debateResult.ModeratorSynthesis != "" {
		fmt.Println("\n## Moderator's Synthesis")
		fmt.Println()
		fmt.Println(debateResult.ModeratorSynthesis)
	}

	// Show model summary
	if len(result.ModelsUsed) > 0 {
		fmt.Println("\n## Models Used")
		fmt.Println()
		for agentID, model := range result.ModelsUsed {
			fmt.Printf("- **%s**: %s\n", agentID, model)
		}
		fmt.Println()
	}

	fmt.Println(strings.Repeat("=", 80))
}

// runList lists workflow files
func runList(cmd *cobra.Command, args []string) {
	// Determine directory to search
	searchDir := "."
	if len(args) > 0 {
		searchDir = args[0]
	} else if workflowDir != "" {
		searchDir = workflowDir
	} else {
		// Try default locations
		defaultDirs := []string{
			"./workflows",
			"./examples/workflows",
			filepath.Join(loomconfig.GetLoomDataDir(), "workflows"),
		}

		for _, dir := range defaultDirs {
			if info, err := os.Stat(dir); err == nil && info.IsDir() {
				searchDir = dir
				break
			}
		}
	}

	// Scan for workflow files
	fmt.Printf("📁 Scanning: %s\n\n", searchDir)

	var workflows []workflowInfo
	err := filepath.Walk(searchDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return nil // Skip errors
		}

		// Check if it's a YAML file
		if info.IsDir() || (!strings.HasSuffix(path, ".yaml") && !strings.HasSuffix(path, ".yml")) {
			return nil
		}

		// Try to parse as workflow
		pattern, err := orchestration.LoadWorkflowFromYAML(path)
		if err != nil {
			return nil // Skip invalid files
		}

		// Extract metadata
		relPath, _ := filepath.Rel(searchDir, path)
		wf := workflowInfo{
			Path:    relPath,
			Type:    getPatternType(pattern),
			IsValid: true,
		}

		// Try to read metadata
		if metadata := extractMetadata(path); metadata != nil {
			wf.Name = metadata.Name
			wf.Description = metadata.Description
		}

		workflows = append(workflows, wf)
		return nil
	})

	if err != nil {
		fmt.Fprintf(os.Stderr, "Error scanning directory: %v\n", err)
		os.Exit(1)
	}

	// Print workflows
	if len(workflows) == 0 {
		fmt.Println("No workflow files found.")
		return
	}

	fmt.Printf("Found %d workflow(s):\n\n", len(workflows))
	for _, wf := range workflows {
		fmt.Printf("📝 %s\n", wf.Path)
		if wf.Name != "" {
			fmt.Printf("   Name: %s\n", wf.Name)
		}
		fmt.Printf("   Type: %s\n", wf.Type)
		if wf.Description != "" {
			fmt.Printf("   Description: %s\n", wf.Description)
		}
		fmt.Println()
	}
}

// Helper types and functions

type workflowInfo struct {
	Path        string
	Name        string
	Type        string
	Description string
	IsValid     bool
}

// createLLMProvider creates an LLM provider using config settings (same logic
// as serve command). It exits the process when no provider can be built, or
// when the configured provider cannot be built and refuses a fallback. `looms
// eval` calls it. The workflow commands call configuredLLMProvider, which
// returns that failure: they hold a runtime that must be closed first.
//
// logger receives warnings from the provider build (a failed gateway catalog
// fetch). The looms workflow and eval commands never replace the global zap
// logger, so zap.L() would discard them; nil selects a warn-level logger on
// stderr.
func createLLMProvider(logger *zap.Logger) (agent.LLMProvider, string) {
	p, label, err := configuredLLMProvider(logger)
	if err != nil {
		os.Exit(1)
	}
	return p, label
}

// errNoLLMProvider is the failure of a workflow or eval command for which no
// LLM provider is configured. configuredLLMProvider prints how to configure
// one and returns it.
var errNoLLMProvider = errors.New("no LLM provider is configured")

// configuredLLMProvider is the LLM provider of the looms config and its
// label (resolveLLMProvider). When no provider can be built, it prints what
// createLLMProvider printed before it ended the process, and returns the
// failure as a printedFailure: the caller decides when the process ends.
// startOrchestrator and createLLMProvider call it. logger is as for
// createLLMProvider.
func configuredLLMProvider(logger *zap.Logger) (agent.LLMProvider, string, error) {
	if logger == nil {
		logger = stderrWarnLogger()
	}
	p, label, err := resolveLLMProvider(logger)
	if err != nil {
		return nil, "", printFailure("\n❌ %v\n", err)
	}
	if p != nil {
		return p, label, nil
	}
	printNoLLMProviderHelp()
	return nil, "", &printedFailure{cause: errNoLLMProvider}
}

// stderrWarnLogger is a warn-level console logger on stderr for CLI paths
// that have no logger of their own.
func stderrWarnLogger() *zap.Logger {
	cfg := zap.NewDevelopmentEncoderConfig()
	return zap.New(zapcore.NewCore(zapcore.NewConsoleEncoder(cfg), zapcore.Lock(os.Stderr), zap.WarnLevel))
}

// errNoFallbackProvider explains why a configured provider that failed to
// build does not fall through to the environment providers.
func errNoFallbackProvider(provider string, err error) error {
	return fmt.Errorf("llm.provider %s is configured but its client cannot be built: %w\n"+
		"   Not falling back to another provider: its configuration can carry routing or data-handling policy (for example zero data retention) that another provider would not honour. Fix the configuration and run again", provider, err)
}

// resolveLLMProvider picks the provider for looms workflow and looms eval:
// the configured llm.provider, then ANTHROPIC_API_KEY, then the Bedrock
// "bedrock" profile. It returns nil, "", nil when none is available, and an
// error when the configured provider fails to build and customLLMFallbackAllowed
// refuses a substitute (bedrock-mantle, vercel-ai-gateway).
func resolveLLMProvider(logger *zap.Logger) (agent.LLMProvider, string, error) {
	// First check config file (preferred method)
	if config.LLM.Provider != "" {
		switch config.LLM.Provider {
		case "anthropic":
			if config.LLM.AnthropicAPIKey != "" {
				client := anthropic.NewClient(anthropic.Config{
					APIKey:      config.LLM.AnthropicAPIKey,
					Model:       config.LLM.AnthropicModel,
					Temperature: config.LLM.Temperature,
					MaxTokens:   config.LLM.MaxTokens,
				})
				return client, "Anthropic (config)", nil
			}

		case "bedrock":
			client, err := bedrock.NewClientForModel(bedrock.Config{
				Profile:         config.LLM.BedrockProfile,
				Region:          config.LLM.BedrockRegion,
				ModelID:         config.LLM.BedrockModelID,
				AccessKeyID:     config.LLM.BedrockAccessKeyID,
				SecretAccessKey: config.LLM.BedrockSecretAccessKey,
				SessionToken:    config.LLM.BedrockSessionToken,
				BearerToken:     config.LLM.BedrockBearerToken,
				MaxTokens:       config.LLM.MaxTokens,
				Temperature:     config.LLM.Temperature,
			})
			if err == nil {
				return client, "AWS Bedrock (config)", nil
			}

		case bedrockmantle.ProviderName:
			client, err := bedrockmantle.NewClientForModel(mantleConfigFrom(config.LLM))
			if err != nil {
				return nil, "", errNoFallbackProvider(config.LLM.Provider, err)
			}
			return client, "AWS Bedrock Mantle (config)", nil

		case vercelgateway.ProviderName, vercelgateway.ProviderAlias:
			gc := vercelGatewayConfigFrom(config.LLM)
			gc.RateLimiterConfig.Enabled = true
			client, err := vercelgateway.NewClient(gc)
			if err != nil {
				return nil, "", errNoFallbackProvider(config.LLM.Provider, err)
			}
			ensureVercelGatewayCatalog(client.BaseURL(), logger)
			return client, "Vercel AI Gateway (config)", nil

		case "ollama":
			client := ollama.NewClient(ollama.Config{
				Endpoint:    config.LLM.OllamaEndpoint,
				Model:       config.LLM.OllamaModel,
				MaxTokens:   config.LLM.MaxTokens,
				Temperature: config.LLM.Temperature,
				Timeout:     time.Duration(config.LLM.Timeout) * time.Second,
			})
			return client, "Ollama (config)", nil

		case "openai":
			if config.LLM.OpenAIAPIKey != "" {
				client := openai.NewClient(openai.Config{
					APIKey:      config.LLM.OpenAIAPIKey,
					Model:       config.LLM.OpenAIModel,
					MaxTokens:   config.LLM.MaxTokens,
					Temperature: config.LLM.Temperature,
					Timeout:     time.Duration(config.LLM.Timeout) * time.Second,
				})
				return client, "OpenAI (config)", nil
			}

		case "azure-openai", "azureopenai":
			client, err := azureopenai.NewClient(azureopenai.Config{
				Endpoint:     config.LLM.AzureOpenAIEndpoint,
				DeploymentID: config.LLM.AzureOpenAIDeploymentID,
				APIKey:       config.LLM.AzureOpenAIAPIKey,
				EntraToken:   config.LLM.AzureOpenAIEntraToken,
				MaxTokens:    config.LLM.MaxTokens,
				Temperature:  config.LLM.Temperature,
				Timeout:      time.Duration(config.LLM.Timeout) * time.Second,
			})
			if err == nil {
				return client, "Azure OpenAI (config)", nil
			}

		case "mistral":
			if config.LLM.MistralAPIKey != "" {
				client := mistral.NewClient(mistral.Config{
					APIKey:      config.LLM.MistralAPIKey,
					Model:       config.LLM.MistralModel,
					MaxTokens:   config.LLM.MaxTokens,
					Temperature: config.LLM.Temperature,
					Timeout:     time.Duration(config.LLM.Timeout) * time.Second,
				})
				return client, "Mistral AI (config)", nil
			}

		case "gemini":
			if config.LLM.GeminiAPIKey != "" {
				client := gemini.NewClient(gemini.Config{
					APIKey:      config.LLM.GeminiAPIKey,
					Model:       config.LLM.GeminiModel,
					MaxTokens:   config.LLM.MaxTokens,
					Temperature: config.LLM.Temperature,
					Timeout:     time.Duration(config.LLM.Timeout) * time.Second,
				})
				return client, "Google Gemini (config)", nil
			}

		case "huggingface":
			if config.LLM.HuggingFaceToken != "" {
				client := huggingface.NewClient(huggingface.Config{
					Token:       config.LLM.HuggingFaceToken,
					Model:       config.LLM.HuggingFaceModel,
					MaxTokens:   config.LLM.MaxTokens,
					Temperature: config.LLM.Temperature,
					Timeout:     time.Duration(config.LLM.Timeout) * time.Second,
				})
				return client, "HuggingFace (config)", nil
			}
		}
	}

	// Fall back to environment variables
	// Try Anthropic first
	if apiKey := os.Getenv("ANTHROPIC_API_KEY"); apiKey != "" {
		client := anthropic.NewClient(anthropic.Config{
			APIKey:      apiKey,
			Model:       "claude-sonnet-4-5-20250929",
			Temperature: 1.0,
			MaxTokens:   4096,
		})
		return client, "Anthropic (env)", nil
	}

	// Try Bedrock
	bedrockClient, err := bedrock.NewClientForModel(bedrock.Config{
		Profile: "bedrock",
		Region:  "us-west-2",
		ModelID: "anthropic.claude-sonnet-4-5-20250929-v1:0",
	})
	if err == nil {
		return bedrockClient, "AWS Bedrock (env)", nil
	}

	return nil, "", nil
}

// printNoLLMProviderHelp explains how to configure a provider.
func printNoLLMProviderHelp() {
	fmt.Fprint(os.Stderr, `
❌ No LLM provider configured!

Please configure an LLM provider:

Option 1: Configure in $LOOM_DATA_DIR/looms.yaml (recommended)
  looms config init

Option 2: Anthropic Direct API (env var)
  export ANTHROPIC_API_KEY=your_key

Option 3: AWS Bedrock (env var)
  Configure AWS credentials with profile 'bedrock' in ~/.aws/credentials

Supported providers:
  - anthropic    (Anthropic Claude API)
  - bedrock      (AWS Bedrock)
  - bedrock-mantle (AWS Bedrock Mantle endpoint)
  - vercel-ai-gateway (Vercel AI Gateway; alias: vercel)
  - ollama       (Local Ollama)
  - openai       (OpenAI GPT models)
  - azure-openai (Azure OpenAI Service)
  - mistral      (Mistral AI)
  - gemini       (Google Gemini)
  - huggingface  (HuggingFace Inference)

Then run again.
`)
}

// getPatternType returns the pattern type as a string
func getPatternType(pattern *loomv1.WorkflowPattern) string {
	switch pattern.Pattern.(type) {
	case *loomv1.WorkflowPattern_Debate:
		return "debate"
	case *loomv1.WorkflowPattern_ForkJoin:
		return "fork-join"
	case *loomv1.WorkflowPattern_Pipeline:
		return "pipeline"
	case *loomv1.WorkflowPattern_Parallel:
		return "parallel"
	case *loomv1.WorkflowPattern_Conditional:
		return "conditional"
	case *loomv1.WorkflowPattern_Swarm:
		return "swarm"
	case *loomv1.WorkflowPattern_Iterative:
		return "iterative"
	case *loomv1.WorkflowPattern_StateMachine:
		return "state-machine"
	default:
		return "unknown"
	}
}

// printPatternSummary prints a summary of the pattern
func printPatternSummary(pattern *loomv1.WorkflowPattern) {
	fmt.Printf("   Pattern: %s\n", getPatternType(pattern))
	agentIDs := orchestration.ExtractAgentIDs(pattern)
	fmt.Printf("   Agents: %d (%s)\n", len(agentIDs), strings.Join(agentIDs, ", "))
}

// extractMetadata reads metadata from YAML file
func extractMetadata(path string) *struct {
	Name        string
	Description string
} {
	cleanPath := filepath.Clean(path)
	// #nosec G304 -- path from CLI argument, cleaned for safety
	data, err := os.ReadFile(cleanPath)
	if err != nil {
		return nil
	}

	var config struct {
		Metadata struct {
			Name        string `yaml:"name"`
			Description string `yaml:"description"`
		} `yaml:"metadata"`
	}

	if err := yaml.Unmarshal(data, &config); err != nil {
		return nil
	}

	return &struct {
		Name        string
		Description string
	}{
		Name:        config.Metadata.Name,
		Description: config.Metadata.Description,
	}
}

// openWorkflowBackend opens the storage backend `looms workflow run` uses.
// A backend that cannot be opened comes back as a nil interface, so the
// caller's `!= nil` holds: NewStorageBackend's own error return can carry a
// nil *SQLiteBackend, which is not == nil and panics on its first call.
func openWorkflowBackend(ctx context.Context, cfg *loomv1.StorageConfig, tracer observability.Tracer) (backend.StorageBackend, error) {
	sb, err := backend.NewStorageBackend(ctx, cfg, tracer)
	if err != nil {
		return nil, err
	}
	return sb, nil
}
