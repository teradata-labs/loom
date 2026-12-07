// Copyright © 2026 Teradata Corporation - All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/teradata-labs/loom/pkg/config"
	"github.com/teradata-labs/loom/pkg/session"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"github.com/teradata-labs/loom/pkg/validation"
	"gopkg.in/yaml.v3"
)

// SkillWriteHook is invoked after a skill YAML is successfully written
// to disk by create_skill or update_skill. Used by cmd/looms/cmd_serve.go
// to trigger Registry.ReloadAllSkillRouters so the new/changed skill
// becomes routable without a server restart.
//
// The hook receives the bare skill name (no .yaml extension) and the
// absolute path of the written YAML. Errors are logged by the caller;
// a hook failure does not roll back the write.
type SkillWriteHook func(skillName, filePath string)

// AgentManagementToolOption configures an AgentManagementTool. Functional
// options keep the zero-arg constructor working for existing callers
// while letting cmd_serve.go inject side-effect handlers.
type AgentManagementToolOption func(*AgentManagementTool)

// WithSkillWriteHook installs a callback fired after a successful skill
// write (create_skill or update_skill). When unset, writes complete
// silently — same behavior as before this option existed.
func WithSkillWriteHook(hook SkillWriteHook) AgentManagementToolOption {
	return func(t *AgentManagementTool) {
		t.skillWriteHook = hook
	}
}

// AgentManagementTool provides agent and workflow YAML management with validation.
// This tool is designed for meta-agents like weaver that create and manage agent/workflow configurations.
type AgentManagementTool struct {
	// skillWriteHook fires after create_skill / update_skill writes
	// succeed. nil means "no-op", which is the default zero-value
	// behavior. The cmd/looms/cmd_serve.go wiring sets this to a
	// closure that calls Registry.ReloadAllSkillRouters so weaver-
	// authored skills become routable without a server restart.
	skillWriteHook SkillWriteHook

	// beforeWrite, when not nil, runs in a write action after every check
	// and immediately before the write, with the path of the file. A test
	// sets it to change the folder in that window. Nothing else sets it,
	// and there is no option for it, so outside a test it is nil and the
	// write actions do not call it.
	beforeWrite func(path string)
}

// K8sStyleAgentConfig represents the K8s-style agent YAML format.
// This is a local copy to avoid import cycle with pkg/agent.
type K8sStyleAgentConfig struct {
	APIVersion string                 `yaml:"apiVersion" json:"apiVersion"`
	Kind       string                 `yaml:"kind" json:"kind"`
	Metadata   map[string]interface{} `yaml:"metadata" json:"metadata"`
	Spec       map[string]interface{} `yaml:"spec" json:"spec"`
}

// WorkflowConfig represents the K8s-style workflow YAML format.
// This is a local copy to avoid import cycle with pkg/orchestration.
type WorkflowConfig struct {
	APIVersion string                 `yaml:"apiVersion" json:"apiVersion"`
	Kind       string                 `yaml:"kind" json:"kind"`
	Metadata   map[string]interface{} `yaml:"metadata" json:"metadata"`
	Spec       map[string]interface{} `yaml:"spec" json:"spec"`
	Schedule   map[string]interface{} `yaml:"schedule,omitempty" json:"schedule,omitempty"`
}

// NewAgentManagementTool creates a new agent management tool.
//
// Options:
//   - WithSkillWriteHook: install a callback fired after a successful
//     skill YAML write. Used by cmd/looms/cmd_serve.go to trigger
//     Registry.ReloadAllSkillRouters so weaver-authored skills become
//     routable without a server restart.
func NewAgentManagementTool(opts ...AgentManagementToolOption) *AgentManagementTool {
	t := &AgentManagementTool{}
	for _, opt := range opts {
		opt(t)
	}
	return t
}

func (t *AgentManagementTool) Name() string {
	return "agent_management"
}

func (t *AgentManagementTool) Backend() string {
	return "" // Backend-agnostic
}

// Description returns the tool description.
// Deprecated: Description loaded from PromptRegistry (prompts/tools/agent_management.yaml).
// This fallback is used only when prompts are not configured.
func (t *AgentManagementTool) Description() string {
	return `Manages agent and workflow YAML configurations with automatic validation.

Use this tool to:
- Create new agent or workflow YAML files
- Update existing configurations
- Read agent/workflow definitions
- List all agents or workflows
- Validate YAML before writing
- Delete configurations

All files are written to $LOOM_DATA_DIR/agents/ or $LOOM_DATA_DIR/workflows/ (defaults to ~/.loom) and automatically validated.
Validation errors are returned immediately with actionable fixes.

This tool is intended for meta-agents that generate configurations (like weaver).`
}

