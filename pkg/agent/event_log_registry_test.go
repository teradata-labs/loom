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

package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/teradata-labs/loom/pkg/eventlog"
	"github.com/teradata-labs/loom/pkg/observability"
)

// TestRegistry_BuiltAgentsRecordTheEventLog covers the production path from
// review round 1, F1: `looms serve` builds agents through the registry, so an
// EventLogStore given to the registry must reach those agents and be recorded
// during a normal turn, before any crash.
func TestRegistry_BuiltAgentsRecordTheEventLog(t *testing.T) {
	recorder := &recordingEventLog{}
	tmpDir := t.TempDir()
	registry, err := NewRegistry(RegistryConfig{
		ConfigDir:     tmpDir,
		DBPath:        filepath.Join(tmpDir, "registry.db"),
		LLMProvider:   &mockSimpleLLM{},
		Logger:        zap.NewNop(),
		EventLogStore: recorder,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = registry.Close() })

	agentsDir := filepath.Join(tmpDir, "agents")
	require.NoError(t, os.MkdirAll(agentsDir, 0o755))
	require.NoError(t, SaveAgentConfig(createTestAgentConfig("logged"), filepath.Join(agentsDir, "logged.yaml")))
	ctx := context.Background()
	require.NoError(t, registry.LoadAgents(ctx))
	ag, err := registry.CreateAgent(ctx, "logged")
	require.NoError(t, err)

	_, err = ag.Chat(ctx, "s-registry", "hello")
	require.NoError(t, err)

	var sawLLMIntent bool
	for _, e := range recorder.AllRecordedEvents("s-registry") {
		if e.EventType == eventlog.EventLLMCallIntent {
			sawLLMIntent = true
		}
	}
	require.True(t, sawLLMIntent, "a registry-built agent recorded no execution events during its turn")
}

// Without an EventLogStore the registry builds agents that record nothing,
// which is what keeps the log opt-in.
func TestRegistry_NoEventLogStore_AgentsDoNotRecord(t *testing.T) {
	registry, tmpDir := createTestRegistry(t)
	agentsDir := filepath.Join(tmpDir, "agents")
	require.NoError(t, os.MkdirAll(agentsDir, 0o755))
	require.NoError(t, SaveAgentConfig(createTestAgentConfig("unlogged"), filepath.Join(agentsDir, "unlogged.yaml")))
	ctx := context.Background()
	require.NoError(t, registry.LoadAgents(ctx))
	ag, err := registry.CreateAgent(ctx, "unlogged")
	require.NoError(t, err)
	require.Nil(t, ag.eventLog)
}

// sessionRowLease is an event log whose lease, like the SQLite and Postgres
// leases, references the session row: it refuses a session that is not in
// the session store.
type sessionRowLease struct {
	recordingEventLog
	sessions SessionStorage
}

func (l *sessionRowLease) AcquireSessionLease(ctx context.Context, sessionID, holder string, ttl time.Duration) (bool, error) {
	if _, err := l.sessions.LoadSession(ctx, sessionID); err != nil {
		return false, fmt.Errorf("FOREIGN KEY constraint failed: %w", err)
	}
	return l.recordingEventLog.AcquireSessionLease(ctx, sessionID, holder, ttl)
}

// An agent whose configuration keeps its sessions in memory, which is the
// default, takes the session lease on every turn once the registry has an
// event log. The lease row references the session row, so the registry must
// store that agent's sessions in its session store. Before it did, every turn
// of such an agent failed with a foreign-key error when it took the lease.
func TestRegistry_EventLogAgentWithInMemorySessionsStoresThem(t *testing.T) {
	tmpDir := t.TempDir()
	sessions, err := NewSessionStore(filepath.Join(tmpDir, "sessions.db"), observability.NewNoOpTracer())
	require.NoError(t, err, "open the session store")
	t.Cleanup(func() { _ = sessions.Close() })
	lease := &sessionRowLease{sessions: sessions}

	registry, err := NewRegistry(RegistryConfig{
		ConfigDir:     tmpDir,
		DBPath:        filepath.Join(tmpDir, "registry.db"),
		LLMProvider:   &mockSimpleLLM{},
		Logger:        zap.NewNop(),
		SessionStore:  sessions,
		EventLogStore: lease,
	})
	require.NoError(t, err, "create the registry")
	t.Cleanup(func() { _ = registry.Close() })

	cfg := createTestAgentConfig("in-memory")
	require.Equal(t, "memory", cfg.GetMemory().GetType(), "the agent under test asks for in-memory sessions")
	agentsDir := filepath.Join(tmpDir, "agents")
	require.NoError(t, os.MkdirAll(agentsDir, 0o755), "create the agents directory")
	require.NoError(t, SaveAgentConfig(cfg, filepath.Join(agentsDir, "in-memory.yaml")), "save the agent")
	ctx := context.Background()
	require.NoError(t, registry.LoadAgents(ctx), "load the agents")
	ag, err := registry.CreateAgent(ctx, "in-memory")
	require.NoError(t, err, "create the agent")
	require.True(t, ag.HasEventLog(), "the agent has the registry's event log")

	_, err = ag.Chat(ctx, "s-in-memory", "hello")
	require.NoError(t, err, "a turn takes the lease on a stored session")
	_, err = sessions.LoadSession(ctx, "s-in-memory")
	assert.NoError(t, err, "the session is in the registry's session store")
}
