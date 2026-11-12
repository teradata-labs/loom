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
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/teradata-labs/loom/pkg/artifacts"
	"github.com/teradata-labs/loom/pkg/config"
	"github.com/teradata-labs/loom/pkg/session"
	"github.com/teradata-labs/loom/pkg/shuttle"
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
)

// ShellExecuteTool provides cross-platform shell command execution.
// Supports Unix (bash/sh) and Windows (PowerShell/cmd).
// With session-based path restrictions for security.
type ShellExecuteTool struct {
	baseDir        string   // Base directory for resolving relative paths
	placed         bool     // Built with a base directory: commands start there
	loomDataDir    string   // LOOM_DATA_DIR for boundary checking
	restrictWrites bool     // Enforce write restrictions (default: true)
	restrictReads  string   // Read restriction level: "session" or "all_sessions"
	also           []string // Folders beyond its own a placed tool may run in
}

// NewShellExecuteTool creates a new shell execution tool.
// A tool built with a baseDir starts its commands there: whoever builds the
// tool says where its agent works. Built with none, commands start in
// LOOM_SANDBOX_DIR and relative paths resolve against the current directory.
// Defaults: restrictWrites=true, restrictReads="session"
func NewShellExecuteTool(baseDir string) *ShellExecuteTool {
	placed := baseDir != ""
	if placed {
		// Absolute, so it is the same place wherever it is resolved from.
		if abs, err := filepath.Abs(baseDir); err == nil {
			baseDir = abs
		}
	} else {
		baseDir, _ = os.Getwd()
	}
	return &ShellExecuteTool{
		baseDir:        baseDir,
		placed:         placed,
		loomDataDir:    os.Getenv("LOOM_DATA_DIR"), // Will be set from config in agent initialization
		restrictWrites: true,                       // Default to restricted writes
		restrictReads:  "session",                  // Default to session-only reads
	}
}

// Allow lets a placed tool run commands in more folders than its own.
func (t *ShellExecuteTool) Allow(dirs ...string) {
	for _, d := range dirs {
		if abs, err := filepath.Abs(d); err == nil {
			t.also = append(t.also, abs)
		}
	}
}

