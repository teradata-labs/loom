// Copyright © 2026 Teradata Corporation - All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package builtin

import (
	"context"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/teradata-labs/loom/pkg/artifacts"
	"github.com/teradata-labs/loom/pkg/config"
	"github.com/teradata-labs/loom/pkg/session"
	"github.com/teradata-labs/loom/pkg/shelljail"
	"github.com/teradata-labs/loom/pkg/shellpolicy"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"go.uber.org/zap"
)

const (
	// DefaultShellTimeout is the default execution timeout of a single
	// command (5 minutes). A batch command has perCommandTimeoutSecs.
	DefaultShellTimeout = 300

	// MaxShellTimeout is the maximum allowed timeout (10 minutes).
	MaxShellTimeout = 600

	// DefaultMaxOutputBytes is the most output a single command may produce
	// (1MB). A command that passes it is stopped with OUTPUT_OVERFLOW.
	DefaultMaxOutputBytes = 1024 * 1024

	// PassEnvVar names the environment variable holding a comma-separated list
	// of server variables passed to commands even though their names look
	// sensitive (for example GH_TOKEN for the gh CLI). Every other sensitive
	// server variable is withheld from commands.
	PassEnvVar = "LOOM_SHELL_PASS_ENV" // #nosec G101 -- an environment variable name, not a credential
)

// ShellExecuteTool provides cross-platform shell command execution.
// Supports Unix (bash/sh) and Windows (PowerShell/cmd).
// With session-based path restrictions for security.
type ShellExecuteTool struct {
	baseDir        string   // Base directory for resolving relative paths
	placed         bool     // Built by NewPlacedShellExecuteTool: commands start in baseDir
	loomDataDir    string   // LOOM_DATA_DIR for boundary checking
	restrictWrites bool     // Enforce write restrictions (default: true)
	restrictReads  string   // Read restriction level: "session" or "all_sessions"
	also           []string // Folders beyond its own a placed tool may run in
	// passEnv names sensitive-looking server variables that commands still
	// receive; set from LOOM_SHELL_PASS_ENV or SetPassEnv.
	passEnv map[string]bool
	// jail, when set, runs commands in the jailed runner instead of bash
	// (tools.shell_execute.mode: jailed).
	jail *shelljail.Runner
	// logger receives the names (never values) of withheld server
	// variables; nil means zap.L().
	logger *zap.Logger
}

// defaultJail is the runner every ShellExecuteTool created after SetShellJail
// uses. serve sets it once at startup, before any agent is built.
var defaultJail atomic.Pointer[shelljail.Runner]

// SetShellJail makes every ShellExecuteTool created from now on run commands
// in r (jailed mode); nil restores bash. Tools already created keep the
// runner they were created with.
func SetShellJail(r *shelljail.Runner) { defaultJail.Store(r) }

// ShellJail returns the runner SetShellJail installed, or nil.
func ShellJail() *shelljail.Runner { return defaultJail.Load() }

// testHookAfterWorkingDirCheck, when set by a test, runs after the working
// directory has been checked and before the command starts. Always nil in
// production.
var testHookAfterWorkingDirCheck func()

// NewShellExecuteTool creates a new shell execution tool.
// baseDir is where a relative working_dir resolves; empty means the current
// directory. Commands start in LOOM_SANDBOX_DIR unless the call or the turn
// names a directory, whatever baseDir is, and a session's commands may run in
// LOOM_SANDBOX_DIR and in the temp directory. A host that wants a tool that
// starts in its own directory builds it with NewPlacedShellExecuteTool.
// Defaults: restrictWrites=true, restrictReads="session"
func NewShellExecuteTool(baseDir string) *ShellExecuteTool {
	if baseDir == "" {
		baseDir, _ = os.Getwd()
	}
	return &ShellExecuteTool{
		baseDir:        baseDir,
		loomDataDir:    os.Getenv("LOOM_DATA_DIR"), // Will be set from config in agent initialization
		restrictWrites: true,                       // Default to restricted writes
		restrictReads:  "session",                  // Default to session-only reads
		passEnv:        parsePassEnv(os.Getenv(PassEnvVar)),
		jail:           defaultJail.Load(),
	}
}

// NewPlacedShellExecuteTool creates a shell execution tool that works in dir:
// whoever builds the tool says where its agent works. A host calls it for an
// agent that has a folder of its own, as looms serve does for the weaver.
//
// A placed tool starts its commands in dir when the call and the turn name no
// directory, and a relative working_dir is beneath dir. In a session it may
// run in LOOM_DATA_DIR, in dir, in the folders given with Allow and in the
// turn's directory, and not in LOOM_SANDBOX_DIR or the temp directory: the
// sandbox is one value for the process, and two agents for two places can
// live in it. dir is made absolute, so it is the same place wherever it is
// resolved from.
//
// An empty dir names no place: the result is the tool NewShellExecuteTool("")
// builds, which is not placed.
func NewPlacedShellExecuteTool(dir string) *ShellExecuteTool {
	if dir == "" {
		return NewShellExecuteTool("")
	}
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	t := NewShellExecuteTool(dir)
	t.placed = true
	return t
}

// Allow lets a placed tool (NewPlacedShellExecuteTool) run commands in more
// folders than its own. It changes nothing for a tool that is not placed.
func (t *ShellExecuteTool) Allow(dirs ...string) {
	for _, d := range dirs {
		if abs, err := filepath.Abs(d); err == nil {
			t.also = append(t.also, abs)
		}
	}
}

// SetJail makes this tool run commands in r; nil means bash.
func (t *ShellExecuteTool) SetJail(r *shelljail.Runner) { t.jail = r }

// SetLogger sets the logger the tool reports withheld environment names to;
// nil restores zap.L().
func (t *ShellExecuteTool) SetLogger(l *zap.Logger) { t.logger = l }

