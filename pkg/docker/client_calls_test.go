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
package docker

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"go.uber.org/zap/zaptest"
)

// fakeDaemon is an HTTP server that answers the Docker ping with the given
// API version and every other request with 404. It records the request paths.
type fakeDaemon struct {
	server *httptest.Server
	mu     sync.Mutex
	paths  []string
}

func newFakeDaemon(t *testing.T, apiVersion string) *fakeDaemon {
	t.Helper()
	d := &fakeDaemon{}
	d.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d.mu.Lock()
		d.paths = append(d.paths, r.URL.Path)
		d.mu.Unlock()
		if r.URL.Path == "/_ping" {
			w.Header().Set("Api-Version", apiVersion)
			w.WriteHeader(http.StatusOK)
			return
		}
		http.Error(w, `{"message":"no such container"}`, http.StatusNotFound)
	}))
	t.Cleanup(d.server.Close)
	return d
}

func (d *fakeDaemon) host() string {
	return "tcp://" + strings.TrimPrefix(d.server.URL, "http://")
}

func (d *fakeDaemon) requestPaths() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.paths...)
}

// The Moby client supports API 1.40 (Docker Engine 19.03) and later. A daemon
// older than that is refused when the scheduler or the executor is created,
// with the client's reason. Without the negotiating ping the constructors
// succeed and every later call fails with the daemon's "client version too
// new".
func TestDockerClient_OldDaemonIsRefusedAtStartup(t *testing.T) {
	daemon := newFakeDaemon(t, "1.39")
	ctx := context.Background()
	logger := zaptest.NewLogger(t)

	_, err := NewLocalScheduler(ctx, LocalSchedulerConfig{DockerHost: daemon.host(), Logger: logger})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "minimum supported API version is "+client.MinAPIVersion)

	// The executor needs a scheduler; give it one built against a daemon
	// the client supports, so the executor's own ping is what is tested.
	scheduler, err := NewLocalScheduler(ctx, LocalSchedulerConfig{DockerHost: newFakeDaemon(t, client.MinAPIVersion).host(), Logger: logger})
	require.NoError(t, err)
	defer func() { _ = scheduler.Close() }()

	_, err = NewDockerExecutor(ctx, DockerExecutorConfig{DockerHost: daemon.host(), Scheduler: scheduler, Logger: logger})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "minimum supported API version is "+client.MinAPIVersion)
}

// Against a daemon whose API is older than the client's newest but supported,
// the client settles on the daemon's version when the executor is created,
// and the calls that follow use it.
func TestDockerClient_NegotiatesDownToTheDaemonsVersion(t *testing.T) {
	daemon := newFakeDaemon(t, "1.44")
	ctx := context.Background()
	logger := zaptest.NewLogger(t)

	scheduler, err := NewLocalScheduler(ctx, LocalSchedulerConfig{DockerHost: daemon.host(), Logger: logger})
	require.NoError(t, err)
	defer func() { _ = scheduler.Close() }()
	executor, err := NewDockerExecutor(ctx, DockerExecutorConfig{DockerHost: daemon.host(), Scheduler: scheduler, Logger: logger})
	require.NoError(t, err)
	defer func() { _ = executor.Close() }()
	assert.Equal(t, "1.44", executor.dockerClient.ClientVersion(), "settled by the startup ping, before any other call")

	_, err = executor.GetContainerLogs(ctx, "abc", 0, false)
	require.Error(t, err, "the fake daemon has no container")
	assert.Contains(t, daemon.requestPaths(), "/v1.44/containers/abc/logs")
}

// removeTestContainers force-removes the Docker containers the scheduler
// tracks. Nothing else removes them: the scheduler's Close only closes its
// client. Deferred after the executor's Close is deferred, so it runs while
// the executor's client is still open.
func removeTestContainers(t *testing.T, executor *DockerExecutor, scheduler *LocalScheduler) {
	t.Helper()
	ctx := context.Background()
	containers, err := scheduler.ListContainers(ctx, map[string]string{})
	if err != nil {
		t.Logf("cleanup: listing containers: %v", err)
		return
	}
	for _, c := range containers {
		// The scheduler's ID is the container's name in Docker.
		if _, err := executor.dockerClient.ContainerRemove(ctx, c.Id, client.ContainerRemoveOptions{Force: true}); err != nil {
			t.Logf("cleanup: removing %s: %v", c.Id, err)
		}
	}
}

