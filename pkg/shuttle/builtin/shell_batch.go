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

package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/teradata-labs/loom/pkg/shuttle"
)

// Batch mode for shell_execute: up to batchMaxCommands commands in one call,
// each in its own shell, all running in parallel. The rendered text has one
// section for each command in submission order — never completion order — so
// the same batch renders the same sections every time.
//
// Each command is started by this process as its own process group, with its
// own timeout and its own output budget (runCommand). There is no driver
// script and no marker in the output: what a command prints cannot change
// which section it is in, its exit code is the one the operating system
// reports, and a command that runs past its limit is known because this
// process stopped it, not because of its exit code. A command that is stopped
// keeps what it had printed, and the other commands are not affected.
//
// A budget is one number for capture and for rendering. Output over it is cut
// in the middle, with the start and the end kept and a notice that states how
// many bytes were left out.

const (
	// defaultCommandBudget is the rendered output of one stream of one batch
	// command, when the caller gives no max_output_bytes.
	defaultCommandBudget = 64 * 1024
	// batchStderrBudget bounds the stderr of one batch command.
	batchStderrBudget = 4 * 1024
	// batchMaxCommands is how many commands one call runs. Commands after
	// these are not run, and each one has a section that says so.
	batchMaxCommands = 5
	// perCommandTimeoutSecs is the wall clock of each batch command when the
	// caller gives no timeout_seconds. The commands run at the same time, so
	// it is also about the longest the call lasts.
	perCommandTimeoutSecs = 270
	// batchBudgetHint is added to the cut notice of a batch section.
	batchBudgetHint = ", or raise max_output_bytes"
	// maxCommandBudget is the largest budget one batch command may have,
	// whatever max_output_bytes asks for: the most one single command may
	// produce by default. A command keeps up to its budget of head and of
	// tail in memory, so the model's number must not set that size alone.
	maxCommandBudget = DefaultMaxOutputBytes
)

// batchBudget is a batch command's output budget for a max_output_bytes the
// caller gave, clamped to maxCommandBudget. Execute and parseBatchCommands
// call it for the call's and each command's max_output_bytes.
func batchBudget(requested float64) int {
	if requested >= maxCommandBudget {
		return maxCommandBudget
	}
	return int(requested)
}

// batchCmd is one entry of "commands".
type batchCmd struct {
	command string
	label   string
	// budget is the output budget of the command's stdout, in bytes.
	budget int
}

// batchSection is what one batch command produced and how it ended.
type batchSection struct {
	stdout  string
	stderr  string
	outcome commandOutcome
	// bytes is the size of both streams as the command produced them.
	bytes int64
}

// parseBatchCommands reads params["commands"]. It accepts an array of
// strings, an array of {command, label?, max_output_bytes?} objects, a single
// object, or a JSON string of any of these. An entry with no command text is
// refused with its index: running an empty command would report success for
// work that was not done.
//
// run holds the first batchMaxCommands entries and notRun the others; Execute
// reports each of the others as not run. isBatch is false when the parameter
// is absent.
func parseBatchCommands(params map[string]interface{}, defaultBudget int) (run, notRun []batchCmd, isBatch bool, err error) {
	raw, ok := params["commands"]
	if !ok || raw == nil {
		return nil, nil, false, nil
	}
	if s, isStr := raw.(string); isStr {
		trimmed := strings.TrimSpace(s)
		raw = []interface{}{s}
		if strings.HasPrefix(trimmed, "[") || strings.HasPrefix(trimmed, "{") {
			var decoded interface{}
			if jerr := json.Unmarshal([]byte(trimmed), &decoded); jerr == nil {
				raw = decoded
			}
		}
	}
	if m, isMap := raw.(map[string]interface{}); isMap {
		raw = []interface{}{m}
	}
	items, isList := raw.([]interface{})
	if !isList || len(items) == 0 {
		return nil, nil, true, fmt.Errorf("'commands' must be a non-empty array of shell command strings or {\"command\": ..., \"label\"?, \"max_output_bytes\"?} objects")
	}

	all := make([]batchCmd, 0, len(items))
	for i, it := range items {
		c := batchCmd{label: fmt.Sprintf("command %d", i+1), budget: defaultBudget}
		switch v := it.(type) {
		case string:
			c.command = v
		case map[string]interface{}:
			c.command, _ = v["command"].(string)
			if c.command == "" {
				c.command, _ = v["cmd"].(string)
			}
			if label, _ := v["label"].(string); strings.TrimSpace(label) != "" {
				// One line: a label is a section heading.
				c.label = strings.Join(strings.Fields(label), " ")
			}
			if mob, ok := v["max_output_bytes"].(float64); ok && mob > 0 {
				c.budget = batchBudget(mob)
			}
		default:
			return nil, nil, true, fmt.Errorf("commands[%d] must be a shell command string or an object {\"command\": \"...\", \"label\"?: str, \"max_output_bytes\"?: int}", i)
		}
		if strings.TrimSpace(c.command) == "" {
			return nil, nil, true, fmt.Errorf("commands[%d] has no command text: give a shell command string, or an object with a non-empty \"command\"", i)
		}
		all = append(all, c)
	}
	if len(all) > batchMaxCommands {
		return all[:batchMaxCommands], all[batchMaxCommands:], true, nil
	}
	return all, nil, true, nil
}