func (t *ShellExecuteTool) log() *zap.Logger {
	if t.logger != nil {
		return t.logger
	}
	return zap.L()
}

// SetPassEnv replaces the list of sensitive-looking server variables that
// commands still receive. Names match exactly.
func (t *ShellExecuteTool) SetPassEnv(names []string) {
	t.passEnv = parsePassEnv(strings.Join(names, ","))
}

// parsePassEnv turns a comma-separated list into a set, skipping blanks.
func parsePassEnv(list string) map[string]bool {
	set := make(map[string]bool)
	for _, name := range strings.Split(list, ",") {
		if name = strings.TrimSpace(name); name != "" {
			set[name] = true
		}
	}
	return set
}

// SetLoomDataDir sets the LOOM_DATA_DIR for path validation.
// This is typically called after tool creation to configure it.
func (t *ShellExecuteTool) SetLoomDataDir(dir string) {
	t.loomDataDir = dir
}

// SetRestrictWrites enables or disables write restrictions.
func (t *ShellExecuteTool) SetRestrictWrites(restrict bool) {
	t.restrictWrites = restrict
}

// SetRestrictReads sets the read restriction level ("session" or "all_sessions").
func (t *ShellExecuteTool) SetRestrictReads(level string) {
	t.restrictReads = level
}

func (t *ShellExecuteTool) Name() string {
	return "shell_execute"
}

// Description returns the tool description.
// Deprecated: Description loaded from PromptRegistry (prompts/tools/shell.yaml).
// This fallback is used only when prompts are not configured. It says the
// same as that file, in fewer words; TestShellGuidance holds the two together.
func (t *ShellExecuteTool) Description() string {
	return `Executes shell commands on the local system — general-purpose. Supports bash/sh on Unix and PowerShell/cmd on Windows.
Prefer file_read for reading and searching files, and file_write/edit_files for changing them; use shell for everything else: builds, tests, scripts, git, OS operations.
One command: "command". The result has stdout, stderr and the exit code; check the exit code before assuming success.
Several commands: "commands" (an array) runs up to 5 in PARALLEL, each in its own shell — cd and variables do NOT carry between them, so use working_dir, absolute paths, or chain with && inside one command. The result is one text with a "== label ==" section per command, in the order listed. A failing command is an "ERROR: exit N" section and the others still run.
  commands: ["git status --short", {"command": "git diff --stat", "label": "diff"}]
Long output keeps its start and its end around a notice that states the bytes left out; rerun with a filter to see the middle.
Security: validates working directories, filters sensitive env vars, enforces timeouts.`
}

// InputSchema returns the JSON schema of the tool's parameters. A call gives
// "command" or "commands"; JSON Schema as providers accept it cannot say "one
// of the two", so neither is in required and Execute refuses a call with
// neither or with both.
func (t *ShellExecuteTool) InputSchema() *shuttle.JSONSchema {
	// The descriptions are short on purpose: the schema is sent with every
	// model call (TestToolSchemaSize holds the size).
	commands := shuttle.NewArraySchema(
		fmt.Sprintf("Commands run in parallel, each in its own shell; the first %d run.", batchMaxCommands),
		&shuttle.JSONSchema{AnyOf: []*shuttle.JSONSchema{
			{Type: "string"},
			{
				Type: "object",
				Properties: map[string]*shuttle.JSONSchema{
					"command":          {Type: "string"},
					"label":            shuttle.NewStringSchema("Section heading."),
					"max_output_bytes": shuttle.NewNumberSchema("Output budget in bytes."),
				},
				Required: []string{"command"},
			},
		}},
	)
	return shuttle.NewObjectSchema(
		"Parameters for shell command execution",
		map[string]*shuttle.JSONSchema{
			"command":  shuttle.NewStringSchema("Shell command. Give command or commands."),
			"commands": commands,
			"working_dir": shuttle.NewStringSchema(
				"Working directory for command execution.",
			),
			"env": shuttle.NewObjectSchema(
				"Environment variables to set (merged with system environment)",
				nil,
				nil,
			),
			"timeout_seconds": shuttle.NewNumberSchema(
				fmt.Sprintf("Maximum execution time in seconds (default: %d, max: %d); with commands, per command (default: %d)",
					DefaultShellTimeout, MaxShellTimeout, perCommandTimeoutSecs),
			).WithDefault(DefaultShellTimeout).
				WithRange(intPtr(1), intPtr(MaxShellTimeout)),
			"shell": shuttle.NewStringSchema(
				"Shell to use.",
			).WithEnum("default", "bash", "sh", "powershell", "cmd").
				WithDefault("default"),
			// No schema default: the parameter has a different default in
			// each mode, and a model that echoes a default would set the
			// wrong one.
			"max_output_bytes": shuttle.NewNumberSchema(
				fmt.Sprintf("With command: output limit in bytes; over it the command is stopped (default %d). With commands: output budget per command (default %d).",
					DefaultMaxOutputBytes, defaultCommandBudget),
			),
		},
		nil,
	)
}

// intPtr returns a pointer to an int as a float64 (helper for schema ranges).
func intPtr(i int) *float64 {
	f := float64(i)
	return &f
}