func (t *AgentManagementTool) InputSchema() *shuttle.JSONSchema {
	// Union schema covering every action variant. The LLM needs to see
	// each action-specific parameter documented or it can't reliably
	// construct calls — Bedrock-side schema-aware sampling especially
	// benefits from explicit property declarations. Discriminator pattern:
	// `action` decides which other properties are meaningful per call.
	return &shuttle.JSONSchema{
		Type:        "object",
		Description: "Parameters for agent/workflow/skill management. Supports structured creation (create_agent / create_workflow / create_skill with a config object), structured update, simple read/list/validate/delete with a type filter, preset + template scaffolding (presets / apply_preset / templates / apply_template), and discover for pattern config introspection.",
		Properties: map[string]*shuttle.JSONSchema{
			"action": shuttle.NewStringSchema("Operation to perform").
				WithEnum(
					"create_agent", "create_workflow", "create_skill",
					"update_agent", "update_workflow", "update_skill",
					"read", "list", "validate", "delete",
					"presets", "apply_preset",
					"templates", "apply_template",
				),

			// Discriminator-dependent fields. Specific actions require
			// specific subsets; the handler validates per-action.
			"config": shuttle.NewObjectSchema(
				"Structured agent / workflow / skill config (for create_*, update_*).",
				map[string]*shuttle.JSONSchema{},
				nil,
			),
			"name": shuttle.NewStringSchema(
				"Resource name (for read, list, validate, delete, update_*, apply_preset, apply_template). One plain file name: no '/' or '\\', not '.' or '..'; ':' is allowed.",
			),
			"type": shuttle.NewStringSchema(
				"Resource kind for read/list/validate/delete: 'agent', 'workflow', or 'skill'.",
			).WithEnum("agent", "workflow", "skill"),

			// apply_preset-specific.
			"preset": shuttle.NewStringSchema(
				"Preset id for apply_preset. One of: personal_assistant, research_analyst, teradata_analyst, creative_writer, ui_specialist, task_automator, quick_chat, coordinator.",
			).WithEnum(
				"personal_assistant", "research_analyst", "teradata_analyst",
				"creative_writer", "ui_specialist", "task_automator",
				"quick_chat", "coordinator",
			),
			"system_prompt": shuttle.NewStringSchema(
				"Direct task-oriented system prompt for the agent being created. Required for apply_preset.",
			),

			// apply_template-specific.
			"workflow_name": shuttle.NewStringSchema(
				"Workflow name for apply_template. Optional; defaults to the template id.",
			),
			"agent_name_overrides": shuttle.NewObjectSchema(
				"Optional map of slot index (as string) → custom agent name for apply_template.",
				map[string]*shuttle.JSONSchema{},
				nil,
			),
			"active_provider": shuttle.NewStringSchema(
				"Optional named-pool LLM provider to assign on every created agent (apply_preset / apply_template).",
			),
		},
		Required: []string{"action"},
	}
}

func (t *AgentManagementTool) Execute(ctx context.Context, params map[string]interface{}) (*shuttle.Result, error) {
	start := time.Now()

	// SECURITY: Restrict this tool to weaver and guide agents only
	agentID := session.AgentIDFromContext(ctx)
	if agentID != "weaver" && agentID != "guide" {
		return &shuttle.Result{
			Success: false,
			Error: &shuttle.Error{
				Code:    "UNAUTHORIZED",
				Message: "This tool is restricted to the weaver and guide meta-agents only",
			},
			ExecutionTimeMs: time.Since(start).Milliseconds(),
		}, nil
	}

	// Extract parameters
	action, ok := params["action"].(string)
	if !ok || action == "" {
		return &shuttle.Result{
			Success: false,
			Error: &shuttle.Error{
				Code:    "INVALID_PARAMS",
				Message: "action parameter is required",
			},
			ExecutionTimeMs: time.Since(start).Milliseconds(),
		}, nil
	}

	// SECURITY: Guide agent is READ-ONLY (can only list, read, presets, templates)
	if agentID == "guide" && action != "list" && action != "read" && action != "presets" && action != "templates" {
		return &shuttle.Result{
			Success: false,
			Error: &shuttle.Error{
				Code:    "UNAUTHORIZED",
				Message: fmt.Sprintf("Guide agent is read-only. Only 'list', 'read', 'presets', 'templates' actions are allowed, not '%s'", action),
			},
			ExecutionTimeMs: time.Since(start).Milliseconds(),
		}, nil
	}

	// Route to appropriate handler based on action
	switch action {
	case "create_agent":
		return t.executeCreateAgent(ctx, params, start)
	case "create_workflow":
		return t.executeCreateWorkflow(ctx, params, start)
	case "create_skill":
		return t.executeCreateSkill(ctx, params, start)
	case "presets":
		return t.executePresets(start)
	case "apply_preset":
		return t.executeApplyPreset(params, start)
	case "templates":
		return t.executeTemplates(start)
	case "apply_template":
		return t.executeApplyTemplate(params, start)
	case "update_agent":
		return t.executeUpdateAgent(ctx, params, start)
	case "update_workflow":
		return t.executeUpdateWorkflow(ctx, params, start)
	case "update_skill":
		return t.executeUpdateSkill(ctx, params, start)
	case "read", "list", "validate", "delete":
		// These actions require "type" parameter for backward compatibility
		configType, ok := params["type"].(string)
		if !ok || configType == "" {
			return &shuttle.Result{
				Success: false,
				Error: &shuttle.Error{
					Code:    "INVALID_PARAMS",
					Message: "type parameter is required for this action (must be 'agent' or 'workflow')",
				},
				ExecutionTimeMs: time.Since(start).Milliseconds(),
			}, nil
		}

		// Validate type
		if configType != "agent" && configType != "workflow" && configType != "skill" {
			return &shuttle.Result{
				Success: false,
				Error: &shuttle.Error{
					Code:    "INVALID_PARAMS",
					Message: fmt.Sprintf("invalid type: %s (must be 'agent', 'workflow', or 'skill')", configType),
				},
				ExecutionTimeMs: time.Since(start).Milliseconds(),
			}, nil
		}

		// Route to legacy handlers
		switch action {
		case "read":
			return t.executeRead(ctx, configType, params, start)
		case "list":
			return t.executeList(ctx, configType, params, start)
		case "validate":
			return t.executeValidate(ctx, configType, params, start)
		case "delete":
			return t.executeDelete(ctx, configType, params, start)
		}
	default:
		return &shuttle.Result{
			Success: false,
			Error: &shuttle.Error{
				Code:    "INVALID_ACTION",
				Message: fmt.Sprintf("unknown action: %s (must be create_agent, create_workflow, update_agent, update_workflow, read, list, validate, or delete)", action),
			},
			ExecutionTimeMs: time.Since(start).Milliseconds(),
		}, nil
	}

	// Should never reach here
	return &shuttle.Result{
		Success: false,
		Error: &shuttle.Error{
			Code:    "INTERNAL_ERROR",
			Message: "internal routing error",
		},
		ExecutionTimeMs: time.Since(start).Milliseconds(),
	}, nil
}

