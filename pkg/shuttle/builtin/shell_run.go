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
	"errors"
	"fmt"
	"io"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

// One shell command, run and bounded. Execute uses runCommand for a single
// command and for each command of a batch, so both have the same process
// handling: the command is the leader of its own process group, its output is
// drained into bounded captures, and a timeout, a cancelled context or an
// output overflow kills the whole group.

// commandSpec is one shell command ready to start. Execute builds it after
// every check on the command, the directory and the environment has passed.
type commandSpec struct {
	binary string
	args   []string
	dir    string
	env    []string
	// timeout is the command's own wall clock.
	timeout time.Duration
	// stdout and stderr receive the two streams. They never block.
	stdout, stderr *outputCapture
	// overflow is closed when a capture passes its limit. Nil when the
	// captures have no limit.
	overflow <-chan struct{}

	// prepared, when set, is the command to start instead of binary and
	// args: the jailed shell, which shelljail.Runner.Command built with its
	// own directory, environment, stdin and process group. dir and env are
	// not applied to it.
	prepared *exec.Cmd
	// afterStart, when set, is called right after Start, whether Start
	// succeeded or not (shelljail.Child.Started).
	afterStart func()
	// killTreeAtEnd kills the whole process group also when the command
	// ended by itself, so nothing it started in the background outlives the
	// call. Jailed mode sets it.
	killTreeAtEnd bool
}

// commandOutcome says how one command ended. At most one of timedOut,
// cancelled and overflowed is true; err is set when the command did not start
// or ended with an error that is not an exit code.
type commandOutcome struct {
	exitCode   int
	err        error
	timedOut   bool
	cancelled  bool
	overflowed bool
	elapsed    time.Duration
}

// stopped reports whether the command was killed before it ended by itself.
func (o commandOutcome) stopped() bool { return o.timedOut || o.cancelled || o.overflowed }

// runCommand starts the command, waits for it, and stops its whole process
// tree if its timeout passes, ctx is cancelled or its output overflows. It
// returns when the command has ended or has been stopped; it does not return
// a Go error, because every failure is part of the outcome the caller renders.
func runCommand(ctx context.Context, spec commandSpec) (out commandOutcome) {
	started := time.Now()
	defer func() { out.elapsed = time.Since(started) }()

	if ctx.Err() != nil {
		// Do not start work for a call that is already cancelled.
		out.cancelled, out.exitCode = true, -1
		return out
	}

	cmd := spec.prepared
	if cmd == nil {
		cmd = exec.Command(spec.binary, spec.args...) // #nosec G204 -- binary is one of the shells detectShell found; the command text is the tool's purpose
		cmd.Dir = spec.dir
		cmd.Env = spec.env
		// Own process group (a Job Object on Windows), so a stop reaches every
		// process the shell started, not only the shell. A prepared command
		// already leads its own group.
		setProcessGroup(cmd)
	}

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		out.err, out.exitCode = fmt.Errorf("create stdout pipe: %w", err), -1
		return out
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		out.err, out.exitCode = fmt.Errorf("create stderr pipe: %w", err), -1
		return out
	}
	startErr := cmd.Start()
	if spec.afterStart != nil {
		spec.afterStart()
	}
	if startErr != nil {
		out.err, out.exitCode = fmt.Errorf("start command: %w", startErr), -1
		return out
	}
	tree, err := containProcessTree(cmd)
	if err != nil {
		_ = cmd.Wait() // the shell was killed; release it
		out.err, out.exitCode = fmt.Errorf("start command: %w", err), -1
		return out
	}
	defer releaseProcessTree(tree)

	// Each pipe is drained to EOF into a capture that accepts every byte and
	// keeps a bounded part, so the command never blocks on a full pipe.
	var drains sync.WaitGroup
	drains.Add(2)
	go func() { defer drains.Done(); _, _ = io.Copy(spec.stdout, stdoutPipe) }()
	go func() { defer drains.Done(); _, _ = io.Copy(spec.stderr, stderrPipe) }()

	// All reads from the pipes must finish before cmd.Wait, which closes them.
	waitDone := make(chan error, 1)
	go func() {
		drains.Wait()
		waitDone <- cmd.Wait()
	}()

	timer := time.NewTimer(spec.timeout)
	defer timer.Stop()

	var waitErr error
	// stop kills the whole process group, then waits a short time for the
	// exit status and the streams. It never blocks for long: a process that
	// left the group (setsid) can keep a pipe open.
	stop := func() {
		killProcessTree(tree)
		// One group kill can miss a process the shell forks while the kill is
		// delivered. The straggler holds the pipes open, so the group is
		// killed again until the exit status arrives.
		deadline := time.NewTimer(500 * time.Millisecond)
		defer deadline.Stop()
		rekill := time.NewTicker(25 * time.Millisecond)
		defer rekill.Stop()
	wait:
		for {
			select {
			case <-waitDone:
				break wait
			case <-rekill.C:
				rekillProcessGroup(tree)
			case <-deadline.C:
				break wait
			}
		}
		drained := make(chan struct{})
		go func() {
			drains.Wait()
			close(drained)
		}()
		select {
		case <-drained:
		case <-time.After(100 * time.Millisecond):
		}
	}

	select {
	case waitErr = <-waitDone:
	case <-timer.C:
		out.timedOut = true
		stop()
	case <-ctx.Done():
		out.cancelled = true
		stop()
	case <-spec.overflow:
		out.overflowed = true
		stop()
	}
	if spec.killTreeAtEnd {
		// What the command started in the background dies with the call.
		killProcessTree(tree)
	}

	if out.stopped() {
		out.exitCode = -1
		return out
	}
	if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			out.exitCode = exitErr.ExitCode()
		} else {
			out.err, out.exitCode = waitErr, -1
		}
	}
	return out
}

