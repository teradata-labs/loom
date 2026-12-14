// Copyright © 2026 Teradata Corporation - All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package agent

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/decision"
	"github.com/teradata-labs/loom/pkg/failurerecovery"
	"github.com/teradata-labs/loom/pkg/llm"
	"github.com/teradata-labs/loom/pkg/llm/vercelgateway"
	"github.com/teradata-labs/loom/pkg/skills"
	"go.uber.org/zap"
	"gopkg.in/yaml.v3"
)

// safeInt32 safely converts an int to int32 with bounds checking.
// Returns an error if the value is outside the int32 range.
func safeInt32(val int, fieldName string) (int32, error) {
	if val > math.MaxInt32 {
		return 0, fmt.Errorf("%s value %d exceeds maximum int32 value (%d)", fieldName, val, math.MaxInt32)
	}
	if val < math.MinInt32 {
		return 0, fmt.Errorf("%s value %d is below minimum int32 value (%d)", fieldName, val, math.MinInt32)
	}
	return int32(val), nil
}

// copyInt64Ptr returns a fresh pointer holding the same value, or nil for nil.
// Used for optional scalar fields so the YAML struct and the proto message never
// share the same backing int64.
func copyInt64Ptr(val *int64) *int64 {
	if val == nil {
		return nil
	}
	v := *val
	return &v
}

// convertLLMConfigYAMLToProto converts a LLMConfigYAML pointer to a proto LLMConfig.
// Returns (nil, nil) if the input is nil, allowing callers to distinguish "not configured"
// from "configured with values". This is used for role-specific LLM configs (judge, orchestrator, etc.)
// where nil means "fall back to the main LLM".
func convertLLMConfigYAMLToProto(y *LLMConfigYAML) (*loomv1.LLMConfig, error) {
	if y == nil {
		return nil, nil
	}
	maxTokens, err := safeInt32(y.MaxTokens, "LLM.MaxTokens")
	if err != nil {
		return nil, err
	}
	topK, err := safeInt32(y.TopK, "LLM.TopK")
	if err != nil {
		return nil, err
	}
	maxContextTokens, err := safeInt32(y.MaxContextTokens, "LLM.MaxContextTokens")
	if err != nil {
		return nil, err
	}
	reservedOutputTokens, err := safeInt32(y.ReservedOutputTokens, "LLM.ReservedOutputTokens")
	if err != nil {
		return nil, err
	}
	maxModelContextTokens, err := safeInt32(y.MaxModelContextTokens, "LLM.MaxModelContextTokens")
	if err != nil {
		return nil, err
	}
	var rateLimit *loomv1.LLMRateLimitConfig
	if y.RateLimit != nil {
		rateLimit = &loomv1.LLMRateLimitConfig{
			Disabled:            y.RateLimit.Disabled,
			RequestsPerSecond:   y.RateLimit.RequestsPerSecond,
			TokensPerMinute:     y.RateLimit.TokensPerMinute,
			BurstCapacity:       y.RateLimit.BurstCapacity,
			MinDelayMs:          y.RateLimit.MinDelayMs,
			MaxRetries:          y.RateLimit.MaxRetries,
			RetryBackoffMs:      y.RateLimit.RetryBackoffMs,
			QueueTimeoutSeconds: y.RateLimit.QueueTimeoutSeconds,
		}
	}
	return &loomv1.LLMConfig{
		// Aliases ("vercel") become canonical names at load, so limiter keys,
		// the catalog namespace and span attributes never see an alias.
		Provider:              llm.NormalizeProviderName(y.Provider),
		Model:                 y.Model,
		Temperature:           float32(y.Temperature),
		MaxTokens:             maxTokens,
		StopSequences:         y.StopSequences,
		TopP:                  float32(y.TopP),
		TopK:                  topK,
		MaxContextTokens:      maxContextTokens,
		ReservedOutputTokens:  reservedOutputTokens,
		MaxModelContextTokens: maxModelContextTokens,
		RateLimit:             rateLimit,
		Seed:                  copyInt64Ptr(y.Seed),
		GatewayRouting:        gatewayRoutingYAMLToProto(y.GatewayRouting),
	}, nil
}

// convertProtoToLLMConfigYAML converts a proto LLMConfig to a LLMConfigYAML pointer.
// Returns nil if the input is nil or has no provider set.
func convertProtoToLLMConfigYAML(pb *loomv1.LLMConfig) *LLMConfigYAML {
	if pb == nil || pb.Provider == "" {
		return nil
	}
	return &LLMConfigYAML{
		Provider:              pb.Provider,
		Model:                 pb.Model,
		Temperature:           float64(pb.Temperature),
		MaxTokens:             int(pb.MaxTokens),
		StopSequences:         pb.StopSequences,
		TopP:                  float64(pb.TopP),
		TopK:                  int(pb.TopK),
		MaxContextTokens:      int(pb.MaxContextTokens),
		ReservedOutputTokens:  int(pb.ReservedOutputTokens),
		MaxModelContextTokens: int(pb.MaxModelContextTokens),
		RateLimit:             rateLimitProtoToYAML(pb.RateLimit),
		Seed:                  copyInt64Ptr(pb.Seed),
		GatewayRouting:        gatewayRoutingProtoToYAML(pb.GatewayRouting),
	}
}

// DecisionConfigYAML mirrors proto DecisionConfig (pkg/decision) for agent
// YAML files.
//
//	decision:
//	  provider: llm          # off | llm | mock | jev
//	  llm_role: classifier   # which role LLM the "llm" provider adapts
//	  model: jev-1.13.0      # pinned; aliases rejected unless allow_alias
//	                         # (jev via the Vercel AI Gateway: typesafe-ai/jev + allow_alias: true;
//	                         #  credentials from TYPESAFE_API_KEY / AI_GATEWAY_API_KEY, never YAML;
//	                         #  the endpoint from looms.yaml decision.base_url, never agent YAML)
//	  timeout_ms: 2000
//	  max_per_session: 200
//	  max_cost_usd_per_session: 0.05
//	  bands:
//	    - site: recall.rerank
//	      act_min: 0.9
//	      mode: replace        # replace | tighten_only; unset = tighten_only at the gate
//	                           # sites (stage.validation, debate.consensus), replace elsewhere
//	      shadow: true         # record only, never act
type DecisionConfigYAML struct {
	Provider   string `yaml:"provider"`
	Model      string `yaml:"model"`
	AllowAlias bool   `yaml:"allow_alias"`
	TimeoutMs  int64  `yaml:"timeout_ms"`
	// BaseURL is parsed only so that setting it fails loudly: the decider
	// endpoint is server-level (decision.ValidateConfig rejects it here).
	// omitempty keeps SaveAgentConfig from ever writing the key.
	BaseURL              string  `yaml:"base_url,omitempty"`
	MaxPerSession        int64   `yaml:"max_per_session"`
	MaxCostUSDPerSession float64 `yaml:"max_cost_usd_per_session"`
	LLMRole              string  `yaml:"llm_role"`
	// RequestsPerMinute is the process-wide decider budget, from the tier in
	// use (gateway free tier: 30). Agents with identical decider settings
	// share one client, so this is a fleet figure, not a per-agent one.
	RequestsPerMinute int64 `yaml:"requests_per_minute"`
	// ExposeTool registers the "decide" builtin so the agent can ask the
	// decider directly. Off by default.
	ExposeTool bool `yaml:"expose_tool"`
	// MaxQuestionsPerRequest splits larger requests into concurrent chunks
	// (0 = the decider's default; Jev 16).
	MaxQuestionsPerRequest int64                    `yaml:"max_questions_per_request"`
	Bands                  []DecisionBandConfigYAML `yaml:"bands"`
}

// DecisionBandConfigYAML mirrors proto DecisionBand.
type DecisionBandConfigYAML struct {
	Site   string  `yaml:"site"`
	ActMin float64 `yaml:"act_min"`
	Mode   string  `yaml:"mode,omitempty"`
	Shadow bool    `yaml:"shadow"`
	// Aggregate: min (default) | per_question. Fan-out sites such as the
	// reranks use per_question so one uncertain candidate cannot veto the rest.
	Aggregate string `yaml:"aggregate"`
	// TrueMin is the probability at or above which a yes/no answer counts as
	// true at this site: the keep threshold at a rerank, "valid" at a stage
	// gate. 0 means the site default (0.5). It is not act_min, which asks
	// how decisive an answer must be before the site acts at all.
	TrueMin float64 `yaml:"true_min"`
}

// convertProtoToDecisionConfigYAML is the inverse of
// convertDecisionConfigYAMLToProto, used by SaveAgentConfig. base_url is never
// written (the endpoint is server-level), and an UNSPECIFIED band mode is left
// out so the file stays unset; the loader and the router both read that as
// replace. A nil config converts to nil (no decision block).
func convertProtoToDecisionConfigYAML(cfg *loomv1.DecisionConfig) *DecisionConfigYAML {
	if cfg == nil {
		return nil
	}
	y := &DecisionConfigYAML{
		Provider:               cfg.Provider,
		Model:                  cfg.Model,
		AllowAlias:             cfg.AllowAlias,
		TimeoutMs:              cfg.TimeoutMs,
		MaxPerSession:          cfg.MaxPerSession,
		MaxCostUSDPerSession:   cfg.MaxCostUsdPerSession,
		LLMRole:                cfg.LlmRole,
		RequestsPerMinute:      cfg.RequestsPerMinute,
		ExposeTool:             cfg.ExposeTool,
		MaxQuestionsPerRequest: cfg.MaxQuestionsPerRequest,
	}
	for _, b := range cfg.Bands {
		if b == nil {
			continue
		}
		var mode string
		switch b.Mode {
		case loomv1.DecisionBandMode_DECISION_BAND_MODE_REPLACE:
			mode = "replace"
		case loomv1.DecisionBandMode_DECISION_BAND_MODE_TIGHTEN_ONLY:
			mode = "tighten_only"
		}
		var agg string
		if b.Aggregate == loomv1.DecisionBandAggregate_DECISION_BAND_AGGREGATE_PER_QUESTION {
			agg = "per_question"
		}
		y.Bands = append(y.Bands, DecisionBandConfigYAML{
			Site:      b.Site,
			ActMin:    b.ActMin,
			TrueMin:   b.TrueMin,
			Mode:      mode,
			Shadow:    b.Shadow,
			Aggregate: agg,
		})
	}
	return y
}