// executeCreateAgent creates a new agent using structured JSON config.
func (t *AgentManagementTool) executeCreateAgent(ctx context.Context, params map[string]interface{}, start time.Time) (*shuttle.Result, error) {
	// Extract config object
	configObj, ok := params["config"]
	if !ok {
		return &shuttle.Result{
			Success: false,
			Error: &shuttle.Error{
				Code:    "INVALID_PARAMS",
				Message: "config parameter is required for create_agent action",
			},
			ExecutionTimeMs: time.Since(start).Milliseconds(),
		}, nil
	}

	// Convert to YAML using the structured config
	yamlContent, agentName, err := t.convertStructuredAgentToYAML(configObj)
	if err != nil {
		return &shuttle.Result{
			Success: false,
			Error: &shuttle.Error{
				Code:    "CONVERSION_ERROR",
				Message: fmt.Sprintf("failed to convert config to YAML: %v", err),
			},
			ExecutionTimeMs: time.Since(start).Milliseconds(),
		}, nil
	}

	// Write to file
	return t.writeAgentFile(agentName, yamlContent, false, start)
}

// executeCreateWorkflow creates a new workflow using structured JSON config.
func (t *AgentManagementTool) executeCreateWorkflow(ctx context.Context, params map[string]interface{}, start time.Time) (*shuttle.Result, error) {
	// Extract config object
	configObj, ok := params["config"]
	if !ok {
		return &shuttle.Result{
			Success: false,
			Error: &shuttle.Error{
				Code:    "INVALID_PARAMS",
				Message: "config parameter is required for create_workflow action",
			},
			ExecutionTimeMs: time.Since(start).Milliseconds(),
		}, nil
	}

	// Convert to YAML
	yamlContent, workflowName, err := t.convertStructuredWorkflowToYAML(configObj)
	if err != nil {
		return &shuttle.Result{
			Success: false,
			Error: &shuttle.Error{
				Code:    "CONVERSION_ERROR",
				Message: fmt.Sprintf("failed to convert config to YAML: %v", err),
			},
			ExecutionTimeMs: time.Since(start).Milliseconds(),
		}, nil
	}

	// Perform semantic validation on workflow spec
	if configMap, ok := configObj.(map[string]interface{}); ok {
		if spec, ok := configMap["spec"].(map[string]interface{}); ok {
			// Validate workflow agent field (role vs agent_id)
			if validationErr := validateWorkflowAgentField(spec); validationErr != nil {
				return &shuttle.Result{
					Success:         false,
					Error:           validationErr,
					ExecutionTimeMs: time.Since(start).Milliseconds(),
				}, nil
			}

			// Validate agent references exist
			if validationErr := validateAgentReferences(spec); validationErr != nil {
				return &shuttle.Result{
					Success:         false,
					Error:           validationErr,
					ExecutionTimeMs: time.Since(start).Milliseconds(),
				}, nil
			}
		}
	}

	// Write to file
	return t.writeWorkflowFile(workflowName, yamlContent, false, start)
}