// outputCapture is the io.Writer one stream of a command is copied into. It
// keeps the first headMax bytes and the last tailMax bytes and counts the
// rest. Write always accepts everything, so the copy never stops reading and
// the command never blocks on a full pipe.
//
// With a limit, the capture also signals an overflow: when the bytes counted
// in shared (one counter for both streams of a command) pass limit, overflow
// is called once. runCommand's caller turns that into a stop.
type outputCapture struct {
	mu      sync.Mutex
	head    []byte
	tail    []byte
	headMax int
	tailMax int
	total   int64

	limit    int64
	shared   *atomic.Int64
	overflow func()
}

// Write stores what fits and counts everything.
func (c *outputCapture) Write(p []byte) (int, error) {
	n := len(p)
	c.mu.Lock()
	c.total += int64(n)
	if room := c.headMax - len(c.head); room > 0 {
		take := min(room, len(p))
		c.head = append(c.head, p[:take]...)
		p = p[take:]
	}
	if len(p) > 0 && c.tailMax > 0 {
		if len(p) >= c.tailMax {
			c.tail = append(c.tail[:0], p[len(p)-c.tailMax:]...)
		} else {
			if over := len(c.tail) + len(p) - c.tailMax; over > 0 {
				c.tail = append(c.tail[:0], c.tail[over:]...)
			}
			c.tail = append(c.tail, p...)
		}
	}
	c.mu.Unlock()

	if c.limit > 0 && c.shared != nil && c.shared.Add(int64(n)) > c.limit && c.overflow != nil {
		c.overflow()
	}
	return n, nil
}

// parts returns the kept start, the kept end, and how many bytes between them
// were not kept. It is safe while the stream is still being written.
func (c *outputCapture) parts() (head, tail string, dropped int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return string(c.head), string(c.tail), c.total - int64(len(c.head)) - int64(len(c.tail))
}

// bytesSeen is how many bytes the stream produced, kept or not.
func (c *outputCapture) bytesSeen() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.total
}

// ansiEscape matches CSI/OSC terminal escape sequences — pure rendering bytes
// that inflate build-tool output without carrying information.
var ansiEscape = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07]*\x07`)

const (
	// shellOutputCap bounds one stream of a single command in the result.
	shellOutputCap = 12 * 1024
	// elidedNotice is the marker between the kept start and the kept end.
	// %d is the number of bytes left out; %s is an extra hint or "".
	elidedNotice = "\n[... %d bytes elided — rerun with a filter (grep/tail) to see the middle%s ...]\n"
)

// compactShellOutput is the rendering of one stream of a single command:
// terminal escape sequences are removed and, past shellOutputCap, the start
// and the end are kept (one third and two thirds: a build tool puts its
// summary and its failure at the end) with an explicit notice between them.
func compactShellOutput(s string) string {
	return compactOutput(s, "", 0, shellOutputCap, "")
}

// compactOutput renders a captured stream inside limit bytes. head and tail
// are the kept start and end, and dropped is the number of bytes the capture
// did not keep between them. Terminal escape sequences are removed first.
// When everything fits, the text is returned whole. Otherwise the first third
// and the last two thirds of limit are kept, around a notice that states how
// many bytes were left out. Cuts land on rune boundaries, so valid UTF-8 in
// gives valid UTF-8 out.
func compactOutput(head, tail string, dropped int64, limit int, hint string) string {
	head = ansiEscape.ReplaceAllString(head, "")
	tail = ansiEscape.ReplaceAllString(tail, "")
	if dropped <= 0 {
		head, tail = head+tail, ""
		if limit <= 0 || len(head) <= limit {
			return head
		}
		// Everything was captured and it is over the limit: the end comes
		// from the same text.
		tail = head
	}
	headShare := limit / 3
	tailShare := limit - headShare

	keepHead := runeBoundaryBefore(head, headShare)
	tailFrom := runeBoundaryAfter(tail, len(tail)-tailShare)
	var elided int64
	if dropped <= 0 {
		elided = int64(tailFrom - keepHead)
	} else {
		elided = dropped + int64(len(head)-keepHead) + int64(tailFrom)
	}
	return head[:keepHead] + fmt.Sprintf(elidedNotice, elided, hint) + tail[tailFrom:]
}

// runeBoundaryBefore returns the largest index <= i that starts a rune.
func runeBoundaryBefore(s string, i int) int {
	if i >= len(s) {
		return len(s)
	}
	if i < 0 {
		return 0
	}
	for i > 0 && !utf8.RuneStart(s[i]) {
		i--
	}
	return i
}

// runeBoundaryAfter returns the smallest index >= i that starts a rune.
func runeBoundaryAfter(s string, i int) int {
	if i < 0 {
		return 0
	}
	for i < len(s) && !utf8.RuneStart(s[i]) {
		i++
	}
	return i
}

// streamText is a captured stream as the text a result carries: line ends are
// "\n" and the last one is dropped, as a line scanner gives them.
func streamText(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.TrimSuffix(s, "\n")
}
