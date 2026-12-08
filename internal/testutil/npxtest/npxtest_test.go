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
package npxtest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/mcp/client"
)

func TestArgs(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		got  []string
		want []string
	}{
		{
			name: "prepare installs the package and runs a node command that exits",
			got:  PrepareArgs(FilesystemServer),
			want: []string{"--yes", "--package=@modelcontextprotocol/server-filesystem", "--", "node", "-e", ""},
		},
		{
			name: "offline prepare is the same command with --offline in front",
			got:  OfflinePrepareArgs(MemoryServer),
			want: []string{"--offline", "--yes", "--package=@modelcontextprotocol/server-memory", "--", "node", "-e", ""},
		},
		{
			name: "start is offline and passes the server arguments after the package",
			got:  StartArgs(FilesystemServer, "/tmp/a", "/tmp/b"),
			want: []string{"--offline", "-y", "@modelcontextprotocol/server-filesystem", "/tmp/a", "/tmp/b"},
		},
		{
			name: "start without server arguments",
			got:  StartArgs(MemoryServer),
			want: []string{"--offline", "-y", "@modelcontextprotocol/server-memory"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, tt.got, "npx arguments")
		})
	}
}

func TestStartArgs_DoesNotShareTheCallersSlice(t *testing.T) {
	t.Parallel()

	serverArgs := make([]string, 1, 4)
	serverArgs[0] = "/tmp/a"
	first := StartArgs(FilesystemServer, serverArgs...)
	second := StartArgs(FilesystemServer, serverArgs...)
	first = append(first, "extra")

	assert.Equal(t, []string{"--offline", "-y", FilesystemServer, "/tmp/a"}, second,
		"an append to one result must not change another result")
	assert.Len(t, first, 5, "the first result keeps its own append")
}

func TestBounds(t *testing.T) {
	t.Parallel()

	// The MCP client waits client.DefaultRequestTimeout for its
	// server/discover probe before it falls back to initialize. A start
	// bound at or below that never reaches the fallback. The client's own
	// constant is read here, so a longer probe wait fails this test.
	assert.Greater(t, StartTimeout, client.DefaultRequestTimeout,
		"the start bound must leave time for the initialize fallback after the probe")
	assert.Greater(t, TestTimeout, StartTimeout,
		"the test bound must outlast the start bound so that the start reports its own error")
	assert.Greater(t, PrepareTimeout, offlineProbeTimeout,
		"the install that may download must get time after the offline attempt")
	assert.Equal(t, "45s", StartTimeout.String(),
		"the manager tests pass this string as ServerConfig.Timeout")
}

// TestCIPrewarmMatchesPrepareArgs pins the CI pre-warm steps to PrepareArgs:
// the steps must install exactly what the tests start, for both servers, in
// both jobs that run these tests (test and test-windows).
func TestCIPrewarmMatchesPrepareArgs(t *testing.T) {
	t.Parallel()

	workflow, err := os.ReadFile(filepath.Join("..", "..", "..", ".github", "workflows", "ci.yml"))
	require.NoError(t, err, "read the CI workflow")

	// Render PrepareArgs the way the workflow's shell loop writes it.
	words := []string{Command}
	for _, arg := range PrepareArgs(`"$pkg"`) {
		if arg == "" {
			arg = `""`
		}
		words = append(words, arg)
	}
	install := strings.Join(words, " ") + " && break"
	loop := "for pkg in " + FilesystemServer + " " + MemoryServer + "; do"

	assert.Equal(t, `npx --yes --package="$pkg" -- node -e "" && break`, install,
		"the rendered prepare command")
	assert.Equal(t, 2, strings.Count(string(workflow), install),
		"both unit test jobs must pre-warm with the prepare command %q", install)
	assert.Equal(t, 2, strings.Count(string(workflow), loop),
		"both unit test jobs must pre-warm both servers (%q)", loop)
}

// fakeNPX stands in for exec.LookPath and for npx in a gate.
type fakeNPX struct {
	mu    sync.Mutex
	calls [][]string

	missing bool
	// offline and online answer the install from the npm cache alone and
	// the install that may download. A nil func succeeds.
	offline func(ctx context.Context) ([]byte, error)
	online  func(ctx context.Context) ([]byte, error)
}