// pathWithin reports whether path is dir itself or sits beneath it. A bare
// strings.HasPrefix accepts a sibling whose name merely starts the same way —
// /work/proj also admitting /work/proj-evil — so containment is tested on
// whole path segments.
func pathWithin(path, dir string) bool {
	if dir == "" || path == "" {
		return false
	}
	path = filepath.Clean(path)
	dir = filepath.Clean(dir)
	if path == dir {
		return true
	}
	return strings.HasPrefix(path, dir+string(filepath.Separator))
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
// Deprecated: Description loaded from PromptRegistry (prompts/tools/shell_execute.yaml).
// This fallback is used only when prompts are not configured.
func (t *ShellExecuteTool) Description() string {
	return `Run shell commands. One call can run up to 5: pass "commands" (an array) and they run in PARALLEL, each in its own shell — cd and variables do NOT carry between them, so use working_dir, absolute paths, or chain with && inside a single command. The result is one text with a "== label ==" section per command, always in the order you listed them. A failing command is an "ERROR: exit N" section and the others still run.

Reading code is a batch. Locate, then read the regions you need, across several files, in one call:
  commands: [
    {"command": "grep -n 'def run_handlers\\|_pending_handler' lib/ansible/plugins/strategy/__init__.py", "label": "locate"},
    {"command": "sed -n '300,420p' lib/ansible/executor/play_iterator.py", "label": "play_iterator 300-420"},
    {"command": "sed -n '40,120p' lib/ansible/playbook/handler.py", "label": "handler 40-120"}
  ]
Read a region rather than a whole file unless the file is small; what you read stays in context while you work on it.

Each command's output is guaranteed a byte budget (default 64K, or its own max_output_bytes). A cut section says how many bytes were cut and how to narrow.

Independent work is a batch: several greps, git status and diff. Dependent steps chain with && inside one command: build && test.

Single command: "command". Working directory: "working_dir".`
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
		commandBudget = int(mob)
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
	// directory, 3) the directory the tool was built with,
	// 4) LOOM_SANDBOX_DIR (agent execution context).
	// LOOM_SANDBOX_DIR is one value for the process; where one agent's
	// commands start is that agent's own, so a placed tool does not take it.
	// A relative working_dir is beneath whichever of 2 and 3 applies.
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
			"Provide a valid, accessible directory path")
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

	// Security: Block execution in sensitive system directories
	if isBlockedWorkingDir(cleanWorkingDir) {
		return refuse("UNSAFE_PATH", fmt.Sprintf("Cannot execute commands in system directory: %s", cleanWorkingDir),
			"Execute commands in your project directory or user data directories")
	}

	// Session-based path restrictions
	if loomDataDir != "" && sessionID != "" {
		if !t.mayRunIn(cleanWorkingDir, loomDataDir, turnDir) {
			return refuse("PATH_RESTRICTED", fmt.Sprintf("Working directory outside LOOM_DATA_DIR: %s", cleanWorkingDir),
				"Execute commands within LOOM_SANDBOX_DIR, LOOM_DATA_DIR, or /tmp")
		}
	}

	// Environment: the system environment, then the call's own variables with
	// the sensitive ones removed, then what a session's commands are told.
	env := os.Environ()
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

	if batchMode {
		return t.runBatch(ctx, start, batchRun{
			cmds: batchCmds, notRun: batchNotRun, shellType: shellType,
			dir: cleanWorkingDir, env: env, timeout: timeout,
		}), nil
	}

	// Detect shell binary
	shellBinary, shellArgs, actualShellType, err := detectShell(shellType, command)
	if err != nil {
		return refuse("SHELL_NOT_FOUND", fmt.Sprintf("Shell not found: %v", err),
			"Ensure bash/sh (Unix) or PowerShell/cmd (Windows) is installed")
	}

	// Both streams count toward one limit. The first byte over it stops the
	// command at once: a command that floods its output is not left running
	// to its timeout.
	overflow := make(chan struct{})
	var overflowOnce sync.Once
	signalOverflow := func() { overflowOnce.Do(func() { close(overflow) }) }
	var produced atomic.Int64
	keep := int(min(maxOutputBytes, int64(math.MaxInt32)))
	stdoutCap := &outputCapture{headMax: keep, limit: maxOutputBytes, shared: &produced, overflow: signalOverflow}
	stderrCap := &outputCapture{headMax: keep, limit: maxOutputBytes, shared: &produced, overflow: signalOverflow}

	outcome := runCommand(ctx, commandSpec{
		binary: shellBinary, args: shellArgs, dir: cleanWorkingDir, env: env,
		timeout: timeout, stdout: stdoutCap, stderr: stderrCap, overflow: overflow,
	})

	rawStdout, _, _ := stdoutCap.parts()
	rawStderr, _, _ := stderrCap.parts()
	stdout := compactShellOutput(streamText(rawStdout))
	stderr := compactShellOutput(streamText(rawStderr))
	outputBytes := stdoutCap.bytesSeen() + stderrCap.bytesSeen()

	// stoppedData is the payload of a command that was stopped. What it had
	// printed goes in Data, with the notice after it: Error.Message and
	// Error.Suggestion are not part of the rendered tool result, so a payload
	// with only a flag tells the model nothing.
	stoppedData := func(notice string) map[string]interface{} {
		text := notice
		if stdout != "" {
			text = stdout + "\n" + notice
		}
		return map[string]interface{}{
			"result":      text,
			"stdout":      stdout,
			"stderr":      stderr,
			"exit_code":   -1,
			"shell":       actualShellType,
			"working_dir": cleanWorkingDir,
			"timed_out":   outcome.timedOut,
			"cancelled":   outcome.cancelled,
		}
	}

	switch {
	case outcome.err != nil:
		return refuse("EXECUTION_FAILED", fmt.Sprintf("Command execution error: %v", outcome.err),
			"Check command syntax and ensure required executables are available")

	case outcome.overflowed:
		message := fmt.Sprintf("output exceeded maximum size (%d bytes)", maxOutputBytes)
		return &shuttle.Result{
			Success: false,
			Error: &shuttle.Error{
				Code:       "OUTPUT_OVERFLOW",
				Message:    message,
				Suggestion: "Increase max_output_bytes or reduce command output",
			},
			Data:            stoppedData("OUTPUT OVERFLOW: " + message + " — the command and every process it started were stopped. Reduce the output with a filter (grep, head, tail) or raise max_output_bytes."),
			ExecutionTimeMs: time.Since(start).Milliseconds(),
		}, nil

	case outcome.timedOut:
		return &shuttle.Result{
			Success: false,
			Error: &shuttle.Error{
				Code:    "TIMEOUT",
				Message: fmt.Sprintf("Command execution timeout after %d seconds", timeoutSeconds),
				// Split first; raising the limit is the last resort, not the first.
				Suggestion: "Split the command into smaller steps and send them as one parallel batch; raise timeout_seconds only if the step cannot be split",
				Retryable:  false,
			},
			Data:            stoppedData(timedOutAdvice(timeoutSeconds)),
			ExecutionTimeMs: time.Since(start).Milliseconds(),
		}, nil

	case outcome.cancelled:
		return &shuttle.Result{
			Success: false,
			Error: &shuttle.Error{
				Code:      "CANCELLED",
				Message:   fmt.Sprintf("The call was cancelled after %s; the command was stopped", roundElapsed(outcome.elapsed)),
				Retryable: false,
			},
			Data:            stoppedData(cancelledNotice(outcome.elapsed)),
			ExecutionTimeMs: time.Since(start).Milliseconds(),
		}, nil
	}

	exitCode := outcome.exitCode
	success := exitCode == 0

	result := &shuttle.Result{
		Success: success,
		Data: map[string]interface{}{
			"stdout":      stdout,
			"stderr":      stderr,
			"exit_code":   exitCode,
			"shell":       actualShellType,
			"working_dir": cleanWorkingDir,
			"timed_out":   false,
		},
		Metadata: map[string]interface{}{
			"command":      sanitizeCommandForTracing(command),
			"shell_type":   actualShellType,
			"shell_os":     runtime.GOOS,
			"output_bytes": outputBytes,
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
	}

	return result, nil
}

// mayRunIn reports whether a session's command may run in dir. Execute calls
// it when the call has a session and a data directory.
//
// LOOM_DATA_DIR is open to every tool. So is the turn's directory (turnDir,
// from shuttle.ContextWithWorkDir) and what is beneath it: the host that runs
// the turn set it, in code, and it is where file_read and file_write already
// work in that turn. A model cannot set it; the working_dir a model passes is
// held to the places listed here. A tool built with no place also runs in
// LOOM_SANDBOX_DIR and in the temp directory. A tool built for a place runs
// in that place and in the folders it was allowed (Allow), and not in the
// sandbox or the temp directory: the sandbox is one value for the process,
// and two agents for two places can live in it.
func (t *ShellExecuteTool) mayRunIn(dir, loomDataDir, turnDir string) bool {
	absDir, _ := filepath.Abs(dir)
	if absData, _ := filepath.Abs(loomDataDir); pathWithin(absDir, absData) {
		return true
	}
	if turnDir != "" {
		if absTurn, _ := filepath.Abs(turnDir); pathWithin(absDir, absTurn) {
			return true
		}
	}
	if t.placed {
		if pathWithin(absDir, t.baseDir) {
			return true
		}
		for _, d := range t.also {
			if pathWithin(absDir, d) {
				return true
			}
		}
		return false
	}
	if absSandbox, _ := filepath.Abs(config.GetLoomSandboxDir()); pathWithin(absDir, absSandbox) {
		return true
	}
	if runtime.GOOS != "windows" {
		return pathWithin(absDir, "/tmp")
	}
	if temp := os.Getenv("TEMP"); temp != "" {
		if absTemp, _ := filepath.Abs(temp); pathWithin(absDir, absTemp) {
			return true
		}
	}
	return false
}

func (t *ShellExecuteTool) Backend() string {
	return "" // Backend-agnostic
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
	// Sensitive environment variables to block
	blockedVars := map[string]bool{
		"AWS_SECRET_ACCESS_KEY": true,
		"AWS_SESSION_TOKEN":     true,
		"GITHUB_TOKEN":          true,
		"ANTHROPIC_API_KEY":     true,
		"OPENAI_API_KEY":        true,
		"DATABASE_PASSWORD":     true,
		"DB_PASSWORD":           true,
		"DB_PASS":               true,
		"MYSQL_PASSWORD":        true,
		"POSTGRES_PASSWORD":     true,
	}

	filtered := make(map[string]string)
	for k, v := range envVars {
		keyUpper := strings.ToUpper(k)
		if !blockedVars[keyUpper] && !strings.Contains(keyUpper, "SECRET") && !strings.Contains(keyUpper, "PASSWORD") {
			filtered[k] = v
		}
	}

	return filtered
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
