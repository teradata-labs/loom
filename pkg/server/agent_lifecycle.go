// Copyright © 2026 Teradata Corporation - All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package server

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/types"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// agentState tracks lifecycle state for an agent managed by the server.
// This is separate from the agent instance itself, which may be nil when stopped.
// Fields are only accessed while holding s.mu (read or write lock).
type agentState struct {
	ID        string
	Name      string
	Status    string // "running", "stopped", "error", "initializing"
	CreatedAt time.Time
	UpdatedAt time.Time
	Config    *loomv1.AgentConfig
	Error     string // Error message if status is "error"
}

// snapshot returns a copy of the agentState for safe use outside the lock.
func (st *agentState) snapshot() agentState {
	return agentState{
		ID:        st.ID,
		Name:      st.Name,
		Status:    st.Status,
		CreatedAt: st.CreatedAt,
		UpdatedAt: st.UpdatedAt,
		Config:    st.Config,
		Error:     st.Error,
	}
}

// getOrInitAgentStates lazily initializes the agentStates map. Must be called with s.mu held.
func (s *MultiAgentServer) getOrInitAgentStates() map[string]*agentState {
	if s.agentStates == nil {
		s.agentStates = make(map[string]*agentState)
	}
	return s.agentStates
}

// buildAgentInfo constructs an AgentInfo proto from an agent and a state snapshot.
// The state parameter must be a value copy (not a pointer into the shared map) to avoid races.
func (s *MultiAgentServer) buildAgentInfo(ag *agent.Agent, agentID string, state *agentState) *loomv1.AgentInfo {
	info := &loomv1.AgentInfo{
		Id:   agentID,
		Name: ag.GetName(),
	}

	// Build metadata
	metadata := make(map[string]string)
	if ag.GetDescription() != "" {
		metadata["description"] = ag.GetDescription()
	}
	info.Metadata = metadata

	// Count active sessions
	info.ActiveSessions = types.SafeInt32(len(ag.ListSessions()))

	if state != nil {
		info.Status = state.Status
		info.CreatedAt = state.CreatedAt.Unix()
		info.UpdatedAt = state.UpdatedAt.Unix()
		info.Config = state.Config
		info.Error = state.Error

		// Calculate uptime if running
		if state.Status == "running" {
			info.UptimeSeconds = int64(time.Since(state.CreatedAt).Seconds())
		}
	} else {
		info.Status = "running"
		info.CreatedAt = time.Now().Unix()
		info.UpdatedAt = time.Now().Unix()
	}
	if info.Config == nil && s.registry != nil {
		info.Config = s.registry.GetConfig(ag.GetName())
	}
	info.Config = redactAgentConfig(info.Config)

	return info
}

func redactAgentConfig(config *loomv1.AgentConfig) *loomv1.AgentConfig {
	if config == nil {
		return nil
	}

	safe := proto.Clone(config).(*loomv1.AgentConfig)
	if safe.Memory != nil && safe.Memory.Dsn != "" {
		safe.Memory.Dsn = "[REDACTED]"
	}
	return safe
}

// snapshotStateLocked reads and snapshots agent state. Must be called with s.mu held (read or write).
func (s *MultiAgentServer) snapshotStateLocked(agentID string) *agentState {
	if s.agentStates == nil {
		return nil
	}
	st, ok := s.agentStates[agentID]
	if !ok {
		return nil
	}
	snap := st.snapshot()
	return &snap
}

// ensureConfigDefaults fills in nil nested config fields with sensible defaults.
// This prevents nil pointer dereferences when the inline AgentConfig only sets
// top-level fields (name, description, system_prompt) without nested messages
// like Llm, Tools, Memory, or Behavior.
func ensureConfigDefaults(config *loomv1.AgentConfig) {
	if config.Llm == nil {
		config.Llm = &loomv1.LLMConfig{}
	}
	if config.Tools == nil {
		config.Tools = &loomv1.ToolsConfig{}
	}
	if config.Memory == nil {
		// No Type: the agent uses the server's session store, like every agent
		// loaded at startup, so its conversations survive a restart. Only a
		// caller that asks for type "memory" gets sessions held in memory.
		config.Memory = &loomv1.MemoryConfig{
			MaxHistory: 50,
		}
	}
	if config.Behavior == nil {
		config.Behavior = &loomv1.BehaviorConfig{
			MaxIterations:     10,
			TimeoutSeconds:    300,
			MaxTurns:          25,
			MaxToolExecutions: 50,
		}
	}
}

