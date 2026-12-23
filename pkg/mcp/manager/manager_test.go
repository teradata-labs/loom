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
package manager

import (
	"context"
	"fmt"
	"os"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/teradata-labs/loom/internal/testutil/npxtest"
	"go.uber.org/zap"
)

func TestNewManager(t *testing.T) {
	config := Config{
		Servers: map[string]ServerConfig{
			"test": {
				Enabled:   true,
				Transport: "stdio",
				Command:   "echo",
			},
		},
		ClientInfo: ClientInfo{Name: "test", Version: "0.1.0"},
	}

	mgr, err := NewManager(config, nil)
	require.NoError(t, err)
	require.NotNil(t, mgr)
	assert.NotNil(t, mgr.logger)
	assert.NotNil(t, mgr.clients)
	assert.False(t, mgr.started)
}

func TestManager_AddServerDoesNotExpandEnvironment(t *testing.T) {
	t.Setenv("MCP_TEST_URL", "http://127.0.0.1:1")
	manager, err := NewManager(Config{
		ClientInfo: ClientInfo{Name: "test-client", Version: "1.0.0"},
	}, zap.NewNop())
	require.NoError(t, err)
	err = manager.AddServer(context.Background(), "remote", ServerConfig{
		Enabled:   true,
		Transport: "streamable-http",
		URL:       "${MCP_TEST_URL}",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "MCP_TEST_URL")
	assert.NotContains(t, err.Error(), "127.0.0.1:1")
}

func TestNewManager_InvalidConfig(t *testing.T) {
	// Test with negative cache size (invalid)
	config := Config{
		Servers: map[string]ServerConfig{},
		DynamicDiscovery: DynamicDiscoveryConfig{
			CacheSize: -1, // Invalid
		},
	}

	mgr, err := NewManager(config, nil)
	require.Error(t, err)
	assert.Nil(t, mgr)
	assert.Contains(t, err.Error(), "invalid config")
}

func TestManager_ListServers(t *testing.T) {
	config := Config{
		Servers: map[string]ServerConfig{
			"filesystem": {
				Enabled:   true,
				Transport: "stdio",
				Command:   "npx",
			},
			"github": {
				Enabled:   false,
				Transport: "stdio",
				Command:   "npx",
			},
			"postgres": {
				Enabled:   true,
				Transport: "http",
				URL:       "http://localhost:8080",
			},
		},
		ClientInfo: ClientInfo{Name: "test", Version: "0.1.0"},
	}

	mgr, err := NewManager(config, zap.NewNop())
	require.NoError(t, err)

	servers := mgr.ListServers()
	require.Len(t, servers, 3)

	// Find each server
	var fs, gh, pg *ServerInfo
	for i := range servers {
		switch servers[i].Name {
		case "filesystem":
			fs = &servers[i]
		case "github":
			gh = &servers[i]
		case "postgres":
			pg = &servers[i]
		}
	}

	require.NotNil(t, fs)
	assert.True(t, fs.Enabled)
	assert.False(t, fs.Connected)
	assert.Equal(t, "stdio", fs.Transport)

	require.NotNil(t, gh)
	assert.False(t, gh.Enabled)
	assert.False(t, gh.Connected)

	require.NotNil(t, pg)
	assert.True(t, pg.Enabled)
	assert.False(t, pg.Connected)
	assert.Equal(t, "http", pg.Transport)
}

func TestManager_ServerNames(t *testing.T) {
	config := Config{
		Servers: map[string]ServerConfig{
			"server1": {Enabled: true, Transport: "stdio", Command: "echo"},
			"server2": {Enabled: true, Transport: "stdio", Command: "echo"},
		},
		ClientInfo: ClientInfo{Name: "test", Version: "0.1.0"},
	}

	mgr, err := NewManager(config, zap.NewNop())
	require.NoError(t, err)

	names := mgr.ServerNames()
	assert.Empty(t, names) // No servers started yet

	// Note: We can't actually start servers in unit tests without real MCP servers
	// Integration tests will cover Start/Stop
}

func TestManager_GetClient_NotStarted(t *testing.T) {
	config := Config{
		Servers: map[string]ServerConfig{
			"test": {Enabled: true, Transport: "stdio", Command: "echo"},
		},
		ClientInfo: ClientInfo{Name: "test", Version: "0.1.0"},
	}

	mgr, err := NewManager(config, zap.NewNop())
	require.NoError(t, err)

	client, err := mgr.GetClient("test")
	assert.Error(t, err)
	assert.Nil(t, client)
	assert.Contains(t, err.Error(), "server not found")
}

func TestManager_GetClient_NonExistent(t *testing.T) {
	config := Config{
		Servers: map[string]ServerConfig{
			"test": {Enabled: true, Transport: "stdio", Command: "echo"},
		},
		ClientInfo: ClientInfo{Name: "test", Version: "0.1.0"},
	}

	mgr, err := NewManager(config, zap.NewNop())
	require.NoError(t, err)

	client, err := mgr.GetClient("nonexistent")
	assert.Error(t, err)
	assert.Nil(t, client)
	assert.Contains(t, err.Error(), "server not found")
	assert.ErrorIs(t, err, ErrServerNotFound,
		"GetClient must wrap the sentinel so callers can errors.Is it (issue #334)")
}

func TestManager_GetServerConfig(t *testing.T) {
	config := Config{
		Servers: map[string]ServerConfig{
			"filesystem": {
				Enabled:   true,
				Transport: "stdio",
				Command:   "npx",
				Args:      []string{"-y", "@modelcontextprotocol/server-filesystem"},
				ToolFilter: ToolFilter{
					Include: []string{"read_file", "write_file"},
				},
			},
		},
		ClientInfo: ClientInfo{Name: "test", Version: "0.1.0"},
	}

	mgr, err := NewManager(config, zap.NewNop())
	require.NoError(t, err)

	serverConfig, err := mgr.GetServerConfig("filesystem")
	require.NoError(t, err)
	assert.True(t, serverConfig.Enabled)
	assert.Equal(t, "stdio", serverConfig.Transport)
	assert.Equal(t, "npx", serverConfig.Command)
	assert.Len(t, serverConfig.ToolFilter.Include, 2)

	_, err = mgr.GetServerConfig("nonexistent")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "server not found")
}