// TestE2E_ContainerCalls runs, against a real daemon, the client calls that
// the execution tests do not reach: writing stdin to an exec, Health, the
// container's logs, starting a stopped container again, and the stop and
// remove of a rotation.
func TestE2E_ContainerCalls(t *testing.T) {
	requireDockerImage(t, "python:3.11-slim")

	ctx := context.Background()
	logger := zaptest.NewLogger(t)

	scheduler, err := NewLocalScheduler(ctx, LocalSchedulerConfig{Logger: logger})
	require.NoError(t, err)
	defer func() { _ = scheduler.Close() }()
	executor, err := NewDockerExecutor(ctx, DockerExecutorConfig{Scheduler: scheduler, Logger: logger})
	require.NoError(t, err)
	defer func() { _ = executor.Close() }()
	defer removeTestContainers(t, executor, scheduler)

	config := &loomv1.DockerBackendConfig{
		Name:        "e2e-container-calls",
		RuntimeType: loomv1.RuntimeType_RUNTIME_TYPE_PYTHON,
		ImageSource: &loomv1.DockerBackendConfig_BaseImage{BaseImage: "python:3.11-slim"},
	}

	// Stdin reaches the command, and its end is signalled: cat returns.
	// Execute cannot be cancelled while it reads output, so a cat that
	// never sees the end of its input is given two minutes here, not the
	// whole test binary's timeout.
	type result struct {
		resp *loomv1.ExecuteResponse
		err  error
	}
	done := make(chan result, 1)
	go func() {
		resp, err := executor.Execute(ctx, &loomv1.ExecuteRequest{
			RuntimeType: loomv1.RuntimeType_RUNTIME_TYPE_PYTHON,
			Command:     []string{"cat"},
			Stdin:       []byte("sent on stdin\n"),
			Config:      config,
		})
		done <- result{resp, err}
	}()
	var resp *loomv1.ExecuteResponse
	select {
	case r := <-done:
		resp, err = r.resp, r.err
	case <-time.After(2 * time.Minute):
		t.Fatal("cat did not return: the end of stdin was not signalled")
	}
	require.NoError(t, err)
	require.Equal(t, int32(0), resp.ExitCode, string(resp.Stderr))
	assert.Equal(t, "sent on stdin\n", string(resp.Stdout))
	assert.True(t, resp.ContainerCreated)

	require.NoError(t, executor.Health(ctx))

	// The scheduler's ID is the container's name in Docker.
	containers, err := scheduler.ListContainers(ctx, map[string]string{})
	require.NoError(t, err)
	require.Len(t, containers, 1)
	name := containers[0].Id

	// Logs: a line written to the output of the container's main process.
	_, _, exitCode, err := executor.executeCommand(ctx, name, []string{"sh", "-c", "echo line-in-the-container-log > /proc/1/fd/1"}, nil, "", nil)
	require.NoError(t, err)
	require.Equal(t, 0, exitCode)
	logs, err := executor.GetContainerLogs(ctx, name, 10, false)
	require.NoError(t, err)
	assert.Contains(t, logs, "line-in-the-container-log")

	// A stopped container is started again.
	noWait := 0
	_, err = executor.dockerClient.ContainerStop(ctx, name, client.ContainerStopOptions{Timeout: &noWait})
	require.NoError(t, err)
	stopped, err := executor.dockerClient.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
	require.NoError(t, err)
	require.NotNil(t, stopped.Container.State)
	require.False(t, stopped.Container.State.Running, "the container is stopped")

	require.NoError(t, executor.ensureContainerStarted(ctx, name))
	started, err := executor.dockerClient.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
	require.NoError(t, err)
	require.NotNil(t, started.Container.State)
	assert.True(t, started.Container.State.Running, "the container runs again")

	// A rotation stops the container, removes it from Docker and from the
	// scheduler.
	require.NoError(t, executor.rotateContainer(ctx, name))
	_, err = executor.dockerClient.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
	require.Error(t, err, "the container is gone from Docker")
	containers, err = scheduler.ListContainers(ctx, map[string]string{})
	require.NoError(t, err)
	assert.Empty(t, containers, "and from the scheduler")
}