// directAgentOptions are the options of an agent that a server with no
// registry builds from a config: CreateAgentFromConfig and ReloadAgent call
// it on that path. The agent's runtime Config is built by
// agent.RegistryAgentConfig, the builder the registry and looms serve use, so
// the request's behavior limits, LLM window figures, metadata switches and
// memory_compression.disable_auto_fold reach the agent. Before, only the
// name, description, system prompt, ROM and metadata did, and the RPC still
// answered success.
//
// What this path still does not build, because it has no registry: an LLM
// provider, tools, a session store and the compression profile (thresholds,
// protected_recent_turns, max_failed_fold_rounds) on the agent's memory.
func directAgentOptions(config *loomv1.AgentConfig) []agent.Option {
	opts := []agent.Option{agent.WithConfig(agent.RegistryAgentConfig(config, nil))}
	// Per-agent tools.disabled: no tool is ever registered on this agent,
	// including later server wiring.
	if config.GetTools().GetDisabled() {
		opts = append(opts, agent.WithoutTools())
	}
	return opts
}

// CreateAgentFromConfig creates a new agent from the provided configuration or config file path.
func (s *MultiAgentServer) CreateAgentFromConfig(ctx context.Context, req *loomv1.CreateAgentRequest) (*loomv1.AgentInfo, error) {
	if req.Config == nil && req.ConfigPath == "" {
		return nil, status.Error(codes.InvalidArgument, "either config or config_path must be provided")
	}

	var agentConfig *loomv1.AgentConfig

	if req.ConfigPath != "" {
		// Load config from file
		cfg, err := agent.LoadAgentConfig(req.ConfigPath)
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "failed to load config from %s: %v", req.ConfigPath, err)
		}
		agentConfig = cfg
	} else {
		agentConfig = req.Config
	}

	// Validate config
	if err := agent.ValidateAgentConfig(agentConfig); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid agent config: %v", err)
	}

	// Ensure nested config fields have defaults to prevent nil pointer dereferences.
	// Inline configs from gRPC clients may only set top-level fields (name, description,
	// system_prompt) and leave Llm, Tools, Memory, Behavior as nil.
	ensureConfigDefaults(agentConfig)

	// If we have a registry, use it to create the agent with proper LLM provider resolution
	if s.registry != nil {
		// Register the config so the registry knows about it
		s.registry.RegisterConfig(agentConfig)

		// Create agent through registry (handles LLM provider, tools, etc.)
		ag, err := s.registry.CreateAgent(ctx, agentConfig.Name)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to create agent from registry: %v", err)
		}

		agentID := ag.GetID()
		s.AddAgent(agentID, ag)

		now := time.Now()
		state := &agentState{
			ID:        agentID,
			Name:      agentConfig.Name,
			Status:    "running",
			CreatedAt: now,
			UpdatedAt: now,
			Config:    agentConfig,
		}

		s.mu.Lock()
		s.getOrInitAgentStates()[agentID] = state
		snap := state.snapshot()
		s.mu.Unlock()

		if s.logger != nil {
			s.logger.Info("Agent created from config via registry",
				zap.String("agent_id", agentID),
				zap.String("name", agentConfig.Name))
		}

		return s.buildAgentInfo(ag, agentID, &snap), nil
	}

	// Fallback: create agent directly without registry (for testing or simple setups)
	agentID := uuid.New().String()

	ag := agent.NewAgent(nil, nil, s.directAgentOptions(agentConfig)...)
	ag.SetID(agentID)

	s.AddAgent(agentID, ag)

	now := time.Now()
	state := &agentState{
		ID:        agentID,
		Name:      agentConfig.Name,
		Status:    "running",
		CreatedAt: now,
		UpdatedAt: now,
		Config:    agentConfig,
	}

	s.mu.Lock()
	s.getOrInitAgentStates()[agentID] = state
	snap := state.snapshot()
	s.mu.Unlock()

	if s.logger != nil {
		s.logger.Info("Agent created from config (direct)",
			zap.String("agent_id", agentID),
			zap.String("name", agentConfig.Name))
	}

	return s.buildAgentInfo(ag, agentID, &snap), nil
}