// Execute runs one command ("command") or several at the same time
// ("commands"). Every check — the parameters, the working directory, the
// size of each command, the places a session may run in — is made before
// anything starts, and applies to both forms. A failure of the call is a
// result with an Error; the Go error is always nil.
func (t *ShellExecuteTool) Execute(ctx context.Context, params map[string]interface{}) (*shuttle.Result, error) {
	start := time.Now()
	refuse := func(code, message, suggestion string) (*shuttle.Result, error) {
		return &shuttle.Result{
			Success:         false,
			Error:           &shuttle.Error{Code: code, Message: message, Suggestion: suggestion},
			ExecutionTimeMs: time.Since(start).Milliseconds(),
		}, nil
	}

	// Extract session ID from context for path restrictions
	sessionID := session.SessionIDFromContext(ctx)

	// Determine LOOM_DATA_DIR (from environment or config)
	loomDataDir := t.loomDataDir
	if loomDataDir == "" {
		loomDataDir = config.GetLoomDataDir()
	}

	// max_output_bytes has one meaning in each mode. For a single command it
	// is the most the command may produce before it is stopped
	// (OUTPUT_OVERFLOW), as before batch mode existed. For a batch it is the
	// default output budget of each command.
	maxOutputBytes := int64(DefaultMaxOutputBytes)
	commandBudget := defaultCommandBudget
	if mob, ok := params["max_output_bytes"].(float64); ok && mob > 0 {
		maxOutputBytes = int64(mob)
		commandBudget = batchBudget(mob)
	}

	batchCmds, batchNotRun, batchMode, batchErr := parseBatchCommands(params, commandBudget)
	if batchErr != nil {
		return refuse("INVALID_PARAMS", batchErr.Error(),
			`commands: ["git status --short", {"command": "sed -n '40,120p' README.md", "label": "README 40-120"}]`)
	}

	command, _ := params["command"].(string)
	switch {
	case batchMode && command != "":
		// Running one and dropping the other would report success for work
		// that was not done.
		return refuse("INVALID_PARAMS", "give 'command' or 'commands', not both",
			"Put the single command in the 'commands' array, or remove 'commands'")
	case !batchMode && command == "":
		return refuse("INVALID_PARAMS", "command is required",
			"Provide a shell command to execute (e.g., 'ls -la' or 'echo hello'), or 'commands' for several")
	}

	// Determine working directory
	// Priority: 1) explicit working_dir param, 2) the turn's working
	// directory, 3) a placed tool's own directory
	// (NewPlacedShellExecuteTool), 4) LOOM_SANDBOX_DIR (agent execution
	// context). LOOM_SANDBOX_DIR is one value for the process; where one
	// agent's commands start is that agent's own, so a placed tool does not
	// take it. A tool that is not placed starts in LOOM_SANDBOX_DIR whatever
	// directory it was built with. A relative working_dir is beneath the
	// turn's directory, or else beneath the directory the tool was built with.
	// Note: LOOM_SANDBOX_DIR defaults to LOOM_DATA_DIR (see config.GetLoomSandboxDir)
	baseDir := t.baseDir
	workingDir := config.GetLoomSandboxDir()
	if t.placed {
		workingDir = baseDir
	}
	turnDir := shuttle.WorkDirFromContext(ctx)
	if turnDir != "" {
		baseDir, workingDir = turnDir, turnDir
	}
	if wd, ok := params["working_dir"].(string); ok && wd != "" {
		workingDir = wd // Explicit override always wins
	}

	// Jailed mode resolves the working directory and the read/write roots the
	// same way the command-policy hook did when it admitted the call: the
	// session scratchpad by default, relative paths against it.
	var jailOpt shellpolicy.Options
	if t.jail != nil {
		if st, ok := params["shell"].(string); ok && st != "" && st != "default" && st != "bash" && st != "sh" {
			return refuse("INVALID_PARAMS",
				fmt.Sprintf("shell %q is not available: commands run in the jailed bash-compatible interpreter", st),
				"Omit the shell parameter")
		}
		// The command-policy hook judges, and a person approves, one command
		// per call (shellpolicy.CommandParam). A batch cannot be admitted that
		// way, so jailed mode runs single commands only.
		if batchMode {
			return refuse("INVALID_PARAMS",
				"'commands' is not available: in jailed mode each call runs one command",
				"Send each command in its own call with 'command'")
		}
		wd, _ := params["working_dir"].(string)
		opt, err := t.jail.Options(sessionID, wd)
		if err != nil {
			return refuse("JAIL_UNAVAILABLE", fmt.Sprintf("the jailed shell cannot run this call: %v", err),
				"Run the command inside a session")
		}
		jailOpt = opt
		workingDir = opt.WorkingDir
	}

	// timeout_seconds is the limit of the single command, or of each command
	// of a batch (they run at the same time, so it also bounds the call).
	timeoutSeconds := DefaultShellTimeout
	if batchMode {
		timeoutSeconds = perCommandTimeoutSecs
	}
	if ts, ok := params["timeout_seconds"].(float64); ok {
		timeoutSeconds = int(ts)
		if timeoutSeconds < 1 {
			timeoutSeconds = 1
		}
		if timeoutSeconds > MaxShellTimeout {
			timeoutSeconds = MaxShellTimeout
		}
	}
	timeout := time.Duration(timeoutSeconds) * time.Second

	shellType := "default"
	if st, ok := params["shell"].(string); ok && st != "" {
		shellType = st
	}

	// Extract environment variables
	envVars := make(map[string]string)
	if env, ok := params["env"].(map[string]interface{}); ok {
		for k, v := range env {
			if vStr, ok := v.(string); ok {
				envVars[k] = vStr
			}
		}
	}

	// Validate and resolve working directory
	cleanWorkingDir, err := resolveWorkingDir(workingDir, baseDir)
	if err != nil {
		return refuse("INVALID_WORKDIR", fmt.Sprintf("Invalid working directory: %v", err),
			"Provide a valid, accessible directory path "+t.runPlaces(loomDataDir, turnDir))
	}

	// TOKEN SIZE CHECK: Prevent commands with huge content from executing
	// This is critical for preventing output token exhaustion from large file writes
	const tooLargeSuggestion = "Break the operation into smaller chunks. Instead of writing a 10MB file at once, create sections separately and append them."
	if !batchMode {
		if err := checkCommandTokenSize(command); err != nil {
			return refuse("COMMAND_TOO_LARGE", err.Error(), tooLargeSuggestion)
		}
	}
	for i, c := range batchCmds {
		if err := checkCommandTokenSize(c.command); err != nil {
			return refuse("COMMAND_TOO_LARGE", fmt.Sprintf("commands[%d]: %v", i, err), tooLargeSuggestion)
		}
	}

	// Security: Block execution in sensitive system directories, judged on both
	// the path as given and where its symlinks lead.
	resolvedWorkingDir := resolvedAbs(cleanWorkingDir)
	if isBlockedWorkingDir(cleanWorkingDir) || isBlockedWorkingDir(resolvedWorkingDir) {
		return refuse("UNSAFE_PATH", fmt.Sprintf("Cannot execute commands in system directory: %s", cleanWorkingDir),
			"Execute commands in your project directory or user data directories")
	}

	// Session-based path restrictions. Containment is judged on
	// symlink-resolved paths (see mayRunIn).
	if loomDataDir != "" && sessionID != "" {
		if !t.mayRunIn(resolvedWorkingDir, loomDataDir, turnDir) {
			return refuse("PATH_RESTRICTED", fmt.Sprintf("Working directory outside LOOM_DATA_DIR: %s", cleanWorkingDir),
				"Execute commands "+t.runPlaces(loomDataDir, turnDir))
		}
	}

	if testHookAfterWorkingDirCheck != nil {
		testHookAfterWorkingDirCheck()
	}

	if t.jail != nil {
		return t.runJailed(ctx, start, jailedRun{
			command: command, opt: jailOpt, dir: resolvedWorkingDir, shownDir: cleanWorkingDir,
			sessionID: sessionID, loomDataDir: loomDataDir, envVars: envVars,
			timeoutSeconds: timeoutSeconds, maxOutputBytes: maxOutputBytes,
		}), nil
	}

	// Environment: the server's environment minus anything that looks like a
	// credential (unless the operator passed it by name), then the call's own
	// variables filtered the same way, then what a session's commands are told.
	env := inheritedEnv(os.Environ(), t.passEnv, t.log().With(zap.String("session_id", sessionID)))
	for k, v := range filterSensitiveEnvVars(envVars) {
		env = append(env, fmt.Sprintf("%s=%s", k, v))
	}
	if sessionID != "" && loomDataDir != "" {
		env = append(env,
			fmt.Sprintf("LOOM_DATA_DIR=%s", loomDataDir),
			fmt.Sprintf("SESSION_ID=%s", sessionID),
		)
		if sessionArtifactDir, err := artifacts.GetArtifactDir(sessionID, artifacts.SourceAgent); err == nil {
			env = append(env, fmt.Sprintf("SESSION_ARTIFACT_DIR=%s", sessionArtifactDir))
		}
		if scratchpadDir, err := artifacts.GetScratchpadDir(sessionID); err == nil {
			env = append(env, fmt.Sprintf("SESSION_SCRATCHPAD_DIR=%s", scratchpadDir))
		}
	}

	// Commands run in the directory the checks above approved.
	// cleanWorkingDir may be a symlink, and a link repointed after the check
	// would otherwise carry the command outside LOOM_DATA_DIR.
	if batchMode {
		return t.runBatch(ctx, start, batchRun{
			cmds: batchCmds, notRun: batchNotRun, shellType: shellType,
			dir: resolvedWorkingDir, shownDir: cleanWorkingDir, env: env, timeout: timeout,
		}), nil
	}

	// Detect shell binary
	shellBinary, shellArgs, actualShellType, err := detectShell(shellType, command)
	if err != nil {
		return refuse("SHELL_NOT_FOUND", fmt.Sprintf("Shell not found: %v", err),
			"Ensure bash/sh (Unix) or PowerShell/cmd (Windows) is installed")
	}

	stdoutCap, stderrCap, overflow := singleCommandCaptures(maxOutputBytes)
	outcome := runCommand(ctx, commandSpec{
		binary: shellBinary, args: shellArgs, dir: resolvedWorkingDir, env: env,
		timeout: timeout, stdout: stdoutCap, stderr: stderrCap, overflow: overflow,
	})

	rawStdout, _, _ := stdoutCap.parts()
	rawStderr, _, _ := stderrCap.parts()
	return singleCommandResult(start, singleRun{
		command: command, shell: actualShellType, shownDir: cleanWorkingDir,
		timeoutSeconds: timeoutSeconds, maxOutputBytes: maxOutputBytes,
		outcome:     outcome,
		stdout:      compactShellOutput(streamText(rawStdout)),
		stderr:      compactShellOutput(streamText(rawStderr)),
		outputBytes: stdoutCap.bytesSeen() + stderrCap.bytesSeen(),
	}), nil
}

