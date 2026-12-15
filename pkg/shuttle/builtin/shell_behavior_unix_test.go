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

//go:build !windows

package builtin

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/teradata-labs/loom/pkg/session"
	"github.com/teradata-labs/loom/pkg/shuttle"
)

// Behavior tests of shell_execute that need a Unix shell and Unix signals.
// They run in the unit-test lane (go test -tags fts5 -race ./...).

// batchText runs a batch and returns the rendered text and the result data.
func batchText(t *testing.T, ctx context.Context, tool *ShellExecuteTool, params map[string]interface{}) (string, map[string]interface{}, *shuttle.Result) {
	t.Helper()
	res, err := tool.Execute(ctx, params)
	require.NoError(t, err, "Execute must not return a Go error")
	require.NotNil(t, res, "Execute must return a result")
	data, _ := res.Data.(map[string]interface{})
	text, _ := data["result"].(string)
	return text, data, res
}

// section returns the text of one "== label ==" section of a rendered batch.
func section(t *testing.T, text, label string) string {
	t.Helper()
	head := "== " + label + " ==\n"
	i := strings.Index(text, head)
	require.GreaterOrEqual(t, i, 0, "section %q is missing in:\n%s", label, text)
	rest := text[i+len(head):]
	if j := strings.Index(rest, "\n\n== "); j >= 0 {
		rest = rest[:j]
	}
	return rest
}

// processGone reports whether a process no longer exists. It waits a short
// time, because a killed process is gone only after it is reaped.
func processGone(pid int) bool {
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); err == syscall.ESRCH {
			return true
		}
		time.Sleep(50 * time.Millisecond)
	}
	return false
}