// GetAgent retrieves information about a specific agent.
func (s *MultiAgentServer) GetAgent(ctx context.Context, req *loomv1.GetAgentRequest) (*loomv1.AgentInfo, error) {
	if req.AgentId == "" {
		return nil, status.Error(codes.InvalidArgument, "agent_id is required")
	}

	ag, resolvedID, err := s.getAgent(req.AgentId)
	if err != nil {
		return nil, err // getAgent already returns gRPC status errors
	}

	s.mu.RLock()
	snap := s.snapshotStateLocked(resolvedID)
	s.mu.RUnlock()

	return s.buildAgentInfo(ag, resolvedID, snap), nil
}

// StartAgent starts a stopped agent, making it available for requests.
func (s *MultiAgentServer) StartAgent(ctx context.Context, req *loomv1.StartAgentRequest) (*loomv1.AgentInfo, error) {
	if req.AgentId == "" {
		return nil, status.Error(codes.InvalidArgument, "agent_id is required")
	}

	ag, resolvedID, err := s.getAgent(req.AgentId)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	states := s.getOrInitAgentStates()
	state, exists := states[resolvedID]
	if !exists {
		// No tracked state yet -- agent was added externally; treat as already running
		now := time.Now()
		state = &agentState{
			ID:        resolvedID,
			Name:      ag.GetName(),
			Status:    "running",
			CreatedAt: now,
			UpdatedAt: now,
		}
		states[resolvedID] = state
		snap := state.snapshot()
		s.mu.Unlock()
		return s.buildAgentInfo(ag, resolvedID, &snap), nil
	}

	if state.Status == "running" {
		// Already running, return current info
		snap := state.snapshot()
		s.mu.Unlock()
		return s.buildAgentInfo(ag, resolvedID, &snap), nil
	}

	// Transition to running
	state.Status = "running"
	state.UpdatedAt = time.Now()
	state.Error = ""
	snap := state.snapshot()
	s.mu.Unlock()

	// If registry is available, delegate start to registry for proper state tracking
	if s.registry != nil {
		if startErr := s.registry.StartAgent(ctx, resolvedID); startErr != nil {
			// Non-fatal: registry might not track this agent
			if s.logger != nil {
				s.logger.Debug("Registry.StartAgent returned error (non-fatal)",
					zap.String("agent_id", resolvedID),
					zap.Error(startErr))
			}
		}
	}

	if s.logger != nil {
		s.logger.Info("Agent started",
			zap.String("agent_id", resolvedID),
			zap.String("name", ag.GetName()))
	}

	return s.buildAgentInfo(ag, resolvedID, &snap), nil
}