// convertDecisionConfigYAMLToProto normalises the YAML spellings (provider
// case, mode aliases) and converts the decision block; the rules themselves
// are decision.ValidateConfig, which every other config path runs too. A nil
// block converts to nil (layer off).
func convertDecisionConfigYAMLToProto(y *DecisionConfigYAML) (*loomv1.DecisionConfig, error) {
	if y == nil {
		return nil, nil
	}
	provider := strings.ToLower(strings.TrimSpace(y.Provider))
	if provider == "" {
		provider = DecisionProviderOff
	}
	cfg := &loomv1.DecisionConfig{
		Provider:               provider,
		Model:                  y.Model,
		AllowAlias:             y.AllowAlias,
		TimeoutMs:              y.TimeoutMs,
		BaseUrl:                y.BaseURL,
		MaxPerSession:          y.MaxPerSession,
		MaxCostUsdPerSession:   y.MaxCostUSDPerSession,
		LlmRole:                y.LLMRole,
		RequestsPerMinute:      y.RequestsPerMinute,
		ExposeTool:             y.ExposeTool,
		MaxQuestionsPerRequest: y.MaxQuestionsPerRequest,
	}
	for i, b := range y.Bands {
		var mode loomv1.DecisionBandMode
		switch strings.ToLower(strings.TrimSpace(b.Mode)) {
		case "":
			// Unset: the site's default applies (tighten-only at the gate
			// sites, replace elsewhere; decision.Band.ModeOr).
			mode = loomv1.DecisionBandMode_DECISION_BAND_MODE_UNSPECIFIED
		case "replace":
			mode = loomv1.DecisionBandMode_DECISION_BAND_MODE_REPLACE
		case "tighten_only", "tighten-only", "tighten":
			mode = loomv1.DecisionBandMode_DECISION_BAND_MODE_TIGHTEN_ONLY
		default:
			return nil, fmt.Errorf("decision.bands[%d] (%s): mode %q must be replace or tighten_only", i, b.Site, b.Mode)
		}
		var agg loomv1.DecisionBandAggregate
		switch strings.ToLower(strings.TrimSpace(b.Aggregate)) {
		case "", "min":
			agg = loomv1.DecisionBandAggregate_DECISION_BAND_AGGREGATE_MIN
		case "per_question", "per-question", "each":
			agg = loomv1.DecisionBandAggregate_DECISION_BAND_AGGREGATE_PER_QUESTION
		default:
			return nil, fmt.Errorf("decision.bands[%d] (%s): aggregate %q must be min or per_question", i, b.Site, b.Aggregate)
		}
		cfg.Bands = append(cfg.Bands, &loomv1.DecisionBand{
			Site:      b.Site,
			ActMin:    b.ActMin,
			TrueMin:   b.TrueMin,
			Mode:      mode,
			Shadow:    b.Shadow,
			Aggregate: agg,
		})
	}
	if err := decision.ValidateConfig(cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

// AgentConfigYAML represents the YAML structure for agent configuration.
// This struct mirrors the proto AgentConfig but uses YAML-friendly types.
// Legacy format with "agent:" as root key.
type AgentConfigYAML struct {
	Agent struct {
		Name             string                 `yaml:"name"`
		Description      string                 `yaml:"description"`
		BackendPath      string                 `yaml:"backend_path"`
		LLM              LLMConfigYAML          `yaml:"llm"`
		JudgeLLM         *LLMConfigYAML         `yaml:"judge_llm"`
		OrchestratorLLM  *LLMConfigYAML         `yaml:"orchestrator_llm"`
		ClassifierLLM    *LLMConfigYAML         `yaml:"classifier_llm"`
		CompressorLLM    *LLMConfigYAML         `yaml:"compressor_llm"`
		Decision         *DecisionConfigYAML    `yaml:"decision"`
		ActiveProvider   string                 `yaml:"active_provider"`
		AllowedProviders []string               `yaml:"allowed_providers"`
		SystemPrompt     string                 `yaml:"system_prompt"`
		ROM              string                 `yaml:"rom"` // ROM identifier: "TD", "teradata", "auto", or ""
		Tools            ToolsConfigYAML        `yaml:"tools"`
		Memory           MemoryConfigYAML       `yaml:"memory"`
		Behavior         BehaviorConfigYAML     `yaml:"behavior"`
		Metadata         map[string]interface{} `yaml:"metadata"`
	} `yaml:"agent"`
}

// K8sStyleAgentConfig represents the new k8s-style YAML format with apiVersion, kind, metadata, spec.
type K8sStyleAgentConfig struct {
	APIVersion string `yaml:"apiVersion"`
	Kind       string `yaml:"kind"`
	Metadata   struct {
		Name        string                 `yaml:"name"`
		Version     string                 `yaml:"version"`
		Description string                 `yaml:"description"`
		Role        string                 `yaml:"role"`
		Workflow    string                 `yaml:"workflow"`
		Labels      map[string]interface{} `yaml:"labels"`
	} `yaml:"metadata"`
	Spec struct {
		Backend struct {
			Name   string                 `yaml:"name"`
			Type   string                 `yaml:"type"`
			Config map[string]interface{} `yaml:"config"`
		} `yaml:"backend"`
		BackendPath      string                 `yaml:"backend_path"` // Path to backend YAML config file
		LLM              LLMConfigYAML          `yaml:"llm"`
		JudgeLLM         *LLMConfigYAML         `yaml:"judge_llm"`
		OrchestratorLLM  *LLMConfigYAML         `yaml:"orchestrator_llm"`
		ClassifierLLM    *LLMConfigYAML         `yaml:"classifier_llm"`
		CompressorLLM    *LLMConfigYAML         `yaml:"compressor_llm"`
		Decision         *DecisionConfigYAML    `yaml:"decision"`
		ActiveProvider   string                 `yaml:"active_provider"`
		AllowedProviders []string               `yaml:"allowed_providers"`
		Tools            interface{}            `yaml:"tools"` // Can be ToolsConfigYAML or []interface{}
		SystemPrompt     string                 `yaml:"system_prompt"`
		ROM              string                 `yaml:"rom"` // ROM identifier: "TD", "teradata", "auto", or ""
		Config           BehaviorConfigYAML     `yaml:"config"`
		Memory           MemoryConfigYAML       `yaml:"memory"`
		Observability    map[string]interface{} `yaml:"observability"`
	} `yaml:"spec"`
}

// LLMConfigYAML represents LLM configuration in YAML
type LLMConfigYAML struct {
	Provider             string   `yaml:"provider"`
	Model                string   `yaml:"model"`
	Temperature          float64  `yaml:"temperature"`
	MaxTokens            int      `yaml:"max_tokens"`
	StopSequences        []string `yaml:"stop_sequences"`
	TopP                 float64  `yaml:"top_p"`
	TopK                 int      `yaml:"top_k"`
	MaxContextTokens     int      `yaml:"max_context_tokens"`
	ReservedOutputTokens int      `yaml:"reserved_output_tokens"`
	// MaxModelContextTokens is the window the model is served with, when it
	// is below the model's listed window; see Config.MaxModelContextTokens.
	MaxModelContextTokens int               `yaml:"max_model_context_tokens"`
	RateLimit             *LLMRateLimitYAML `yaml:"rate_limit"`

	// Seed pins the sampling seed for reproducible generations.
	// A pointer so that an omitted key (nil → provider samples randomly) is
	// distinguishable from an explicit `seed: 0`, which some providers accept
	// as a real seed. Honored by the ollama provider; others ignore it.
	Seed *int64 `yaml:"seed"`

	// GatewayRouting mirrors proto LLMGatewayRouting: upstream selection for a
	// multi-provider gateway. Honored by vercel-ai-gateway; others ignore it.
	GatewayRouting *LLMGatewayRoutingYAML `yaml:"gateway_routing"`
}

// LLMGatewayRoutingYAML mirrors proto LLMGatewayRouting for agent YAML.
//
//	llm:
//	  provider: vercel-ai-gateway
//	  model: anthropic/claude-sonnet-4.5
//	  gateway_routing:
//	    order: [bedrock, anthropic]
//	    fallback_models: [openai/gpt-5]
type LLMGatewayRoutingYAML struct {
	Order             []string `yaml:"order,omitempty"`
	Only              []string `yaml:"only,omitempty"`
	Sort              string   `yaml:"sort,omitempty"`
	FallbackModels    []string `yaml:"fallback_models,omitempty"`
	ZeroDataRetention bool     `yaml:"zero_data_retention,omitempty"`
	Caching           string   `yaml:"caching,omitempty"`
}

func gatewayRoutingYAMLToProto(y *LLMGatewayRoutingYAML) *loomv1.LLMGatewayRouting {
	if y == nil {
		return nil
	}
	return &loomv1.LLMGatewayRouting{
		Order:             append([]string(nil), y.Order...),
		Only:              append([]string(nil), y.Only...),
		Sort:              y.Sort,
		FallbackModels:    append([]string(nil), y.FallbackModels...),
		ZeroDataRetention: y.ZeroDataRetention,
		Caching:           y.Caching,
	}
}

func gatewayRoutingProtoToYAML(p *loomv1.LLMGatewayRouting) *LLMGatewayRoutingYAML {
	if p == nil {
		return nil
	}
	return &LLMGatewayRoutingYAML{
		Order:             append([]string(nil), p.GetOrder()...),
		Only:              append([]string(nil), p.GetOnly()...),
		Sort:              p.GetSort(),
		FallbackModels:    append([]string(nil), p.GetFallbackModels()...),
		ZeroDataRetention: p.GetZeroDataRetention(),
		Caching:           p.GetCaching(),
	}
}

// rateLimitProtoToYAML converts proto LLMRateLimitConfig; nil in, nil out.
func rateLimitProtoToYAML(p *loomv1.LLMRateLimitConfig) *LLMRateLimitYAML {
	if p == nil {
		return nil
	}
	return &LLMRateLimitYAML{
		Disabled:            p.Disabled,
		RequestsPerSecond:   p.RequestsPerSecond,
		TokensPerMinute:     p.TokensPerMinute,
		BurstCapacity:       p.BurstCapacity,
		MinDelayMs:          p.MinDelayMs,
		MaxRetries:          p.MaxRetries,
		RetryBackoffMs:      p.RetryBackoffMs,
		QueueTimeoutSeconds: p.QueueTimeoutSeconds,
	}
}

// LLMRateLimitYAML mirrors proto LLMRateLimitConfig for agent YAML files.
// Before this existed, a spec.llm.rate_limit block was silently dropped by
// the loader — the proto field was never populated from YAML (issue #348).
//
// Note: tokens_per_minute is OBSERVATIONAL ONLY today — tracked and reported
// in rate-limiter metrics, never enforced. Only requests_per_second,
// burst_capacity, and min_delay_ms gate requests.
type LLMRateLimitYAML struct {
	Disabled            bool    `yaml:"disabled"`
	RequestsPerSecond   float64 `yaml:"requests_per_second"`
	TokensPerMinute     int64   `yaml:"tokens_per_minute"`
	BurstCapacity       int32   `yaml:"burst_capacity"`
	MinDelayMs          int32   `yaml:"min_delay_ms"`
	MaxRetries          int32   `yaml:"max_retries"`
	RetryBackoffMs      int32   `yaml:"retry_backoff_ms"`
	QueueTimeoutSeconds int32   `yaml:"queue_timeout_seconds"`
}

// ToolsConfigYAML represents tools configuration in YAML
type ToolsConfigYAML struct {
	MCP     []MCPToolConfigYAML    `yaml:"mcp"`
	Custom  []CustomToolConfigYAML `yaml:"custom"`
	Builtin []string               `yaml:"builtin"`
}

// MCPToolConfigYAML represents MCP tool configuration in YAML
type MCPToolConfigYAML struct {
	Server string   `yaml:"server"`
	Tools  []string `yaml:"tools"`
}

// CustomToolConfigYAML represents custom tool configuration in YAML
type CustomToolConfigYAML struct {
	Name           string `yaml:"name"`
	Implementation string `yaml:"implementation"`
}

// MemoryConfigYAML represents memory configuration in YAML
type MemoryConfigYAML struct {
	Type                       string                       `yaml:"type"`
	Path                       string                       `yaml:"path"`
	DSN                        string                       `yaml:"dsn"`
	MaxHistory                 int                          `yaml:"max_history"`
	SharedMemoryThresholdBytes int64                        `yaml:"shared_memory_threshold_bytes"`
	MaxToolResults             int                          `yaml:"max_tool_results"`
	MemoryCompression          *MemoryCompressionConfigYAML `yaml:"memory_compression"`
	GraphMemory                *GraphMemoryConfigYAML       `yaml:"graph_memory"`
	TaskBoard                  *TaskBoardConfigYAML         `yaml:"task_board"`
}

// TaskBoardConfigYAML represents task board configuration in YAML.
type TaskBoardConfigYAML struct {
	Enabled             *bool                    `yaml:"enabled"`
	AutoDecompose       bool                     `yaml:"auto_decompose"`
	MaxDepth            int                      `yaml:"max_depth"`
	DefaultBoardID      string                   `yaml:"default_board_id"`
	DefaultStrategy     int                      `yaml:"default_strategy"`
	ContextBudgetTokens int                      `yaml:"context_budget_tokens"`
	ImplicitTasks       *ImplicitTasksConfigYAML `yaml:"implicit_tasks"`
}

// ImplicitTasksConfigYAML represents runtime task minting configuration in YAML.
//
// It maps onto TaskBoardConfig.implicit_tasks, the proto message the runtime
// already resolves in NewAgent. Without this struct the whole message was
// unreachable from an agent YAML file: the documented knobs existed in the
// proto and in the resolver and had no way in, so the only expressible policy
// was the default.
//
// Note that `enabled` on the parent gates the AGENT's task_board tool and
// context block, while this gates whether the RUNTIME mints a task at all —
// they are deliberately independent, so a board-less agent can still be
// recorded for a human-facing timeline.
type ImplicitTasksConfigYAML struct {
	// Mode is "enabled"/"on", "disabled"/"off", or empty for the proto default
	// (which is enabled — implicit recording is opt-out).
	Mode string `yaml:"mode"`
	// Triggers restricts minting to these events ("only these"). Empty leaves
	// the built-in default set.
	Triggers []string `yaml:"triggers"`
	// ExcludedTriggers is subtracted from the effective set after Triggers
	// ("everything except these").
	ExcludedTriggers []string `yaml:"excluded_triggers"`
	// MaxPerSession caps implicit tasks per session; 0 means the built-in
	// default.
	MaxPerSession int `yaml:"max_per_session"`
	// AgentVisible surfaces implicit tasks in the agent's own task context
	// block and ready front. Default false, and that default is load-bearing —
	// see the field's comment in agent_config.proto.
	AgentVisible bool `yaml:"agent_visible"`
}

// GraphMemoryConfigYAML represents graph memory configuration in YAML.
// Enabled is a *bool so we can distinguish "not set" (nil → defaults to true, opt-out)
// from "explicitly set to false" (opt-out by the user).
type GraphMemoryConfigYAML struct {
	Enabled                       *bool   `yaml:"enabled"`
	ContextBudgetPercent          int     `yaml:"context_budget_percent"`
	MaxContextTokens              int     `yaml:"max_context_tokens"`
	DecayRate                     float64 `yaml:"decay_rate"`
	BoostAmount                   float64 `yaml:"boost_amount"`
	MinSalienceThreshold          float64 `yaml:"min_salience_threshold"`
	MaxRecallCandidates           int     `yaml:"max_recall_candidates"`
	DefaultSalience               float64 `yaml:"default_salience"`
	EnableExtraction              *bool   `yaml:"enable_extraction"`
	ExtractionCadence             int     `yaml:"extraction_cadence"`
	MaxEntitiesPerExtraction      int     `yaml:"max_entities_per_extraction"`
	ConversationExtractionCadence int     `yaml:"conversation_extraction_cadence"`
	ExtractionTimeoutSeconds      int     `yaml:"extraction_timeout_seconds"`
	FleetLessonSharing            bool    `yaml:"fleet_lesson_sharing"`       // opt-in: share mined lessons across all agents
	ShareLessonsAcrossUsers       bool    `yaml:"share_lessons_across_users"` // opt-in: share mined lessons among the agent's users
}

// MemoryCompressionConfigYAML represents memory compression configuration in YAML
type MemoryCompressionConfigYAML struct {
	WorkloadProfile          string                           `yaml:"workload_profile"`
	MaxL1Messages            int                              `yaml:"max_l1_messages"`
	MinL1Messages            int                              `yaml:"min_l1_messages"`
	WarningThresholdPercent  int                              `yaml:"warning_threshold_percent"`
	CriticalThresholdPercent int                              `yaml:"critical_threshold_percent"`
	ProtectedRecentTurns     int                              `yaml:"protected_recent_turns"`
	MaxFailedFoldRounds      *int                             `yaml:"max_failed_fold_rounds"`
	BatchSizes               *MemoryCompressionBatchSizesYAML `yaml:"batch_sizes"`
	// DisableAutoFold turns the automatic fold off (proto disable_auto_fold).
	// Absent or false keeps it on.
	DisableAutoFold bool `yaml:"disable_auto_fold"`
}

// MemoryCompressionBatchSizesYAML represents compression batch sizes in YAML
type MemoryCompressionBatchSizesYAML struct {
	Normal   int `yaml:"normal"`
	Warning  int `yaml:"warning"`
	Critical int `yaml:"critical"`
}

// BehaviorConfigYAML represents behavior configuration in YAML
type BehaviorConfigYAML struct {
	MaxIterations          int                `yaml:"max_iterations"`
	TimeoutSeconds         int                `yaml:"timeout_seconds"`
	AllowCodeExecution     bool               `yaml:"allow_code_execution"`
	AllowedDomains         []string           `yaml:"allowed_domains"`
	MaxTurns               int                `yaml:"max_turns"`
	MaxToolExecutions      int                `yaml:"max_tool_executions"`
	Patterns               *PatternConfigYAML `yaml:"patterns"`
	Skills                 SkillsConfigYAML   `yaml:"skills"`
	OutputTokenCBThreshold int                `yaml:"output_token_cb_threshold"`
	EnableSelfHealing      *bool              `yaml:"enable_self_healing"`
	// RepeatCallHint opts the agent into the repeat-call note (default off).
	RepeatCallHint *bool `yaml:"repeat_call_hint"`
	// ToolChangeNote opts the agent into the tool-change note (default off).
	ToolChangeNote bool `yaml:"tool_change_note"`
	// ParallelReadTools opts the agent into running consecutive
	// concurrency-safe tool calls of one response in parallel (default off).
	ParallelReadTools bool `yaml:"parallel_read_tools"`
	// FailureRecovery configures the durable failure-recovery memory feature.
	// Nil leaves the feature off.
	FailureRecovery *FailureRecoveryConfigYAML `yaml:"failure_recovery"`
}

// FailureRecoveryConfigYAML represents behavior.failure_recovery in YAML. It
// mirrors loomv1.FailureRecoveryConfig; unset numeric fields take the defaults
// applied by the failurerecovery package.
type FailureRecoveryConfigYAML struct {
	Enabled             bool                     `yaml:"enabled"`
	SimilarityThreshold float32                  `yaml:"similarity_threshold"`
	MaxHints            int                      `yaml:"max_hints"`
	Classes             []string                 `yaml:"classes"`
	InitialSalience     float32                  `yaml:"initial_salience"`
	Proactive           ProactiveConfigYAML      `yaml:"proactive"`
	UserScoped          bool                     `yaml:"user_scoped"`
	PreserveDetails     bool                     `yaml:"preserve_details"`
	LLMAbstraction      LLMAbstractionConfigYAML `yaml:"llm_abstraction"`
}

// ProactiveConfigYAML represents behavior.failure_recovery.proactive in YAML.
type ProactiveConfigYAML struct {
	// Enabled and LLMIntent default to true when omitted; set false to opt out.
	Enabled   *bool   `yaml:"enabled"`
	Threshold float32 `yaml:"threshold"`
	LLMIntent *bool   `yaml:"llm_intent"`
}

// LLMAbstractionConfigYAML represents
// behavior.failure_recovery.llm_abstraction in YAML.
type LLMAbstractionConfigYAML struct {
	Enabled    bool `yaml:"enabled"`
	TimeoutSec int  `yaml:"timeout_sec"`
}

// SkillsConfigYAML represents skills configuration in YAML
type SkillsConfigYAML struct {
	Enabled              *bool    `yaml:"enabled"`
	EnabledSkills        []string `yaml:"enabled_skills"`
	DisabledSkills       []string `yaml:"disabled_skills"`
	MinAutoConfidence    *float64 `yaml:"min_auto_confidence"`
	MaxConcurrentSkills  *int     `yaml:"max_concurrent_skills"`
	SkillsDir            string   `yaml:"skills_dir"`
	ContextBudgetPercent *int     `yaml:"context_budget_percent"`

	// Declarative skill attachment for this agent. Empty falls back to the
	// legacy enabled_skills/disabled_skills filter via the resolver shim.
	Bindings []SkillBindingYAML `yaml:"bindings"`

	// Hierarchical (PageIndex-style) router controls.
	RouterEnabled         *bool  `yaml:"router_enabled"`
	RouterMaxCandidates   *int   `yaml:"router_max_candidates"`
	RouterCacheTTLSeconds *int   `yaml:"router_cache_ttl_seconds"`
	RouterModelOverride   string `yaml:"router_model_override"`

	// Skill -> task integration controls.
	SkillTaskBoardID string `yaml:"skill_task_board_id"`
	TasksEnabled     *bool  `yaml:"tasks_enabled"`
}

// SkillBindingYAML represents a single skill binding entry in agent YAML.
type SkillBindingYAML struct {
	Name       string            `yaml:"name"`
	Mode       string            `yaml:"mode"`
	Priority   int32             `yaml:"priority"`
	LabelMatch map[string]string `yaml:"label_match"`
	MinVersion string            `yaml:"min_version"`
}

// PatternConfigYAML represents pattern configuration in YAML
type PatternConfigYAML struct {
	Enabled            *bool    `yaml:"enabled"`
	MinConfidence      *float64 `yaml:"min_confidence"`
	MaxPatternsPerTurn *int     `yaml:"max_patterns_per_turn"`
	EnableTracking     *bool    `yaml:"enable_tracking"`
	UseLLMClassifier   *bool    `yaml:"use_llm_classifier"`
}

// LoadAgentConfig loads agent configuration from a YAML file and converts it to proto.
func LoadAgentConfig(path string) (*loomv1.AgentConfig, error) {
	path = filepath.Clean(path)
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read config file %s: %w", path, err)
	}

	return LoadConfigFromString(string(data))
}

// declaredAgentName returns the agent name that the config file at path
// declares, for a file that LoadAgentConfig refused, and whether it could be
// read. It reads only the name, from the place LoadConfigFromString reads it
// (metadata.name in a k8s-style file, agent.name otherwise), so a bad value
// elsewhere in the file does not hide it. It reports false when the file
// cannot be read or parsed, or declares no name. It does not guess from the
// file name, which is often not the agent name
// (examples/reference/agents/sql_expert.yaml declares sql-expert).
// Registry.rejectAgentFile calls it to find the stored config that a failed
// file must not leave serving.
func declaredAgentName(path string) (string, bool) {
	path = filepath.Clean(path)

	data, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	yamlOnly := strings.SplitN(expandEnvVars(string(data)), "\n...\n", 2)[0]

	var declared struct {
		APIVersion string `yaml:"apiVersion"`
		Metadata   struct {
			Name string `yaml:"name"`
		} `yaml:"metadata"`
		Agent struct {
			Name string `yaml:"name"`
		} `yaml:"agent"`
	}
	if err := yaml.Unmarshal([]byte(yamlOnly), &declared); err != nil {
		return "", false
	}
	name := declared.Agent.Name
	if declared.APIVersion != "" {
		name = declared.Metadata.Name
	}
	return name, name != ""
}

// LoadConfigFromString loads agent configuration from a YAML string and converts it to proto.
// This is used by the meta-agent factory to spawn agents from generated YAML configs.
// Supports both legacy format (agent:) and k8s-style format (apiVersion/kind/metadata/spec).
func LoadConfigFromString(yamlContent string) (*loomv1.AgentConfig, error) {
	// Support environment variable expansion
	dataStr := expandEnvVars(yamlContent)

	// Split at YAML document terminator if present
	// Everything after "..." is documentation/ROM and should not be parsed
	parts := strings.SplitN(dataStr, "\n...\n", 2)
	yamlOnly := parts[0]

	// Detect format by checking for apiVersion field
	var formatDetector struct {
		APIVersion string `yaml:"apiVersion"`
		Agent      struct {
			Name string `yaml:"name"`
		} `yaml:"agent"`
	}
	if err := yaml.Unmarshal([]byte(yamlOnly), &formatDetector); err != nil {
		return nil, fmt.Errorf("failed to parse YAML config: %w", err)
	}

	var yamlConfig AgentConfigYAML

	// If apiVersion is present, it's k8s-style format
	if formatDetector.APIVersion != "" {
		var k8sConfig K8sStyleAgentConfig
		if err := yaml.Unmarshal([]byte(yamlOnly), &k8sConfig); err != nil {
			return nil, fmt.Errorf("failed to parse k8s-style YAML config: %w", err)
		}
		yamlConfig = convertK8sToLegacy(&k8sConfig)
	} else {
		// Legacy format
		if err := yaml.Unmarshal([]byte(yamlOnly), &yamlConfig); err != nil {
			return nil, fmt.Errorf("failed to parse YAML config: %w", err)
		}
	}

	warnMisnestedTaskBoard(yamlOnly)
	warnRemovedKeys(yamlOnly)

	// Validate required fields
	if yamlConfig.Agent.Name == "" {
		return nil, fmt.Errorf("agent name is required")
	}

	// LLM config is optional - agents inherit server's LLM provider if not specified
	// If partially specified, both provider and model are required
	hasProvider := yamlConfig.Agent.LLM.Provider != ""
	hasModel := yamlConfig.Agent.LLM.Model != ""

	if hasProvider && !hasModel {
		return nil, fmt.Errorf("LLM model is required when provider is specified")
	}
	if hasModel && !hasProvider {
		return nil, fmt.Errorf("LLM provider is required when model is specified")
	}

	// Validate role-specific LLMs: if partially specified, both provider and model are required
	roleLLMs := map[string]*LLMConfigYAML{
		"judge_llm":        yamlConfig.Agent.JudgeLLM,
		"orchestrator_llm": yamlConfig.Agent.OrchestratorLLM,
		"classifier_llm":   yamlConfig.Agent.ClassifierLLM,
		"compressor_llm":   yamlConfig.Agent.CompressorLLM,
	}
	for roleName, roleLLM := range roleLLMs {
		if roleLLM != nil {
			roleHasProvider := roleLLM.Provider != ""
			roleHasModel := roleLLM.Model != ""
			if roleHasProvider && !roleHasModel {
				return nil, fmt.Errorf("LLM model is required when provider is specified (in %s config)", roleName)
			}
			if roleHasModel && !roleHasProvider {
				return nil, fmt.Errorf("LLM provider is required when model is specified (in %s config)", roleName)
			}
		}
	}

	// Convert YAML to proto
	return yamlToProto(&yamlConfig)
}

// convertK8sToLegacy converts k8s-style config to legacy format.
func convertK8sToLegacy(k8s *K8sStyleAgentConfig) AgentConfigYAML {
	var legacy AgentConfigYAML

	// Basic fields from metadata
	legacy.Agent.Name = k8s.Metadata.Name
	legacy.Agent.Description = k8s.Metadata.Description

	// LLM config
	legacy.Agent.LLM = k8s.Spec.LLM
	legacy.Agent.JudgeLLM = k8s.Spec.JudgeLLM
	legacy.Agent.OrchestratorLLM = k8s.Spec.OrchestratorLLM
	legacy.Agent.ClassifierLLM = k8s.Spec.ClassifierLLM
	legacy.Agent.CompressorLLM = k8s.Spec.CompressorLLM
	legacy.Agent.Decision = k8s.Spec.Decision
	legacy.Agent.ActiveProvider = k8s.Spec.ActiveProvider
	legacy.Agent.AllowedProviders = k8s.Spec.AllowedProviders

	// System prompt
	legacy.Agent.SystemPrompt = k8s.Spec.SystemPrompt

	// ROM identifier
	legacy.Agent.ROM = k8s.Spec.ROM

	// Tools - handle both old ToolsConfigYAML and new simplified format
	switch tools := k8s.Spec.Tools.(type) {
	case map[string]interface{}:
		// Old format with mcp/custom/builtin
		if mcp, ok := tools["mcp"].([]interface{}); ok {
			for _, m := range mcp {
				if mcpMap, ok := m.(map[string]interface{}); ok {
					server, _ := mcpMap["server"].(string)
					var toolsList []string
					if t, ok := mcpMap["tools"].([]interface{}); ok {
						for _, tool := range t {
							if toolStr, ok := tool.(string); ok {
								toolsList = append(toolsList, toolStr)
							}
						}
					}
					legacy.Agent.Tools.MCP = append(legacy.Agent.Tools.MCP, MCPToolConfigYAML{
						Server: server,
						Tools:  toolsList,
					})
				}
			}
		}
		if builtin, ok := tools["builtin"].([]interface{}); ok {
			for _, b := range builtin {
				if builtinStr, ok := b.(string); ok {
					legacy.Agent.Tools.Builtin = append(legacy.Agent.Tools.Builtin, builtinStr)
				}
			}
		}
		if custom, ok := tools["custom"].([]interface{}); ok {
			for _, c := range custom {
				if customMap, ok := c.(map[string]interface{}); ok {
					name, _ := customMap["name"].(string)
					impl, _ := customMap["implementation"].(string)
					legacy.Agent.Tools.Custom = append(legacy.Agent.Tools.Custom, CustomToolConfigYAML{
						Name:           name,
						Implementation: impl,
					})
				}
			}
		}
	case []interface{}:
		// New simplified format - array of tool names (assume builtin)
		for _, tool := range tools {
			if toolStr, ok := tool.(string); ok {
				legacy.Agent.Tools.Builtin = append(legacy.Agent.Tools.Builtin, toolStr)
			}
		}
	}

	// Behavior/config
	legacy.Agent.Behavior = k8s.Spec.Config

	// Memory
	legacy.Agent.Memory = k8s.Spec.Memory

	// Metadata - merge labels and other metadata fields
	legacy.Agent.Metadata = make(map[string]interface{})
	if k8s.Metadata.Version != "" {
		legacy.Agent.Metadata["version"] = k8s.Metadata.Version
	}
	if k8s.Metadata.Role != "" {
		legacy.Agent.Metadata["role"] = k8s.Metadata.Role
	}
	if k8s.Metadata.Workflow != "" {
		legacy.Agent.Metadata["workflow"] = k8s.Metadata.Workflow
	}
	for k, v := range k8s.Metadata.Labels {
		legacy.Agent.Metadata[k] = v
	}

	// Backend path from spec.backend_path or spec.backend
	if k8s.Spec.BackendPath != "" {
		legacy.Agent.BackendPath = k8s.Spec.BackendPath
	}
	if k8s.Spec.Backend.Name != "" {
		legacy.Agent.Metadata["backend_name"] = k8s.Spec.Backend.Name
		legacy.Agent.Metadata["backend_type"] = k8s.Spec.Backend.Type
	}

	return legacy
}

// convertMetadata converts map[string]interface{} to map[string]string
// Complex values (lists, maps) are JSON-encoded
func convertMetadata(metadata map[string]interface{}) map[string]string {
	result := make(map[string]string)
	for k, v := range metadata {
		switch val := v.(type) {
		case string:
			result[k] = val
		case []interface{}, map[string]interface{}:
			// JSON-encode complex types
			jsonBytes, err := json.Marshal(val)
			if err == nil {
				result[k] = string(jsonBytes)
			}
		default:
			// Convert other types to string
			result[k] = fmt.Sprintf("%v", val)
		}
	}
	return result
}

// convertMetadataToInterface converts map[string]string to map[string]interface{}
func convertMetadataToInterface(metadata map[string]string) map[string]interface{} {
	result := make(map[string]interface{})
	for k, v := range metadata {
		result[k] = v
	}
	return result
}

// yamlToProto converts YAML config to proto AgentConfig
func yamlToProto(yaml *AgentConfigYAML) (*loomv1.AgentConfig, error) {
	// Start with existing metadata
	metadata := convertMetadata(yaml.Agent.Metadata)
	if metadata == nil {
		metadata = make(map[string]string)
	}

	// Add backend_path to metadata if specified
	if yaml.Agent.BackendPath != "" {
		metadata["backend_path"] = yaml.Agent.BackendPath
	}

	config := &loomv1.AgentConfig{
		Name:         yaml.Agent.Name,
		Description:  yaml.Agent.Description,
		SystemPrompt: yaml.Agent.SystemPrompt,
		Rom:          yaml.Agent.ROM, // ROM identifier from YAML
		Metadata:     metadata,
	}

	// Convert main LLM config using helper (main LLM is not a pointer, so take its address)
	mainLLM, err := convertLLMConfigYAMLToProto(&yaml.Agent.LLM)
	if err != nil {
		return nil, fmt.Errorf("invalid LLM config: %w", err)
	}
	config.Llm = mainLLM

	// Set defaults for LLM if not specified
	if config.Llm.MaxTokens == 0 {
		config.Llm.MaxTokens = 4096
	}
	if config.Llm.Temperature == 0 {
		config.Llm.Temperature = 0.7
	}

	// Convert role-specific LLM configs
	if yaml.Agent.JudgeLLM != nil {
		judgeLLM, err := convertLLMConfigYAMLToProto(yaml.Agent.JudgeLLM)
		if err != nil {
			return nil, fmt.Errorf("invalid judge_llm config: %w", err)
		}
		config.JudgeLlm = judgeLLM
	}
	if yaml.Agent.OrchestratorLLM != nil {
		orchestratorLLM, err := convertLLMConfigYAMLToProto(yaml.Agent.OrchestratorLLM)
		if err != nil {
			return nil, fmt.Errorf("invalid orchestrator_llm config: %w", err)
		}
		config.OrchestratorLlm = orchestratorLLM
	}
	if yaml.Agent.ClassifierLLM != nil {
		classifierLLM, err := convertLLMConfigYAMLToProto(yaml.Agent.ClassifierLLM)
		if err != nil {
			return nil, fmt.Errorf("invalid classifier_llm config: %w", err)
		}
		config.ClassifierLlm = classifierLLM
	}
	if yaml.Agent.CompressorLLM != nil {
		compressorLLM, err := convertLLMConfigYAMLToProto(yaml.Agent.CompressorLLM)
		if err != nil {
			return nil, fmt.Errorf("invalid compressor_llm config: %w", err)
		}
		config.CompressorLlm = compressorLLM
	}

	// Decision layer (pkg/decision); nil means off.
	decisionCfg, err := convertDecisionConfigYAMLToProto(yaml.Agent.Decision)
	if err != nil {
		return nil, err
	}
	config.Decision = decisionCfg

	// Provider pool fields
	config.ActiveProvider = yaml.Agent.ActiveProvider
	config.AllowedProviders = yaml.Agent.AllowedProviders

	// Convert tools config
	config.Tools = &loomv1.ToolsConfig{
		Mcp:     make([]*loomv1.MCPToolConfig, len(yaml.Agent.Tools.MCP)),
		Custom:  make([]*loomv1.CustomToolConfig, len(yaml.Agent.Tools.Custom)),
		Builtin: yaml.Agent.Tools.Builtin,
	}

	for i, mcp := range yaml.Agent.Tools.MCP {
		config.Tools.Mcp[i] = &loomv1.MCPToolConfig{
			Server: mcp.Server,
			Tools:  mcp.Tools,
		}
	}

	for i, custom := range yaml.Agent.Tools.Custom {
		config.Tools.Custom[i] = &loomv1.CustomToolConfig{
			Name:           custom.Name,
			Implementation: custom.Implementation,
		}
	}

	// Convert memory config with safe integer conversion
	maxHistory, err := safeInt32(yaml.Agent.Memory.MaxHistory, "Memory.MaxHistory")
	if err != nil {
		return nil, fmt.Errorf("invalid memory config: %w", err)
	}

	config.Memory = &loomv1.MemoryConfig{
		Type:                       yaml.Agent.Memory.Type,
		Path:                       yaml.Agent.Memory.Path,
		Dsn:                        yaml.Agent.Memory.DSN,
		MaxHistory:                 maxHistory,
		SharedMemoryThresholdBytes: yaml.Agent.Memory.SharedMemoryThresholdBytes,
		MaxToolResults:             int32(yaml.Agent.Memory.MaxToolResults),
	}

	// Set defaults for memory
	if config.Memory.Type == "" {
		config.Memory.Type = "memory" // In-memory by default
	}
	if config.Memory.MaxHistory == 0 {
		config.Memory.MaxHistory = 50
	}

	// Convert memory compression config if specified
	if yaml.Agent.Memory.MemoryCompression != nil {
		mc, err := parseMemoryCompressionConfig(yaml.Agent.Memory.MemoryCompression)
		if err != nil {
			return nil, err
		}
		config.Memory.MemoryCompression = mc
	}

	// Convert graph memory config if specified
	if yaml.Agent.Memory.GraphMemory != nil {
		config.Memory.GraphMemory = parseGraphMemoryConfig(yaml.Agent.Memory.GraphMemory)
	}

	// Convert task board config if specified
	if yaml.Agent.Memory.TaskBoard != nil {
		config.Memory.TaskBoard = parseTaskBoardConfig(yaml.Agent.Memory.TaskBoard)
	}

	// Convert behavior config with safe integer conversions
	maxIterations, err := safeInt32(yaml.Agent.Behavior.MaxIterations, "MaxIterations")
	if err != nil {
		return nil, fmt.Errorf("invalid behavior config: %w", err)
	}
	timeoutSeconds, err := safeInt32(yaml.Agent.Behavior.TimeoutSeconds, "TimeoutSeconds")
	if err != nil {
		return nil, fmt.Errorf("invalid behavior config: %w", err)
	}
	maxTurns, err := safeInt32(yaml.Agent.Behavior.MaxTurns, "MaxTurns")
	if err != nil {
		return nil, fmt.Errorf("invalid behavior config: %w", err)
	}
	maxToolExecutions, err := safeInt32(yaml.Agent.Behavior.MaxToolExecutions, "MaxToolExecutions")
	if err != nil {
		return nil, fmt.Errorf("invalid behavior config: %w", err)
	}
	outputTokenCBThreshold, err := safeInt32(yaml.Agent.Behavior.OutputTokenCBThreshold, "OutputTokenCBThreshold")
	if err != nil {
		return nil, fmt.Errorf("invalid behavior config: %w", err)
	}

	config.Behavior = &loomv1.BehaviorConfig{
		MaxIterations:          maxIterations,
		TimeoutSeconds:         timeoutSeconds,
		AllowCodeExecution:     yaml.Agent.Behavior.AllowCodeExecution,
		AllowedDomains:         yaml.Agent.Behavior.AllowedDomains,
		MaxTurns:               maxTurns,
		MaxToolExecutions:      maxToolExecutions,
		OutputTokenCbThreshold: outputTokenCBThreshold,
	}

	if fr := yaml.Agent.Behavior.FailureRecovery; fr != nil {
		frProto, err := failureRecoveryYAMLToProto(fr)
		if err != nil {
			return nil, fmt.Errorf("invalid behavior.failure_recovery config: %w", err)
		}
		config.Behavior.FailureRecovery = frProto
	}

	// Parse pattern config if present
	if yaml.Agent.Behavior.Patterns != nil {
		pc := yaml.Agent.Behavior.Patterns
		config.Behavior.Patterns = &loomv1.PatternConfig{
			Enabled:            true, // default
			MinConfidence:      0.75, // default
			MaxPatternsPerTurn: 1,    // default
			EnableTracking:     true, // default
		}

		if pc.Enabled != nil {
			config.Behavior.Patterns.Enabled = *pc.Enabled
		}
		if pc.MinConfidence != nil {
			config.Behavior.Patterns.MinConfidence = float32(*pc.MinConfidence)
		}
		if pc.MaxPatternsPerTurn != nil {
			maxPatternsPerTurn, err := safeInt32(*pc.MaxPatternsPerTurn, "MaxPatternsPerTurn")
			if err != nil {
				return nil, fmt.Errorf("invalid pattern config: %w", err)
			}
			config.Behavior.Patterns.MaxPatternsPerTurn = maxPatternsPerTurn
		}
		if pc.EnableTracking != nil {
			config.Behavior.Patterns.EnableTracking = *pc.EnableTracking
		}
		if pc.UseLLMClassifier != nil {
			config.Behavior.Patterns.UseLlmClassifier = *pc.UseLLMClassifier
		}
	}

	// Build SkillsConfig from YAML and stash as JSON in metadata.
	// Serialize when the user has configured ANY skill-related field (Enabled,
	// Bindings, router knobs, task knobs). The previous gate was sc.Enabled != nil
	// only; widened so configs that declare bindings or router settings without
	// an explicit `enabled: true` still take effect.
	{
		sc := yaml.Agent.Behavior.Skills
		hasSkillSettings := sc.Enabled != nil ||
			len(sc.Bindings) > 0 ||
			len(sc.EnabledSkills) > 0 ||
			len(sc.DisabledSkills) > 0 ||
			sc.RouterEnabled != nil ||
			sc.RouterMaxCandidates != nil ||
			sc.RouterCacheTTLSeconds != nil ||
			sc.RouterModelOverride != "" ||
			sc.SkillTaskBoardID != "" ||
			sc.TasksEnabled != nil
		if hasSkillSettings {
			skillsConfig := skills.DefaultSkillsConfig()
			if sc.Enabled != nil {
				skillsConfig.Enabled = *sc.Enabled
			}
			if sc.MinAutoConfidence != nil {
				skillsConfig.MinAutoConfidence = *sc.MinAutoConfidence
			}
			if sc.MaxConcurrentSkills != nil {
				skillsConfig.MaxConcurrentSkills = *sc.MaxConcurrentSkills
			}
			if sc.SkillsDir != "" {
				skillsConfig.SkillsDir = sc.SkillsDir
			}
			if sc.ContextBudgetPercent != nil {
				skillsConfig.ContextBudgetPercent = *sc.ContextBudgetPercent
			}
			skillsConfig.EnabledSkills = sc.EnabledSkills
			skillsConfig.DisabledSkills = sc.DisabledSkills
			skillsConfig.Bindings = convertSkillBindings(sc.Bindings)
			skillsConfig.RouterEnabled = sc.RouterEnabled
			if sc.RouterMaxCandidates != nil {
				skillsConfig.RouterMaxCandidates = *sc.RouterMaxCandidates
			}
			if sc.RouterCacheTTLSeconds != nil {
				skillsConfig.RouterCacheTTLSeconds = *sc.RouterCacheTTLSeconds
			}
			skillsConfig.RouterModelOverride = sc.RouterModelOverride
			skillsConfig.SkillTaskBoardID = sc.SkillTaskBoardID
			skillsConfig.TasksEnabled = sc.TasksEnabled

			skillsJSON, err := json.Marshal(skillsConfig)
			if err == nil {
				if config.Metadata == nil {
					config.Metadata = make(map[string]string)
				}
				config.Metadata["_skills_config"] = string(skillsJSON)
			}
		}
	}

	// Set defaults for behavior
	if config.Behavior.MaxIterations == 0 {
		config.Behavior.MaxIterations = 10
	}
	if config.Behavior.TimeoutSeconds == 0 {
		config.Behavior.TimeoutSeconds = 300
	}
	if config.Behavior.MaxTurns == 0 {
		config.Behavior.MaxTurns = 25 // Default conversation turns
	}
	if config.Behavior.MaxToolExecutions == 0 {
		config.Behavior.MaxToolExecutions = 50 // Default tool executions
	}
	// 0 means use default (8). Negative value (-1) means disabled (handled in agent).
	if config.Behavior.OutputTokenCbThreshold == 0 {
		config.Behavior.OutputTokenCbThreshold = 8 // Default CB threshold
	}

	// Stash enable_self_healing in metadata (not in proto; internal config only).
	if yaml.Agent.Behavior.EnableSelfHealing != nil && !*yaml.Agent.Behavior.EnableSelfHealing {
		if config.Metadata == nil {
			config.Metadata = make(map[string]string)
		}
		config.Metadata["_enable_self_healing"] = "false"
	}

	// Stash the repeat-call opt-in the same way; registry.go turns it into
	// RecoveryConfig thresholds. Off unless the YAML sets it true.
	if yaml.Agent.Behavior.RepeatCallHint != nil && *yaml.Agent.Behavior.RepeatCallHint {
		if config.Metadata == nil {
			config.Metadata = make(map[string]string)
		}
		config.Metadata["_repeat_call_hint"] = "true"
	}

	// The tool-change note is opt-in the same way.
	if yaml.Agent.Behavior.ToolChangeNote {
		if config.Metadata == nil {
			config.Metadata = make(map[string]string)
		}
		config.Metadata["_tool_change_note"] = "true"
	}

	// Parallel dispatch of read-only tool calls is opt-in the same way.
	if yaml.Agent.Behavior.ParallelReadTools {
		if config.Metadata == nil {
			config.Metadata = make(map[string]string)
		}
		config.Metadata["_parallel_read_tools"] = "true"
	}

	return config, nil
}

// ApplyMetadataBehavior maps the behavior flags yamlToProto encodes in an
// agent's metadata onto cfg. Every place that builds a Config from a
// loomv1.AgentConfig calls it, so a YAML key cannot work in one host and be
// ignored in another. It maps only _parallel_read_tools for now; the sibling
// flags (_tool_change_note, _repeat_call_hint) are
// tracked in issue #526.
//
// A stored AgentConfig can still carry _preflight_fit or
// _auto_compact_percent: the loader of an earlier loom wrote them for
// behavior.preflight_fit and behavior.auto_compact_percent. They are not
// read; warnRetiredMetadataKeys reports each one once per process.
func ApplyMetadataBehavior(cfg *Config, md map[string]string) {
	cfg.ParallelReadTools = md["_parallel_read_tools"] == "true"
	warnRetiredMetadataKeys(cfg.Name, md)
}

// retiredMetadataKeys are the AgentConfig.Metadata keys an earlier loader
// wrote and this one no longer reads, each with the behavior key it came
// from. The warning text is that key's entry in removedBehaviorKeys.
var retiredMetadataKeys = []struct{ metadataKey, behaviorKey string }{
	{"_preflight_fit", "preflight_fit"},
	{"_auto_compact_percent", "auto_compact_percent"},
}

// retiredMetadataWarned holds the retired metadata keys already reported,
// so a host that rebuilds agents per turn logs each key once.
var retiredMetadataWarned sync.Map

// warnRetiredMetadataKeys logs, once per process for each key, that a stored
// AgentConfig sets a metadata key this loader no longer reads.
// ApplyMetadataBehavior calls it. The log names the key and the agent, never
// the value.
func warnRetiredMetadataKeys(agentName string, md map[string]string) {
	for _, k := range retiredMetadataKeys {
		if _, set := md[k.metadataKey]; !set {
			continue
		}
		if _, seen := retiredMetadataWarned.LoadOrStore(k.metadataKey, true); seen {
			continue
		}
		for _, r := range removedBehaviorKeys {
			if r.key == k.behaviorKey {
				zap.L().Warn("stored agent config sets a retired key: "+r.warning,
					zap.String("metadata_key", k.metadataKey),
					zap.String("agent", agentName))
			}
		}
	}
}

// memoryCompressionInt converts one memory_compression integer to int32. It
// fails when the value is outside int32 or negative: every key in the block
// uses 0 for "the profile default", so a negative value is always a mistake.
// parseMemoryCompressionConfig calls it for each key; the error names the
// YAML key and the value so the operator can find the line.
func memoryCompressionInt(val int, key string) (int32, error) {
	if val < 0 {
		return 0, fmt.Errorf("memory_compression.%s: value %d must not be negative", key, val)
	}
	v, err := safeInt32(val, "memory_compression."+key)
	if err != nil {
		return 0, err
	}
	return v, nil
}

// parseMemoryCompressionConfig converts the YAML memory_compression block to
// proto. yamlToProto calls it. It returns an error, never a partial or nil
// block, when a value is out of range, negative or unknown: before, one bad
// value made the whole block nil and the agent ran on the balanced defaults
// with no log line.
func parseMemoryCompressionConfig(yaml *MemoryCompressionConfigYAML) (*loomv1.MemoryCompressionConfig, error) {
	if yaml == nil {
		return nil, nil
	}

	config := &loomv1.MemoryCompressionConfig{}
	for _, f := range []struct {
		key string
		val int
		dst *int32
	}{
		{"max_l1_messages", yaml.MaxL1Messages, &config.MaxL1Messages},
		{"min_l1_messages", yaml.MinL1Messages, &config.MinL1Messages},
		{"warning_threshold_percent", yaml.WarningThresholdPercent, &config.WarningThresholdPercent},
		{"critical_threshold_percent", yaml.CriticalThresholdPercent, &config.CriticalThresholdPercent},
		{"protected_recent_turns", yaml.ProtectedRecentTurns, &config.ProtectedRecentTurns},
	} {
		v, err := memoryCompressionInt(f.val, f.key)
		if err != nil {
			return nil, err
		}
		*f.dst = v
	}
	// max_failed_fold_rounds keeps its presence: unset means the default
	// (1), and an explicit 0 means never stop.
	if yaml.MaxFailedFoldRounds != nil {
		rounds, err := memoryCompressionInt(*yaml.MaxFailedFoldRounds, "max_failed_fold_rounds")
		if err != nil {
			return nil, err
		}
		config.MaxFailedFoldRounds = &rounds
	}

	// The fold switch: absent or false keeps the automatic fold on.
	config.DisableAutoFold = yaml.DisableAutoFold

	switch strings.ToLower(yaml.WorkloadProfile) {
	case "data_intensive":
		config.WorkloadProfile = loomv1.WorkloadProfile_WORKLOAD_PROFILE_DATA_INTENSIVE
	case "conversational":
		config.WorkloadProfile = loomv1.WorkloadProfile_WORKLOAD_PROFILE_CONVERSATIONAL
	case "balanced":
		config.WorkloadProfile = loomv1.WorkloadProfile_WORKLOAD_PROFILE_BALANCED
	case "":
		// Unset resolves to the balanced profile.
		config.WorkloadProfile = loomv1.WorkloadProfile_WORKLOAD_PROFILE_UNSPECIFIED
	default:
		return nil, fmt.Errorf("memory_compression.workload_profile: unknown value %q (use balanced, data_intensive or conversational)", yaml.WorkloadProfile)
	}

	if yaml.BatchSizes != nil {
		config.BatchSizes = &loomv1.MemoryCompressionBatchSizes{}
		for _, f := range []struct {
			key string
			val int
			dst *int32
		}{
			{"batch_sizes.normal", yaml.BatchSizes.Normal, &config.BatchSizes.Normal},
			{"batch_sizes.warning", yaml.BatchSizes.Warning, &config.BatchSizes.Warning},
			{"batch_sizes.critical", yaml.BatchSizes.Critical, &config.BatchSizes.Critical},
		} {
			v, err := memoryCompressionInt(f.val, f.key)
			if err != nil {
				return nil, err
			}
			*f.dst = v
		}
	}

	// The block must also resolve to a valid profile (for example critical
	// above warning). The agent builders run the same check; doing it here
	// makes the load fail instead of the build.
	if _, err := ResolveCompressionProfile(config); err != nil {
		return nil, fmt.Errorf("memory_compression: %w", err)
	}

	return config, nil
}

// validateMemoryCompressionValues rejects a negative value in each integer
// key of a proto memory_compression block, with the error the YAML loader
// gives (memoryCompressionInt), which names the key and the value.
// ValidateAgentConfig calls it for a config that did not come through the
// loader (an RPC config, a stored config). ResolveCompressionProfile alone
// does not catch these: it reads a value that is not above zero as "unset"
// and uses the profile default. Zero keeps its meaning in every key (the
// profile default; for max_failed_fold_rounds, never stop).
func validateMemoryCompressionValues(mc *loomv1.MemoryCompressionConfig) error {
	fields := []struct {
		key string
		val int32
	}{
		{"max_l1_messages", mc.GetMaxL1Messages()},
		{"min_l1_messages", mc.GetMinL1Messages()},
		{"warning_threshold_percent", mc.GetWarningThresholdPercent()},
		{"critical_threshold_percent", mc.GetCriticalThresholdPercent()},
		{"protected_recent_turns", mc.GetProtectedRecentTurns()},
		{"max_failed_fold_rounds", mc.GetMaxFailedFoldRounds()},
		{"batch_sizes.normal", mc.GetBatchSizes().GetNormal()},
		{"batch_sizes.warning", mc.GetBatchSizes().GetWarning()},
		{"batch_sizes.critical", mc.GetBatchSizes().GetCritical()},
	}
	for _, f := range fields {
		if _, err := memoryCompressionInt(int(f.val), f.key); err != nil {
			return err
		}
	}
	return nil
}

// memoryCompressionProtoToYAML converts proto MemoryCompressionConfig for
// SaveAgentConfig; nil in, nil out. Before this existed a saved agent file had
// no memory_compression block, so an agent saved with the fold turned off
// (disable_auto_fold), or with a failed-round cap (max_failed_fold_rounds),
// loaded without it. max_failed_fold_rounds keeps its presence: unset is
// written as no key, and an explicit 0 (never stop) as 0.
func memoryCompressionProtoToYAML(p *loomv1.MemoryCompressionConfig) *MemoryCompressionConfigYAML {
	if p == nil {
		return nil
	}
	out := &MemoryCompressionConfigYAML{
		MaxL1Messages:            int(p.GetMaxL1Messages()),
		MinL1Messages:            int(p.GetMinL1Messages()),
		WarningThresholdPercent:  int(p.GetWarningThresholdPercent()),
		CriticalThresholdPercent: int(p.GetCriticalThresholdPercent()),
		ProtectedRecentTurns:     int(p.GetProtectedRecentTurns()),
		DisableAutoFold:          p.GetDisableAutoFold(),
	}
	if p.MaxFailedFoldRounds != nil {
		rounds := int(p.GetMaxFailedFoldRounds())
		out.MaxFailedFoldRounds = &rounds
	}
	// The names parseMemoryCompressionConfig reads; unspecified stays empty.
	switch p.GetWorkloadProfile() {
	case loomv1.WorkloadProfile_WORKLOAD_PROFILE_DATA_INTENSIVE:
		out.WorkloadProfile = "data_intensive"
	case loomv1.WorkloadProfile_WORKLOAD_PROFILE_CONVERSATIONAL:
		out.WorkloadProfile = "conversational"
	case loomv1.WorkloadProfile_WORKLOAD_PROFILE_BALANCED:
		out.WorkloadProfile = "balanced"
	}
	if b := p.GetBatchSizes(); b != nil {
		out.BatchSizes = &MemoryCompressionBatchSizesYAML{
			Normal:   int(b.GetNormal()),
			Warning:  int(b.GetWarning()),
			Critical: int(b.GetCritical()),
		}
	}
	return out
}

// DefaultGraphMemoryConfig returns a GraphMemoryConfig with sane defaults.
// Used when graph memory is enabled but no explicit config is provided (e.g., pre-existing agents).
func DefaultGraphMemoryConfig() *loomv1.GraphMemoryConfig {
	return &loomv1.GraphMemoryConfig{
		Enabled:              true,
		ContextBudgetPercent: 20,
		MaxContextTokens:     0, // 0 = use ContextBudgetPercent instead of absolute cap
		// DecayRate/BoostAmount below are agent-tuned graph-memory defaults. They
		// intentionally differ from the pkg/memory salience-engine spec defaults
		// (memory.DefaultDecayRate=0.995, memory.DefaultBoostAmount=0.05); the
		// 0.95/0.1 pairing here is what the memory benchmarks validated. Change
		// deliberately — it is benchmark-sensitive.
		DecayRate:                     0.95,
		EnableExtraction:              true,
		ExtractionCadence:             5,
		MaxEntitiesPerExtraction:      10,
		BoostAmount:                   0.1,
		MinSalienceThreshold:          0.1,
		MaxRecallCandidates:           50,
		DefaultSalience:               0.5,
		ConversationExtractionCadence: 0,  // disabled by default (tool-based extraction is primary)
		ExtractionTimeoutSeconds:      30, // 30s default — enough for Bedrock/Anthropic
	}
}

// parseGraphMemoryConfig converts YAML graph memory config to proto.
// Graph memory is opt-out: if Enabled is nil (not specified), it defaults to true.
func parseGraphMemoryConfig(yaml *GraphMemoryConfigYAML) *loomv1.GraphMemoryConfig {
	if yaml == nil {
		return nil
	}

	contextBudgetPercent, err := safeInt32(yaml.ContextBudgetPercent, "GraphMemory.ContextBudgetPercent")
	if err != nil {
		return nil
	}
	maxContextTokens, err := safeInt32(yaml.MaxContextTokens, "GraphMemory.MaxContextTokens")
	if err != nil {
		return nil
	}
	maxRecallCandidates, err := safeInt32(yaml.MaxRecallCandidates, "GraphMemory.MaxRecallCandidates")
	if err != nil {
		return nil
	}

	// Opt-out: default to enabled unless explicitly set to false
	enabled := true
	if yaml.Enabled != nil {
		enabled = *yaml.Enabled
	}

	// Extraction: opt-out, defaults to true when graph memory is enabled
	enableExtraction := true
	if yaml.EnableExtraction != nil {
		enableExtraction = *yaml.EnableExtraction
	}

	extractionCadence, err := safeInt32(yaml.ExtractionCadence, "GraphMemory.ExtractionCadence")
	if err != nil {
		return nil
	}
	maxEntitiesPerExtraction, err := safeInt32(yaml.MaxEntitiesPerExtraction, "GraphMemory.MaxEntitiesPerExtraction")
	if err != nil {
		return nil
	}

	conversationExtractionCadence, err := safeInt32(yaml.ConversationExtractionCadence, "GraphMemory.ConversationExtractionCadence")
	if err != nil {
		return nil
	}
	extractionTimeoutSeconds, err := safeInt32(yaml.ExtractionTimeoutSeconds, "GraphMemory.ExtractionTimeoutSeconds")
	if err != nil {
		return nil
	}

	return &loomv1.GraphMemoryConfig{
		Enabled:                       enabled,
		ContextBudgetPercent:          contextBudgetPercent,
		MaxContextTokens:              maxContextTokens,
		DecayRate:                     float32(yaml.DecayRate),
		BoostAmount:                   float32(yaml.BoostAmount),
		MinSalienceThreshold:          float32(yaml.MinSalienceThreshold),
		MaxRecallCandidates:           maxRecallCandidates,
		DefaultSalience:               float32(yaml.DefaultSalience),
		EnableExtraction:              enableExtraction,
		ExtractionCadence:             extractionCadence,
		MaxEntitiesPerExtraction:      maxEntitiesPerExtraction,
		ConversationExtractionCadence: conversationExtractionCadence,
		ExtractionTimeoutSeconds:      extractionTimeoutSeconds,
		FleetLessonSharing:            yaml.FleetLessonSharing,
		ShareLessonsAcrossUsers:       yaml.ShareLessonsAcrossUsers,
	}
}

// parseTaskBoardConfig converts YAML task board config to proto.
func parseTaskBoardConfig(yaml *TaskBoardConfigYAML) *loomv1.TaskBoardConfig {
	if yaml == nil {
		return nil
	}

	enabled := false
	if yaml.Enabled != nil {
		enabled = *yaml.Enabled
	}

	maxDepth := int32(yaml.MaxDepth)
	if maxDepth == 0 {
		maxDepth = 3
	}
	contextBudget := int32(yaml.ContextBudgetTokens)
	if contextBudget == 0 {
		contextBudget = 500
	}

	return &loomv1.TaskBoardConfig{
		Enabled:             enabled,
		AutoDecompose:       yaml.AutoDecompose,
		MaxDepth:            maxDepth,
		DefaultBoardId:      yaml.DefaultBoardID,
		DefaultStrategy:     loomv1.DecomposeStrategy(yaml.DefaultStrategy),
		ContextBudgetTokens: contextBudget,
		ImplicitTasks:       parseImplicitTasksConfig(yaml.ImplicitTasks),
	}
}

// parseImplicitTasksConfig converts YAML implicit task config to proto.
//
// nil in, nil out: an absent block must resolve to the proto default rather
// than to a zero-valued message, because ResolveImplicitPolicy distinguishes
// them — a present message with an empty trigger list still means "the default
// set", but the caller has to be able to say nothing at all.
func parseImplicitTasksConfig(yaml *ImplicitTasksConfigYAML) *loomv1.ImplicitTaskConfig {
	if yaml == nil {
		return nil
	}

	cfg := &loomv1.ImplicitTaskConfig{
		AgentVisible: yaml.AgentVisible,
	}

	// This block is the OFF SWITCH for a feature that writes durable rows by
	// default, so it fails CLOSED: any value that is present but unparseable —
	// a typo'd mode, an unrecognised trigger name, a negative cap — disables
	// emission entirely and warns, rather than silently resolving to some
	// default. The earlier shape dropped unrecognised trigger names, and a
	// list that named nothing recognisable left cfg.Triggers empty — which
	// ResolveImplicitPolicy reads as "no override, use the defaults", so
	// `triggers: [tol_call]` WIDENED the policy to all three default triggers:
	// failing open, in the opposite direction from what an operator narrowing
	// emission intended.
	failClosed := func(field, value string) *loomv1.ImplicitTaskConfig {
		zap.L().Warn("implicit_tasks config is unparseable; disabling implicit task emission (fail closed)",
			zap.String("field", field), zap.String("value", value))
		return &loomv1.ImplicitTaskConfig{Mode: loomv1.ImplicitTaskMode_IMPLICIT_TASK_MODE_DISABLED}
	}

	if yaml.MaxPerSession < 0 {
		return failClosed("max_per_session", fmt.Sprintf("%d", yaml.MaxPerSession))
	}
	if yaml.MaxPerSession > 0 {
		v, err := safeInt32(yaml.MaxPerSession, "TaskBoard.ImplicitTasks.MaxPerSession")
		if err != nil {
			// An int32-overflowing cap is present-but-unparseable. Swallowing
			// the error left the field at 0, which ResolveImplicitPolicy reads
			// as "unset" and fills with the default 100 — failing OPEN in the
			// one block whose entire purpose is to fail closed.
			return failClosed("max_per_session", fmt.Sprintf("%d", yaml.MaxPerSession))
		}
		cfg.MaxPerSession = v
	}

	switch strings.ToLower(yaml.Mode) {
	case "enabled", "on":
		cfg.Mode = loomv1.ImplicitTaskMode_IMPLICIT_TASK_MODE_ENABLED
	case "disabled", "off":
		cfg.Mode = loomv1.ImplicitTaskMode_IMPLICIT_TASK_MODE_DISABLED
	case "":
		cfg.Mode = loomv1.ImplicitTaskMode_IMPLICIT_TASK_MODE_UNSPECIFIED
	default:
		return failClosed("mode", yaml.Mode)
	}

	for _, name := range yaml.Triggers {
		tr := parseImplicitTaskTrigger(name)
		if tr == loomv1.ImplicitTaskTrigger_IMPLICIT_TASK_TRIGGER_UNSPECIFIED {
			return failClosed("triggers", name)
		}
		cfg.Triggers = append(cfg.Triggers, tr)
	}
	for _, name := range yaml.ExcludedTriggers {
		tr := parseImplicitTaskTrigger(name)
		if tr == loomv1.ImplicitTaskTrigger_IMPLICIT_TASK_TRIGGER_UNSPECIFIED {
			return failClosed("excluded_triggers", name)
		}
		cfg.ExcludedTriggers = append(cfg.ExcludedTriggers, tr)
	}
	return cfg
}

// removedBehaviorKeys are the behavior keys the loader once read and no longer
// does, each with the warning a file that still sets it gets.
// context_relief_warning went with the relief note. preflight_fit and
// auto_compact_percent are superseded by the in-loop fold and the step check
// (fitStepToWindow), which keep every send inside the provider's window; their
// warnings name the setting that does the job now.
var removedBehaviorKeys = []struct{ key, warning string }{
	{"context_relief_warning", "behavior.context_relief_warning is no longer read; the setting has no effect"},
	{"preflight_fit", "behavior.preflight_fit is no longer read; to hold every request under the context window, set llm.max_model_context_tokens to it"},
	{"auto_compact_percent", "behavior.auto_compact_percent is no longer read; the in-loop fold compacts at memory.memory_compression.critical_threshold_percent"},
}

// warnRemovedKeys reports a key the loader once read and no longer does, so a
// file that still sets it learns the setting has no effect. LoadAgentConfig
// calls it; the file still loads.
func warnRemovedKeys(yamlOnly string) {
	var probe struct {
		Agent struct {
			Behavior map[string]any `yaml:"behavior"`
		} `yaml:"agent"`
		Spec struct {
			Behavior map[string]any `yaml:"behavior"`
		} `yaml:"spec"`
	}
	if err := yaml.Unmarshal([]byte(yamlOnly), &probe); err != nil {
		return
	}
	for _, b := range []map[string]any{probe.Agent.Behavior, probe.Spec.Behavior} {
		for _, k := range removedBehaviorKeys {
			if _, set := b[k.key]; set {
				zap.L().Warn(k.warning)
			}
		}
	}
}

// warnMisnestedTaskBoard reports a task_board block written where the loader
// does not read it.
//
// task_board is read at agent.memory.task_board (spec.memory.task_board in
// k8s style) and nowhere else. yaml.Unmarshal is not strict, so a block in any
// other position is dropped in silence — and because implicit_tasks defaults
// to ON and writes durable rows, a dropped block means an operator who wrote
// the off switch one level too high still gets recording, with nothing
// anywhere to say why. Warning is deliberately not an error: the block is
// inert either way, and refusing to load an agent over a stray key would be a
// breaking change for configs that load today.
func warnMisnestedTaskBoard(yamlOnly string) {
	var probe struct {
		TaskBoard *TaskBoardConfigYAML `yaml:"task_board"`
		Agent     struct {
			TaskBoard *TaskBoardConfigYAML `yaml:"task_board"`
		} `yaml:"agent"`
		Spec struct {
			TaskBoard *TaskBoardConfigYAML `yaml:"task_board"`
		} `yaml:"spec"`
	}
	// A parse failure here is not this function's to report: the caller has
	// already unmarshalled the same document and surfaced any syntax error.
	if err := yaml.Unmarshal([]byte(yamlOnly), &probe); err != nil {
		return
	}

	for _, at := range []struct {
		where string
		block *TaskBoardConfigYAML
	}{
		{"task_board", probe.TaskBoard},
		{"agent.task_board", probe.Agent.TaskBoard},
		{"spec.task_board", probe.Spec.TaskBoard},
	} {
		if at.block == nil {
			continue
		}
		zap.L().Warn("task_board is configured where the loader does not read it; the block was IGNORED",
			zap.String("found_at", at.where),
			zap.String("expected_at", "agent.memory.task_board (spec.memory.task_board in k8s-style configs)"),
			zap.Bool("implicit_tasks_present", at.block.ImplicitTasks != nil))
	}
}

// parseImplicitTaskTrigger maps a YAML trigger name to its enum value. The
// bare name and the full enum name both parse, so a config copied out of the
// proto still loads. UNSPECIFIED means "not a trigger name".
func parseImplicitTaskTrigger(name string) loomv1.ImplicitTaskTrigger {
	n := strings.ToUpper(strings.TrimSpace(name))
	n = strings.TrimPrefix(n, "IMPLICIT_TASK_TRIGGER_")
	switch n {
	case "TOOL_CALL":
		return loomv1.ImplicitTaskTrigger_IMPLICIT_TASK_TRIGGER_TOOL_CALL
	case "SKILL_ACTIVATION":
		return loomv1.ImplicitTaskTrigger_IMPLICIT_TASK_TRIGGER_SKILL_ACTIVATION
	case "HUMAN_REQUEST":
		return loomv1.ImplicitTaskTrigger_IMPLICIT_TASK_TRIGGER_HUMAN_REQUEST
	case "SUBAGENT_SPAWN":
		return loomv1.ImplicitTaskTrigger_IMPLICIT_TASK_TRIGGER_SUBAGENT_SPAWN
	case "WORKFLOW_STEP":
		return loomv1.ImplicitTaskTrigger_IMPLICIT_TASK_TRIGGER_WORKFLOW_STEP
	default:
		return loomv1.ImplicitTaskTrigger_IMPLICIT_TASK_TRIGGER_UNSPECIFIED
	}
}

// expandEnvVars replaces ${VAR} or $VAR with environment variable values
func expandEnvVars(s string) string {
	return os.Expand(s, func(key string) string {
		return os.Getenv(key)
	})
}

// validateGatewayRouting rejects a gateway_routing block that would be
// ignored or is malformed. Only vercel-ai-gateway reads it, so a block on any
// other provider, or on a role that names no provider (and so runs on
// whatever the server's default is), would be accepted and silently dropped;
// for a block that requires zero data retention that is a policy bypass.
func validateGatewayRouting(role string, l *loomv1.LLMConfig) error {
	if l == nil || l.GetGatewayRouting() == nil {
		return nil
	}
	if !llm.IsVercelAIGateway(l.GetProvider()) {
		return fmt.Errorf("%s.gateway_routing is honoured only by provider %s (got provider %q); set provider: %s or remove the block", role, llm.ProviderVercelAIGateway, l.GetProvider(), llm.ProviderVercelAIGateway)
	}
	if err := vercelgateway.RoutingFromProto(l.GetGatewayRouting()).Validate(); err != nil {
		return fmt.Errorf("%s.gateway_routing: %w", role, err)
	}
	return nil
}

// ValidateAgentConfig validates an agent configuration
func ValidateAgentConfig(config *loomv1.AgentConfig) error {
	for _, r := range []struct {
		role string
		cfg  *loomv1.LLMConfig
	}{
		{"llm", config.GetLlm()}, {"judge_llm", config.GetJudgeLlm()}, {"orchestrator_llm", config.GetOrchestratorLlm()},
		{"classifier_llm", config.GetClassifierLlm()}, {"compressor_llm", config.GetCompressorLlm()},
	} {
		if err := validateGatewayRouting(r.role, r.cfg); err != nil {
			return err
		}
	}

	if config.Name == "" {
		return fmt.Errorf("agent name is required")
	}

	// A stored or RPC-supplied config reaches here without the YAML loader,
	// so the memory_compression block is checked again: a negative value or
	// a block that does not resolve fails the config instead of falling
	// back to the defaults.
	if err := validateMemoryCompressionBlock(config.GetMemory().GetMemoryCompression()); err != nil {
		return err
	}

	// LLM config is optional - agents inherit server's LLM provider if not specified
	// Only validate if LLM config is actually provided (has provider or model set)
	if config.Llm != nil && (config.Llm.Provider != "" || config.Llm.Model != "") {
		// If LLM config provided, validate it's complete
		if config.Llm.Provider == "" {
			return fmt.Errorf("LLM provider is required when model is specified")
		}

		if config.Llm.Model == "" {
			return fmt.Errorf("LLM model is required when provider is specified")
		}

		// Validate provider is supported
		validProviders := map[string]bool{
			"anthropic":                      true,
			"bedrock":                        true,
			"bedrock-mantle":                 true,
			"litellm":                        true,
			llm.ProviderVercelAIGateway:      true,
			llm.ProviderVercelAIGatewayAlias: true,
			"ollama":                         true,
			"openai":                         true,
			"azure-openai":                   true,
			"azureopenai":                    true,
			"mistral":                        true,
			"gemini":                         true,
			"huggingface":                    true,
		}
		provider := strings.ToLower(config.Llm.Provider)
		if !validProviders[provider] {
			return fmt.Errorf("unsupported LLM provider: %s (must be one of: anthropic, bedrock, bedrock-mantle, litellm, ollama, openai, azure-openai, mistral, gemini, huggingface, vercel-ai-gateway)", config.Llm.Provider)
		}
		if llm.IsVercelAIGateway(provider) {
			if err := vercelgateway.ValidateModelID(config.Llm.Model); err != nil {
				return err
			}
		}

		// Validate temperature range
		if config.Llm.Temperature < 0 || config.Llm.Temperature > 1 {
			return fmt.Errorf("temperature must be between 0 and 1, got: %f", config.Llm.Temperature)
		}
	}

	// Validate memory type
	if config.Memory != nil && config.Memory.Type != "" {
		validMemoryTypes := map[string]bool{
			"memory":   true,
			"sqlite":   true,
			"postgres": true,
		}
		if !validMemoryTypes[config.Memory.Type] {
			return fmt.Errorf("unsupported memory type: %s (must be one of: memory, sqlite, postgres)", config.Memory.Type)
		}
	}

	// Decision layer: the same rules as the YAML loader, so an inline
	// AgentConfig (CreateAgentFromConfig, loom-mcp create_agent) cannot
	// carry what a YAML file could not (an agent-chosen endpoint, an
	// unacknowledged alias, an out-of-range band).
	if err := decision.ValidateConfig(config.GetDecision()); err != nil {
		return err
	}

	return nil
}

// validateMemoryCompressionBlock is the check of a proto memory_compression
// block: no negative value (validateMemoryCompressionValues) and a block that
// resolves to a valid profile (ResolveCompressionProfile). A nil block passes.
// ValidateAgentConfig calls it for every config that is loaded, and
// SaveAgentConfig calls it before it writes, so the two cannot disagree: a
// file that SaveAgentConfig writes is a file LoadAgentConfig accepts.
func validateMemoryCompressionBlock(mc *loomv1.MemoryCompressionConfig) error {
	if mc == nil {
		return nil
	}
	if err := validateMemoryCompressionValues(mc); err != nil {
		return err
	}
	if _, err := ResolveCompressionProfile(mc); err != nil {
		return fmt.Errorf("memory_compression: %w", err)
	}
	return nil
}

// SaveAgentConfig saves an agent configuration to a YAML file. It writes the
// memory_compression block, so it first checks that block with the function
// the loader uses (validateMemoryCompressionBlock): a block LoadAgentConfig
// would refuse is an error here, and nothing is written.
func SaveAgentConfig(config *loomv1.AgentConfig, path string) error {
	if err := validateMemoryCompressionBlock(config.GetMemory().GetMemoryCompression()); err != nil {
		return fmt.Errorf("agent config not saved: %w", err)
	}
	yamlConfig := protoToYAML(config)

	data, err := yaml.Marshal(yamlConfig)
	if err != nil {
		return fmt.Errorf("failed to marshal config to YAML: %w", err)
	}

	if err := os.WriteFile(path, data, 0600); err != nil {
		return fmt.Errorf("failed to write config file: %w", err)
	}

	return nil
}

// protoToYAML converts proto AgentConfig to YAML structure
func protoToYAML(config *loomv1.AgentConfig) *AgentConfigYAML {
	yaml := &AgentConfigYAML{}

	yaml.Agent.Name = config.Name
	yaml.Agent.Description = config.Description
	yaml.Agent.SystemPrompt = config.SystemPrompt
	yaml.Agent.ROM = config.Rom
	yaml.Agent.Metadata = convertMetadataToInterface(config.Metadata)

	// Convert LLM config
	if config.Llm != nil {
		yaml.Agent.LLM = LLMConfigYAML{
			Provider:              config.Llm.Provider,
			Model:                 config.Llm.Model,
			Temperature:           float64(config.Llm.Temperature),
			MaxTokens:             int(config.Llm.MaxTokens),
			StopSequences:         config.Llm.StopSequences,
			TopP:                  float64(config.Llm.TopP),
			TopK:                  int(config.Llm.TopK),
			MaxContextTokens:      int(config.Llm.MaxContextTokens),
			ReservedOutputTokens:  int(config.Llm.ReservedOutputTokens),
			MaxModelContextTokens: int(config.Llm.MaxModelContextTokens),
			// rate_limit used to be dropped here for the main LLM (the role
			// LLMs below kept it), so a save/load round trip lost it.
			RateLimit:      rateLimitProtoToYAML(config.Llm.RateLimit),
			Seed:           copyInt64Ptr(config.Llm.Seed),
			GatewayRouting: gatewayRoutingProtoToYAML(config.Llm.GatewayRouting),
		}
	}

	// Convert role-specific LLM configs
	yaml.Agent.JudgeLLM = convertProtoToLLMConfigYAML(config.JudgeLlm)
	yaml.Agent.OrchestratorLLM = convertProtoToLLMConfigYAML(config.OrchestratorLlm)
	yaml.Agent.ClassifierLLM = convertProtoToLLMConfigYAML(config.ClassifierLlm)
	yaml.Agent.CompressorLLM = convertProtoToLLMConfigYAML(config.CompressorLlm)

	// Convert tools config
	if config.Tools != nil {
		yaml.Agent.Tools.MCP = make([]MCPToolConfigYAML, len(config.Tools.Mcp))
		for i, mcp := range config.Tools.Mcp {
			yaml.Agent.Tools.MCP[i] = MCPToolConfigYAML{
				Server: mcp.Server,
				Tools:  mcp.Tools,
			}
		}

		yaml.Agent.Tools.Custom = make([]CustomToolConfigYAML, len(config.Tools.Custom))
		for i, custom := range config.Tools.Custom {
			yaml.Agent.Tools.Custom[i] = CustomToolConfigYAML{
				Name:           custom.Name,
				Implementation: custom.Implementation,
			}
		}

		yaml.Agent.Tools.Builtin = config.Tools.Builtin
	}

	// Convert memory config
	if config.Memory != nil {
		yaml.Agent.Memory = MemoryConfigYAML{
			Type:       config.Memory.Type,
			Path:       config.Memory.Path,
			DSN:        config.Memory.Dsn,
			MaxHistory: int(config.Memory.MaxHistory),
		}
		yaml.Agent.Memory.MemoryCompression = memoryCompressionProtoToYAML(config.Memory.MemoryCompression)
		if config.Memory.GraphMemory != nil {
			enabled := config.Memory.GraphMemory.Enabled
			enableExtraction := config.Memory.GraphMemory.EnableExtraction
			yaml.Agent.Memory.GraphMemory = &GraphMemoryConfigYAML{
				Enabled:                       &enabled,
				ContextBudgetPercent:          int(config.Memory.GraphMemory.ContextBudgetPercent),
				MaxContextTokens:              int(config.Memory.GraphMemory.MaxContextTokens),
				DecayRate:                     float64(config.Memory.GraphMemory.DecayRate),
				BoostAmount:                   float64(config.Memory.GraphMemory.BoostAmount),
				MinSalienceThreshold:          float64(config.Memory.GraphMemory.MinSalienceThreshold),
				MaxRecallCandidates:           int(config.Memory.GraphMemory.MaxRecallCandidates),
				DefaultSalience:               float64(config.Memory.GraphMemory.DefaultSalience),
				EnableExtraction:              &enableExtraction,
				ExtractionCadence:             int(config.Memory.GraphMemory.ExtractionCadence),
				MaxEntitiesPerExtraction:      int(config.Memory.GraphMemory.MaxEntitiesPerExtraction),
				ConversationExtractionCadence: int(config.Memory.GraphMemory.ConversationExtractionCadence),
				ExtractionTimeoutSeconds:      int(config.Memory.GraphMemory.ExtractionTimeoutSeconds),
				FleetLessonSharing:            config.Memory.GraphMemory.FleetLessonSharing,
				ShareLessonsAcrossUsers:       config.Memory.GraphMemory.ShareLessonsAcrossUsers,
			}
		}
	}

	// Convert behavior config
	if config.Behavior != nil {
		yaml.Agent.Behavior = BehaviorConfigYAML{
			MaxIterations:          int(config.Behavior.MaxIterations),
			TimeoutSeconds:         int(config.Behavior.TimeoutSeconds),
			AllowCodeExecution:     config.Behavior.AllowCodeExecution,
			AllowedDomains:         config.Behavior.AllowedDomains,
			MaxTurns:               int(config.Behavior.MaxTurns),
			MaxToolExecutions:      int(config.Behavior.MaxToolExecutions),
			OutputTokenCBThreshold: int(config.Behavior.GetOutputTokenCbThreshold()),
			FailureRecovery:        failureRecoveryProtoToYAML(config.Behavior.GetFailureRecovery()),
		}
	}

	// Decision layer; nil leaves the block out.
	yaml.Agent.Decision = convertProtoToDecisionConfigYAML(config.Decision)

	return yaml
}

// convertSkillBindings translates the YAML binding slice into the skills
// package mirror. Mode strings are uppercased; unknown values fall through
// as-is and the resolver treats them as zero (LAZY default).
func convertSkillBindings(in []SkillBindingYAML) []skills.SkillBinding {
	if len(in) == 0 {
		return nil
	}
	out := make([]skills.SkillBinding, 0, len(in))
	for _, b := range in {
		out = append(out, skills.SkillBinding{
			Name:       b.Name,
			Mode:       skills.SkillBindingMode(strings.ToUpper(b.Mode)),
			Priority:   b.Priority,
			LabelMatch: b.LabelMatch,
			MinVersion: b.MinVersion,
		})
	}
	return out
}

// ExtractSkillsConfig extracts a SkillsConfig from proto metadata.
// Returns nil if no skills config is present in metadata.
func ExtractSkillsConfig(metadata map[string]string) *skills.SkillsConfig {
	if metadata == nil {
		return nil
	}
	raw, ok := metadata["_skills_config"]
	if !ok || raw == "" {
		return nil
	}
	var sc skills.SkillsConfig
	if err := json.Unmarshal([]byte(raw), &sc); err != nil {
		return nil
	}
	return &sc
}

// failureRecoveryYAMLToProto converts the YAML failure_recovery block to its
// proto form, rejecting integer values that overflow int32.
func failureRecoveryYAMLToProto(in *FailureRecoveryConfigYAML) (*loomv1.FailureRecoveryConfig, error) {
	maxHints, err := safeInt32(in.MaxHints, "failure_recovery.max_hints")
	if err != nil {
		return nil, err
	}
	timeoutSec, err := safeInt32(in.LLMAbstraction.TimeoutSec, "failure_recovery.llm_abstraction.timeout_sec")
	if err != nil {
		return nil, err
	}
	pb := &loomv1.FailureRecoveryConfig{
		Enabled:             in.Enabled,
		SimilarityThreshold: in.SimilarityThreshold,
		MaxHints:            maxHints,
		Classes:             in.Classes,
		InitialSalience:     in.InitialSalience,
		Proactive: &loomv1.FailureRecoveryProactiveConfig{
			Enabled:   in.Proactive.Enabled,
			Threshold: in.Proactive.Threshold,
			LlmIntent: in.Proactive.LLMIntent,
		},
		UserScoped:      in.UserScoped,
		PreserveDetails: in.PreserveDetails,
		LlmAbstraction: &loomv1.FailureRecoveryLLMAbstractionConfig{
			Enabled:    in.LLMAbstraction.Enabled,
			TimeoutSec: timeoutSec,
		},
	}
	if err := FailureRecoveryConfigFromProto(pb).Validate(); err != nil {
		return nil, err
	}
	return pb, nil
}

// proactiveEnabledPtr returns the optional proactive.enabled value, nil-safe.
func proactiveEnabledPtr(p *loomv1.FailureRecoveryProactiveConfig) *bool {
	if p == nil {
		return nil
	}
	return p.Enabled
}

// proactiveLLMIntentPtr returns the optional proactive.llm_intent value, nil-safe.
func proactiveLLMIntentPtr(p *loomv1.FailureRecoveryProactiveConfig) *bool {
	if p == nil {
		return nil
	}
	return p.LlmIntent
}

// boolDefaultTrue resolves an optional bool: unset means true.
func boolDefaultTrue(v *bool) bool {
	return v == nil || *v
}

// failureRecoveryProtoToYAML is the inverse of failureRecoveryYAMLToProto.
// Returns nil when the proto field is unset.
func failureRecoveryProtoToYAML(in *loomv1.FailureRecoveryConfig) *FailureRecoveryConfigYAML {
	if in == nil {
		return nil
	}
	return &FailureRecoveryConfigYAML{
		Enabled:             in.GetEnabled(),
		SimilarityThreshold: in.GetSimilarityThreshold(),
		MaxHints:            int(in.GetMaxHints()),
		Classes:             in.GetClasses(),
		InitialSalience:     in.GetInitialSalience(),
		Proactive: ProactiveConfigYAML{
			Enabled:   proactiveEnabledPtr(in.GetProactive()),
			Threshold: in.GetProactive().GetThreshold(),
			LLMIntent: proactiveLLMIntentPtr(in.GetProactive()),
		},
		UserScoped:      in.GetUserScoped(),
		PreserveDetails: in.GetPreserveDetails(),
		LLMAbstraction: LLMAbstractionConfigYAML{
			Enabled:    in.GetLlmAbstraction().GetEnabled(),
			TimeoutSec: int(in.GetLlmAbstraction().GetTimeoutSec()),
		},
	}
}

// FailureRecoveryConfigFromProto converts the proto failure-recovery config to
// the runtime failurerecovery.Config. Returns nil when the proto field is unset,
// which leaves the feature off. Zero-valued numeric fields stay zero so the
// failurerecovery package applies its documented defaults.
func FailureRecoveryConfigFromProto(in *loomv1.FailureRecoveryConfig) *failurerecovery.Config {
	if in == nil {
		return nil
	}
	return &failurerecovery.Config{
		Enabled:             in.GetEnabled(),
		UserScoped:          in.GetUserScoped(),
		PreserveDetails:     in.GetPreserveDetails(),
		SimilarityThreshold: in.GetSimilarityThreshold(),
		MaxHints:            int(in.GetMaxHints()),
		Classes:             in.GetClasses(),
		InitialSalience:     float64(in.GetInitialSalience()),
		Proactive: failurerecovery.ProactiveConfig{
			// Unset means on; only an explicit false opts out. The whole block
			// is still gated by failure_recovery.enabled.
			Enabled:   boolDefaultTrue(proactiveEnabledPtr(in.GetProactive())),
			Threshold: in.GetProactive().GetThreshold(),
			LLMIntent: boolDefaultTrue(proactiveLLMIntentPtr(in.GetProactive())),
		},
		LLMAbstraction: failurerecovery.LLMAbstractionConfig{
			Enabled:    in.GetLlmAbstraction().GetEnabled(),
			TimeoutSec: int(in.GetLlmAbstraction().GetTimeoutSec()),
		},
	}
}

// LoadWorkflowAgents loads a workflow file and extracts ALL agent configs (coordinator + sub-agents).
// Returns a slice of AgentConfigs with proper namespacing:
//   - Coordinator: registered as {workflow-name}
//   - Sub-agents: registered as {workflow-name}:{agent-id}
//
// Supports two formats:
// 1. Orchestration format (apiVersion/kind/spec) - used by looms workflow run
// 2. Weaver format (agent config with embedded workflow section)
//
// This allows connecting to individual agents while ensuring the workflow uses the same registered instances.
func LoadWorkflowAgents(path string, llmProvider LLMProvider) ([]*loomv1.AgentConfig, error) {
	path = filepath.Clean(path)
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read workflow file %s: %w", path, err)
	}

	// Parse workflow structure
	var workflowData map[string]interface{}
	if err := yaml.Unmarshal(data, &workflowData); err != nil {
		return nil, fmt.Errorf("failed to parse workflow YAML: %w", err)
	}

	// Detect format: orchestration (apiVersion) vs weaver (name + workflow)
	if apiVersion, ok := workflowData["apiVersion"].(string); ok && strings.HasPrefix(apiVersion, "loom") {
		// Orchestration format
		return loadOrchestrationWorkflow(path, workflowData, llmProvider)
	}

	// Try weaver format (agent config with embedded workflow section)
	if _, hasName := workflowData["name"]; hasName {
		if _, hasWorkflow := workflowData["workflow"]; hasWorkflow {
			return loadWeaverWorkflow(path, workflowData, llmProvider)
		}
	}

	return nil, fmt.Errorf("unrecognized workflow format (must have 'apiVersion: loom/v1' or 'name' + 'workflow' sections)")
}