// readPID waits for a command to write the PID of a process it started.
func readPID(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(path) // #nosec G304 -- path is under t.TempDir()
		if pid, perr := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && perr == nil && pid > 0 {
			return pid
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("no PID was written to %s", path)
	return 0
}

// TestShellBatch_CutIsAlwaysStated is the one-budget rule. A command gets the
// budget it was given, and output over it is cut with a notice that states
// the true size. Earlier, a command after a short one inherited the unspent
// budget for rendering while its capture stayed at its own budget, so its
// output was cut with no notice.
func TestShellBatch_CutIsAlwaysStated(t *testing.T) {
	dir := t.TempDir()
	tool := NewShellExecuteTool(dir)
	text, data, res := batchText(t, context.Background(), tool, map[string]interface{}{
		"max_output_bytes": float64(2000),
		"commands": []interface{}{
			"echo small",
			"head -c 5000 /dev/zero | tr '\\0' 'a'; echo; echo THE-LAST-LINE",
		},
	})
	require.True(t, res.Success, "the batch must run: %+v", res.Error)

	assert.Equal(t, "small", section(t, text, "command 1"), "a short command renders whole")
	second := section(t, text, "command 2")
	assert.Contains(t, second, "bytes elided", "output over the budget must carry a cut notice:\n%s", second)
	assert.Contains(t, second, "THE-LAST-LINE", "the end of the output must be kept:\n%s", second)
	assert.LessOrEqual(t, len(second), 2000+300, "the section must be bounded by its budget")
	assert.Equal(t, 0, data["failed"], "no command failed")
}

// TestShellBatch_CancelStopsEveryProcessAndKeepsFinishedOutput covers a
// cancelled call: every process the commands started is killed, the output of
// the command that had finished is reported, the stopped command keeps what
// it had printed, the text states the real duration, and no scratch directory
// stays behind.
func TestShellBatch_CancelStopsEveryProcessAndKeepsFinishedOutput(t *testing.T) {
	dir := t.TempDir()
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	pidFile := filepath.Join(dir, "child.pid")

	// Placed, so that the command's relative child.pid lands in dir.
	tool := NewPlacedShellExecuteTool(dir)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		// Cancel when the long command has started its child.
		deadline := time.Now().Add(20 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(pidFile); err == nil {
				time.Sleep(300 * time.Millisecond)
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		cancel()
	}()

	started := time.Now()
	text, data, res := batchText(t, ctx, tool, map[string]interface{}{
		"commands": []interface{}{
			map[string]interface{}{"command": "echo finished-early", "label": "quick"},
			map[string]interface{}{"command": "echo printed-before-the-stop; sleep 300 & echo $! > child.pid; wait", "label": "slow"},
		},
	})
	elapsed := time.Since(started)

	assert.Less(t, elapsed, 60*time.Second, "a cancelled call must return at once")
	assert.False(t, res.Success, "a cancelled call is not a success")
	assert.Equal(t, "finished-early", section(t, text, "quick"), "a command that finished keeps its output")
	slow := section(t, text, "slow")
	assert.Contains(t, slow, "printed-before-the-stop", "a stopped command keeps what it printed")
	assert.Contains(t, slow, "CANCELLED", "a stopped command says it was stopped:\n%s", slow)
	assert.NotContains(t, text, fmt.Sprintf("%ds", perCommandTimeoutSecs), "the text must not state a limit that did not apply")
	assert.NotContains(t, text, "TIMED OUT", "a cancelled call is not a timeout")
	assert.Equal(t, true, data["cancelled"], "the data must say the call was cancelled")

	pid := readPID(t, pidFile)
	assert.True(t, processGone(pid), "the process a command started in the background (pid %d) must be killed", pid)

	left, err := os.ReadDir(tmp)
	require.NoError(t, err, "read the temp directory")
	assert.Empty(t, left, "the call must leave nothing in the temp directory")
}

// TestShellBatch_TimeoutStopsOneCommandAndKeepsTheOthers covers a command
// that runs past its limit: it alone is stopped, with its process tree, it
// keeps what it printed, and the other commands report as usual.
func TestShellBatch_TimeoutStopsOneCommandAndKeepsTheOthers(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")
	// Placed, so that the command's relative child.pid lands in dir.
	tool := NewPlacedShellExecuteTool(dir)

	text, data, res := batchText(t, context.Background(), tool, map[string]interface{}{
		"timeout_seconds": float64(2),
		"commands": []interface{}{
			map[string]interface{}{"command": "echo quick-output", "label": "quick"},
			map[string]interface{}{"command": "echo slow-output; sleep 300 & echo $! > child.pid; wait", "label": "slow"},
		},
	})
	require.NotNil(t, res, "a result is returned")

	assert.Equal(t, "quick-output", section(t, text, "quick"), "the command that finished keeps its output")
	slow := section(t, text, "slow")
	assert.Contains(t, slow, "slow-output", "the stopped command keeps what it printed:\n%s", slow)
	assert.Contains(t, slow, "TIMED OUT after 2s", "the text states the limit that applied:\n%s", slow)
	assert.Equal(t, true, data["timed_out"], "the data must say a command timed out")
	assert.Equal(t, 1, data["failed"], "one command failed")

	pid := readPID(t, pidFile)
	assert.True(t, processGone(pid), "the process the timed-out command started (pid %d) must be killed", pid)
}

// TestShellBatch_CommandsPastTheMaximumAreReported checks a call with more
// commands than one call runs: the first batchMaxCommands run and each of the
// others has a section that says it was not run.
func TestShellBatch_CommandsPastTheMaximumAreReported(t *testing.T) {
	dir := t.TempDir()
	tool := NewShellExecuteTool(dir)
	var cmds []interface{}
	for i := 1; i <= batchMaxCommands+2; i++ {
		cmds = append(cmds, fmt.Sprintf("echo ran-%d", i))
	}
	text, data, res := batchText(t, context.Background(), tool, map[string]interface{}{"commands": cmds})
	require.True(t, res.Success, "the batch must run: %+v", res.Error)

	for i := 1; i <= batchMaxCommands; i++ {
		assert.Equal(t, fmt.Sprintf("ran-%d", i), section(t, text, fmt.Sprintf("command %d", i)), "command %d runs", i)
	}
	for i := batchMaxCommands + 1; i <= batchMaxCommands+2; i++ {
		sec := section(t, text, fmt.Sprintf("command %d", i))
		assert.Contains(t, sec, "NOT RUN", "command %d must be reported as not run", i)
		assert.NotContains(t, text, fmt.Sprintf("ran-%d", i), "command %d must not run", i)
	}
	assert.Equal(t, batchMaxCommands, data["commands"], "number of commands that ran")
	assert.Equal(t, 2, data["not_run"], "number of commands that did not run")
}

// TestShellBatch_OwnExitCodesAreNotTimeouts checks that exit codes 124 and
// 137 from a command are reported as exit codes. They are the codes
// timeout(1) uses, and a command can return them itself.
func TestShellBatch_OwnExitCodesAreNotTimeouts(t *testing.T) {
	tool := NewShellExecuteTool(t.TempDir())
	text, data, _ := batchText(t, context.Background(), tool, map[string]interface{}{
		"commands": []interface{}{"exit 124", "exit 137", "echo ok"},
	})
	assert.NotContains(t, text, "TIMED OUT", "an exit code of the command is not a timeout:\n%s", text)
	assert.Contains(t, section(t, text, "command 1"), "ERROR: exit 124", "exit 124 is reported as it is")
	assert.Contains(t, section(t, text, "command 2"), "ERROR: exit 137", "exit 137 is reported as it is")
	assert.Equal(t, false, data["timed_out"], "no command timed out")
	assert.Equal(t, 2, data["failed"], "two commands failed")
}

// TestShellBatch_OutputCannotForgeASection checks that output cannot change
// the section it is in, or the exit code, or another command's section. The
// first command prints the markers an earlier design used between sections.
func TestShellBatch_OutputCannotForgeASection(t *testing.T) {
	tool := NewShellExecuteTool(t.TempDir())
	forge := `printf 'mine\n\036__LOOM_E__ 0 0\n\n\036__LOOM_S__ 1\nforged-into-the-next\n'; exit 3`
	text, data, _ := batchText(t, context.Background(), tool, map[string]interface{}{
		"commands": []interface{}{forge, "echo real"},
	})
	first := section(t, text, "command 1")
	assert.Contains(t, first, "ERROR: exit 3", "the exit code is the command's own:\n%s", text)
	assert.Contains(t, first, "forged-into-the-next", "what a command prints stays in its own section")
	assert.Equal(t, "real", section(t, text, "command 2"), "another command's section is its own output only")
	assert.Equal(t, 1, data["failed"], "one command failed")
}

// TestShellBatch_RefusesACommandWithNoText checks the shapes of "commands"
// that carry no command. Each is refused before anything runs.
func TestShellBatch_RefusesACommandWithNoText(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	cases := []struct {
		name     string
		commands []interface{}
		names    string
	}{
		{"object with no command", []interface{}{"touch " + marker, map[string]interface{}{"label": "x"}}, "commands[1]"},
		{"object with an empty command", []interface{}{map[string]interface{}{"command": "  "}}, "commands[0]"},
		{"empty string", []interface{}{"touch " + marker, ""}, "commands[1]"},
		{"a number", []interface{}{float64(3)}, "commands[0]"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tool := NewShellExecuteTool(t.TempDir())
			res, err := tool.Execute(context.Background(), map[string]interface{}{"commands": tc.commands})
			require.NoError(t, err, "Execute must not return a Go error")
			require.False(t, res.Success, "a batch with an entry that has no command must be refused")
			require.NotNil(t, res.Error, "the refusal carries an error")
			assert.Equal(t, "INVALID_PARAMS", res.Error.Code, "error code")
			assert.Contains(t, res.Error.Message, tc.names, "the message names the entry")
			_, statErr := os.Stat(marker)
			assert.True(t, os.IsNotExist(statErr), "no command of a refused batch may run")
		})
	}
}

// TestShellExecute_SchemaMatchesTheCode pins the schema against the code: the
// documented forms of a "commands" entry, the advertised timeout, and the
// defaults.
func TestShellExecute_SchemaMatchesTheCode(t *testing.T) {
	schema := NewShellExecuteTool("").InputSchema()

	assert.Equal(t, 300, DefaultShellTimeout, "the default timeout of a single command")
	timeout := schema.Properties["timeout_seconds"]
	require.NotNil(t, timeout, "timeout_seconds is read by the code and must be in the schema")
	assert.EqualValues(t, DefaultShellTimeout, timeout.Default, "schema default of timeout_seconds")
	require.NotNil(t, timeout.Maximum, "timeout_seconds has a maximum")
	assert.EqualValues(t, MaxShellTimeout, *timeout.Maximum, "schema maximum of timeout_seconds")

	commands := schema.Properties["commands"]
	require.NotNil(t, commands, "commands is in the schema")
	require.NotNil(t, commands.Items, "commands has an item schema")
	require.Len(t, commands.Items.AnyOf, 2, "an entry is a string or an object")
	var sawString, sawObject bool
	for _, form := range commands.Items.AnyOf {
		switch form.Type {
		case "string":
			sawString = true
		case "object":
			sawObject = true
			assert.Contains(t, form.Required, "command", "the object form requires command")
			for _, key := range []string{"command", "label", "max_output_bytes"} {
				assert.NotNil(t, form.Properties[key], "the object form declares %s", key)
			}
		}
	}
	assert.True(t, sawString, "the string form is declared")
	assert.True(t, sawObject, "the object form is declared")
}

// TestShellExecute_SingleCommandOutput covers the output of one command: the
// end of long output is kept, terminal escape codes are removed, and output
// over max_output_bytes stops the command with OUTPUT_OVERFLOW.
func TestShellExecute_SingleCommandOutput(t *testing.T) {
	tool := NewShellExecuteTool(t.TempDir())

	t.Run("a failure at the end of long output is visible", func(t *testing.T) {
		res, err := tool.Execute(context.Background(), map[string]interface{}{
			"command": "for i in $(seq 1 20000); do echo line-$i-with-some-padding-text; done; echo THE-FAILURE-AT-THE-END; exit 2",
		})
		require.NoError(t, err, "Execute must not return a Go error")
		data, _ := res.Data.(map[string]interface{})
		stdout, _ := data["stdout"].(string)
		assert.False(t, res.Success, "exit 2 is a failure")
		assert.Equal(t, 2, data["exit_code"], "exit code")
		assert.Contains(t, stdout, "line-1-", "the start of the output is kept")
		assert.Contains(t, stdout, "THE-FAILURE-AT-THE-END", "the end of the output is kept")
		assert.Contains(t, stdout, "bytes elided", "the cut is stated")
		assert.LessOrEqual(t, len(stdout), 12*1024+200, "the output is bounded to 12 KiB, as on main")
	})

	t.Run("terminal escape codes are removed", func(t *testing.T) {
		res, err := tool.Execute(context.Background(), map[string]interface{}{
			"command": `printf '\033[31mred\033[0m plain\n'; printf '\033[33mwarn\033[0m\n' >&2`,
		})
		require.NoError(t, err, "Execute must not return a Go error")
		data, _ := res.Data.(map[string]interface{})
		assert.Equal(t, "red plain", strings.TrimSpace(data["stdout"].(string)), "stdout without escape codes")
		assert.Equal(t, "warn", strings.TrimSpace(data["stderr"].(string)), "stderr without escape codes")

		text, _, _ := batchText(t, context.Background(), tool, map[string]interface{}{
			"commands": []interface{}{`printf '\033[31mred\033[0m plain\n'`},
		})
		assert.Equal(t, "red plain", section(t, text, "command 1"), "a batch section without escape codes")
	})

	t.Run("output over max_output_bytes stops the command", func(t *testing.T) {
		started := time.Now()
		res, err := tool.Execute(context.Background(), map[string]interface{}{
			"command":          "head -c 50000 /dev/zero | tr '\\0' 'a'; sleep 30",
			"max_output_bytes": float64(1000),
		})
		require.NoError(t, err, "Execute must not return a Go error")
		assert.Less(t, time.Since(started), 20*time.Second, "the command is stopped when it passes the limit")
		assert.False(t, res.Success, "an overflow is a failure")
		require.NotNil(t, res.Error, "an overflow carries an error")
		assert.Equal(t, "OUTPUT_OVERFLOW", res.Error.Code, "error code, as on main")
	})
}

// TestShellExecute_CancelStatesTheRealDuration checks a cancelled single
// command: the result says cancelled, not timed out, and does not state the
// timeout as the time that passed.
func TestShellExecute_CancelStatesTheRealDuration(t *testing.T) {
	tool := NewShellExecuteTool(t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(time.Second)
		cancel()
	}()
	res, err := tool.Execute(ctx, map[string]interface{}{"command": "echo before-the-stop; sleep 30"})
	require.NoError(t, err, "Execute must not return a Go error")
	require.NotNil(t, res.Error, "a cancelled command carries an error")
	data, _ := res.Data.(map[string]interface{})
	text, _ := data["result"].(string)

	assert.Equal(t, "CANCELLED", res.Error.Code, "error code")
	assert.Equal(t, false, data["timed_out"], "a cancelled command did not time out")
	assert.Equal(t, true, data["cancelled"], "the data says cancelled")
	assert.Contains(t, text, "before-the-stop", "output before the stop is kept")
	assert.NotContains(t, text, fmt.Sprintf("after %ds", DefaultShellTimeout), "the text must not state the timeout as the time that passed")
	assert.NotContains(t, res.Error.Message, fmt.Sprintf("%d seconds", DefaultShellTimeout), "the message must not state the timeout")
}

// TestShellExecute_UnplacedToolRunsInTheTurnDirectory is the case of a tool
// built with no directory, in a session, serving a turn whose directory the
// host set on the context and which is outside LOOM_DATA_DIR,
// LOOM_SANDBOX_DIR and /tmp. The tool starts there and may run there and
// beneath it. A working_dir the caller passes is still held to the allowed
// places.
func TestShellExecute_UnplacedToolRunsInTheTurnDirectory(t *testing.T) {
	// Under the package directory, so it is outside /tmp on every platform.
	// t.TempDir() is under /tmp on Linux, where an unplaced tool may run.
	root, err := os.MkdirTemp(".", "turn-dir-test-")
	require.NoError(t, err, "create a directory outside the temp directory")
	root, err = filepath.Abs(root)
	require.NoError(t, err, "absolute path")
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	root, err = filepath.EvalSymlinks(root)
	require.NoError(t, err, "resolve symlinks")
	// A checkout that is itself under /tmp (a scratch worktree, for one)
	// has no directory outside /tmp to offer, and the refusal below cannot
	// be shown there.
	if pathWithin(root, resolvedAbs("/tmp")) {
		t.Skipf("the package directory is under /tmp (%s); this case needs a directory outside it", root)
	}

	dataDir, sandbox := filepath.Join(root, "data"), filepath.Join(root, "sandbox")
	turn, other := filepath.Join(root, "turn"), filepath.Join(root, "other")
	for _, d := range []string{dataDir, sandbox, filepath.Join(turn, "sub"), other} {
		require.NoError(t, os.MkdirAll(d, 0o750), "create %s", d)
	}
	t.Setenv("LOOM_DATA_DIR", dataDir)
	t.Setenv("LOOM_SANDBOX_DIR", sandbox)

	tool := NewShellExecuteTool("")
	ctx := shuttle.ContextWithWorkDir(session.WithSessionID(context.Background(), "s-turn"), turn)
	run := func(params map[string]interface{}) *shuttle.Result {
		params["command"] = "pwd -P"
		res, err := tool.Execute(ctx, params)
		require.NoError(t, err, "Execute must not return a Go error")
		return res
	}
	where := func(res *shuttle.Result) string {
		return strings.TrimSpace(res.Data.(map[string]interface{})["stdout"].(string))
	}

	res := run(map[string]interface{}{})
	require.True(t, res.Success, "a command with no working_dir must run in the turn directory: %+v", res.Error)
	assert.Equal(t, turn, where(res), "where the command started")

	res = run(map[string]interface{}{"working_dir": "sub"})
	require.True(t, res.Success, "a relative working_dir beneath the turn directory must run: %+v", res.Error)
	assert.Equal(t, filepath.Join(turn, "sub"), where(res), "where a relative working_dir led")

	res = run(map[string]interface{}{"working_dir": other})
	require.False(t, res.Success, "a working_dir outside every allowed place must be refused")
	require.NotNil(t, res.Error, "the refusal carries an error")
	assert.Equal(t, "PATH_RESTRICTED", res.Error.Code, "error code")

	res = run(map[string]interface{}{"working_dir": sandbox})
	assert.True(t, res.Success, "the sandbox stays allowed for an unplaced tool: %+v", res.Error)
}