// singleCommandCaptures returns the two captures of a single command and the
// channel that says its output overflowed. Both streams count toward one
// limit, maxOutputBytes. The first byte over it closes the channel, and
// runCommand stops the command at once: a command that floods its output is
// not left running to its timeout. Execute (bash mode) and runJailed use it.
func singleCommandCaptures(maxOutputBytes int64) (stdout, stderr *outputCapture, overflow <-chan struct{}) {
	ch := make(chan struct{})
	var once sync.Once
	signal := func() { once.Do(func() { close(ch) }) }
	produced := &atomic.Int64{}
	keep := int(min(maxOutputBytes, int64(math.MaxInt32)))
	stdout = &outputCapture{headMax: keep, limit: maxOutputBytes, shared: produced, overflow: signal}
	stderr = &outputCapture{headMax: keep, limit: maxOutputBytes, shared: produced, overflow: signal}
	return stdout, stderr, ch
}

// singleRun is one command that runCommand ran, as singleCommandResult needs
// it.
type singleRun struct {
	command        string
	shell          string
	shownDir       string
	timeoutSeconds int
	maxOutputBytes int64
	outcome        commandOutcome
	stdout         string
	stderr         string
	outputBytes    int64
	// jail is what the jailed shell reported; nil in bash mode.
	jail *shelljail.Result
}