// StopAgent stops a running agent. The agent remains registered but will not process requests.
func (s *MultiAgentServer) StopAgent(ctx context.Context, req *loomv1.StopAgentRequest) (*loomv1.AgentInfo, error) {
	if req.AgentId == "" {
		return nil, status.Error(codes.InvalidArgument, "agent_id is required")
	}

	ag, resolvedID, err := s.getAgent(req.AgentId)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	states := s.getOrInitAgentStates()
	state, exists := states[resolvedID]
	if !exists {
		now := time.Now()
		state = &agentState{
			ID:        resolvedID,
			Name:      ag.GetName(),
			Status:    "running",
			CreatedAt: now,
			UpdatedAt: now,
		}
		states[resolvedID] = state
	}

	if state.Status == "stopped" {
		snap := state.snapshot()
		s.mu.Unlock()
		return s.buildAgentInfo(ag, resolvedID, &snap), nil
	}

	state.Status = "stopped"
	state.UpdatedAt = time.Now()
	snap := state.snapshot()
	s.mu.Unlock()

	// If registry is available, delegate stop to registry
	if s.registry != nil {
		if stopErr := s.registry.StopAgent(ctx, resolvedID); stopErr != nil {
			if s.logger != nil {
				s.logger.Debug("Registry.StopAgent returned error (non-fatal)",
					zap.String("agent_id", resolvedID),
					zap.Error(stopErr))
			}
		}
	}

	if s.logger != nil {
		s.logger.Info("Agent stopped",
			zap.String("agent_id", resolvedID),
			zap.String("name", ag.GetName()))
	}

	return s.buildAgentInfo(ag, resolvedID, &snap), nil
}

// DeleteAgent removes an agent from the server.
// If force is false and the agent is running, returns FailedPrecondition.
// If force is true, the agent is stopped first then deleted.
func (s *MultiAgentServer) DeleteAgent(ctx context.Context, req *loomv1.DeleteAgentRequest) (*loomv1.DeleteAgentResponse, error) {
	if req.AgentId == "" {
		return nil, status.Error(codes.InvalidArgument, "agent_id is required")
	}

	_, resolvedID, err := s.getAgent(req.AgentId)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	states := s.getOrInitAgentStates()
	state := states[resolvedID]

	// Check if agent is running and force is not set
	isRunning := state == nil || state.Status == "running"
	if isRunning && !req.Force {
		s.mu.Unlock()
		return nil, status.Errorf(codes.FailedPrecondition,
			"agent %s is running; set force=true to delete a running agent", resolvedID)
	}
	s.mu.Unlock()

	// If force and running, stop first
	if isRunning && req.Force {
		if s.registry != nil {
			_ = s.registry.StopAgent(ctx, resolvedID)
		}
	}

	// Remove from agents map
	if removeErr := s.RemoveAgent(resolvedID); removeErr != nil {
		return nil, status.Errorf(codes.Internal, "failed to remove agent: %v", removeErr)
	}

	// Clean up state tracking and hot-reloaders in a single lock
	s.mu.Lock()
	delete(states, resolvedID)
	if s.hotReloaders != nil {
		if hr, ok := s.hotReloaders[resolvedID]; ok {
			_ = hr.Stop()
			delete(s.hotReloaders, resolvedID)
		}
	}
	s.mu.Unlock()

	// If registry available, delegate delete for database cleanup
	if s.registry != nil {
		if delErr := s.registry.DeleteAgent(ctx, resolvedID, true); delErr != nil {
			if s.logger != nil {
				s.logger.Debug("Registry.DeleteAgent returned error (non-fatal, already removed from server)",
					zap.String("agent_id", resolvedID),
					zap.Error(delErr))
			}
		}
	}

	if s.logger != nil {
		s.logger.Info("Agent deleted",
			zap.String("agent_id", resolvedID),
			zap.Bool("force", req.Force))
	}

	return &loomv1.DeleteAgentResponse{
		Success: true,
		AgentId: resolvedID,
	}, nil
}