// batchRun is what runBatch needs from Execute: everything Execute already
// checked and resolved for the call.
type batchRun struct {
	cmds      []batchCmd
	notRun    []batchCmd
	shellType string
	// dir is where the commands run: the symlink-resolved directory the
	// checks approved. shownDir is that directory as the call named it, for
	// the result.
	dir      string
	shownDir string
	env      []string
	timeout  time.Duration
}

// runBatch runs every command of a batch at the same time and returns the
// rendered result. Execute calls it after the working directory, the
// environment and each command have passed their checks. A cancelled ctx
// stops every command; the result then still carries each section.
func (t *ShellExecuteTool) runBatch(ctx context.Context, start time.Time, run batchRun) *shuttle.Result {
	// Every command uses the same shell, so one detection failure is the
	// call's failure and nothing is started.
	specs := make([]commandSpec, len(run.cmds))
	stdouts := make([]*outputCapture, len(run.cmds))
	stderrs := make([]*outputCapture, len(run.cmds))
	shellName := ""
	for i, c := range run.cmds {
		binary, args, actual, err := detectShell(run.shellType, c.command)
		if err != nil {
			return &shuttle.Result{
				Success: false,
				Error: &shuttle.Error{
					Code:       "SHELL_NOT_FOUND",
					Message:    fmt.Sprintf("Shell not found: %v", err),
					Suggestion: "Ensure bash/sh (Unix) or PowerShell/cmd (Windows) is installed",
				},
				ExecutionTimeMs: time.Since(start).Milliseconds(),
			}
		}
		shellName = actual
		errBudget := min(c.budget, batchStderrBudget)
		stdouts[i] = &outputCapture{headMax: c.budget, tailMax: c.budget}
		stderrs[i] = &outputCapture{headMax: errBudget, tailMax: errBudget}
		specs[i] = commandSpec{
			binary: binary, args: args, dir: run.dir, env: run.env,
			timeout: run.timeout, stdout: stdouts[i], stderr: stderrs[i],
		}
	}

	secs := make([]batchSection, len(run.cmds))
	var wg sync.WaitGroup
	for i := range run.cmds {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			// A panic in one command's goroutine must not end the process:
			// it becomes that command's error.
			defer func() {
				if r := recover(); r != nil {
					secs[i].outcome = commandOutcome{exitCode: -1, err: fmt.Errorf("internal error: %v", r)}
				}
			}()
			secs[i].outcome = runCommand(ctx, specs[i])
		}(i)
	}
	wg.Wait()

	var outputBytes int64
	for i, c := range run.cmds {
		head, tail, dropped := stdouts[i].parts()
		secs[i].stdout = compactBatchStream(head, tail, dropped, c.budget)
		head, tail, dropped = stderrs[i].parts()
		secs[i].stderr = compactBatchStream(head, tail, dropped, min(c.budget, batchStderrBudget))
		secs[i].bytes = stdouts[i].bytesSeen() + stderrs[i].bytesSeen()
		outputBytes += secs[i].bytes
	}

	timeoutSecs := int(run.timeout / time.Second)
	text, tally := renderBatch(run.cmds, secs, run.notRun, timeoutSecs)
	res := &shuttle.Result{
		// A command that fails is a section; the batch itself ran.
		Success: !tally.cancelled,
		Data: map[string]interface{}{
			"result":      text,
			"commands":    len(run.cmds),
			"not_run":     len(run.notRun),
			"failed":      tally.failed,
			"exit_code":   tally.firstExit,
			"shell":       shellName,
			"working_dir": run.shownDir,
			"timed_out":   tally.timedOut,
			"cancelled":   tally.cancelled,
		},
		Metadata: map[string]interface{}{
			"command":      fmt.Sprintf("batch of %d", len(run.cmds)),
			"shell_type":   shellName,
			"shell_os":     runtime.GOOS,
			"output_bytes": outputBytes,
			"exit_code":    tally.firstExit,
			"failed":       tally.failed,
			"not_run":      len(run.notRun),
		},
		ExecutionTimeMs: time.Since(start).Milliseconds(),
	}
	if tally.cancelled {
		res.Error = &shuttle.Error{
			Code:       "CANCELLED",
			Message:    fmt.Sprintf("The call was cancelled after %s; every command that had not finished was stopped", roundElapsed(time.Since(start))),
			Suggestion: "The sections show what each command had produced",
		}
	}
	return res
}