// loadAgentReferenceWorkflow parses agent-reference workflows (references existing agent configs)
// Format: spec.entrypoint + spec.agents with "agent" references
// Creates namespaced copies: workflow-name (entrypoint), workflow-name:agent-id (sub-agents)
func loadAgentReferenceWorkflow(path, workflowName, description, entrypoint string, agentsData []interface{}, llmProvider LLMProvider) ([]*loomv1.AgentConfig, error) {
	// Parse agents list
	type agentRef struct {
		Name        string
		AgentConfig string
		Description string
	}

	agentRefs := make(map[string]agentRef)
	var entrypointRef *agentRef

	for _, agentItem := range agentsData {
		agentMap, ok := agentItem.(map[string]interface{})
		if !ok {
			continue
		}

		name, _ := agentMap["name"].(string)
		agentConfig, _ := agentMap["agent"].(string)
		desc, _ := agentMap["description"].(string)

		if name == "" || agentConfig == "" {
			continue
		}

		ref := agentRef{
			Name:        name,
			AgentConfig: agentConfig,
			Description: desc,
		}

		agentRefs[name] = ref

		if name == entrypoint {
			entrypointRef = &ref
		}
	}

	if entrypointRef == nil {
		return nil, fmt.Errorf("workflow entrypoint '%s' not found in agents list", entrypoint)
	}

	// Load agent configs and create namespaced copies
	var configs []*loomv1.AgentConfig

	// Determine config directory (assume same directory as workflow file or $LOOM_DATA_DIR/agents)
	configDir := filepath.Dir(path)
	agentsDir := filepath.Join(filepath.Dir(configDir), "agents")

	for name, ref := range agentRefs {
		// Try to find the referenced agent config
		var agentConfigPath string

		// Try in agents directory first
		candidatePath := filepath.Join(agentsDir, ref.AgentConfig+".yaml")
		if _, err := os.Stat(candidatePath); err == nil {
			agentConfigPath = candidatePath
		} else {
			// Try subdirectories
			err := filepath.WalkDir(agentsDir, func(p string, d os.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if !d.IsDir() && filepath.Base(p) == ref.AgentConfig+".yaml" {
					agentConfigPath = p
					return filepath.SkipAll
				}
				return nil
			})
			if err != nil || agentConfigPath == "" {
				return nil, fmt.Errorf("agent config '%s' not found in %s", ref.AgentConfig, agentsDir)
			}
		}

		// Load the referenced agent config
		baseConfig, err := LoadAgentConfig(agentConfigPath)
		if err != nil {
			return nil, fmt.Errorf("failed to load agent config '%s': %w", ref.AgentConfig, err)
		}

		// Create namespaced copy
		var namespacedName string
		var role string

		if name == entrypoint {
			// Entrypoint becomes the workflow coordinator
			namespacedName = workflowName
			role = "coordinator"
		} else {
			// Sub-agents get namespaced
			namespacedName = fmt.Sprintf("%s:%s", workflowName, name)
			role = "executor"
		}

		// Clone the config with namespaced name
		namespacedConfig := &loomv1.AgentConfig{
			Name:         namespacedName,
			Description:  baseConfig.Description,
			SystemPrompt: baseConfig.SystemPrompt,
			Llm:          baseConfig.Llm,
			Tools:        baseConfig.Tools,
			Memory:       baseConfig.Memory,
			Behavior:     baseConfig.Behavior,
			Metadata: map[string]string{
				"workflow":            workflowName,
				"role":                role,
				"workflow_file":       path,
				"agent_name":          name,
				"base_agent":          ref.AgentConfig,
				"type":                "workflow_agent",
				"workflow_entrypoint": entrypoint,
			},
		}

		// Preserve any existing metadata and add workflow metadata
		if baseConfig.Metadata != nil {
			for k, v := range baseConfig.Metadata {
				if _, exists := namespacedConfig.Metadata[k]; !exists {
					namespacedConfig.Metadata[k] = v
				}
			}
		}

		configs = append(configs, namespacedConfig)
	}

	return configs, nil
}