// executeUpdateAgent updates an existing agent using structured JSON config.
func (t *AgentManagementTool) executeUpdateAgent(ctx context.Context, params map[string]interface{}, start time.Time) (*shuttle.Result, error) {
	// Extract name
	name, ok := params["name"].(string)
	if !ok || name == "" {
		return &shuttle.Result{
			Success: false,
			Error: &shuttle.Error{
				Code:    "INVALID_PARAMS",
				Message: "name parameter is required for update_agent action",
			},
			ExecutionTimeMs: time.Since(start).Milliseconds(),
		}, nil
	}

	// Extract config object
	configObj, ok := params["config"]
	if !ok {
		return &shuttle.Result{
			Success: false,
			Error: &shuttle.Error{
				Code:    "INVALID_PARAMS",
				Message: "config parameter is required for update_agent action",
			},
			ExecutionTimeMs: time.Since(start).Milliseconds(),
		}, nil
	}

	// Convert to YAML
	yamlContent, configName, err := t.convertStructuredAgentToYAML(configObj)
	if err != nil {
		return &shuttle.Result{
			Success: false,
			Error: &shuttle.Error{
				Code:    "CONVERSION_ERROR",
				Message: fmt.Sprintf("failed to convert config to YAML: %v", err),
			},
			ExecutionTimeMs: time.Since(start).Milliseconds(),
		}, nil
	}
	// The name inside the config is the name the registry loads the agent
	// under, so it takes the name rule too, although the file is named by
	// the name parameter.
	if perr := checkHostConfigName(configName); perr != nil {
		return invalidConfigName(fmt.Errorf("metadata.name: %w", perr), start), nil
	}

	// Write to file (update = true)
	return t.writeAgentFile(name, yamlContent, true, start)
}

// executeUpdateWorkflow updates an existing workflow using structured JSON config.
func (t *AgentManagementTool) executeUpdateWorkflow(ctx context.Context, params map[string]interface{}, start time.Time) (*shuttle.Result, error) {
	// Extract name
	name, ok := params["name"].(string)
	if !ok || name == "" {
		return &shuttle.Result{
			Success: false,
			Error: &shuttle.Error{
				Code:    "INVALID_PARAMS",
				Message: "name parameter is required for update_workflow action",
			},
			ExecutionTimeMs: time.Since(start).Milliseconds(),
		}, nil
	}

	// Extract config object
	configObj, ok := params["config"]
	if !ok {
		return &shuttle.Result{
			Success: false,
			Error: &shuttle.Error{
				Code:    "INVALID_PARAMS",
				Message: "config parameter is required for update_workflow action",
			},
			ExecutionTimeMs: time.Since(start).Milliseconds(),
		}, nil
	}

	// Convert to YAML
	yamlContent, configName, err := t.convertStructuredWorkflowToYAML(configObj)
	if err != nil {
		return &shuttle.Result{
			Success: false,
			Error: &shuttle.Error{
				Code:    "CONVERSION_ERROR",
				Message: fmt.Sprintf("failed to convert config to YAML: %v", err),
			},
			ExecutionTimeMs: time.Since(start).Milliseconds(),
		}, nil
	}
	// As in update_agent: the name inside the config takes the name rule.
	if perr := checkHostConfigName(configName); perr != nil {
		return invalidConfigName(fmt.Errorf("metadata.name: %w", perr), start), nil
	}

	// Perform semantic validation on workflow spec
	if configMap, ok := configObj.(map[string]interface{}); ok {
		if spec, ok := configMap["spec"].(map[string]interface{}); ok {
			// Validate workflow agent field (role vs agent_id)
			if validationErr := validateWorkflowAgentField(spec); validationErr != nil {
				return &shuttle.Result{
					Success:         false,
					Error:           validationErr,
					ExecutionTimeMs: time.Since(start).Milliseconds(),
				}, nil
			}

			// Validate agent references exist
			if validationErr := validateAgentReferences(spec); validationErr != nil {
				return &shuttle.Result{
					Success:         false,
					Error:           validationErr,
					ExecutionTimeMs: time.Since(start).Milliseconds(),
				}, nil
			}
		}
	}

	// Write to file (update = true)
	return t.writeWorkflowFile(name, yamlContent, true, start)
}