// ReloadAgent hot-reloads an agent's configuration.
// If reload_from_file is true, the agent's config is re-read from disk.
// If config is provided, it replaces the current configuration.
func (s *MultiAgentServer) ReloadAgent(ctx context.Context, req *loomv1.ReloadAgentRequest) (*loomv1.AgentInfo, error) {
	if req.AgentId == "" {
		return nil, status.Error(codes.InvalidArgument, "agent_id is required")
	}

	ag, resolvedID, err := s.getAgent(req.AgentId)
	if err != nil {
		return nil, err
	}

	// Determine the new config to apply
	var newConfig *loomv1.AgentConfig

	if req.ReloadFromFile {
		// Delegate to registry for file-based reload
		if s.registry != nil {
			var refreshed *agent.Agent
			if s.registry.OwnsRuntimeAgent(ag) {
				if reloadErr := s.registry.ReloadAgent(ctx, resolvedID); reloadErr != nil {
					if errors.Is(reloadErr, agent.ErrAgentChanged) {
						return nil, status.Errorf(codes.Aborted, "failed to reload agent from file: %v", reloadErr)
					}
					return nil, status.Errorf(codes.Internal, "failed to reload agent from file: %v", reloadErr)
				}
				refreshed, err = s.registry.GetAgent(ctx, resolvedID)
				if err != nil {
					return nil, status.Errorf(codes.Internal, "failed to retrieve reloaded agent: %v", err)
				}
				if updateErr := s.UpdateAgent(resolvedID, refreshed); updateErr != nil {
					return nil, status.Errorf(codes.Internal, "failed to update reloaded agent: %v", updateErr)
				}
			} else if s.registry.HasReloadCallback() {
				previousConfig := s.registry.GetConfig(ag.GetName())
				s.mu.RLock()
				beforeKeys := make(map[string]*agent.Agent, len(s.agents))
				for k, v := range s.agents {
					beforeKeys[k] = v
				}
				s.mu.RUnlock()

				if reloadErr := s.registry.ForceReload(ctx, ag.GetName()); reloadErr != nil {
					if errors.Is(reloadErr, agent.ErrAgentChanged) {
						return nil, status.Errorf(codes.Aborted, "failed to reload agent from file: %v", reloadErr)
					}
					return nil, status.Errorf(codes.Internal, "failed to reload agent from file: %v", reloadErr)
				}
				refreshed, _, err = s.getAgent(resolvedID)
				if err != nil {
					return nil, status.Errorf(codes.Internal, "failed to retrieve reloaded agent: %v", err)
				}
				if refreshed == ag {
					// If the server and registry disagreed on the agent GUID,
					// the callback may have registered the rebuilt agent under
					// a different key (its registry GUID or name). Reconcile it
					// onto resolvedID so the duplicate entry does not linger.
					var extraKey string
					var candidate *agent.Agent
					s.mu.RLock()
					for k, v := range s.agents {
						if k != resolvedID && v != ag && v != nil && v.GetName() == ag.GetName() && beforeKeys[k] != v {
							extraKey = k
							candidate = v
							break
						}
					}
					s.mu.RUnlock()
					if candidate != nil {
						candidate.SetID(resolvedID)
						if updateErr := s.UpdateAgent(resolvedID, candidate); updateErr != nil {
							return nil, status.Errorf(codes.Internal, "failed to update reloaded agent: %v", updateErr)
						}
						s.mu.Lock()
						delete(s.agents, extraKey)
						if s.agentStates != nil {
							delete(s.agentStates, extraKey)
						}
						s.mu.Unlock()
						refreshed = candidate
					} else {
						if previousConfig != nil {
							s.registry.RegisterConfig(previousConfig)
						}
						return nil, status.Errorf(codes.Internal, "reload callback did not replace agent %q", resolvedID)
					}
				}
			} else {
				return nil, status.Errorf(codes.FailedPrecondition, "agent %q has no registry runtime or reload callback", resolvedID)
			}
			newConfig = s.registry.GetConfig(refreshed.GetName())
			if newConfig == nil {
				return nil, status.Errorf(codes.Internal, "reloaded agent %q has no config", refreshed.GetName())
			}
			ag = refreshed
		} else {
			return nil, status.Error(codes.FailedPrecondition, "reload_from_file requires an agent registry; no registry configured")
		}
	} else if req.Config != nil {
		newConfig = req.Config

		// Validate the new config
		if err := agent.ValidateAgentConfig(newConfig); err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "invalid agent config: %v", err)
		}

		// Ensure nested config fields have defaults to prevent nil pointer dereferences.
		ensureConfigDefaults(newConfig)

		// If registry is available, use it for proper rebuild
		if s.registry != nil {
			s.registry.RegisterConfig(newConfig)

			// Remove the existing agent from the registry's runtime map so
			// CreateAgent does not fail with "already running". This only
			// clears the in-memory entry; database records are preserved.
			s.registry.RemoveAgentRuntime(newConfig.Name)

			newAgent, createErr := s.registry.CreateAgent(ctx, newConfig.Name)
			if createErr != nil {
				return nil, status.Errorf(codes.Internal, "failed to rebuild agent: %v", createErr)
			}

			// Set the same ID for consistency
			newAgent.SetID(resolvedID)

			if updateErr := s.UpdateAgent(resolvedID, newAgent); updateErr != nil {
				return nil, status.Errorf(codes.Internal, "failed to update agent: %v", updateErr)
			}

			ag = newAgent
		} else {
			// Simple reload without registry: create new agent with updated opts
			newAgent := agent.NewAgent(nil, nil, s.directAgentOptions(newConfig)...)
			newAgent.SetID(resolvedID)

			if updateErr := s.UpdateAgent(resolvedID, newAgent); updateErr != nil {
				return nil, status.Errorf(codes.Internal, "failed to update agent: %v", updateErr)
			}

			ag = newAgent
		}
	} else {
		return nil, status.Error(codes.InvalidArgument, "either config or reload_from_file must be specified")
	}

	// Update state tracking and snapshot under lock
	now := time.Now()
	s.mu.Lock()
	states := s.getOrInitAgentStates()
	state, exists := states[resolvedID]
	if exists {
		state.UpdatedAt = now
		if newConfig != nil {
			state.Config = newConfig
		}
	} else {
		state = &agentState{
			ID:        resolvedID,
			Name:      ag.GetName(),
			Status:    "running",
			CreatedAt: now,
			UpdatedAt: now,
			Config:    newConfig,
		}
		states[resolvedID] = state
	}
	snap := state.snapshot()
	s.mu.Unlock()

	if s.logger != nil {
		s.logger.Info("Agent reloaded",
			zap.String("agent_id", resolvedID),
			zap.String("name", ag.GetName()),
			zap.Bool("from_file", req.ReloadFromFile))
	}

	return s.buildAgentInfo(ag, resolvedID, &snap), nil
}