func (f *fakeNPX) lookPath(file string) (string, error) {
	if f.missing {
		return "", fmt.Errorf("exec: %q: executable file not found in $PATH", file)
	}
	return "/fake/bin/" + file, nil
}

func (f *fakeNPX) run(ctx context.Context, args []string) ([]byte, error) {
	f.mu.Lock()
	f.calls = append(f.calls, slices.Clone(args))
	f.mu.Unlock()

	answer := f.online
	if len(args) > 0 && args[0] == "--offline" {
		answer = f.offline
	}
	if answer == nil {
		return nil, nil
	}
	return answer(ctx)
}

func (f *fakeNPX) recorded() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

func (f *fakeNPX) gate() *gate { return newGate(f.lookPath, f.run) }

func failWith(output string) func(context.Context) ([]byte, error) {
	return func(context.Context) ([]byte, error) {
		return []byte(output), errors.New("exit status 1")
	}
}

func TestGate_Ensure(t *testing.T) {
	t.Parallel()

	offline := OfflinePrepareArgs(FilesystemServer)
	online := PrepareArgs(FilesystemServer)

	tests := []struct {
		name      string
		npx       *fakeNPX
		wantSkip  string
		wantErr   []string
		wantCalls [][]string
	}{
		{
			name:     "npx missing: skip, and run nothing",
			npx:      &fakeNPX{missing: true},
			wantSkip: "npx not found in PATH",
		},
		{
			name:      "install exists in the npm cache: no command that can reach the registry",
			npx:       &fakeNPX{},
			wantCalls: [][]string{offline},
		},
		{
			name:      "npm cache does not have it: the install that may download runs next",
			npx:       &fakeNPX{offline: failWith("npm error code ENOTCACHED")},
			wantCalls: [][]string{offline, online},
		},
		{
			name: "both installs fail: the error carries both outputs",
			npx: &fakeNPX{
				offline: failWith("npm error code ENOTCACHED"),
				online:  failWith("npm error code ECONNREFUSED"),
			},
			wantErr:   []string{FilesystemServer, "ENOTCACHED", "ECONNREFUSED", "exit status 1"},
			wantCalls: [][]string{offline, online},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			g := tt.npx.gate()

			skip, err := g.ensure(t.Context(), "TestFirst", FilesystemServer)

			if len(tt.wantErr) == 0 {
				require.NoError(t, err, "ensure")
			} else {
				require.Error(t, err, "ensure must report the failed install")
				for _, part := range tt.wantErr {
					assert.Contains(t, err.Error(), part, "install error")
				}
			}
			if tt.wantSkip == "" {
				assert.Empty(t, skip, "skip reason")
			} else {
				assert.Contains(t, skip, tt.wantSkip, "skip reason")
			}
			assert.Equal(t, tt.wantCalls, tt.npx.recorded(), "npx commands, in order")
		})
	}
}

func TestGate_InstallRunsOnceForEachServer(t *testing.T) {
	t.Parallel()
	npx := &fakeNPX{}
	g := npx.gate()

	for range 3 {
		skip, err := g.ensure(t.Context(), t.Name(), FilesystemServer)
		require.NoError(t, err, "ensure filesystem")
		require.Empty(t, skip, "skip reason")
	}
	skip, err := g.ensure(t.Context(), t.Name(), MemoryServer)
	require.NoError(t, err, "ensure memory")
	require.Empty(t, skip, "skip reason")

	assert.Equal(t, [][]string{
		OfflinePrepareArgs(FilesystemServer),
		OfflinePrepareArgs(MemoryServer),
	}, npx.recorded(), "one install for each server, however many tests ask")
}