// singleCommandResult renders the result of a single command. Execute (bash
// mode) and runJailed call it, so both modes report a timeout, a
// cancellation, an output overflow and an exit code the same way.
func singleCommandResult(start time.Time, r singleRun) *shuttle.Result {
	// stoppedData is the payload of a command that was stopped. What it had
	// printed goes in Data, with the notice after it: Error.Message and
	// Error.Suggestion are not part of the rendered tool result, so a payload
	// with only a flag tells the model nothing.
	stoppedData := func(notice string) map[string]interface{} {
		text := notice
		if r.stdout != "" {
			text = r.stdout + "\n" + notice
		}
		data := map[string]interface{}{
			"result":      text,
			"stdout":      r.stdout,
			"stderr":      r.stderr,
			"exit_code":   -1,
			"shell":       r.shell,
			"working_dir": r.shownDir,
			"timed_out":   r.outcome.timedOut,
			"cancelled":   r.outcome.cancelled,
		}
		if r.jail != nil {
			data["jail"] = jailData(r.jail)
		}
		return data
	}

	switch {
	case r.outcome.err != nil:
		return &shuttle.Result{
			Success: false,
			Error: &shuttle.Error{
				Code:       "EXECUTION_FAILED",
				Message:    fmt.Sprintf("Command execution error: %v", r.outcome.err),
				Suggestion: "Check command syntax and ensure required executables are available",
			},
			ExecutionTimeMs: time.Since(start).Milliseconds(),
		}

	case r.outcome.overflowed:
		message := fmt.Sprintf("output exceeded maximum size (%d bytes)", r.maxOutputBytes)
		return &shuttle.Result{
			Success: false,
			Error: &shuttle.Error{
				Code:       "OUTPUT_OVERFLOW",
				Message:    message,
				Suggestion: "Increase max_output_bytes or reduce command output",
			},
			Data:            stoppedData("OUTPUT OVERFLOW: " + message + " — the command and every process it started were stopped. Reduce the output with a filter (grep, head, tail) or raise max_output_bytes."),
			ExecutionTimeMs: time.Since(start).Milliseconds(),
		}

	case r.outcome.timedOut:
		return &shuttle.Result{
			Success: false,
			Error: &shuttle.Error{
				Code:    "TIMEOUT",
				Message: fmt.Sprintf("Command execution timeout after %d seconds", r.timeoutSeconds),
				// Split first; raising the limit is the last resort, not the first.
				Suggestion: "Split the command into smaller steps and send them as one parallel batch; raise timeout_seconds only if the step cannot be split",
				Retryable:  false,
			},
			Data:            stoppedData(timedOutAdvice(r.timeoutSeconds)),
			ExecutionTimeMs: time.Since(start).Milliseconds(),
		}

	case r.outcome.cancelled:
		return &shuttle.Result{
			Success: false,
			Error: &shuttle.Error{
				Code:      "CANCELLED",
				Message:   fmt.Sprintf("The call was cancelled after %s; the command was stopped", roundElapsed(r.outcome.elapsed)),
				Retryable: false,
			},
			Data:            stoppedData(cancelledNotice(r.outcome.elapsed)),
			ExecutionTimeMs: time.Since(start).Milliseconds(),
		}
	}

	exitCode := r.outcome.exitCode
	success := exitCode == 0
	data := map[string]interface{}{
		"stdout":      r.stdout,
		"stderr":      r.stderr,
		"exit_code":   exitCode,
		"shell":       r.shell,
		"working_dir": r.shownDir,
		"timed_out":   false,
	}
	if r.jail != nil {
		data["jail"] = jailData(r.jail)
	}
	result := &shuttle.Result{
		Success: success,
		Data:    data,
		Metadata: map[string]interface{}{
			"command":      sanitizeCommandForTracing(r.command),
			"shell_type":   r.shell,
			"shell_os":     runtime.GOOS,
			"output_bytes": r.outputBytes,
			"exit_code":    exitCode,
		},
		ExecutionTimeMs: time.Since(start).Milliseconds(),
	}

	// Add error for non-zero exit codes
	if !success {
		result.Error = &shuttle.Error{
			Code:       "EXIT_ERROR",
			Message:    fmt.Sprintf("Command exited with code %d", exitCode),
			Suggestion: "Check stderr output for details",
			Retryable:  true, // Non-zero exit might be transient
		}
		if r.jail != nil && len(r.jail.Blocked) > 0 {
			result.Error.Message += "; the shell policy blocked: " + describeBlocked(r.jail.Blocked)
			result.Error.Suggestion = "A program that is not on the shell allowlist runs only with a person's approval, and only when the command names it literally. Call again with it written out (not computed through a variable or substitution) so it can be approved, or use an allowed program."
		}
		if r.jail != nil && r.jail.Limit != "" {
			result.Error.Message += "; the command hit the jail's " + r.jail.Limit + " limit"
			result.Error.Retryable = false
		}
	}
	return result
}

// jailedRun is what runJailed needs from Execute: the command and everything
// Execute already checked and resolved for the call.
type jailedRun struct {
	command string
	opt     shellpolicy.Options
	// dir is where the command runs: the symlink-resolved directory the
	// checks approved. shownDir is that directory as the call named it.
	dir            string
	shownDir       string
	sessionID      string
	loomDataDir    string
	envVars        map[string]string
	timeoutSeconds int
	maxOutputBytes int64
}