// executeRead reads an agent or workflow configuration file.
func (t *AgentManagementTool) executeRead(ctx context.Context, configType string, params map[string]interface{}, start time.Time) (*shuttle.Result, error) {
	name, ok := params["name"].(string)
	if !ok || name == "" {
		return &shuttle.Result{
			Success: false,
			Error: &shuttle.Error{
				Code:    "INVALID_PARAMS",
				Message: "name parameter is required for read action",
			},
			ExecutionTimeMs: time.Since(start).Milliseconds(),
		}, nil
	}

	// Determine target directory
	var dir string
	if configType == "agent" {
		dir = config.GetLoomSubDir("agents")
	} else if configType == "skill" {
		dir = config.GetLoomSubDir("skills")
	} else {
		dir = config.GetLoomSubDir("workflows")
	}

	// Construct file path: name must be one plain file name in dir.
	filePath, perr := configPath(dir, name)
	if perr != nil {
		return invalidConfigName(perr, start), nil
	}

	// Read file - path validated and restricted to $LOOM_DATA_DIR/agents/, $LOOM_DATA_DIR/skills/, or $LOOM_DATA_DIR/workflows/
	content, err := os.ReadFile(filePath) // #nosec G304 -- Path is validated and sanitized above
	if err != nil {
		if os.IsNotExist(err) {
			return &shuttle.Result{
				Success: false,
				Error: &shuttle.Error{
					Code:    "FILE_NOT_FOUND",
					Message: fmt.Sprintf("%s not found: %s", configType, filePath),
				},
				ExecutionTimeMs: time.Since(start).Milliseconds(),
			}, nil
		}
		return &shuttle.Result{
			Success: false,
			Error: &shuttle.Error{
				Code:    "READ_ERROR",
				Message: fmt.Sprintf("failed to read file: %v", err),
			},
			ExecutionTimeMs: time.Since(start).Milliseconds(),
		}, nil
	}

	return &shuttle.Result{
		Success: true,
		Data: map[string]interface{}{
			"action":  "read",
			"type":    configType,
			"name":    name,
			"path":    filePath,
			"content": string(content),
		},
		ExecutionTimeMs: time.Since(start).Milliseconds(),
	}, nil
}

// executeList lists all agents or workflows.
func (t *AgentManagementTool) executeList(ctx context.Context, configType string, params map[string]interface{}, start time.Time) (*shuttle.Result, error) {
	// Determine target directory
	var dir string
	if configType == "agent" {
		dir = config.GetLoomSubDir("agents")
	} else if configType == "skill" {
		dir = config.GetLoomSubDir("skills")
	} else {
		dir = config.GetLoomSubDir("workflows")
	}

	// Read directory
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			// Directory doesn't exist yet - return empty list
			return &shuttle.Result{
				Success: true,
				Data: map[string]interface{}{
					"action": "list",
					"type":   configType,
					"count":  0,
					"files":  []map[string]interface{}{},
				},
				ExecutionTimeMs: time.Since(start).Milliseconds(),
			}, nil
		}
		return &shuttle.Result{
			Success: false,
			Error: &shuttle.Error{
				Code:    "READ_ERROR",
				Message: fmt.Sprintf("failed to read directory: %v", err),
			},
			ExecutionTimeMs: time.Since(start).Milliseconds(),
		}, nil
	}

	// Filter YAML files
	var files []map[string]interface{}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}

		name := entry.Name()
		if !strings.HasSuffix(name, ".yaml") && !strings.HasSuffix(name, ".yml") {
			continue
		}

		info, err := entry.Info()
		if err != nil {
			continue
		}

		files = append(files, map[string]interface{}{
			"name":     name,
			"size":     info.Size(),
			"modified": info.ModTime().Format(time.RFC3339),
		})
	}

	return &shuttle.Result{
		Success: true,
		Data: map[string]interface{}{
			"action": "list",
			"type":   configType,
			"count":  len(files),
			"files":  files,
		},
		ExecutionTimeMs: time.Since(start).Milliseconds(),
	}, nil
}

// executeValidate validates YAML content without writing to disk.
func (t *AgentManagementTool) executeValidate(ctx context.Context, configType string, params map[string]interface{}, start time.Time) (*shuttle.Result, error) {
	content, ok := params["content"].(string)
	if !ok || content == "" {
		return &shuttle.Result{
			Success: false,
			Error: &shuttle.Error{
				Code:    "INVALID_PARAMS",
				Message: "content parameter is required for validate action",
			},
			ExecutionTimeMs: time.Since(start).Milliseconds(),
		}, nil
	}

	// Validate YAML content
	validationResult := validation.ValidateYAMLContent(content, "")

	return &shuttle.Result{
		Success: validationResult.Valid,
		Data: map[string]interface{}{
			"action":     "validate",
			"type":       configType,
			"valid":      validationResult.Valid,
			"validation": validationResult.FormatForWeaver(),
			"errors":     validationResult.Errors,
			"warnings":   validationResult.Warnings,
		},
		ExecutionTimeMs: time.Since(start).Milliseconds(),
	}, nil
}