// loadOrchestrationWorkflow parses orchestration format workflows (apiVersion/kind/spec)
func loadOrchestrationWorkflow(path string, data map[string]interface{}, llmProvider LLMProvider) ([]*loomv1.AgentConfig, error) {
	// Extract metadata
	metadata, ok := data["metadata"].(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("orchestration workflow missing 'metadata' section")
	}

	workflowName, _ := metadata["name"].(string)
	if workflowName == "" {
		return nil, fmt.Errorf("orchestration workflow missing 'metadata.name'")
	}

	description, _ := metadata["description"].(string)

	// Extract spec
	spec, ok := data["spec"].(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("orchestration workflow missing 'spec' section")
	}

	// Check if this is an agent-reference workflow (has entrypoint and agents list)
	if entrypoint, hasEntrypoint := spec["entrypoint"].(string); hasEntrypoint {
		if agentsData, hasAgents := spec["agents"].([]interface{}); hasAgents {
			return loadAgentReferenceWorkflow(path, workflowName, description, entrypoint, agentsData, llmProvider)
		}
	}

	patternType, _ := spec["type"].(string)
	if patternType == "" {
		return nil, fmt.Errorf("orchestration workflow missing 'spec.type' (or use spec.entrypoint for agent-reference workflows)")
	}

	// Collect every agent ID the workflow references, recursing into nested
	// patterns (conditional branches, iterative base pipelines).
	agentIDs, err := workflowAgentIDs(spec)
	if err != nil {
		return nil, err
	}

	if len(agentIDs) == 0 {
		return nil, fmt.Errorf("no agents found in workflow")
	}

	// Build LLM config from provider
	llmConfig := &loomv1.LLMConfig{
		Provider:    llmProvider.Name(),
		Model:       llmProvider.Model(),
		Temperature: 0.7,
		MaxTokens:   4096,
	}

	var configs []*loomv1.AgentConfig

	// Create coordinator agent
	coordinatorPrompt := fmt.Sprintf(`You are the coordinator for the "%s" workflow.
Pattern: %s
Description: %s

Your role is to orchestrate the workflow execution, manage agent coordination, and ensure proper sequencing of tasks.

Sub-agents: %s`,
		workflowName, patternType, description, strings.Join(agentIDs, ", "))

	coordinatorConfig := &loomv1.AgentConfig{
		Name:         workflowName,
		Description:  fmt.Sprintf("%s workflow coordinator", workflowName),
		SystemPrompt: coordinatorPrompt,
		Llm:          llmConfig,
		Tools: &loomv1.ToolsConfig{
			Builtin: []string{"send_message", "publish", "shared_memory_read", "shared_memory_write"},
		},
		Memory: &loomv1.MemoryConfig{
			Type:       "sqlite",
			Path:       fmt.Sprintf("$LOOM_DATA_DIR/memory/%s-coordinator.db", workflowName),
			MaxHistory: 100,
		},
		Behavior: &loomv1.BehaviorConfig{
			MaxIterations:  20,
			TimeoutSeconds: 900,
		},
		Metadata: map[string]string{
			"workflow":      workflowName,
			"role":          "coordinator",
			"pattern":       patternType,
			"workflow_file": path,
			"type":          "workflow_coordinator",
		},
	}
	configs = append(configs, coordinatorConfig)

	// Create sub-agent configs (placeholders - actual agents should exist in registry)
	for _, agentID := range agentIDs {
		subAgentName := fmt.Sprintf("%s:%s", workflowName, agentID)
		subAgentConfig := &loomv1.AgentConfig{
			Name:         subAgentName,
			Description:  fmt.Sprintf("%s sub-agent for %s workflow", agentID, workflowName),
			SystemPrompt: fmt.Sprintf("You are the %s agent in the %s workflow. Follow the workflow coordinator's instructions.", agentID, workflowName),
			Llm:          llmConfig,
			Tools: &loomv1.ToolsConfig{
				Builtin: []string{"shared_memory_read", "shared_memory_write", "send_message", "publish"},
			},
			Memory: &loomv1.MemoryConfig{
				Type:       "sqlite",
				Path:       fmt.Sprintf("$LOOM_DATA_DIR/memory/%s-%s.db", workflowName, agentID),
				MaxHistory: 100,
			},
			Behavior: &loomv1.BehaviorConfig{
				MaxIterations:  15,
				TimeoutSeconds: 600,
			},
			Metadata: map[string]string{
				"workflow":      workflowName,
				"role":          "executor",
				"agent_id":      agentID,
				"workflow_file": path,
				"type":          "workflow_agent",
			},
		}
		configs = append(configs, subAgentConfig)
	}

	return configs, nil
}