// runJailed runs one command in the jailed shell (tools.shell_execute.mode:
// jailed) and renders its result. Execute calls it after every check on the
// call has passed. The jail child is the interpreter in a process of its own:
// it judges every launch against the policy and what a person approved for
// this call (the admission grants), with an environment built from scratch.
// runCommand starts, bounds and stops it as it does a bash command, and also
// kills what it left running in the background.
func (t *ShellExecuteTool) runJailed(ctx context.Context, start time.Time, run jailedRun) *shuttle.Result {
	sessionVars := map[string]string{"LOOM_DATA_DIR": run.loomDataDir, "SESSION_ID": run.sessionID}
	if d, err := artifacts.GetArtifactDir(run.sessionID, artifacts.SourceAgent); err == nil {
		sessionVars["SESSION_ARTIFACT_DIR"] = d
	}
	if d, err := artifacts.GetScratchpadDir(run.sessionID); err == nil {
		sessionVars["SESSION_SCRATCHPAD_DIR"] = d
	}
	// Run in the directory the checks approved, as bash mode does.
	run.opt.WorkingDir = run.dir
	env, dropped := t.jail.BaseEnv(run.opt.WorkingDir, sessionVars, run.envVars)
	grant := shellpolicy.MergeGrants(shuttle.AdmissionGrantsFromContext(ctx))
	timeout := time.Duration(run.timeoutSeconds) * time.Second
	spec := t.jail.Spec(run.command, run.opt, grant, env, timeout)
	child, err := t.jail.Command(spec)
	if err != nil {
		return &shuttle.Result{
			Success:         false,
			Error:           &shuttle.Error{Code: "JAIL_UNAVAILABLE", Message: fmt.Sprintf("cannot start the jailed shell: %v", err)},
			ExecutionTimeMs: time.Since(start).Milliseconds(),
		}
	}
	defer child.Started() // idempotent safety net; runCommand calls it right after Start

	stdoutCap, stderrCap, overflow := singleCommandCaptures(run.maxOutputBytes)
	outcome := runCommand(ctx, commandSpec{
		prepared: child.Cmd, afterStart: child.Started, killTreeAtEnd: true,
		timeout: timeout, stdout: stdoutCap, stderr: stderrCap, overflow: overflow,
	})

	// A call cancelled before the start never started the child; the host's
	// end of the result pipe must still be closed before Result reads it.
	child.Started()
	res := child.Result()
	res.EnvDropped = mergeNames(dropped, res.EnvDropped)

	rawStdout, _, _ := stdoutCap.parts()
	rawStderr, _, _ := stderrCap.parts()
	stderrText := streamText(rawStderr)
	// A jail child that died for lack of memory before its watchdog saw it
	// (RLIMIT_DATA on Linux) reports nothing and leaves a Go runtime crash
	// dump on stderr. Settle names the memory limit and keeps the dump out of
	// the result. Only the dump's first line (the runtime's own failure
	// message) and its size are logged, at Debug: the rest is goroutine
	// stacks, and anything a background program wrote after it.
	// A timeout is named first, so Settle never reads a timed-out command's
	// own output as a memory death (review #431 N1). A cancelled command is
	// not settled for the same reason; its stderr is kept whole.
	if outcome.timedOut && res.Limit == "" {
		res.Limit = "timeout"
	}
	if !outcome.cancelled {
		visible, dump := child.Settle(&res, stderrText)
		if dump != "" {
			first, _, _ := strings.Cut(dump, "\n")
			t.log().Debug("shell_execute: the jailed shell died at its memory limit; runtime output withheld from the result",
				zap.String("session_id", run.sessionID),
				zap.String("runtime_message", first[:runeBoundaryBefore(first, 200)]),
				zap.Int("withheld_bytes", len(dump)))
		}
		stderrText = visible
	}

	return singleCommandResult(start, singleRun{
		command: run.command, shell: "jailed", shownDir: run.shownDir,
		timeoutSeconds: run.timeoutSeconds, maxOutputBytes: run.maxOutputBytes,
		outcome:     outcome,
		stdout:      compactShellOutput(streamText(rawStdout)),
		stderr:      compactShellOutput(stderrText),
		outputBytes: stdoutCap.bytesSeen() + stderrCap.bytesSeen(),
		jail:        &res,
	})
}

// mayRunIn reports whether a session's command may run in dir. Execute calls
// it when the call has a session and a data directory.
//
// LOOM_DATA_DIR is open to every tool. So is the turn's directory (turnDir,
// from shuttle.ContextWithWorkDir) and what is beneath it: it is where
// file_read and file_write already work in that turn. The model of the turn
// cannot set it, but a workflow definition can: a state machine installs its
// agent_dir, and a definition can come from a remote caller. The engine holds
// that folder to the host's allowed folders (orchestration.PatternPolicy) before
// it installs it, so this check trusts it. The working_dir a model passes is
// held to the places listed here. A tool that is not placed
// (NewShellExecuteTool) also runs in LOOM_SANDBOX_DIR and in the temp
// directory, whatever directory it was built with. A placed tool
// (NewPlacedShellExecuteTool) runs in its place and in the folders it was
// allowed (Allow), and not in the sandbox or the temp directory: the sandbox
// is one value for the process, and two agents for two places can live in it.
//
// Containment is judged on symlink-resolved paths (resolvedAbs) with a
// path-component comparison (pathWithin), never a string prefix: a link
// inside LOOM_DATA_DIR or the turn's directory that points elsewhere is
// elsewhere, and "/tmpfoo" is not inside "/tmp". dir must already be
// resolved; Execute passes the resolved working directory.
func (t *ShellExecuteTool) mayRunIn(dir, loomDataDir, turnDir string) bool {
	within := func(root string) bool {
		return root != "" && pathWithin(dir, resolvedAbs(root))
	}
	if within(loomDataDir) || within(turnDir) {
		return true
	}
	if t.placed {
		if within(t.baseDir) {
			return true
		}
		for _, d := range t.also {
			if within(d) {
				return true
			}
		}
		return false
	}
	if within(config.GetLoomSandboxDir()) {
		return true
	}
	if runtime.GOOS != "windows" {
		return within("/tmp")
	}
	return within(os.Getenv("TEMP"))
}

