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

// Package npxtest is test support for the tests that start an MCP reference
// server through npx (pkg/agent, pkg/mcp, pkg/mcp/manager and
// pkg/mcp/conformance). It is not part of the product: only _test.go files
// import it.
//
// The tests work in two steps, so that the npm registry is never inside a
// timed handshake:
//
//  1. Prepare installs the server into npx's own directory (`_npx/<hash>` in
//     the npm cache) under PrepareTimeout. It first asks npx to do this from
//     the npm cache alone, which makes no registry call and succeeds when the
//     install exists already. Only when that fails does it run the install
//     that may download.
//  2. The test starts the server with StartArgs (`npx --offline -y <server>`)
//     under StartTimeout. With --offline npx resolves the package from the
//     npm cache and makes no registry call. Without it, `npx -y <server>`
//     asks the registry at every start, even when a copy is installed, and
//     hangs when the registry does not answer.
//
// The CI workflow makes the same install before the tests run, with the
// command of PrepareArgs (see the "Pre-warm" steps in
// .github/workflows/ci.yml). TestCIPrewarmMatchesPrepareArgs pins the two
// together.
//
// A test process stops trying after its first failure: when a prepare step
// or a start fails, every later call to Prepare in the same test binary
// skips and names that first failure. One hung start then costs one
// StartTimeout for the package, not one for each test.
package npxtest

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"sync"
	"testing"
	"time"
)

const (
	// Command is the executable that the tests start the servers with.
	Command = "npx"

	// FilesystemServer is the npm package of the MCP reference filesystem
	// server.
	FilesystemServer = "@modelcontextprotocol/server-filesystem"

	// MemoryServer is the npm package of the MCP reference memory server.
	MemoryServer = "@modelcontextprotocol/server-memory"

	// PrepareTimeout bounds the install of one server. A download from a
	// slow registry can take most of it; it is never counted against
	// StartTimeout.
	PrepareTimeout = 2 * time.Minute

	// StartTimeout bounds the start of a prepared server up to the end of
	// the protocol handshake. A prepared server answers in about half a
	// second on a developer machine. The bound must stay above the wait of
	// the MCP client for its server/discover probe
	// (client.DefaultRequestTimeout, 30 s; TestBounds checks it): a server that
	// starts slowly then still gets the initialize fallback. It is the bound
	// that the conformance tests use for the same start.
	StartTimeout = 45 * time.Second

	// TestTimeout bounds a whole test that gives the start its own
	// StartTimeout (a manager.ServerConfig.Timeout) and then makes a few
	// calls. It is longer than StartTimeout so that a single start that
	// hangs reaches its own bound first and reports its own error. A test
	// that makes two starts one after the other under one TestTimeout
	// (TestManager_Integration_MultipleServers) can reach the test bound
	// first: it still fails, with the context's error.
	TestTimeout = StartTimeout + 15*time.Second

	// offlineProbeTimeout bounds the install attempt that uses the npm cache
	// alone. That attempt makes no network call, so it ends in about a
	// second; the bound only keeps a stuck npx from using the whole
	// PrepareTimeout before the install that may download gets its turn.
	offlineProbeTimeout = 30 * time.Second

	// outputTailBytes is how much of a failed npx command's output an error
	// keeps. npm prints the reason in its last lines.
	outputTailBytes = 2048
)

// PrepareArgs returns the npx arguments that install server into npx's own
// directory and then exit. The command runs `node -e ""` and does not start
// the server: a stdio server would wait for input, and server flags such as
// --version can be read as filesystem paths. The CI pre-warm steps run the
// same command.
func PrepareArgs(server string) []string {
	return []string{"--yes", "--package=" + server, "--", "node", "-e", ""}
}

// OfflinePrepareArgs returns PrepareArgs with --offline in front: npx then
// uses the npm cache alone and makes no registry call. The command succeeds
// when the install exists or can be completed from the cache, and fails at
// once when it cannot.
func OfflinePrepareArgs(server string) []string {
	return append([]string{"--offline"}, PrepareArgs(server)...)
}

// StartArgs returns the npx arguments that start a prepared server with no
// registry call. serverArgs follow the package name and go to the server.
func StartArgs(server string, serverArgs ...string) []string {
	args := make([]string, 0, 3+len(serverArgs))
	args = append(args, "--offline", "-y", server)
	return append(args, serverArgs...)
}

// Prepare makes server ready to start, or stops the test:
//
//   - it skips the test when npx is not in PATH;
//   - it skips the test when an earlier prepare step or start failed in this
//     test binary, and names that failure;
//   - it fails the test when the install fails.
//
// The install runs once for each server in a test binary. Call Prepare (or
// StartContext) at the top of every test that starts a server through npx.
func Prepare(t testing.TB, server string) {
	t.Helper()
	std.prepareOrStop(t, server)
}

// StartContext calls Prepare and then returns a context that expires after
// timeout. The time that the install takes is not counted in timeout. The
// context ends with the test.
func StartContext(t testing.TB, server string, timeout time.Duration) context.Context {
	t.Helper()
	return std.startContext(t, server, timeout)
}

// RequireStarted fails the test when err, the result of starting a prepared
// server, is not nil. It records the failure first, so that the later tests
// of this test binary skip in Prepare and do not wait for the same start.
// Register the cleanup that stops the server before the call: the call does
// not return on failure.
func RequireStarted(t testing.TB, err error) {
	t.Helper()
	std.requireStarted(t, err)
}

// std is the state of the test binary that imports this package. A test
// binary holds one package's tests, so the state is per test package.
var std = newGate(exec.LookPath, runNPX)