// workflowAgentIDs extracts the ordered, de-duplicated set of agent IDs a
// canonical orchestration workflow references, recursing into nested patterns
// (conditional branches and default_branch, the iterative base pipeline). The
// accepted spec.type vocabulary is exactly the canonical hyphenated set shared
// with pkg/validation and pkg/orchestration — pinned by the loader contract
// test so it cannot drift from the validator again.
func workflowAgentIDs(spec map[string]interface{}) ([]string, error) {
	c := &workflowAgentCollector{seen: make(map[string]bool)}
	if err := c.collect(spec); err != nil {
		return nil, err
	}
	return c.ids, nil
}

// workflowAgentCollector accumulates agent IDs in first-seen order across a
// (possibly nested) workflow spec.
type workflowAgentCollector struct {
	seen map[string]bool
	ids  []string
}

func (c *workflowAgentCollector) add(id string) {
	if strings.TrimSpace(id) == "" || c.seen[id] {
		return
	}
	c.seen[id] = true
	c.ids = append(c.ids, id)
}

func (c *workflowAgentCollector) addList(raw interface{}) {
	items, _ := raw.([]interface{})
	for _, item := range items {
		if id, ok := item.(string); ok {
			c.add(id)
		}
	}
}

func (c *workflowAgentCollector) addPipelineStages(spec map[string]interface{}) {
	stages, _ := spec["stages"].([]interface{})
	for _, stage := range stages {
		if stageMap, ok := stage.(map[string]interface{}); ok {
			if agentID, ok := stageMap["agent_id"].(string); ok {
				c.add(agentID)
			}
		}
	}
}