// runPlaces names the folders mayRunIn grants, for the suggestion of a
// refused call. Execute calls it when it refuses a working directory. A placed
// tool may not use LOOM_SANDBOX_DIR or the temporary directory, so its text
// does not name them: a model that follows the suggestion is refused again.
func (t *ShellExecuteTool) runPlaces(loomDataDir, turnDir string) string {
	places := make([]string, 0, 4+len(t.also))
	if turnDir != "" {
		places = append(places, "this turn's folder ("+turnDir+")")
	}
	if t.placed {
		places = append(places, "this tool's folder ("+t.baseDir+")")
		places = append(places, t.also...)
	} else {
		places = append(places, "LOOM_SANDBOX_DIR")
	}
	if loomDataDir != "" {
		places = append(places, "LOOM_DATA_DIR ("+loomDataDir+")")
	}
	if !t.placed {
		if runtime.GOOS != "windows" {
			places = append(places, "/tmp")
		} else {
			places = append(places, "TEMP")
		}
	}
	return "within " + strings.Join(places, ", ")
}

func (t *ShellExecuteTool) Backend() string {
	return "" // Backend-agnostic
}

// jailData renders a jail result for the tool's Data.
func jailData(r *shelljail.Result) map[string]interface{} {
	if r == nil {
		return nil
	}
	blocked := make([]map[string]interface{}, 0, len(r.Blocked))
	for _, b := range r.Blocked {
		blocked = append(blocked, map[string]interface{}{"name": b.Name, "reason": b.Reason, "pos": b.Pos})
	}
	out := map[string]interface{}{"blocked": blocked, "env_dropped": r.EnvDropped, "limit": r.Limit}
	if r.Error != "" {
		out["error"] = r.Error
	}
	return out
}

// describeBlocked lists blocked items for an error message, at most five.
func describeBlocked(blocked []shelljail.Blocked) string {
	parts := make([]string, 0, 5)
	for i, b := range blocked {
		if i == 5 {
			parts = append(parts, fmt.Sprintf("and %d more", len(blocked)-5))
			break
		}
		at := ""
		if b.Pos != "" {
			at = " (" + b.Pos + ")"
		}
		parts = append(parts, b.Name+at+": "+b.Reason)
	}
	return strings.Join(parts, "; ")
}