// TestManager_GetServerConfig_ConcurrentWithAddRemove is a -race regression:
// GetServerConfig used to read m.config.Servers without holding m.mu while
// AddServer/RemoveServer mutate the map under the write lock.
func TestManager_GetServerConfig_ConcurrentWithAddRemove(t *testing.T) {
	mgr, err := NewManager(Config{
		Servers:    map[string]ServerConfig{},
		ClientInfo: ClientInfo{Name: "test", Version: "0.1.0"},
	}, zap.NewNop())
	require.NoError(t, err)

	ctx := context.Background()
	// A disabled server is never started, so AddServer only mutates the
	// config map — exactly the write the unlocked read raced with.
	cfg := ServerConfig{Enabled: false, Transport: "stdio", Command: "echo"}

	const iterations = 500
	var wg sync.WaitGroup
	wg.Add(3)

	go func() {
		defer wg.Done()
		for i := 0; i < iterations; i++ {
			_ = mgr.AddServer(ctx, "racer", cfg)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < iterations; i++ {
			_ = mgr.RemoveServer("racer")
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < iterations; i++ {
			// Both outcomes are valid mid-race; the assertion is the race
			// detector staying quiet.
			if config, err := mgr.GetServerConfig("racer"); err == nil {
				assert.False(t, config.Enabled)
			}
		}
	}()

	wg.Wait()
}

func TestManager_Stop_NotStarted(t *testing.T) {
	config := Config{
		Servers: map[string]ServerConfig{
			"test": {Enabled: true, Transport: "stdio", Command: "echo"},
		},
		ClientInfo: ClientInfo{Name: "test", Version: "0.1.0"},
	}

	mgr, err := NewManager(config, zap.NewNop())
	require.NoError(t, err)

	err = mgr.Stop()
	assert.NoError(t, err) // Should be idempotent
}

func TestManager_Start_AlreadyStarted(t *testing.T) {
	config := Config{
		Servers: map[string]ServerConfig{
			"test": {Enabled: true, Transport: "stdio", Command: "echo"},
		},
		ClientInfo: ClientInfo{Name: "test", Version: "0.1.0"},
	}

	mgr, err := NewManager(config, zap.NewNop())
	require.NoError(t, err)

	// Manually mark as started
	mgr.mu.Lock()
	mgr.started = true
	mgr.mu.Unlock()

	ctx := context.Background()
	err = mgr.Start(ctx)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "already started")
}

// npxFilesystemServer is the configuration of an MCP filesystem server that
// the integration tests below start through npx, with access to dir. The
// tests install the server first (npxtest.StartContext), outside every bound,
// and start it with --offline, so the start makes no call to the npm registry
// and npxtest.StartTimeout bounds only the start itself.
func npxFilesystemServer(dir string) ServerConfig {
	return ServerConfig{
		Enabled:   true,
		Transport: "stdio",
		Command:   npxtest.Command,
		Args:      npxtest.StartArgs(npxtest.FilesystemServer, dir),
		Timeout:   npxtest.StartTimeout.String(),
	}
}

// requireNPXServersStarted fails the test when Start returned startErr or
// when one of the servers in names is not connected. Start returns nil when
// at least one server connected, so a server that did not answer shows only
// here. The failure is recorded (npxtest.RequireStarted): the later npx tests
// of this package then skip and do not wait for the same start.
func requireNPXServersStarted(t *testing.T, mgr *Manager, startErr error, names ...string) {
	t.Helper()
	if startErr == nil {
		for _, name := range names {
			if _, err := mgr.GetClient(name); err != nil {
				startErr = fmt.Errorf("server %q did not connect within %s: %w", name, npxtest.StartTimeout, err)
				break
			}
		}
	}
	npxtest.RequireStarted(t, startErr)
}

func TestManager_Integration_Lifecycle(t *testing.T) {
	// Integration test: needs npx. Skips without it, and after an earlier
	// npx start failure in this package.
	ctx := npxtest.StartContext(t, npxtest.FilesystemServer, npxtest.TestTimeout)

	config := Config{
		Servers: map[string]ServerConfig{
			"filesystem": npxFilesystemServer(os.TempDir()),
		},
		ClientInfo: ClientInfo{
			Name:    "loom-test",
			Version: "0.1.0",
		},
	}

	logger := zap.NewNop()
	mgr, err := NewManager(config, logger)
	require.NoError(t, err)
	defer func() { _ = mgr.Stop() }()

	// Start manager
	requireNPXServersStarted(t, mgr, mgr.Start(ctx), "filesystem")

	// Verify server is connected
	names := mgr.ServerNames()
	assert.Contains(t, names, "filesystem")

	// Get client
	client, err := mgr.GetClient("filesystem")
	require.NoError(t, err)
	require.NotNil(t, client)
	assert.True(t, client.IsInitialized())

	// Health check
	healthy := mgr.IsHealthy(ctx, "filesystem")
	assert.True(t, healthy)

	// Health check all
	health := mgr.HealthCheck(ctx)
	assert.Contains(t, health, "filesystem")
	assert.True(t, health["filesystem"])

	// Stop manager
	err = mgr.Stop()
	require.NoError(t, err)

	// Verify stopped
	assert.Empty(t, mgr.ServerNames())
}

func TestManager_Integration_PartialFailure(t *testing.T) {
	ctx := npxtest.StartContext(t, npxtest.FilesystemServer, npxtest.TestTimeout)

	config := Config{
		Servers: map[string]ServerConfig{
			"filesystem": npxFilesystemServer(os.TempDir()),
			"invalid": {
				Enabled:   true,
				Transport: "stdio",
				Command:   "nonexistent-command-12345",
				Timeout:   "5s",
			},
		},
		ClientInfo: ClientInfo{
			Name:    "loom-test",
			Version: "0.1.0",
		},
	}

	logger := zap.NewNop()
	mgr, err := NewManager(config, logger)
	require.NoError(t, err)
	defer func() { _ = mgr.Stop() }()

	// Start should succeed even if one server fails: partial failure is OK.
	requireNPXServersStarted(t, mgr, mgr.Start(ctx), "filesystem")

	// Filesystem should be connected
	names := mgr.ServerNames()
	assert.Contains(t, names, "filesystem")
	assert.NotContains(t, names, "invalid") // Failed server not in list

	// Verify filesystem is healthy
	healthy := mgr.IsHealthy(ctx, "filesystem")
	assert.True(t, healthy)

	// Invalid server health check should return false
	healthy = mgr.IsHealthy(ctx, "invalid")
	assert.False(t, healthy)
}

func TestManager_Integration_DisabledServers(t *testing.T) {
	config := Config{
		Servers: map[string]ServerConfig{
			"enabled": {
				Enabled:   true,
				Transport: "stdio",
				Command:   "echo",
			},
			"disabled": {
				Enabled:   false,
				Transport: "stdio",
				Command:   "npx",
			},
		},
		ClientInfo: ClientInfo{Name: "test", Version: "0.1.0"},
	}

	mgr, err := NewManager(config, zap.NewNop())
	require.NoError(t, err)

	servers := mgr.ListServers()
	require.Len(t, servers, 2)

	// Both servers should be in list
	var enabled, disabled *ServerInfo
	for i := range servers {
		switch servers[i].Name {
		case "enabled":
			enabled = &servers[i]
		case "disabled":
			disabled = &servers[i]
		}
	}

	require.NotNil(t, enabled)
	assert.True(t, enabled.Enabled)

	require.NotNil(t, disabled)
	assert.False(t, disabled.Enabled)
}

func TestManager_Integration_MultipleServers(t *testing.T) {
	ctx := npxtest.StartContext(t, npxtest.FilesystemServer, npxtest.TestTimeout)

	tmpDir1 := t.TempDir()
	tmpDir2 := t.TempDir()

	config := Config{
		Servers: map[string]ServerConfig{
			"fs1": npxFilesystemServer(tmpDir1),
			"fs2": npxFilesystemServer(tmpDir2),
		},
		ClientInfo: ClientInfo{
			Name:    "loom-test",
			Version: "0.1.0",
		},
	}

	logger := zap.NewNop()
	mgr, err := NewManager(config, logger)
	require.NoError(t, err)
	defer func() { _ = mgr.Stop() }()

	requireNPXServersStarted(t, mgr, mgr.Start(ctx), "fs1", "fs2")

	names := mgr.ServerNames()
	assert.Len(t, names, 2)
	assert.Contains(t, names, "fs1")
	assert.Contains(t, names, "fs2")

	// Both should be healthy
	health := mgr.HealthCheck(ctx)
	assert.True(t, health["fs1"])
	assert.True(t, health["fs2"])
}

func TestUnresolvedEnvVariables(t *testing.T) {
	t.Setenv("MCP_SET", "configured")
	missing := unresolvedEnvVariables(
		"${MCP_ENDPOINT_MISSING}",
		map[string]string{
			"Authorization": "Bearer ${MCP_TOKEN_MISSING}",
			"X-Configured":  "${MCP_SET}",
			"X-Duplicate":   "${MCP_ENDPOINT_MISSING}",
		},
	)
	assert.Equal(t, []string{"MCP_ENDPOINT_MISSING", "MCP_TOKEN_MISSING"}, missing)
}