func (c *workflowAgentCollector) collect(spec map[string]interface{}) error {
	patternType, _ := spec["type"].(string)
	if patternType == "" {
		return fmt.Errorf("workflow pattern spec missing 'type' field")
	}

	switch patternType {
	case "debate":
		c.addList(spec["agent_ids"])
		if moderator, ok := spec["moderator_agent_id"].(string); ok {
			c.add(moderator)
		}

	case "fork-join":
		c.addList(spec["agent_ids"])

	case "swarm":
		c.addList(spec["agent_ids"])
		if judge, ok := spec["judge_agent_id"].(string); ok {
			c.add(judge)
		}

	case "parallel":
		tasks, ok := spec["tasks"].([]interface{})
		if !ok {
			return fmt.Errorf("parallel workflow requires 'spec.tasks' array")
		}
		for i, task := range tasks {
			taskMap, ok := task.(map[string]interface{})
			if !ok {
				return fmt.Errorf("parallel workflow task %d must be an object", i)
			}
			agentID, ok := taskMap["agent_id"].(string)
			if !ok || strings.TrimSpace(agentID) == "" {
				return fmt.Errorf("parallel workflow task %d missing non-empty 'agent_id'", i)
			}
			c.add(agentID)
		}

	case "pipeline":
		c.addPipelineStages(spec)

	case "iterative":
		pipelineSpec, ok := spec["pipeline"].(map[string]interface{})
		if !ok {
			return fmt.Errorf("iterative workflow requires 'spec.pipeline' object")
		}
		c.addPipelineStages(pipelineSpec)

	case "conditional":
		// convertConditionalPattern requires both fields; rejecting them here
		// keeps the registry from registering a workflow that can never run.
		conditionAgent, ok := spec["condition_agent_id"].(string)
		if !ok || strings.TrimSpace(conditionAgent) == "" {
			return fmt.Errorf("conditional workflow requires non-empty 'condition_agent_id'")
		}
		c.add(conditionAgent)
		if prompt, ok := spec["condition_prompt"].(string); !ok || strings.TrimSpace(prompt) == "" {
			return fmt.Errorf("conditional workflow requires non-empty 'condition_prompt'")
		}
		branches, ok := spec["branches"].(map[string]interface{})
		if !ok {
			return fmt.Errorf("conditional workflow requires 'spec.branches' map")
		}
		// Branches are nested workflow patterns; iterate in sorted order so
		// sub-agent registration order is deterministic across runs.
		branchNames := make([]string, 0, len(branches))
		for name := range branches {
			branchNames = append(branchNames, name)
		}
		sort.Strings(branchNames)
		for _, name := range branchNames {
			branchSpec, ok := branches[name].(map[string]interface{})
			if !ok {
				return fmt.Errorf("conditional branch %q must be an object with a 'type' field", name)
			}
			if err := c.collect(branchSpec); err != nil {
				return fmt.Errorf("conditional branch %q: %w", name, err)
			}
		}
		if defaultRaw, hasDefault := spec["default_branch"]; hasDefault {
			defaultSpec, ok := defaultRaw.(map[string]interface{})
			if !ok {
				return fmt.Errorf("conditional default_branch must be an object with a 'type' field")
			}
			if err := c.collect(defaultSpec); err != nil {
				return fmt.Errorf("conditional default_branch: %w", err)
			}
		}

	default:
		return fmt.Errorf("unsupported workflow pattern type: %s", patternType)
	}

	return nil
}