// mergeNames returns the sorted union of two name lists.
func mergeNames(a, b []string) []string {
	set := map[string]bool{}
	for _, n := range append(append([]string{}, a...), b...) {
		set[n] = true
	}
	out := make([]string, 0, len(set))
	for n := range set {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// detectShell determines which shell to use based on OS and user preference.
func detectShell(shellType, command string) (binary string, args []string, actualType string, err error) {
	switch shellType {
	case "bash":
		binary, err = exec.LookPath("bash")
		if err != nil {
			return "", nil, "", fmt.Errorf("bash not found")
		}
		return binary, []string{"-c", command}, "bash", nil

	case "sh":
		binary, err = exec.LookPath("sh")
		if err != nil {
			return "", nil, "", fmt.Errorf("sh not found")
		}
		return binary, []string{"-c", command}, "sh", nil

	case "powershell":
		binary, err = exec.LookPath("powershell.exe")
		if err != nil {
			binary, err = exec.LookPath("powershell")
		}
		if err != nil {
			return "", nil, "", fmt.Errorf("powershell not found")
		}
		return binary, []string{"-NoProfile", "-NonInteractive", "-Command", command}, "powershell", nil

	case "cmd":
		binary, err = exec.LookPath("cmd.exe")
		if err != nil {
			binary, err = exec.LookPath("cmd")
		}
		if err != nil {
			return "", nil, "", fmt.Errorf("cmd not found")
		}
		return binary, []string{"/C", command}, "cmd", nil

	case "default":
		// Auto-detect based on OS
		switch runtime.GOOS {
		case "windows":
			// Try PowerShell first, fallback to cmd
			if binary, err = exec.LookPath("powershell.exe"); err == nil {
				return binary, []string{"-NoProfile", "-NonInteractive", "-Command", command}, "powershell", nil
			}
			if binary, err = exec.LookPath("powershell"); err == nil {
				return binary, []string{"-NoProfile", "-NonInteractive", "-Command", command}, "powershell", nil
			}
			if binary, err = exec.LookPath("cmd.exe"); err == nil {
				return binary, []string{"/C", command}, "cmd", nil
			}
			if binary, err = exec.LookPath("cmd"); err == nil {
				return binary, []string{"/C", command}, "cmd", nil
			}
			return "", nil, "", fmt.Errorf("no shell found (tried powershell, cmd)")

		default:
			// Unix: Try bash first, fallback to sh
			if binary, err = exec.LookPath("bash"); err == nil {
				return binary, []string{"-c", command}, "bash", nil
			}
			if binary, err = exec.LookPath("sh"); err == nil {
				return binary, []string{"-c", command}, "sh", nil
			}
			return "", nil, "", fmt.Errorf("no shell found (tried bash, sh)")
		}

	default:
		return "", nil, "", fmt.Errorf("unknown shell type: %s", shellType)
	}
}

// resolveWorkingDir resolves and validates the working directory.
func resolveWorkingDir(workingDir, baseDir string) (string, error) {
	if workingDir == "" {
		return baseDir, nil
	}

	// Clean the path
	cleanDir := filepath.Clean(workingDir)

	// If relative, make it relative to baseDir
	if !filepath.IsAbs(cleanDir) {
		cleanDir = filepath.Join(baseDir, cleanDir)
	}

	// Check if directory exists
	info, err := os.Stat(cleanDir)
	if os.IsNotExist(err) {
		return "", fmt.Errorf("directory does not exist: %s", cleanDir)
	}
	if err != nil {
		return "", fmt.Errorf("cannot access directory: %v", err)
	}

	// Ensure it's a directory
	if !info.IsDir() {
		return "", fmt.Errorf("path is not a directory: %s", cleanDir)
	}

	return cleanDir, nil
}

// isBlockedWorkingDir checks if a working directory is in a sensitive system location.
func isBlockedWorkingDir(path string) bool {
	// System-critical directories to block
	blockedDirs := []string{
		"/etc",
		"/bin",
		"/sbin",
		"/boot",
		"/sys",
		"/proc",
		"/private/etc",
		"/System",
		"/Library",
		"C:/Windows/System32",
		"C:/Windows/SysWOW64",
		"C:/Windows/WinSxS",
	}

	_, blocked := matchBlockedPath(filepath.Clean(path), blockedDirs)
	return blocked
}

// filterSensitiveEnvVars removes sensitive environment variables from user input.
func filterSensitiveEnvVars(envVars map[string]string) map[string]string {
	filtered := make(map[string]string)
	for k, v := range envVars {
		if !isSensitiveEnvName(k) && !hasURLCredentials(v) {
			filtered[k] = v
		}
	}
	return filtered
}

// inheritedEnv returns the server environment a command receives: every
// "NAME=value" entry except those whose name looks like a credential or whose
// value is a URL carrying a password, unless passEnv names the variable. It
// logs the withheld names at Debug (never their values), so an operator
// whose command lost a token can see which one and pass it with
// LOOM_SHELL_PASS_ENV.
func inheritedEnv(environ []string, passEnv map[string]bool, logger *zap.Logger) []string {
	out := make([]string, 0, len(environ))
	var dropped []string
	seen := map[string]bool{}
	for _, kv := range environ {
		name, value, _ := strings.Cut(kv, "=")
		if passEnv[name] || (!isSensitiveEnvName(name) && !hasURLCredentials(value)) {
			out = append(out, kv)
			continue
		}
		if !seen[name] {
			seen[name] = true
			dropped = append(dropped, name)
		}
	}
	if len(dropped) > 0 && logger != nil {
		sort.Strings(dropped)
		logger.Debug("shell_execute withheld credential-like server environment variables from the command",
			zap.Strings("names", dropped),
			zap.String("pass_with", PassEnvVar))
	}
	return out
}

// isSensitiveEnvName reports whether an environment variable's name looks like
// it holds a credential. The rules live in shelljail so bash mode and jailed
// mode withhold the same names.
func isSensitiveEnvName(name string) bool { return shelljail.SensitiveEnvName(name) }

// hasURLCredentials reports whether value is a URL with a password in its
// userinfo (postgres://user:pw@host, http://user:pw@proxy).
func hasURLCredentials(value string) bool { return shelljail.URLHasPassword(value) }

// resolvedAbs returns path made absolute and with its symlinks resolved. When
// resolution fails (the path does not exist yet), it returns the cleaned
// absolute path.
func resolvedAbs(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = filepath.Clean(path)
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved
	}
	return abs
}

// sanitizeCommandForTracing redacts sensitive information from commands for tracing.
func sanitizeCommandForTracing(command string) string {
	// Patterns to redact (order matters - more specific first)
	patterns := []*regexp.Regexp{
		regexp.MustCompile(`(?i)(api[_-]?key)[=\s:]+[^\s'";]+`), // API_KEY=xxx, api-key: xxx
		regexp.MustCompile(`(?i)(password)[=\s:]+[^\s'";]+`),    // password=xxx, password: xxx
		regexp.MustCompile(`(?i)(token)[=\s:]+[^\s'";]+`),       // token=xxx, token: xxx
		regexp.MustCompile(`(?i)(secret)[=\s:]+[^\s'";]+`),      // secret=xxx, secret: xxx
		regexp.MustCompile(`(?i)(key)[=\s:]+[^\s'";]+`),         // key=xxx, key: xxx
	}

	sanitized := command
	for _, pattern := range patterns {
		sanitized = pattern.ReplaceAllString(sanitized, "***")
	}

	// Truncate if too long
	if len(sanitized) > 200 {
		return sanitized[:197] + "..."
	}

	return sanitized
}

// checkCommandTokenSize validates that a command isn't too large to execute safely.
// Large commands (especially heredocs) can cause output token exhaustion and infinite error loops.
//
// Token estimation: ~4 characters per token (conservative estimate)
// Threshold: 10,000 tokens (~40KB) - allows reasonable commands while blocking giant file writes
//
// This check prevents scenarios like:
// - Agent attempts to write 10MB file via heredoc
// - LLM output hits 8,192 token limit mid-generation
// - Tool call gets truncated with empty parameters
// - Agent retries same failed command 59+ times
func checkCommandTokenSize(command string) error {
	const (
		maxCommandTokens = 10000                            // Maximum tokens in a single command
		charsPerToken    = 4                                // Conservative estimate
		maxCommandChars  = maxCommandTokens * charsPerToken // 40,000 characters
	)

	commandLength := len(command)
	estimatedTokens := commandLength / charsPerToken

	if commandLength > maxCommandChars {
		return fmt.Errorf(
			"command is too large: %d characters (~%d tokens), maximum: %d characters (~%d tokens); "+
				"large commands often fail due to output token limits - consider breaking large file writes into smaller sections, "+
				"using multiple append operations instead of one large write, "+
				"or writing data incrementally rather than all at once",
			commandLength, estimatedTokens, maxCommandChars, maxCommandTokens,
		)
	}

	return nil
}

// pathWithin reports whether path is dir itself or sits beneath it. A bare
// strings.HasPrefix accepts a sibling whose name merely starts the same way —
// /work/proj also admitting /work/proj-evil — so containment is tested on
// whole path segments. Neither path is symlink-resolved; callers that need
// that pass resolvedAbs paths.
func pathWithin(path, dir string) bool {
	if dir == "" || path == "" {
		return false
	}
	rel, err := filepath.Rel(filepath.Clean(dir), filepath.Clean(path))
	if err != nil || filepath.IsAbs(rel) {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