// gate holds what a test binary knows about its npx servers: which are
// prepared, and the first failure. The exported functions use std; the tests
// of this package make their own gate with a fake lookPath and run.
type gate struct {
	// lookPath finds an executable in PATH (exec.LookPath).
	lookPath func(file string) (string, error)
	// run runs npx with args and returns its combined output.
	run func(ctx context.Context, args []string) ([]byte, error)

	// prepMu serializes the installs of one test binary and guards prepared.
	// Two tests that run in parallel must not install into the same npx
	// directory at the same time.
	prepMu   sync.Mutex
	prepared map[string]bool

	// failMu guards firstFailure. When both locks are needed, take prepMu
	// first.
	failMu       sync.Mutex
	firstFailure string
}

// newGate returns a gate with nothing prepared and no failure.
func newGate(lookPath func(string) (string, error), run func(context.Context, []string) ([]byte, error)) *gate {
	return &gate{
		lookPath: lookPath,
		run:      run,
		prepared: make(map[string]bool),
	}
}

// runNPX runs npx with args and returns its combined output. WaitDelay makes
// the call return soon after ctx ends even when a child process of npx keeps
// the output pipe open.
func runNPX(ctx context.Context, args []string) ([]byte, error) {
	// The arguments come from this package's builders (PrepareArgs, StartArgs)
	// with a server name that a test wrote; nothing here is user input.
	// #nosec G204 -- test helper: the program is the constant Command (npx).
	cmd := exec.CommandContext(ctx, Command, args...)
	cmd.WaitDelay = 5 * time.Second
	return cmd.CombinedOutput()
}

// prepareOrStop is Prepare for one gate.
func (g *gate) prepareOrStop(t testing.TB, server string) {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), PrepareTimeout)
	defer cancel()

	skip, err := g.ensure(ctx, t.Name(), server)
	if err != nil {
		t.Fatalf("prepare MCP server: %v", err)
	}
	if skip != "" {
		t.Skip(skip)
	}
}

// startContext is StartContext for one gate.
func (g *gate) startContext(t testing.TB, server string, timeout time.Duration) context.Context {
	t.Helper()
	g.prepareOrStop(t, server)

	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	t.Cleanup(cancel)
	return ctx
}

// requireStarted is RequireStarted for one gate.
func (g *gate) requireStarted(t testing.TB, err error) {
	t.Helper()
	if err == nil {
		return
	}
	g.recordFailure(t.Name(), fmt.Errorf("start: %w", err))
	t.Fatalf("start MCP server through npx: %v", err)
}

// ensure decides what the test testName, which needs server, does next. A
// non-empty skip is the reason to skip the test. A non-nil err is a failed
// install, already recorded as the first failure. With neither, server is
// installed.
func (g *gate) ensure(ctx context.Context, testName, server string) (skip string, err error) {
	if _, lookErr := g.lookPath(Command); lookErr != nil {
		return "npx not found in PATH - skipping the test that starts an MCP server through npx", nil
	}
	if first := g.failure(); first != "" {
		return skipAfter(first), nil
	}

	g.prepMu.Lock()
	defer g.prepMu.Unlock()

	// A test that ran in parallel can have failed while this one waited.
	if first := g.failure(); first != "" {
		return skipAfter(first), nil
	}
	if g.prepared[server] {
		return "", nil
	}
	if installErr := g.install(ctx, server); installErr != nil {
		g.recordFailure(testName, fmt.Errorf("prepare: %w", installErr))
		return "", installErr
	}
	g.prepared[server] = true
	return "", nil
}

// install puts server into npx's directory: from the npm cache alone when
// that works, otherwise with the command that may download.
func (g *gate) install(ctx context.Context, server string) error {
	probeCtx, cancelProbe := context.WithTimeout(ctx, offlineProbeTimeout)
	offlineOut, offlineErr := g.run(probeCtx, OfflinePrepareArgs(server))
	cancelProbe()
	if offlineErr == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("install %s from the npm cache: %w (npx: %v; output: %s)",
			server, err, offlineErr, tail(offlineOut))
	}

	onlineOut, onlineErr := g.run(ctx, PrepareArgs(server))
	if onlineErr == nil {
		return nil
	}
	return fmt.Errorf("install %s: %w (output: %s); the npm cache alone did not have it: %v (output: %s)",
		server, onlineErr, tail(onlineOut), offlineErr, tail(offlineOut))
}

// failure returns the first recorded failure, or "" when there is none.
func (g *gate) failure() string {
	g.failMu.Lock()
	defer g.failMu.Unlock()
	return g.firstFailure
}

// recordFailure keeps the failure of testName when it is the first one.
func (g *gate) recordFailure(testName string, err error) {
	g.failMu.Lock()
	defer g.failMu.Unlock()
	if g.firstFailure == "" {
		g.firstFailure = fmt.Sprintf("%s: %v", testName, err)
	}
}

// skipAfter is the skip reason of a test that comes after the failure first.
func skipAfter(first string) string {
	return "skipping: an earlier test of this package could not prepare or start its MCP server through npx, " +
		"and another attempt would wait for the same bound. First failure: " + first
}

// tail returns the end of a command's output, trimmed, for an error message.
func tail(output []byte) string {
	output = bytes.TrimSpace(output)
	if len(output) > outputTailBytes {
		output = append([]byte("..."), output[len(output)-outputTailBytes:]...)
	}
	if len(output) == 0 {
		return "none"
	}
	return string(output)
}