// loadWeaverWorkflow parses weaver-generated workflows (agent config with embedded workflow section)
func loadWeaverWorkflow(path string, data map[string]interface{}, llmProvider LLMProvider) ([]*loomv1.AgentConfig, error) {
	// Extract root-level agent config (this is the coordinator)
	workflowName, _ := data["name"].(string)
	if workflowName == "" {
		return nil, fmt.Errorf("weaver workflow missing 'name' field")
	}

	// Use filename (without .yaml) as the display name instead of the name field
	// This preserves what the user actually typed when creating the workflow
	// Example: user types "dnd-campaign-creator" but weaver generates name: "dnd-campaign-orchestrator"
	// We want to show "dnd-campaign-creator" in the sidebar
	displayName := filepath.Base(path)
	displayName = strings.TrimSuffix(displayName, ".yaml")
	displayName = strings.TrimSuffix(displayName, ".yml")

	description, _ := data["description"].(string)
	systemPrompt, _ := data["system_prompt"].(string)

	// Extract LLM config from file or use provider default
	var llmConfig *loomv1.LLMConfig
	if llmData, ok := data["llm"].(map[string]interface{}); ok {
		provider, _ := llmData["provider"].(string)
		model, _ := llmData["model"].(string)
		temperature := 0.7
		if tempVal, ok := llmData["temperature"].(float64); ok {
			temperature = tempVal
		}
		maxTokens := int32(4096)
		if tokensVal, ok := llmData["max_tokens"].(float64); ok {
			maxTokensVal, err := safeInt32(int(tokensVal), "max_tokens")
			if err != nil {
				// Ignore error, keep default
				maxTokens = 4096
			} else {
				maxTokens = maxTokensVal
			}
		}

		llmConfig = &loomv1.LLMConfig{
			Provider:    provider,
			Model:       model,
			Temperature: float32(temperature),
			MaxTokens:   maxTokens,
		}
	} else {
		// Fallback to provider default
		llmConfig = &loomv1.LLMConfig{
			Provider:    llmProvider.Name(),
			Model:       llmProvider.Model(),
			Temperature: 0.7,
			MaxTokens:   4096,
		}
	}

	// Extract tools
	var toolStrings []string
	if toolsData, ok := data["tools"].(map[string]interface{}); ok {
		if builtin, ok := toolsData["builtin"].([]interface{}); ok {
			for _, tool := range builtin {
				if toolStr, ok := tool.(string); ok {
					toolStrings = append(toolStrings, toolStr)
				}
			}
		}
	}

	// Extract workflow section
	workflowData, ok := data["workflow"].(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("weaver workflow missing 'workflow' section")
	}

	pattern, _ := workflowData["pattern"].(string)
	agents, ok := workflowData["agents"].([]interface{})
	if !ok || len(agents) == 0 {
		return nil, fmt.Errorf("weaver workflow missing 'workflow.agents' list")
	}

	var configs []*loomv1.AgentConfig

	// Create coordinator agent
	coordinatorConfig := &loomv1.AgentConfig{
		Name:         displayName, // Use display name (from filename) for sidebar
		Description:  description,
		SystemPrompt: systemPrompt,
		Llm:          llmConfig,
		Tools: &loomv1.ToolsConfig{
			Builtin: toolStrings,
		},
		Memory: &loomv1.MemoryConfig{
			Type:       "sqlite",
			Path:       fmt.Sprintf("$LOOM_DATA_DIR/memory/%s-coordinator.db", displayName),
			MaxHistory: 100,
		},
		Behavior: &loomv1.BehaviorConfig{
			MaxIterations:  20,
			TimeoutSeconds: 900,
		},
		Metadata: map[string]string{
			"workflow":      displayName,
			"role":          "coordinator",
			"pattern":       pattern,
			"workflow_file": path,
			"type":          "workflow_coordinator",
		},
	}
	configs = append(configs, coordinatorConfig)

	// Create sub-agent configs
	for _, agentInterface := range agents {
		agentData, ok := agentInterface.(map[string]interface{})
		if !ok {
			continue
		}

		agentName, _ := agentData["name"].(string)
		if agentName == "" {
			continue
		}

		role, _ := agentData["role"].(string)
		if role == "" {
			role = agentName // Use name as fallback
		}

		// Extract tools for this agent
		var agentTools []string
		if tools, ok := agentData["tools"].([]interface{}); ok {
			for _, tool := range tools {
				if toolStr, ok := tool.(string); ok {
					agentTools = append(agentTools, toolStr)
				}
			}
		}

		// Create namespaced agent ID
		subAgentName := fmt.Sprintf("%s:%s", displayName, agentName)

		subAgentConfig := &loomv1.AgentConfig{
			Name:         subAgentName,
			Description:  fmt.Sprintf("%s sub-agent for %s workflow", agentName, displayName),
			SystemPrompt: role, // Use role as system prompt
			Llm:          llmConfig,
			Tools: &loomv1.ToolsConfig{
				Builtin: agentTools,
			},
			Memory: &loomv1.MemoryConfig{
				Type:       "sqlite",
				Path:       fmt.Sprintf("$LOOM_DATA_DIR/memory/%s-%s.db", displayName, agentName),
				MaxHistory: 100,
			},
			Behavior: &loomv1.BehaviorConfig{
				MaxIterations:  15,
				TimeoutSeconds: 600,
			},
			Metadata: map[string]string{
				"workflow":      displayName,
				"role":          "executor",
				"agent_id":      agentName,
				"workflow_file": path,
				"type":          "workflow_agent",
			},
		}
		configs = append(configs, subAgentConfig)
	}

	return configs, nil
}

// LoadWorkflowCoordinator loads a workflow file and extracts only the coordinator agent.
// This is a convenience wrapper around LoadWorkflowAgents for backward compatibility.
// Deprecated: Use LoadWorkflowAgents to register all agents in the workflow.
func LoadWorkflowCoordinator(path string, llmProvider LLMProvider) (*loomv1.AgentConfig, error) {
	configs, err := LoadWorkflowAgents(path, llmProvider)
	if err != nil {
		return nil, err
	}

	// Find and return the coordinator
	for _, config := range configs {
		if config.Metadata["role"] == "coordinator" {
			return config, nil
		}
	}

	return nil, fmt.Errorf("no coordinator found in workflow")
}