// SetAgentConfig records the proto configuration an agent was built from,
// so GetAgent and ListAgents can return it. Agents created through
// CreateAgentFromConfig and ReloadAgent record theirs on the way in; agents
// the host loads itself (looms serve at startup and on hot-reload) call this
// after AddAgent, or GetAgent returns them with no config, which is what
// left the LongMemEval runner cloning a template instead of the named agent.
func (s *MultiAgentServer) SetAgentConfig(agentID string, cfg *loomv1.AgentConfig) {
	if cfg == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	states := s.getOrInitAgentStates()
	now := time.Now()
	if st, ok := states[agentID]; ok {
		st.Config = cfg
		st.UpdatedAt = now
		return
	}
	name := cfg.GetName()
	if ag, ok := s.agents[agentID]; ok && ag != nil {
		name = ag.GetName()
	}
	states[agentID] = &agentState{
		ID:        agentID,
		Name:      name,
		Status:    "running",
		CreatedAt: now,
		UpdatedAt: now,
		Config:    cfg,
	}
}

func (s *MultiAgentServer) directAgentOptions(config *loomv1.AgentConfig) []agent.Option {
	opts := directAgentOptions(config)
	s.mu.RLock()
	recorder := s.trajectoryRecorder
	s.mu.RUnlock()
	if recorder != nil && s.sessionStore != nil {
		// Native stream identity is derived from persisted session rows.
		// Direct agents need the same session store as the server to record.
		opts = append(opts, agent.WithMemory(agent.NewMemoryWithStore(s.sessionStore)))
	}
	return append(opts, agent.WithTrajectoryRecorder(recorder))
}