// compactBatchStream renders one captured stream of a batch command inside
// its budget, without the line ends at its end.
func compactBatchStream(head, tail string, dropped int64, budget int) string {
	head = strings.ReplaceAll(head, "\r\n", "\n")
	tail = strings.ReplaceAll(tail, "\r\n", "\n")
	return strings.TrimRight(compactOutput(head, tail, dropped, budget, batchBudgetHint), "\n")
}

// timedOutAdvice is what a result says about a command that was stopped at
// its time limit. It names the remedies in the order to try them: split the
// work, and raise the limit only when the step cannot be split. afterSecs is
// the limit the command had, so the text never states a limit that did not
// apply.
func timedOutAdvice(afterSecs int) string {
	return fmt.Sprintf("TIMED OUT after %ds — this command and every process it started were stopped; any output"+
		" it had already produced is above.\nSplit it into smaller steps and send them as one batch (up to %d run in"+
		" parallel, so several small steps take no longer than the slowest).\nIf it cannot be"+
		" split, run it as the only command in a call with a larger timeout_seconds (maximum %d).",
		afterSecs, batchMaxCommands, MaxShellTimeout)
}

// cancelledNotice is what a result says about a command that was stopped
// because the call was cancelled. elapsed is how long the command ran.
func cancelledNotice(elapsed time.Duration) string {
	return fmt.Sprintf("CANCELLED after %s — the call was cancelled; this command and every process it started"+
		" were stopped. Any output it had already produced is above.", roundElapsed(elapsed))
}

// roundElapsed renders a duration for a person: tenths of a second.
func roundElapsed(d time.Duration) string {
	return d.Round(100 * time.Millisecond).String()
}

// batchTally is the summary renderBatch returns with the text.
type batchTally struct {
	// failed counts the commands that did not end with exit code 0.
	failed int
	// firstExit is the first exit code that is not 0, or -1 for a command
	// that was stopped or did not start; 0 when every command succeeded.
	firstExit int
	timedOut  bool
	cancelled bool
}

// renderBatch builds the one text the model reads: a section for each
// command in submission order, then a section for each command that was not
// run because the call had more than batchMaxCommands. timeoutSecs is the
// limit each command had.
func renderBatch(cmds []batchCmd, secs []batchSection, notRun []batchCmd, timeoutSecs int) (string, batchTally) {
	var b strings.Builder
	var tally batchTally
	for i, c := range cmds {
		if i > 0 {
			b.WriteString("\n\n")
		}
		fmt.Fprintf(&b, "== %s ==\n", c.label)
		s := secs[i]
		var parts []string
		if s.stdout != "" {
			parts = append(parts, s.stdout)
		}
		if s.stderr != "" {
			parts = append(parts, "stderr:\n"+s.stderr)
		}
		status := ""
		switch {
		case s.outcome.err != nil:
			status = fmt.Sprintf("ERROR: the command did not run: %v", s.outcome.err)
		case s.outcome.timedOut:
			status = timedOutAdvice(timeoutSecs)
			tally.timedOut = true
		case s.outcome.cancelled:
			status = cancelledNotice(s.outcome.elapsed)
			tally.cancelled = true
		case s.outcome.exitCode == -1:
			status = "ERROR: ended by a signal, with no exit code"
		case s.outcome.exitCode != 0:
			status = fmt.Sprintf("ERROR: exit %d", s.outcome.exitCode)
		}
		if status != "" {
			parts = append(parts, status)
			tally.failed++
			if tally.firstExit == 0 {
				tally.firstExit = s.outcome.exitCode
			}
		}
		b.WriteString(strings.Join(parts, "\n"))
	}
	for _, c := range notRun {
		fmt.Fprintf(&b, "\n\n== %s ==\nNOT RUN: one call runs at most %d commands. Send this command in another call.",
			c.label, batchMaxCommands)
	}
	return b.String(), tally
}