func TestGate_SkipsAfterTheFirstFailure(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// fail makes the first failure on g.
		fail      func(t *testing.T, g *gate)
		wantFirst []string
		wantCalls int
	}{
		{
			name: "after a failed install",
			fail: func(t *testing.T, g *gate) {
				_, err := g.ensure(t.Context(), "TestInstallFails", FilesystemServer)
				require.Error(t, err, "the install must fail")
			},
			wantFirst: []string{"TestInstallFails: prepare:", "ECONNREFUSED"},
			wantCalls: 2,
		},
		{
			name: "after a failed start",
			fail: func(t *testing.T, g *gate) {
				g.recordFailure("TestStartHangs", fmt.Errorf("start: %w", context.DeadlineExceeded))
			},
			wantFirst: []string{"TestStartHangs: start: context deadline exceeded"},
			wantCalls: 0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			npx := &fakeNPX{
				offline: failWith("npm error code ENOTCACHED"),
				online:  failWith("npm error code ECONNREFUSED"),
			}
			g := npx.gate()
			tt.fail(t, g)

			// A later failure must not replace the first one.
			g.recordFailure("TestLater", errors.New("start: another reason"))

			for _, server := range []string{FilesystemServer, MemoryServer} {
				skip, err := g.ensure(t.Context(), "TestNext", server)
				require.NoError(t, err, "a test after the first failure must skip, not fail")
				for _, part := range tt.wantFirst {
					assert.Contains(t, skip, part, "the skip reason must name the first failure")
				}
				assert.NotContains(t, skip, "TestLater", "the skip reason names only the first failure")
			}
			assert.Len(t, npx.recorded(), tt.wantCalls,
				"a test that skips must not run npx again")
		})
	}
}

func TestGate_ConcurrentTestsInstallOnce(t *testing.T) {
	t.Parallel()

	var running, maxRunning int
	var mu sync.Mutex
	npx := &fakeNPX{offline: func(context.Context) ([]byte, error) {
		mu.Lock()
		running++
		maxRunning = max(maxRunning, running)
		mu.Unlock()
		runtime.Gosched()
		mu.Lock()
		running--
		mu.Unlock()
		return nil, nil
	}}
	g := npx.gate()

	var wg sync.WaitGroup
	for i := range 16 {
		wg.Go(func() {
			server := FilesystemServer
			if i%2 == 1 {
				server = MemoryServer
			}
			skip, err := g.ensure(t.Context(), t.Name(), server)
			assert.NoError(t, err, "ensure")
			assert.Empty(t, skip, "skip reason")
		})
	}
	wg.Wait()

	assert.Len(t, npx.recorded(), 2, "one install for each of the two servers")
	assert.Equal(t, 1, maxRunning, "installs must not run at the same time")
}

func TestGate_StuckOfflineAttemptLeavesTimeForTheDownload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var onlineStarted time.Duration
		var onlineCtxErr error
		npx := &fakeNPX{
			offline: func(ctx context.Context) ([]byte, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			},
			online: func(ctx context.Context) ([]byte, error) {
				onlineStarted = time.Since(start)
				onlineCtxErr = ctx.Err()
				return nil, nil
			},
		}
		ctx, cancel := context.WithTimeout(t.Context(), PrepareTimeout)
		defer cancel()

		skip, err := npx.gate().ensure(ctx, t.Name(), FilesystemServer)

		require.NoError(t, err, "the download must still run after a stuck offline attempt")
		require.Empty(t, skip, "skip reason")
		assert.Equal(t, offlineProbeTimeout, onlineStarted, "the offline attempt ends at its own bound")
		assert.NoError(t, onlineCtxErr, "the download must get a live context")
	})
}

func TestGate_PrepareTimeoutEndsTheInstall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		npx := &fakeNPX{
			offline: failWith("npm error code ENOTCACHED"),
			online: func(ctx context.Context) ([]byte, error) {
				<-ctx.Done()
				return []byte("npm http fetch GET attempt 2 failed"), ctx.Err()
			},
		}
		g := npx.gate()
		ctx, cancel := context.WithTimeout(t.Context(), PrepareTimeout)
		defer cancel()
		start := time.Now()

		_, err := g.ensure(ctx, "TestSlowRegistry", FilesystemServer)

		require.ErrorIs(t, err, context.DeadlineExceeded, "a download that never ends fails at the prepare bound")
		assert.Equal(t, PrepareTimeout, time.Since(start), "time until the install gave up")
		assert.Contains(t, g.failure(), "TestSlowRegistry: prepare:", "the failure is recorded for the later tests")
	})
}

// stopTB is a testing.TB that records Skip and Fatalf and ends the calling
// goroutine, as the real ones do, without changing the result of the real
// test behind it.
type stopTB struct {
	testing.TB
	skipped string
	fatal   string
}

func (s *stopTB) Skip(args ...any) {
	s.skipped = fmt.Sprint(args...)
	runtime.Goexit()
}

func (s *stopTB) Fatalf(format string, args ...any) {
	s.fatal = fmt.Sprintf(format, args...)
	runtime.Goexit()
}