// executeDelete deletes an agent or workflow configuration file.
func (t *AgentManagementTool) executeDelete(ctx context.Context, configType string, params map[string]interface{}, start time.Time) (*shuttle.Result, error) {
	name, ok := params["name"].(string)
	if !ok || name == "" {
		return &shuttle.Result{
			Success: false,
			Error: &shuttle.Error{
				Code:    "INVALID_PARAMS",
				Message: "name parameter is required for delete action",
			},
			ExecutionTimeMs: time.Since(start).Milliseconds(),
		}, nil
	}

	// Determine target directory
	var dir string
	if configType == "agent" {
		dir = config.GetLoomSubDir("agents")
	} else if configType == "skill" {
		dir = config.GetLoomSubDir("skills")
	} else {
		dir = config.GetLoomSubDir("workflows")
	}

	// Construct file path: name must be one plain file name in dir.
	filePath, perr := configPath(dir, name)
	if perr != nil {
		return invalidConfigName(perr, start), nil
	}

	// Check if file exists
	if _, err := os.Stat(filePath); os.IsNotExist(err) {
		return &shuttle.Result{
			Success: false,
			Error: &shuttle.Error{
				Code:    "FILE_NOT_FOUND",
				Message: fmt.Sprintf("%s not found: %s", configType, filePath),
			},
			ExecutionTimeMs: time.Since(start).Milliseconds(),
		}, nil
	}

	// Delete file
	if err := os.Remove(filePath); err != nil {
		return &shuttle.Result{
			Success: false,
			Error: &shuttle.Error{
				Code:    "DELETE_ERROR",
				Message: fmt.Sprintf("failed to delete file: %v", err),
			},
			ExecutionTimeMs: time.Since(start).Milliseconds(),
		}, nil
	}

	return &shuttle.Result{
		Success: true,
		Data: map[string]interface{}{
			"action": "delete",
			"type":   configType,
			"name":   name,
			"path":   filePath,
		},
		ExecutionTimeMs: time.Since(start).Milliseconds(),
	}, nil
}

// autoInjectedOrSpecialTools are valid tool names the registry wires outside
// builtin.ByName (auto-injected, progressively disclosed, or discovery). Listed
// here so create/update tool validation doesn't false-flag them.
var autoInjectedOrSpecialTools = map[string]bool{
	"tool_search": true, "task_board": true, "graph_memory": true, "workspace": true,
	"query_tool_result": true, "recall": true, "manage_ephemeral_agents": true,
}