// runStopped runs fn with a stopTB on its own goroutine and reports whether
// fn returned (true) or was stopped by Skip or Fatalf (false).
func runStopped(t *testing.T, fn func(tb testing.TB)) (tb *stopTB, returned bool) {
	t.Helper()
	tb = &stopTB{TB: t}
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn(tb)
		returned = true
	}()
	<-done
	return tb, returned
}

func TestGate_PrepareOrStop(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		npx          *fakeNPX
		wantReturned bool
		wantSkip     string
		wantFatal    string
	}{
		{
			name:         "prepared: the test goes on",
			npx:          &fakeNPX{},
			wantReturned: true,
		},
		{
			name:     "npx missing: the test skips",
			npx:      &fakeNPX{missing: true},
			wantSkip: "npx not found in PATH",
		},
		{
			name: "install fails: the test fails",
			npx: &fakeNPX{
				offline: failWith("npm error code ENOTCACHED"),
				online:  failWith("npm error code ECONNREFUSED"),
			},
			wantFatal: "prepare MCP server: install " + FilesystemServer,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			g := tt.npx.gate()

			tb, returned := runStopped(t, func(tb testing.TB) { g.prepareOrStop(tb, FilesystemServer) })

			assert.Equal(t, tt.wantReturned, returned, "whether the test may go on")
			if tt.wantSkip == "" {
				assert.Empty(t, tb.skipped, "skip reason")
			} else {
				assert.Contains(t, tb.skipped, tt.wantSkip, "skip reason")
			}
			if tt.wantFatal == "" {
				assert.Empty(t, tb.fatal, "failure")
			} else {
				assert.Contains(t, tb.fatal, tt.wantFatal, "failure")
			}
		})
	}
}

func TestGate_RequireStarted(t *testing.T) {
	t.Parallel()
	npx := &fakeNPX{}
	g := npx.gate()

	_, returned := runStopped(t, func(tb testing.TB) { g.requireStarted(tb, nil) })
	require.True(t, returned, "a start that worked lets the test go on")
	require.Empty(t, g.failure(), "a start that worked records nothing")

	startErr := fmt.Errorf("failed to connect: %w", context.DeadlineExceeded)
	first, returned := runStopped(t, func(tb testing.TB) { g.requireStarted(tb, startErr) })
	require.False(t, returned, "a failed start stops the test")
	assert.Contains(t, first.fatal, "start MCP server through npx: failed to connect: context deadline exceeded",
		"the test fails with the start error")

	next, returned := runStopped(t, func(tb testing.TB) { g.prepareOrStop(tb, FilesystemServer) })
	require.False(t, returned, "the next test must not go on to another start")
	assert.Empty(t, next.fatal, "the next test skips; it does not fail")
	assert.Contains(t, next.skipped, t.Name()+": start: failed to connect: context deadline exceeded",
		"the skip reason names the test and the error of the first failure")
	assert.Empty(t, npx.recorded(), "the skipped test must not run npx")
}

func TestGate_StartContext_InstallTimeIsNotInTheStartBound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// The install takes longer than the whole start bound.
		npx := &fakeNPX{offline: func(context.Context) ([]byte, error) {
			time.Sleep(StartTimeout + time.Second)
			return nil, nil
		}}

		ctx := npx.gate().startContext(t, FilesystemServer, StartTimeout)

		require.NoError(t, ctx.Err(), "the install must not use up the start bound")
		deadline, ok := ctx.Deadline()
		require.True(t, ok, "the start context must have a deadline")
		assert.Equal(t, StartTimeout, time.Until(deadline), "the start bound begins after the install")

		// The bound must still end a start that never answers.
		time.Sleep(StartTimeout)
		synctest.Wait()
		assert.ErrorIs(t, ctx.Err(), context.DeadlineExceeded, "a start that never answers ends at the bound")
	})
}

func TestTail(t *testing.T) {
	t.Parallel()

	long := strings.Repeat("x", outputTailBytes) + "the reason"
	tests := []struct {
		name   string
		output string
		want   string
	}{
		{name: "no output", output: " \n", want: "none"},
		{name: "short output is trimmed", output: "\nnpm error code ENOTCACHED\n", want: "npm error code ENOTCACHED"},
		{name: "long output keeps its end", output: long, want: "..." + long[len(long)-outputTailBytes:]},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, tail([]byte(tt.output)), "tail of the output")
		})
	}
}