// declaredBuiltinTools extracts the builtin tool names from an agent spec,
// handling both shapes: a flat `tools: [a, b]` and `tools: {builtin: [a, b]}`.
func declaredBuiltinTools(spec map[string]interface{}) []string {
	raw, ok := spec["tools"]
	if !ok {
		return nil
	}
	asStrings := func(v interface{}) []string {
		list, ok := v.([]interface{})
		if !ok {
			return nil
		}
		var out []string
		for _, e := range list {
			if s, ok := e.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
		return out
	}
	switch tv := raw.(type) {
	case []interface{}:
		return asStrings(tv)
	case map[string]interface{}:
		return asStrings(tv["builtin"])
	}
	return nil
}

// unknownToolNames returns declared builtin tools that don't resolve to anything
// real: not a builtin, not an auto-injected/special name, and not an MCP
// `server:tool` reference. The registry silently drops such names at build time,
// so an agent declaring them (or, worse, a prompt that assumes them) ends up
// hallucinating a tool at runtime. Surfacing them at create/update time turns a
// silent footgun into an actionable error.
func unknownToolNames(spec map[string]interface{}) []string {
	valid := map[string]bool{}
	for _, n := range Names() {
		valid[n] = true
	}
	for _, n := range CommunicationToolNames() {
		valid[n] = true
	}
	for n := range autoInjectedOrSpecialTools {
		valid[n] = true
	}
	var unknown []string
	for _, t := range declaredBuiltinTools(spec) {
		if valid[t] || strings.Contains(t, ":") { // colon => MCP server:tool reference
			continue
		}
		unknown = append(unknown, t)
	}
	return unknown
}

// convertStructuredAgentToYAML converts a structured agent config (from JSON) to YAML format.
// Returns the YAML content and the agent name.
func (t *AgentManagementTool) convertStructuredAgentToYAML(configObj interface{}) (string, string, error) {
	// Marshal to JSON then unmarshal to our K8s-style struct
	// This ensures proper type conversion from map[string]interface{}
	jsonBytes, err := json.Marshal(configObj)
	if err != nil {
		return "", "", fmt.Errorf("failed to marshal config to JSON: %w", err)
	}

	var k8sConfig K8sStyleAgentConfig
	if err := json.Unmarshal(jsonBytes, &k8sConfig); err != nil {
		return "", "", fmt.Errorf("failed to unmarshal JSON to K8s config: %w", err)
	}

	// Validate required fields
	metadata, ok := k8sConfig.Metadata["name"].(string)
	if !ok || metadata == "" {
		return "", "", fmt.Errorf("metadata.name is required")
	}

	spec, ok := k8sConfig.Spec["system_prompt"].(string)
	if !ok || spec == "" {
		return "", "", fmt.Errorf("spec.system_prompt is required")
	}

	// Reject invented tool names before they reach disk. An unknown name is
	// silently dropped at build time, leaving the agent's prompt asking for a
	// capability it has no tool for — which makes it hallucinate a tool at
	// runtime (the exact supabase-query-generator failure mode).
	if unknown := unknownToolNames(k8sConfig.Spec); len(unknown) > 0 {
		return "", "", fmt.Errorf("unknown tool(s) %v: not a builtin, not tool_search, and not an MCP \"server:tool\" reference. Run tool_search to find real tool names (or use \"server:tool\" for MCP tools) — do not invent tools. Known builtins: %s",
			unknown, strings.Join(Names(), ", "))
	}

	// Set defaults
	if k8sConfig.APIVersion == "" {
		k8sConfig.APIVersion = "loom/v1"
	}
	if k8sConfig.Kind == "" {
		k8sConfig.Kind = "Agent"
	}

	// Set default version in metadata if not present
	if _, ok := k8sConfig.Metadata["version"]; !ok {
		k8sConfig.Metadata["version"] = "1.0.0"
	}

	// Convert to YAML
	yamlBytes, err := yaml.Marshal(&k8sConfig)
	if err != nil {
		return "", "", fmt.Errorf("failed to marshal to YAML: %w", err)
	}

	return string(yamlBytes), metadata, nil
}

// convertStructuredWorkflowToYAML converts a structured workflow config (from JSON) to YAML format.
// Returns the YAML content and the workflow name.
func (t *AgentManagementTool) convertStructuredWorkflowToYAML(configObj interface{}) (string, string, error) {
	// Marshal to JSON then unmarshal to workflow config struct
	jsonBytes, err := json.Marshal(configObj)
	if err != nil {
		return "", "", fmt.Errorf("failed to marshal config to JSON: %w", err)
	}

	var workflowConfig WorkflowConfig
	if err := json.Unmarshal(jsonBytes, &workflowConfig); err != nil {
		return "", "", fmt.Errorf("failed to unmarshal JSON to workflow config: %w", err)
	}

	// Validate required fields
	name, ok := workflowConfig.Metadata["name"].(string)
	if !ok || name == "" {
		return "", "", fmt.Errorf("metadata.name is required")
	}
	if len(workflowConfig.Spec) == 0 {
		return "", "", fmt.Errorf("spec is required")
	}
	patternType, ok := workflowConfig.Spec["type"].(string)
	if !ok || patternType == "" {
		return "", "", fmt.Errorf("spec.type is required")
	}

	// Set defaults
	if workflowConfig.APIVersion == "" {
		workflowConfig.APIVersion = "loom/v1"
	}
	if workflowConfig.Kind == "" {
		workflowConfig.Kind = "Workflow"
	}

	// Set default version in metadata if not present
	if _, ok := workflowConfig.Metadata["version"]; !ok {
		workflowConfig.Metadata["version"] = "1.0.0"
	}

	// Convert to YAML
	yamlBytes, err := yaml.Marshal(&workflowConfig)
	if err != nil {
		return "", "", fmt.Errorf("failed to marshal to YAML: %w", err)
	}

	return string(yamlBytes), name, nil
}

// writeAgentFile writes an agent YAML file (for create or update).
func (t *AgentManagementTool) writeAgentFile(name, yamlContent string, isUpdate bool, start time.Time) (*shuttle.Result, error) {
	// Validate YAML content
	validationResult := validation.ValidateYAMLContent(yamlContent, "")

	if !validationResult.Valid {
		return &shuttle.Result{
			Success: false,
			Error: &shuttle.Error{
				Code:    "VALIDATION_ERROR",
				Message: "YAML validation failed",
			},
			Data: map[string]interface{}{
				"validation": validationResult.FormatForWeaver(),
				"errors":     validationResult.Errors,
				"warnings":   validationResult.Warnings,
			},
			ExecutionTimeMs: time.Since(start).Milliseconds(),
		}, nil
	}

	// Determine target directory
	dir := config.GetLoomSubDir("agents")

	// Construct file path: name must be one plain file name in dir, and
	// not a link to a file outside dir. The check is before MkdirAll, so a
	// refused name makes no folder.
	file, perr := configWriteFile(dir, name)
	if perr != nil {
		return invalidConfigName(perr, start), nil
	}
	filePath := file.path

	// Ensure directory exists
	// nosec G301 - Directory permissions 0750 (owner: rwx, group: r-x, other: none)
	if err := os.MkdirAll(dir, 0750); err != nil {
		return &shuttle.Result{
			Success: false,
			Error: &shuttle.Error{
				Code:    "DIRECTORY_ERROR",
				Message: fmt.Sprintf("failed to create directory: %v", err),
			},
			ExecutionTimeMs: time.Since(start).Milliseconds(),
		}, nil
	}

	// Check if file exists (for create vs update)
	_, err := os.Stat(filePath)
	fileExists := err == nil

	if !isUpdate && fileExists {
		return &shuttle.Result{
			Success: false,
			Error: &shuttle.Error{
				Code:       "FILE_EXISTS",
				Message:    fmt.Sprintf("agent already exists: %s", filePath),
				Suggestion: "Use 'update_agent' action to modify existing files, or choose a different name",
			},
			ExecutionTimeMs: time.Since(start).Milliseconds(),
		}, nil
	}

	if isUpdate && !fileExists {
		return &shuttle.Result{
			Success: false,
			Error: &shuttle.Error{
				Code:       "FILE_NOT_FOUND",
				Message:    fmt.Sprintf("agent not found: %s", filePath),
				Suggestion: "Use 'create_agent' action to create new files, or check the name",
			},
			ExecutionTimeMs: time.Since(start).Milliseconds(),
		}, nil
	}

	// Write the file (0600 = owner: rw only) through an os.Root on dir
	// (configFile.write), so a symbolic link put at the path after the
	// checks cannot take the write out of dir. configFile.writeOn states
	// the limits.
	if t.beforeWrite != nil {
		t.beforeWrite(filePath)
	}
	if err := file.write([]byte(yamlContent)); err != nil {
		return &shuttle.Result{
			Success: false,
			Error: &shuttle.Error{
				Code:    "WRITE_ERROR",
				Message: fmt.Sprintf("failed to write file: %v", err),
			},
			ExecutionTimeMs: time.Since(start).Milliseconds(),
		}, nil
	}

	action := "create_agent"
	if isUpdate {
		action = "update_agent"
	}

	return &shuttle.Result{
		Success: true,
		Data: map[string]interface{}{
			"action":     action,
			"name":       name,
			"path":       filePath,
			"validation": "✅ Agent validation passed",
			"warnings":   validationResult.Warnings,
		},
		ExecutionTimeMs: time.Since(start).Milliseconds(),
	}, nil
}

// writeWorkflowFile writes a workflow YAML file (for create or update).
func (t *AgentManagementTool) writeWorkflowFile(name, yamlContent string, isUpdate bool, start time.Time) (*shuttle.Result, error) {
	// Validate YAML content
	validationResult := validation.ValidateYAMLContent(yamlContent, "")

	if !validationResult.Valid {
		return &shuttle.Result{
			Success: false,
			Error: &shuttle.Error{
				Code:    "VALIDATION_ERROR",
				Message: "YAML validation failed",
			},
			Data: map[string]interface{}{
				"validation": validationResult.FormatForWeaver(),
				"errors":     validationResult.Errors,
				"warnings":   validationResult.Warnings,
			},
			ExecutionTimeMs: time.Since(start).Milliseconds(),
		}, nil
	}

	// Determine target directory
	dir := config.GetLoomSubDir("workflows")

	// Construct file path: name must be one plain file name in dir, and
	// not a link to a file outside dir. The check is before MkdirAll, so a
	// refused name makes no folder.
	file, perr := configWriteFile(dir, name)
	if perr != nil {
		return invalidConfigName(perr, start), nil
	}
	filePath := file.path

	// Ensure directory exists
	// nosec G301 - Directory permissions 0750 (owner: rwx, group: r-x, other: none)
	if err := os.MkdirAll(dir, 0750); err != nil {
		return &shuttle.Result{
			Success: false,
			Error: &shuttle.Error{
				Code:    "DIRECTORY_ERROR",
				Message: fmt.Sprintf("failed to create directory: %v", err),
			},
			ExecutionTimeMs: time.Since(start).Milliseconds(),
		}, nil
	}

	// Check if file exists (for create vs update)
	_, err := os.Stat(filePath)
	fileExists := err == nil

	if !isUpdate && fileExists {
		return workflowExists(filePath, start), nil
	}

	if isUpdate && !fileExists {
		return &shuttle.Result{
			Success: false,
			Error: &shuttle.Error{
				Code:       "FILE_NOT_FOUND",
				Message:    fmt.Sprintf("workflow not found: %s", filePath),
				Suggestion: "Use 'create_workflow' action to create new files, or check the name",
			},
			ExecutionTimeMs: time.Since(start).Milliseconds(),
		}, nil
	}

	// Write the file (0600 = owner: rw only) through an os.Root on dir
	// (configFile.write), so a symbolic link put at the path after the
	// checks cannot take the write out of dir. configFile.writeOn states
	// the limits.
	if t.beforeWrite != nil {
		t.beforeWrite(filePath)
	}
	if err := file.write([]byte(yamlContent)); err != nil {
		return &shuttle.Result{
			Success: false,
			Error: &shuttle.Error{
				Code:    "WRITE_ERROR",
				Message: fmt.Sprintf("failed to write file: %v", err),
			},
			ExecutionTimeMs: time.Since(start).Milliseconds(),
		}, nil
	}

	action := "create_workflow"
	if isUpdate {
		action = "update_workflow"
	}

	return &shuttle.Result{
		Success: true,
		Data: map[string]interface{}{
			"action":     action,
			"name":       name,
			"path":       filePath,
			"validation": "✅ Workflow validation passed",
			"warnings":   validationResult.Warnings,
		},
		ExecutionTimeMs: time.Since(start).Milliseconds(),
	}, nil
}

// workflowExists is the FILE_EXISTS result of a create for a workflow file
// that is already there. writeWorkflowFile and apply_template (before it
// writes its agents) return it.
func workflowExists(filePath string, start time.Time) *shuttle.Result {
	return &shuttle.Result{
		Success: false,
		Error: &shuttle.Error{
			Code:       "FILE_EXISTS",
			Message:    fmt.Sprintf("workflow already exists: %s", filePath),
			Suggestion: "Use 'update_workflow' action to modify existing files, or choose a different name",
		},
		ExecutionTimeMs: time.Since(start).Milliseconds(),
	}
}
