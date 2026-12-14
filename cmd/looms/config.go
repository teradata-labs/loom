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
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"github.com/go-viper/mapstructure/v2"
	"github.com/spf13/viper"
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	loomconfig "github.com/teradata-labs/loom/pkg/config"
	"github.com/teradata-labs/loom/pkg/decision/jev"
	"github.com/teradata-labs/loom/pkg/llm/bedrockmantle"
	"github.com/teradata-labs/loom/pkg/llm/vercelgateway"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"github.com/zalando/go-keyring"
	"gopkg.in/yaml.v3"
)

const (
	// ServiceName for keyring storage
	ServiceName = "loom"
	// DefaultConfigFileName is the name of the config file
	DefaultConfigFileName = "looms"
)

// Config holds all configuration for the Loom server.
// Priority: CLI flags > config file > env vars > defaults
type Config struct {
	// DataDir is the Loom data directory (computed from LOOM_DATA_DIR env var or ~/.loom)
	// This field is set during config initialization and is read-only.
	// It is not loaded from config file - use LOOM_DATA_DIR environment variable to override.
	DataDir string `mapstructure:"-"`

	// Server configuration
	Server ServerConfig `mapstructure:"server"`

	// LLM provider configuration
	LLM LLMConfig `mapstructure:"llm"`

	// Database configuration (legacy - use Storage instead)
	Database DatabaseConfig `mapstructure:"database"`

	// Storage backend configuration (takes precedence over Database)
	Storage StorageBackendConfig `mapstructure:"storage"`

	// Shared memory configuration
	SharedMemory SharedMemoryConfig `mapstructure:"shared_memory"`

	// Communication configuration (tiered reference-based messaging)
	Communication CommunicationConfig `mapstructure:"communication"`

	// Observability configuration
	Observability ObservabilityConfig `mapstructure:"observability"`

	// Logging configuration
	Logging LoggingConfig `mapstructure:"logging"`

	// Agent configurations (for multi-agent deployment)
	Agents AgentsConfig `mapstructure:"agents"`

	// MCP configuration (for Python tools and other MCP servers)
	MCP MCPConfig `mapstructure:"mcp"`

	// Prompts configuration (for PromptRegistry integration)
	Prompts PromptsConfig `mapstructure:"prompts"`

	// Tools configuration (for builtin tool API keys)
	Tools ToolsConfig `mapstructure:"tools"`

	// Learning agent configuration (for self-improvement)
	Learning LearningConfig `mapstructure:"learning"`

	// Execution log configuration (durable tool-call log for crash resume)
	ExecutionLog ExecutionLogConfig `mapstructure:"execution_log"`

	// Docker configuration (for container-based tool execution)
	Docker DockerConfig `mapstructure:"docker"`

	// TUI configuration (for terminal UI client)
	TUI TUIConfig `mapstructure:"tui"`

	// Artifacts configuration (for file storage and management)
	Artifacts ArtifactsConfig `mapstructure:"artifacts"`

	// Scheduler configuration (for cron-based workflow execution)
	Scheduler SchedulerConfig `mapstructure:"scheduler"`

	// Providers is the global named provider pool.
	// Backward-compat: if empty and LLM is set, a "default" entry is auto-created.
	Providers []ProviderPoolEntry `mapstructure:"providers"`

	// ActiveProvider names the currently active entry in the Providers pool.
	ActiveProvider string `mapstructure:"active_provider"`

	// Embedding configures vector embeddings for hybrid semantic memory search.
	Embedding EmbeddingConfig `mapstructure:"embedding"`

	// Decision holds the server-level settings of the typed decision layer
	// (pkg/decision). Agent and judge configs choose the provider, model and
	// bands; only this block (or TYPESAFE_BASE_URL) chooses the endpoint.
	Decision DecisionServerConfig `mapstructure:"decision"`

	// SkipEmbeddedAgents disables auto-installation of guide, weaver, and bundled
	// skills into the agents/skills directories on startup. Set to true for runtime
	// pods that should only serve the explicitly configured agent(s).
	SkipEmbeddedAgents bool `mapstructure:"skip_embedded_agents"`

	// PatternsDir is the server-level directory containing pattern YAML files.
	// Per-agent metadata["patterns_dir"] overrides this; agents fall back to
	// $LOOM_DATA_DIR/patterns when both are empty.
	PatternsDir string `mapstructure:"patterns_dir"`

	// Sentinel configures the trace-debugging meta-agent's Phoenix access
	// (REST client and the ask_phoenix_assistant tool).
	Sentinel SentinelConfig `mapstructure:"sentinel"`
}

// DecisionServerConfig is the operator's decider endpoint. The endpoint
// decides where the server's decider credential (TYPESAFE_API_KEY,
// AI_GATEWAY_API_KEY, JEV_API_KEY) is sent, which is why agent and judge
// configs cannot set it.
//
//	decision:
//	  base_url: https://ai-gateway.vercel.sh/typesafe   # LOOM_DECISION_BASE_URL
//	  allow_insecure_http: false                         # LOOM_DECISION_ALLOW_INSECURE_HTTP
type DecisionServerConfig struct {
	// BaseURL overrides TYPESAFE_BASE_URL and the provider defaults. Must be
	// https.
	BaseURL string `mapstructure:"base_url"`
	// AllowInsecureHTTP permits an http:// endpoint on a loopback host (a
	// local proxy or mock decider in development). Non-loopback http is
	// refused even with it set.
	AllowInsecureHTTP bool `mapstructure:"allow_insecure_http"`
}

// endpoint converts the block to the jev package's server endpoint.
func (d DecisionServerConfig) endpoint() jev.ServerEndpoint {
	return jev.ServerEndpoint{BaseURL: d.BaseURL, AllowInsecureHTTP: d.AllowInsecureHTTP}
}

// applyDecisionServerConfig installs the server-level decider endpoint for
// this process. Every looms command runs it once the config is loaded, so
// serve, workflow run and eval all build deciders against the same
// operator-chosen endpoint.
func applyDecisionServerConfig(c *Config) error {
	if err := jev.SetServerEndpoint(c.Decision.endpoint()); err != nil {
		return fmt.Errorf("%s: %w", decisionEndpointSources, err)
	}
	return nil
}

// decisionEndpointSources prefixes an endpoint error with where the value can
// have come from, so an operator who set the environment variable, not the
// YAML key, sees the name they used.
const decisionEndpointSources = "decision.base_url (looms.yaml decision.base_url or LOOM_DECISION_BASE_URL; " +
	"decision.allow_insecure_http is LOOM_DECISION_ALLOW_INSECURE_HTTP)"

// EmbeddingConfig configures the vector embedding provider for hybrid memory search.
// Once set, the model should not be changed without re-embedding (different models
// produce incompatible vector spaces). Embeddings from a previous model are
// automatically skipped during recall — new extractions gradually replace them.
type EmbeddingConfig struct {
	// Enabled activates embedding generation during memory extraction and
	// vector similarity search during memory recall. Default: false.
	Enabled bool `mapstructure:"enabled"`

	// Provider: "openai" (default) or "vercel-ai-gateway" (alias "vercel";
	// model is a creator/model id, default openai/text-embedding-3-small,
	// endpoint and key from llm.vercel_gateway_*). Future: "ollama",
	// "bedrock", "gemini".
	Provider string `mapstructure:"provider"`

	// Model name. Default: "text-embedding-3-small" for OpenAI.
	Model string `mapstructure:"model"`

	// Dimensions override (0 = use model default). Only supported by some models.
	Dimensions int `mapstructure:"dimensions"`

	// API key (provider-specific). Resolved: explicit > env > keyring.
	// OpenAI: OPENAI_API_KEY env var. Ollama: not needed.
	APIKey string `mapstructure:"api_key"`
}

// ArtifactsConfig holds artifacts storage configuration.
type ArtifactsConfig struct {
	// MaxFileSize is the maximum file size in bytes (default: 100MB)
	MaxFileSize int64 `mapstructure:"max_file_size"`

	// MaxTotalSize is the maximum total storage size in bytes (default: 10GB)
	MaxTotalSize int64 `mapstructure:"max_total_size"`

	// DefaultTTL is the default time-to-live in seconds (0 = no expiration)
	DefaultTTL int64 `mapstructure:"default_ttl"`

	// AutoCleanup enables automatic cleanup of expired artifacts
	AutoCleanup bool `mapstructure:"auto_cleanup"`

	// SoftDeleteDays is the number of days to keep soft-deleted artifacts (default: 30)
	SoftDeleteDays int `mapstructure:"soft_delete_days"`

	// HotReload enables hot-reload for artifact directory (default: true)
	HotReload bool `mapstructure:"hot_reload"`

	// SessionNamespacing enables session-based artifact organization (default: true)
	SessionNamespacing bool `mapstructure:"session_namespacing"`

	// TempCleanupEnabled enables automatic cleanup of temp directory (default: true)
	TempCleanupEnabled bool `mapstructure:"temp_cleanup_enabled"`

	// TempCleanupAgeDays is the age in days for temp artifact cleanup (default: 7)
	TempCleanupAgeDays int `mapstructure:"temp_cleanup_age_days"`

	// SessionMetadataEnabled writes and reads artifacts/sessions/<id>/metadata.json for attribution
	// and list/get session API enrichment. Default false (opt-in). Env: LOOM_ARTIFACTS_SESSION_METADATA_ENABLED.
	SessionMetadataEnabled bool `mapstructure:"session_metadata_enabled"`
}

// DockerConfig holds Docker daemon configuration.
type DockerConfig struct {
	// Host is the Docker daemon host (default: auto-detect)
	// Examples: "unix:///var/run/docker.sock", "tcp://localhost:2375"
	Host string `mapstructure:"host"`

	// SocketPaths is a list of Docker socket paths to try in order (default: platform-specific)
	// On macOS: [~/.orbstack/run/docker.sock, ~/.docker/run/docker.sock, /var/run/docker.sock]
	// On Linux: [/var/run/docker.sock]
	SocketPaths []string `mapstructure:"socket_paths"`

	// CleanupIntervalSeconds is the interval for container cleanup (default: 300)
	CleanupIntervalSeconds int `mapstructure:"cleanup_interval_seconds"`

	// DefaultRotationHours is the default container rotation interval (default: 4)
	DefaultRotationHours int `mapstructure:"default_rotation_hours"`

	// DefaultMaxExecutions is the default max executions before container rotation (default: 1000)
	DefaultMaxExecutions int `mapstructure:"default_max_executions"`
}

// TUIConfig holds terminal UI client configuration.
type TUIConfig struct {
	// ServerAddr is the default server address to connect to (default: localhost:60051)
	ServerAddr string `mapstructure:"server_addr"`

	// HTTPAddr is the HTTP server address for SSE streaming (default: localhost:8080)
	HTTPAddr string `mapstructure:"http_addr"`

	// Theme is the TUI color theme (default: auto)
	Theme string `mapstructure:"theme"`
}

const defaultServerHost = "127.0.0.1"

// ServerConfig holds server-specific configuration.
type ServerConfig struct {
	Port              int    `mapstructure:"port"`
	Host              string `mapstructure:"host"`
	HTTPPort          int    `mapstructure:"http_port"` // HTTP/REST+SSE port (default: 5006, 0=disabled)
	EnableReflection  bool   `mapstructure:"enable_reflection"`
	InsecureAdmin     bool   `mapstructure:"insecure_admin"`      // Allow admin endpoints without LOOM_ADMIN_TOKEN (default: false)
	AllowTimeOverride bool   `mapstructure:"allow_time_override"` // Honor WeaveRequest.occurred_at for replayed/imported conversations (default: false)
	// AllowAssistantOverride honors WeaveRequest.replay_assistant_message
	// (generation-free conversation replay — the caller supplies the assistant's
	// turn verbatim). Separate from allow_time_override so enabling timestamp
	// anchoring never implicitly accepts caller-supplied assistant content
	// (default: false).
	AllowAssistantOverride bool                `mapstructure:"allow_assistant_override"`
	TLS                    TLSConfig           `mapstructure:"tls"`
	Clarification          ClarificationConfig `mapstructure:"clarification"` // Clarification question timeouts
	CORS                   CORSServerConfig    `mapstructure:"cors"`          // CORS configuration for HTTP endpoints
	Auth                   AuthConfig          `mapstructure:"auth"`          // Endpoint authentication (Supabase JWT)
}

// AuthConfig gates JWT authentication of Loom's gRPC/HTTP endpoints. When
// disabled (the default), Loom uses the legacy trusted x-user-id header.
type AuthConfig struct {
	Enabled  bool               `mapstructure:"enabled"`  // Master switch (default: false)
	Provider string             `mapstructure:"provider"` // Only "supabase" is supported today
	Mode     string             `mapstructure:"mode"`     // "required" (reject unauthenticated) or "optional"
	Supabase SupabaseAuthConfig `mapstructure:"supabase"`
}

// SupabaseAuthConfig holds Supabase-specific JWT verification settings. The
// jwt_secret is sensitive and must come from env/keyring, never YAML.
type SupabaseAuthConfig struct {
	ProjectRef string `mapstructure:"project_ref"` // Used to derive jwks_url/issuer when blank
	JWTSecret  string `mapstructure:"jwt_secret"`  // HS256 shared secret (env/keyring only)
	JWKSURL    string `mapstructure:"jwks_url"`    // Asymmetric keys; auto-derived from project_ref if blank
	Audience   string `mapstructure:"audience"`    // Expected aud claim (default: "authenticated")
	Issuer     string `mapstructure:"issuer"`      // Expected iss; auto-derived from project_ref if blank
}

// CORSServerConfig holds CORS configuration for HTTP endpoints.
//
// Browser access from a different origin requires an explicit allowlist.
type CORSServerConfig struct {
	Enabled          bool     `mapstructure:"enabled"`           // Enable CORS (default: false)
	AllowedOrigins   []string `mapstructure:"allowed_origins"`   // Explicitly allowed browser origins
	AllowedMethods   []string `mapstructure:"allowed_methods"`   // Allowed HTTP methods (default: ["GET", "POST", "PUT", "DELETE", "OPTIONS", "PATCH"])
	AllowedHeaders   []string `mapstructure:"allowed_headers"`   // Allowed headers (default: ["*"])
	ExposedHeaders   []string `mapstructure:"exposed_headers"`   // Exposed headers (default: ["Content-Length", "Content-Type"])
	AllowCredentials bool     `mapstructure:"allow_credentials"` // Allow credentials (default: false - cannot be true with wildcard origins)
	MaxAge           int      `mapstructure:"max_age"`           // Max age in seconds for preflight cache (default: 86400)
}

// ClarificationConfig holds configuration for clarification question timeouts
type ClarificationConfig struct {
	// RPCTimeoutSeconds is the timeout for RPC calls from TUI to server (default: 5)
	RPCTimeoutSeconds int `mapstructure:"rpc_timeout_seconds"`

	// ChannelSendTimeoutMs is the timeout for sending to answer channel (default: 100)
	ChannelSendTimeoutMs int `mapstructure:"channel_send_timeout_ms"`
}

// TLSConfig holds TLS/HTTPS configuration for the server.
type TLSConfig struct {
	Enabled     bool                `mapstructure:"enabled"`     // Enable TLS (default: false)
	Mode        string              `mapstructure:"mode"`        // "manual", "letsencrypt", "self-signed"
	Manual      ManualTLSConfig     `mapstructure:"manual"`      // Manual certificate configuration
	LetsEncrypt LetsEncryptConfig   `mapstructure:"letsencrypt"` // Let's Encrypt configuration
	SelfSigned  SelfSignedTLSConfig `mapstructure:"self_signed"` // Self-signed certificate configuration
}

// ManualTLSConfig holds manual certificate configuration.
type ManualTLSConfig struct {
	CertFile          string `mapstructure:"cert_file"`           // Path to certificate file
	KeyFile           string `mapstructure:"key_file"`            // Path to private key file
	CAFile            string `mapstructure:"ca_file"`             // Path to CA certificate (optional, for mTLS)
	RequireClientCert bool   `mapstructure:"require_client_cert"` // Require client certificates (mTLS)
	// Separate credentials for the HTTP gateway when it dials our gRPC listener.
	GatewayClientCertFile string `mapstructure:"gateway_client_cert_file"`
	GatewayClientKeyFile  string `mapstructure:"gateway_client_key_file"`
}

// LetsEncryptConfig holds Let's Encrypt configuration.
type LetsEncryptConfig struct {
	Domains           []string `mapstructure:"domains"`             // Domain names for certificate
	Email             string   `mapstructure:"email"`               // Email for Let's Encrypt notifications
	ACMEDirectoryURL  string   `mapstructure:"acme_directory_url"`  // ACME directory URL (default: production)
	HTTPChallengePort int32    `mapstructure:"http_challenge_port"` // HTTP-01 challenge port (default: 80)
	CacheDir          string   `mapstructure:"cache_dir"`           // Certificate cache directory
	AutoRenew         bool     `mapstructure:"auto_renew"`          // Enable automatic renewal
	RenewBeforeDays   int32    `mapstructure:"renew_before_days"`   // Renew certificates N days before expiry
	AcceptTOS         bool     `mapstructure:"accept_tos"`          // Accept Let's Encrypt Terms of Service
}

// SelfSignedTLSConfig holds self-signed certificate configuration.
type SelfSignedTLSConfig struct {
	Hostnames    []string `mapstructure:"hostnames"`     // Hostnames to include in certificate
	IPAddresses  []string `mapstructure:"ip_addresses"`  // IP addresses to include in certificate
	ValidityDays int32    `mapstructure:"validity_days"` // Certificate validity in days
	Organization string   `mapstructure:"organization"`  // Organization name
}

// ProviderPoolEntry is a named LLM provider in the global pool.
type ProviderPoolEntry struct {
	Name string    `mapstructure:"name" yaml:"name"`
	LLM  LLMConfig `mapstructure:",squash" yaml:",inline"`
}

// LLMConfig holds LLM provider configuration.
type LLMConfig struct {
	// ChatGPT uses a local OAuth profile, independent of OpenAI API credentials.
	ChatGPTProfile string `mapstructure:"chatgpt_profile"`
	ChatGPTModel   string `mapstructure:"chatgpt_model"`
	Provider       string `mapstructure:"provider"` // anthropic, bedrock, ollama
	Model          string `mapstructure:"model"`    // Deprecated: use provider-specific model fields

	// Anthropic-specific
	AnthropicAPIKey string `mapstructure:"anthropic_api_key"` // From CLI/env/keyring only
	AnthropicModel  string `mapstructure:"anthropic_model"`

	// Bedrock-specific
	BedrockRegion          string `mapstructure:"bedrock_region"`
	BedrockAccessKeyID     string `mapstructure:"bedrock_access_key_id"`     // From CLI/env/keyring only
	BedrockSecretAccessKey string `mapstructure:"bedrock_secret_access_key"` // From CLI/env/keyring only
	BedrockSessionToken    string `mapstructure:"bedrock_session_token"`     // From CLI/env/keyring only
	BedrockBearerToken     string `mapstructure:"bedrock_bearer_token"`      // From CLI/env/keyring only
	BedrockProfile         string `mapstructure:"bedrock_profile"`
	BedrockModelID         string `mapstructure:"bedrock_model_id"`

	// Bedrock Mantle-specific (the bedrock-mantle endpoint). The region falls
	// back to BedrockRegion; SigV4 credentials are shared with the Bedrock
	// fields above (profile, access key, secret, session token).
	BedrockMantleRegion   string `mapstructure:"bedrock_mantle_region"`
	BedrockMantleEndpoint string `mapstructure:"bedrock_mantle_endpoint"`
	BedrockMantleAPIKey   string `mapstructure:"bedrock_mantle_api_key"` // From CLI/env/keyring only
	BedrockMantleModel    string `mapstructure:"bedrock_mantle_model"`

	// Vercel AI Gateway-specific (provider: vercel-ai-gateway, alias vercel).
	// The model is a creator/model id and has no default. The API key comes
	// from the keyring, LOOM_LLM_VERCEL_GATEWAY_API_KEY or AI_GATEWAY_API_KEY;
	// with vercel_gateway_oidc a Vercel OIDC token is used instead.
	VercelGatewayModel         string               `mapstructure:"vercel_gateway_model"`
	VercelGatewayEndpoint      string               `mapstructure:"vercel_gateway_endpoint"`
	VercelGatewayAPIKey        string               `mapstructure:"vercel_gateway_api_key"` // From CLI/env/keyring only
	VercelGatewayOIDC          bool                 `mapstructure:"vercel_gateway_oidc"`
	VercelGatewayOIDCTokenFile string               `mapstructure:"vercel_gateway_oidc_token_file"`
	VercelGatewayRouting       GatewayRoutingConfig `mapstructure:"vercel_gateway_routing"`

	// SchedulerEnabled turns on the LLM slot scheduler: per-quota-scope
	// admission where waiting is a state, not an error
	// (docs/architecture/llm-slot-scheduler.md). Default off.
	SchedulerEnabled bool `mapstructure:"scheduler_enabled"`

	// MaxActiveConversations caps concurrently active batch conversation
	// turns; excess queues FIFO at the door. 0 = unlimited (gate off).
	MaxActiveConversations int `mapstructure:"max_active_conversations"`

	// MaxDoorQueue caps the door queue; beyond it new batch turns are
	// rejected with RESOURCE_EXHAUSTED. 0 = unbounded queueing.
	MaxDoorQueue int `mapstructure:"max_door_queue"`

	// Ollama-specific
	OllamaEndpoint string `mapstructure:"ollama_endpoint"`
	OllamaModel    string `mapstructure:"ollama_model"`

	// OpenAI-specific
	OpenAIAPIKey string `mapstructure:"openai_api_key"` // From CLI/env/keyring only
	OpenAIModel  string `mapstructure:"openai_model"`

	// Azure OpenAI-specific
	AzureOpenAIEndpoint     string `mapstructure:"azure_openai_endpoint"`
	AzureOpenAIDeploymentID string `mapstructure:"azure_openai_deployment_id"`
	AzureOpenAIAPIKey       string `mapstructure:"azure_openai_api_key"`     // From CLI/env/keyring only
	AzureOpenAIEntraToken   string `mapstructure:"azure_openai_entra_token"` // From CLI/env/keyring only

	// Mistral-specific
	MistralAPIKey string `mapstructure:"mistral_api_key"` // From CLI/env/keyring only
	MistralModel  string `mapstructure:"mistral_model"`

	// Gemini-specific
	GeminiAPIKey string `mapstructure:"gemini_api_key"` // From CLI/env/keyring only
	GeminiModel  string `mapstructure:"gemini_model"`

	// HuggingFace-specific
	HuggingFaceToken string `mapstructure:"huggingface_token"` // From CLI/env/keyring only
	HuggingFaceModel string `mapstructure:"huggingface_model"`

	// LiteLLM-specific
	LiteLLMEndpoint     string            `mapstructure:"litellm_endpoint"`
	LiteLLMAPIKey       string            `mapstructure:"litellm_api_key"` // From CLI/env/keyring only
	LiteLLMModel        string            `mapstructure:"litellm_model"`
	LiteLLMExtraHeaders map[string]string `mapstructure:"litellm_extra_headers"`

	// Common generation parameters
	Temperature float64 `mapstructure:"temperature"`
	MaxTokens   int     `mapstructure:"max_tokens"`
	Timeout     int     `mapstructure:"timeout_seconds"`

	// ConcurrencyLimit bounds the number of in-flight LLM calls across the
	// whole server. 1 fully serialises (recommended for a single local
	// Ollama slot); higher values allow parallelism (default: 2).
	ConcurrencyLimit int `mapstructure:"concurrency_limit"`

	// Client-side rate limiting (applies to the server's default provider)
	// Zero values use provider defaults. Example loom.yaml:
	//   llm:
	//     rate_limit:
	//       requests_per_second: 2.0
	//       tokens_per_minute: 30000
	//       min_delay_ms: 400
	RateLimit LLMRateLimitConfig `mapstructure:"rate_limit"`
}

// LLMRateLimitConfig holds client-side rate limiting parameters for the LLM provider.
// All numeric fields default to 0, which means "use provider default".
type LLMRateLimitConfig struct {
	// Disable rate limiting entirely (default: false — rate limiting is ON).
	Disabled bool `mapstructure:"disabled"`

	// Max requests per second (0 = default: 2.0).
	RequestsPerSecond float64 `mapstructure:"requests_per_second"`

	// Max tokens per minute. OBSERVATIONAL ONLY today: token consumption is
	// tracked and reported in rate-limiter metrics, but this value is never
	// enforced — only requests_per_second, burst_capacity, and min_delay_ms
	// gate requests (0 = default: 40000, metrics baseline).
	TokensPerMinute int64 `mapstructure:"tokens_per_minute"`

	// Max burst size before queuing (0 = default: 5).
	BurstCapacity int `mapstructure:"burst_capacity"`

	// Minimum milliseconds between requests (0 = default: 300).
	MinDelayMs int `mapstructure:"min_delay_ms"`

	// Max retries on 429 throttle errors (0 = default: 5).
	MaxRetries int `mapstructure:"max_retries"`

	// Initial retry backoff in milliseconds, doubles each retry (0 = default: 1000).
	RetryBackoffMs int `mapstructure:"retry_backoff_ms"`

	// Max seconds a request can wait in the queue before being dropped (0 = default: 300).
	QueueTimeoutSeconds int `mapstructure:"queue_timeout_seconds"`
}

// DatabaseConfig holds database configuration.
// Deprecated: Use StorageBackendConfig instead. This is kept for backward compatibility.
// If storage: section is present in config, it takes precedence over database: section.
type DatabaseConfig struct {
	Path   string `mapstructure:"path"`
	Driver string `mapstructure:"driver"` // sqlite, postgres
}

// StorageBackendConfig holds the storage backend configuration.
// Maps to the proto StorageConfig message. One storage backend per server.
type StorageBackendConfig struct {
	// Backend type: "sqlite" (default) or "postgres"
	Backend string `mapstructure:"backend"`

	// SQLite-specific configuration
	SQLite SQLiteConfig `mapstructure:"sqlite"`

	// PostgreSQL-specific configuration
	Postgres PostgresConfig `mapstructure:"postgres"`

	// Migration configuration
	Migration MigrationStorageConfig `mapstructure:"migration"`
}

// SQLiteConfig holds SQLite storage configuration.
type SQLiteConfig struct {
	// Path to the SQLite database file (default: $LOOM_DATA_DIR/loom.db)
	Path string `mapstructure:"path"`

	// Enable SQLCipher encryption (default: false)
	Encrypt bool `mapstructure:"encrypt"`

	// Encryption key (or use LOOM_DB_KEY env var)
	EncryptionKey string `mapstructure:"encryption_key"`

	// Enable WAL mode for better concurrency (default: true)
	WALMode bool `mapstructure:"wal_mode"`
}

// PostgresConfig holds PostgreSQL storage configuration.
type PostgresConfig struct {
	// Connection parameters (used if DSN is empty)
	Host     string `mapstructure:"host"`
	Port     int32  `mapstructure:"port"`
	Database string `mapstructure:"database"`
	User     string `mapstructure:"user"`
	Password string `mapstructure:"password"`

	// Full DSN connection string (takes precedence over individual fields)
	DSN string `mapstructure:"dsn"`

	// Connection pool configuration
	Pool PostgresPoolConfig `mapstructure:"pool"`

	// SSL mode: "disable", "require", "verify-ca", "verify-full" (default: "require")
	SSLMode string `mapstructure:"ssl_mode"`

	// Default user ID for single-tenant mode (optional).
	// When set, requests without X-User-ID header use this value instead of rejecting.
	DefaultUserID string `mapstructure:"default_user_id"`

	// PostgreSQL schema to use (default: "public")
	Schema string `mapstructure:"schema"`

	// Soft delete configuration (PostgreSQL-specific)
	SoftDelete SoftDeleteStorageConfig `mapstructure:"soft_delete"`

	// Require X-User-ID header on all requests (default: true).
	// When false, requests without X-User-ID use default_user_id or "default-user".
	RequireUserID bool `mapstructure:"require_user_id"`

	// Supabase configures storage by Supabase project (session-mode pooler DSN)
	// instead of a raw DSN/host. Takes precedence over host fields but not `dsn`.
	Supabase SupabaseStorageConfig `mapstructure:"supabase"`
}

// SupabaseStorageConfig configures Loom storage against a Supabase project.
// When enabled, a session-mode (port 5432) pooler DSN is derived from these
// fields. database_password is sensitive: prefer LOOM_SUPABASE_DB_PASSWORD or
// the keyring over YAML.
type SupabaseStorageConfig struct {
	Enabled          bool   `mapstructure:"enabled"`
	ProjectRef       string `mapstructure:"project_ref"`
	DatabasePassword string `mapstructure:"database_password"`
	Region           string `mapstructure:"region"`
	PoolerHost       string `mapstructure:"pooler_host"`
	Database         string `mapstructure:"database"`
	ProjectURL       string `mapstructure:"project_url"`
	AnonKey          string `mapstructure:"anon_key"`
	ServiceRoleKey   string `mapstructure:"service_role_key"`
}

// PostgresPoolConfig holds PostgreSQL connection pool configuration.
type PostgresPoolConfig struct {
	// Maximum number of connections in the pool (default: 25)
	MaxConnections int32 `mapstructure:"max_connections"`

	// Minimum number of idle connections (default: 5)
	MinConnections int32 `mapstructure:"min_connections"`

	// Maximum time a connection can be idle before being closed (seconds, default: 300)
	MaxIdleTimeSeconds int32 `mapstructure:"max_idle_time_seconds"`

	// Maximum lifetime of a connection (seconds, default: 3600)
	MaxLifetimeSeconds int32 `mapstructure:"max_lifetime_seconds"`

	// Health check interval (seconds, default: 30)
	HealthCheckIntervalSeconds int32 `mapstructure:"health_check_interval_seconds"`
}

// MigrationStorageConfig holds migration behavior configuration.
type MigrationStorageConfig struct {
	// Automatically run migrations on startup (default: true)
	AutoMigrate bool `mapstructure:"auto_migrate"`

	// Target migration version (0 = latest)
	TargetVersion int32 `mapstructure:"target_version"`
}

// SoftDeleteStorageConfig holds soft-delete behavior configuration.
type SoftDeleteStorageConfig struct {
	// Enable soft delete (default: false for SQLite, true for PostgreSQL)
	Enabled bool `mapstructure:"enabled"`

	// Grace period before permanent deletion (seconds, default: 2592000 = 30 days)
	GracePeriodSeconds int32 `mapstructure:"grace_period_seconds"`

	// Interval for cleanup of expired soft-deleted records (seconds, default: 86400 = 1 day)
	CleanupIntervalSeconds int32 `mapstructure:"cleanup_interval_seconds"`
}

// CommunicationConfig holds tiered communication configuration for inter-agent messaging.
type CommunicationConfig struct {
	Store       CommunicationStoreConfig       `mapstructure:"store"`
	GC          CommunicationGCConfig          `mapstructure:"gc"`
	AutoPromote CommunicationAutoPromoteConfig `mapstructure:"auto_promote"`
	Policies    CommunicationPoliciesConfig    `mapstructure:"policies"`
}

// CommunicationStoreConfig holds reference store configuration.
type CommunicationStoreConfig struct {
	Backend  string `mapstructure:"backend"`   // memory | sqlite | redis (default: sqlite)
	Path     string `mapstructure:"path"`      // For sqlite (default: same as database.path)
	RedisURL string `mapstructure:"redis_url"` // For redis (e.g., "redis://localhost:6379/0")
}

// CommunicationGCConfig holds garbage collection configuration for references.
type CommunicationGCConfig struct {
	Enabled  bool   `mapstructure:"enabled"`  // Enable GC (default: true)
	Strategy string `mapstructure:"strategy"` // ref_counting | ttl | manual (default: ref_counting)
	Interval int    `mapstructure:"interval"` // GC interval in seconds (default: 300)
}

// CommunicationAutoPromoteConfig holds auto-promotion configuration (Tier 2).
type CommunicationAutoPromoteConfig struct {
	Enabled   bool  `mapstructure:"enabled"`   // Enable auto-promotion (default: true)
	Threshold int64 `mapstructure:"threshold"` // Size threshold in bytes (default: 10240 = 10KB)
}

// CommunicationPoliciesConfig holds policy overrides for specific message types.
type CommunicationPoliciesConfig struct {
	// Force always-reference for these message types (Tier 1)
	AlwaysReference []string `mapstructure:"always_reference"`

	// Force always-value for these message types (Tier 3)
	AlwaysValue []string `mapstructure:"always_value"`
}

// SharedMemoryConfig holds shared memory configuration.
type SharedMemoryConfig struct {
	Enabled              bool   `mapstructure:"enabled"`               // Enable shared memory (default: true)
	MaxMemoryBytes       int64  `mapstructure:"max_memory_bytes"`      // Max memory size (default: 1GB)
	ThresholdBytes       int64  `mapstructure:"threshold_bytes"`       // Threshold for using shared memory (default: 100KB)
	CompressionThreshold int64  `mapstructure:"compression_threshold"` // Compression threshold (default: 1MB)
	TTLSeconds           int64  `mapstructure:"ttl_seconds"`           // Time-to-live in seconds (default: 3600)
	DiskOverflow         bool   `mapstructure:"disk_overflow_enabled"` // Enable disk overflow (default: true, CRITICAL for preventing data loss)
	DiskCachePath        string `mapstructure:"disk_cache_path"`       // Disk cache path (default: /tmp/loom/cache)
	MaxDiskBytes         int64  `mapstructure:"max_disk_bytes"`        // Max disk cache size (default: 10GB)
}

// ObservabilityConfig holds observability configuration.
type ObservabilityConfig struct {
	Enabled  bool   `mapstructure:"enabled"`
	Provider string `mapstructure:"provider"` // hawk, otlp
	Mode     string `mapstructure:"mode"`     // embedded, service, none

	// Hawk service mode (requires -tags hawk)
	HawkEndpoint string `mapstructure:"hawk_endpoint"`
	HawkAPIKey   string `mapstructure:"hawk_api_key"` // From CLI/env only

	// Embedded mode (always available)
	StorageType   string `mapstructure:"storage_type"`   // memory, sqlite
	SQLitePath    string `mapstructure:"sqlite_path"`    // Path for SQLite storage
	FlushInterval string `mapstructure:"flush_interval"` // e.g., "5s", "30s"

	// OTel mode — exports to any OTLP HTTP backend (Opik, Jaeger, Tempo, etc.)
	OTLPEndpoint     string            `mapstructure:"otlp_endpoint"`      // Full OTLP HTTP URL
	OTLPHeaders      map[string]string `mapstructure:"otlp_headers"`       // e.g. Authorization: Bearer <key>
	OTLPInsecure     bool              `mapstructure:"otlp_insecure"`      // Use plaintext HTTP (local dev only)
	OTLPIncludeSpans []string          `mapstructure:"otlp_include_spans"` // Span name prefixes to export; empty = all

	// PreviewMaxChars bounds each text preview recorded on spans (prompts,
	// completions, LLM input messages, tool arguments and results), in runes.
	// Zero means observability.DefaultPreviewMaxChars (32768).
	PreviewMaxChars int `mapstructure:"preview_max_chars"`
}

// LoggingConfig holds logging configuration.
type LoggingConfig struct {
	Level  string `mapstructure:"level"`  // debug, info, warn, error
	Format string `mapstructure:"format"` // text, json
	File   string `mapstructure:"file"`   // File path for log output (optional, defaults to stdout/stderr)
}

// AgentsConfig holds configuration for multiple agents (for no-code deployment).
type AgentsConfig struct {
	// Agents is a map of agent ID to agent configuration
	Agents map[string]AgentConfig `mapstructure:"agents"`
}

// AgentConfig holds configuration for a single agent.
type AgentConfig struct {
	// Name is the agent name
	Name string `mapstructure:"name"`

	// Description is the agent description
	Description string `mapstructure:"description"`

	// BackendPath is the path to the backend YAML configuration file
	BackendPath string `mapstructure:"backend_path"`

	// SystemPrompt is the direct system prompt text (takes precedence over SystemPromptKey)
	SystemPrompt string `mapstructure:"system_prompt"`

	// SystemPromptKey is the key for loading the system prompt from promptio
	SystemPromptKey string `mapstructure:"system_prompt_key"`

	// MaxTurns is the maximum number of conversation turns
	MaxTurns int `mapstructure:"max_turns"`

	// MaxToolExecutions is the maximum number of tool executions per conversation
	MaxToolExecutions int `mapstructure:"max_tool_executions"`

	// EnableTracing enables observability tracing for this agent
	EnableTracing bool `mapstructure:"enable_tracing"`

	// PatternsDir is the directory containing pattern YAML files (optional)
	PatternsDir string `mapstructure:"patterns_dir"`

	// LLM is the LLM configuration specific to this agent (optional, defaults to server LLM)
	LLM *LLMConfig `mapstructure:"llm"`
}

// MCPConfig holds configuration for MCP servers (for Python tools and other MCP servers).
type MCPConfig struct {
	// Servers is a map of server name to MCP server configuration
	Servers map[string]MCPServerConfig `mapstructure:"servers"`
}

// MCPServerConfig holds configuration for a single MCP server.
type MCPServerConfig struct {
	// Command is the executable to run (e.g., "python3", "node")
	Command string `mapstructure:"command"`

	// Args are the command-line arguments (e.g., ["-m", "mcp_server.main"])
	Args []string `mapstructure:"args"`

	// Env are environment variables to set for the MCP server
	Env map[string]string `mapstructure:"env"`

	// Transport is the communication transport (default: "stdio")
	// Options: "stdio", "http", "sse", "streamable-http"
	Transport string `mapstructure:"transport"`

	// URL is the server URL (required for http/sse/streamable-http transport)
	URL string `mapstructure:"url"`

	// Headers are extra HTTP headers for http/sse/streamable-http transport.
	// Values support ${ENV_VAR} expansion at serve time, so secrets (e.g. an
	// Authorization bearer token) live in the environment, not the config file:
	//   headers: { Authorization: "Bearer ${OPENDATA_API_KEY}" }
	Headers map[string]string `mapstructure:"headers"`

	// EnableSessions enables session management (for streamable-http transport)
	EnableSessions bool `mapstructure:"enable_sessions"`

	// EnableResumption enables stream resumption (for streamable-http transport)
	EnableResumption bool `mapstructure:"enable_resumption"`

	// MaxResponseBytes bounds one JSON-RPC message from this server
	// (streamable-http only). 0 selects the 16 MiB default; raise it for a
	// server that legitimately returns more, or set
	// transport.MaxResponseLimit for effectively no limit. Ignored by stdio,
	// which is unbounded on purpose.
	MaxResponseBytes int64 `mapstructure:"max_response_bytes"`

	// Enabled controls whether this server should be started (default: true)
	// CRITICAL: This field MUST be explicitly written during add/update operations
	// to prevent the server being disabled on restart (Go zero-value is false).
	Enabled bool `mapstructure:"enabled"`

	// WorkingDir is the working directory for the MCP server process (optional)
	WorkingDir string `mapstructure:"working_dir"`

	// TrustAnnotations opts this server in to having its tool annotations
	// (readOnlyHint, destructiveHint) believed, so behavior.parallel_read_tools
	// may run its read-only tools concurrently. Default false.
	TrustAnnotations bool `mapstructure:"trust_annotations"`
}

// PromptsConfig holds configuration for PromptRegistry integration.
type PromptsConfig struct {
	// Source is the prompt source type: "file" (default)
	Source string `mapstructure:"source"`

	// FileDir is the directory for file-based prompts (FileRegistry)
	FileDir string `mapstructure:"file_dir"`

	// CacheSize is the maximum number of prompts to cache
	CacheSize int `mapstructure:"cache_size"`

	// EnableReload enables hot-reload for prompts
	EnableReload bool `mapstructure:"enable_reload"`
}

// ToolsConfig holds configuration for builtin tools.
type ToolsConfig struct {
	// WebSearch holds web search tool configuration
	WebSearch WebSearchConfig `mapstructure:"web_search"`

	// Permissions holds tool permission configuration
	Permissions ToolPermissionsConfig `mapstructure:"permissions"`

	// Hooks holds the library admission-policy bindings. Squashed so the
	// binding list is authored at `tools.hooks` itself (the documented shape),
	// not nested at `tools.hooks.hooks`.
	Hooks shuttle.HooksConfig `mapstructure:",squash"`

	// Executor holds tool executor configuration
	Executor ToolExecutorConfig `mapstructure:"executor"`

	// ShellExecute holds shell_execute tool configuration
	ShellExecute ShellExecuteConfig `mapstructure:"shell_execute"`

	// Lua holds the run_lua tool configuration (off by default). See
	// lua_tools.go and docs/architecture/lua-script-engine.md.
	Lua LuaToolsConfig `mapstructure:"lua"`
}

// ToolExecutorConfig holds tool executor settings.
type ToolExecutorConfig struct {
	// Timeout is the default tool execution timeout (default: 30s)
	TimeoutSeconds int `mapstructure:"timeout_seconds"`

	// MaxRetries is the maximum number of retry attempts (default: 3)
	MaxRetries int `mapstructure:"max_retries"`

	// RetryDelayMs is the delay between retries in milliseconds (default: 100)
	RetryDelayMs int `mapstructure:"retry_delay_ms"`

	// ConcurrentLimit is the maximum concurrent tool executions (default: 10)
	ConcurrentLimit int `mapstructure:"concurrent_limit"`
}

// ShellExecuteConfig holds shell_execute tool configuration.
type ShellExecuteConfig struct {
	// RestrictWrites enforces write restrictions to session directories (default: true)
	RestrictWrites bool `mapstructure:"restrict_writes"`

	// RestrictReads controls read access restrictions (default: "session")
	// Values: "session" (current session only), "all_sessions" (all sessions + docs)
	RestrictReads string `mapstructure:"restrict_reads"`

	// EnablePathValidation enables path traversal validation (default: true)
	EnablePathValidation bool `mapstructure:"enable_path_validation"`

	// Mode selects how commands run: "bash" (default: bash -c) or "jailed"
	// (a pure-Go shell interpreter in a child process that checks every
	// program launch against Policy; see docs/reference/shell-command-policy.md).
	Mode string `mapstructure:"mode"`

	// Policy names the shell policy jailed commands run under (default
	// "readonly"). A command-policy hook binding scoped to shell_execute must
	// name the same policy.
	Policy string `mapstructure:"policy"`

	// Policies defines named policies beyond the built-in "readonly", each
	// extending readonly or another of these.
	Policies map[string]ShellPolicyConfig `mapstructure:"policies"`

	// SearchPath lists the directories allowlisted programs are resolved in,
	// once at startup (default /usr/local/bin, /usr/bin, /bin).
	SearchPath []string `mapstructure:"search_path"`

	// MemoryBytes and FileBytes bound each jailed command (defaults 512 MiB
	// and 256 MiB). Memory is a hard limit on Linux and a watchdog elsewhere.
	MemoryBytes uint64 `mapstructure:"memory_bytes"`
	FileBytes   uint64 `mapstructure:"file_bytes"`

	// Strict runs jailed commands with set -u (default: true).
	Strict bool `mapstructure:"strict"`

	// ReadRoots and WriteRoots add directories jailed commands may read and
	// write, beyond the session's own directory (read) and the session's
	// scratchpad and artifact directories (write). The rest of LOOM_DATA_DIR
	// (the database, the server config, other sessions) is not readable.
	ReadRoots  []string `mapstructure:"read_roots"`
	WriteRoots []string `mapstructure:"write_roots"`
}

// ShellPolicyConfig is one named shell policy.
type ShellPolicyConfig struct {
	// Extends names the policy this one builds on (default "readonly").
	Extends string `mapstructure:"extends"`
	// Allow adds programs that run without approval (path confinement only).
	Allow []string `mapstructure:"allow"`
	// Never adds programs no approval can lift.
	Never []string `mapstructure:"never"`
}

// ToolPermissionsConfig holds tool permission settings.
type ToolPermissionsConfig struct {
	// RequireApproval requires user approval before executing tools (default: false)
	RequireApproval bool `mapstructure:"require_approval"`

	// YOLO mode bypasses all permission prompts (default: false)
	// Can be enabled via --yolo flag or LOOM_YOLO=true env var
	YOLO bool `mapstructure:"yolo"`

	// SafeFiles confines the file tools (file_read, file_write, edit_files) to
	// the workspace — the tool's working directory, the sandbox dir, the loom
	// data dir and temp. Off by default, for the same reason YOLO permissions
	// are on by default: an agent works in its own tree and an absolute path
	// its caller holds is not an escape. Turn it on where the agent is driven
	// against paths the deployment does not trust.
	// --safe-files flag, tools.permissions.safe_files, or LOOM_FILE_SAFE_MODE.
	SafeFiles bool `mapstructure:"safe_files"`

	// AllowedTools is a list of tool names that are always allowed without prompts
	// Empty list means all tools require approval (if RequireApproval is true)
	AllowedTools []string `mapstructure:"allowed_tools"`

	// DisabledTools is a list of tool names that are never allowed
	DisabledTools []string `mapstructure:"disabled_tools"`

	// DefaultAction is the default action when user doesn't respond (allow, deny)
	// Default: "deny"
	DefaultAction string `mapstructure:"default_action"`

	// TimeoutSeconds is how long to wait for user response (default: 300)
	TimeoutSeconds int `mapstructure:"timeout_seconds"`
}

// SentinelConfig holds Sentinel (trace-debugging meta-agent) settings.
// Only the Phoenix access block is implemented; detectors and incidents are
// planned.
type SentinelConfig struct {
	// Phoenix is the Go-side Phoenix REST access, shared by the
	// ask_phoenix_assistant tool and future fixture export.
	Phoenix SentinelPhoenixConfig `mapstructure:"phoenix"`
}

// SentinelPhoenixConfig configures the narrow Phoenix REST client.
type SentinelPhoenixConfig struct {
	// BaseURL is the Phoenix origin, e.g. "http://10.27.87.243:6006".
	BaseURL string `mapstructure:"base_url"`

	// Project is the default Phoenix project traces are looked up in.
	Project string `mapstructure:"project"`

	// APIKeyEnv names the environment variable holding the Phoenix API key.
	// The key itself is never written to config. Default: PHOENIX_API_KEY.
	APIKeyEnv string `mapstructure:"api_key_env"`

	// RequestTimeout bounds one non-streaming request (e.g. "15s").
	RequestTimeout string `mapstructure:"request_timeout"`

	// MaxPages bounds how many pages a listing follows.
	MaxPages int `mapstructure:"max_pages"`

	// MaxResponseBytes bounds one response body.
	MaxResponseBytes int64 `mapstructure:"max_response_bytes"`

	// ReadMaxValueChars bounds each attribute value phoenix_list_spans returns
	// to the model. Zero means phoenixread.DefaultMaxValueChars.
	ReadMaxValueChars int `mapstructure:"read_max_value_chars"`

	// Assistant configures the ask_phoenix_assistant tool.
	Assistant SentinelAssistantConfig `mapstructure:"assistant"`
}

// SentinelAssistantConfig configures ask_phoenix_assistant, which drives
// Phoenix's assistant (PXI) headlessly through /v1/agent_sessions.
type SentinelAssistantConfig struct {
	// Enabled registers the tool for agents that list it in tools.builtin.
	Enabled bool `mapstructure:"enabled"`

	// Model is the model PXI runs on. Phoenix resolves the provider
	// credentials on its side (Settings -> AI Providers).
	Model SentinelAssistantModelConfig `mapstructure:"model"`

	// ApproveTools lists PXI tool names allowed to run when PXI asks for
	// approval. Everything else is denied. Keep it to read-only tools.
	ApproveTools []string `mapstructure:"approve_tools"`

	// Timeout bounds one tool call end to end (e.g. "120s").
	Timeout string `mapstructure:"timeout"`

	// MaxApprovalRounds bounds approval continuations per call.
	MaxApprovalRounds int `mapstructure:"max_approval_rounds"`

	// RecordLocalTraces asks Phoenix to record PXI's own turns as traces in
	// its assistant project so PXI's model spend can be read back.
	RecordLocalTraces bool `mapstructure:"record_local_traces"`
}

// SentinelAssistantModelConfig mirrors Phoenix's AgentModelSelection.
type SentinelAssistantModelConfig struct {
	// ProviderType is "builtin" or "custom".
	ProviderType string `mapstructure:"provider_type"`
	// Provider is a Phoenix ModelProvider enum value such as ANTHROPIC,
	// OPENAI, AWS or GOOGLE (builtin only).
	Provider string `mapstructure:"provider"`
	// ProviderID is the stored custom provider record (custom only).
	ProviderID string `mapstructure:"provider_id"`
	// ModelName is the model identifier Phoenix passes to the provider.
	ModelName string `mapstructure:"model_name"`
}

// WebSearchConfig holds web search API keys.
type WebSearchConfig struct {
	// BraveAPIKey for Brave Search API (from CLI/env/keyring only)
	BraveAPIKey string `mapstructure:"brave_api_key"`

	// TavilyAPIKey for Tavily AI Search API (from CLI/env/keyring only)
	TavilyAPIKey string `mapstructure:"tavily_api_key"`

	// SerpAPIKey for SerpAPI (from CLI/env/keyring only)
	SerpAPIKey string `mapstructure:"serpapi_key"`

	// DefaultProvider is the default web search provider to use
	DefaultProvider string `mapstructure:"default_provider"`

	// Endpoints holds API endpoint URLs (configurable for proxies or self-hosted)
	Endpoints WebSearchEndpointsConfig `mapstructure:"endpoints"`

	// TimeoutSeconds is the HTTP client timeout for search requests (default: 30)
	TimeoutSeconds int `mapstructure:"timeout_seconds"`
}

// WebSearchEndpointsConfig holds configurable API endpoints for web search.
type WebSearchEndpointsConfig struct {
	// Brave is the Brave Search API endpoint (default: https://api.search.brave.com/res/v1/web/search)
	Brave string `mapstructure:"brave"`

	// Tavily is the Tavily API endpoint (default: https://api.tavily.com/search)
	Tavily string `mapstructure:"tavily"`

	// SerpAPI is the SerpAPI endpoint (default: https://serpapi.com/search)
	SerpAPI string `mapstructure:"serpapi"`

	// DuckDuckGo is the DuckDuckGo API endpoint (default: https://api.duckduckgo.com/)
	DuckDuckGo string `mapstructure:"duckduckgo"`
}

// LearningConfig holds configuration for the learning agent (self-improvement system).
// This can be configured via:
// 1. Config file (looms.yaml) - basic settings
// 2. YAML files in $LOOM_DATA_DIR/learning/ - full declarative config (preferred)
// 3. CLI flags - for quick overrides
// ExecutionLogConfig configures the durable execution log. When enabled,
// every agent the server builds from config records a write-ahead event
// before each LLM and tool call, and `loom sessions resume` can finish a turn a
// crash interrupted without re-running calls that already ran. Off by
// default: it adds two database writes per LLM or tool call, and it needs a
// storage backend with the execution_events migration. Turns that ran with
// it off cannot be resumed (resume refuses them).
type ExecutionLogConfig struct {
	Enabled bool `mapstructure:"enabled"`
}

type LearningConfig struct {
	// Enabled enables the learning agent (default: true)
	Enabled bool `mapstructure:"enabled"`

	// ConfigPath is the path to a LearningAgentConfig YAML file
	// If set, this takes precedence over inline config
	ConfigPath string `mapstructure:"config_path"`

	// ConfigDir is a directory containing LearningAgentConfig YAML files
	// All *.yaml files in this directory will be loaded
	// Default: $LOOM_DATA_DIR/learning/
	ConfigDir string `mapstructure:"config_dir"`

	// AutonomyLevel controls how improvements are applied
	// Values: "manual" (default), "human_approval", "full"
	AutonomyLevel string `mapstructure:"autonomy_level"`

	// AnalysisInterval is how often to analyze judge results
	// Format: Go duration string (e.g., "1h", "30m")
	// Default: "1h"
	AnalysisInterval string `mapstructure:"analysis_interval"`

	// Domains to analyze (empty = all domains)
	Domains []string `mapstructure:"domains"`
}

// SchedulerConfig holds workflow scheduler configuration.
type SchedulerConfig struct {
	// Enabled enables the workflow scheduler (default: false)
	Enabled bool `mapstructure:"enabled"`

	// WorkflowDir is the directory containing workflow YAML files with schedule sections
	// Default: $LOOM_DATA_DIR/workflows/
	WorkflowDir string `mapstructure:"workflow_dir"`

	// DBPath is the path to the scheduler SQLite database. On a single-database
	// install (SQLite backend, not encrypted) schedules live in loom.db and an
	// existing file here is folded into it at startup.
	// Default: $LOOM_DATA_DIR/scheduler.db
	DBPath string `mapstructure:"db_path"`

	// HotReload enables automatic reloading when workflow files change (default: true)
	HotReload bool `mapstructure:"hot_reload"`
}

// fixMCPEnvCase restores the original case of MCP environment variable keys.
// Viper lowercases all keys when reading YAML, which breaks env vars like WORKSPACES_API_URL.
// This function reads the YAML file directly to extract the original case.
func fixMCPEnvCase(config *Config, configFile string) error {
	// Validate and sanitize config file path to prevent path traversal attacks
	if configFile == "" {
		return fmt.Errorf("config file path is empty")
	}

	// Clean the path to prevent path traversal (removes ../, ./, etc.)
	cleanPath := filepath.Clean(configFile)

	// Ensure the path is absolute (Viper should always return absolute paths)
	if !filepath.IsAbs(cleanPath) {
		return fmt.Errorf("config file path must be absolute: %s", cleanPath)
	}

	// Read the YAML file directly
	// #nosec G304 -- cleanPath is from viper.ConfigFileUsed() (already loaded and validated),
	// sanitized with filepath.Clean(), and validated as absolute path. User controls this via
	// --config flag anyway, so no additional security risk beyond what user already has.
	data, err := os.ReadFile(cleanPath)
	if err != nil {
		return fmt.Errorf("failed to read config file: %w", err)
	}

	// Parse as generic YAML (preserves case)
	var rawConfig map[string]interface{}
	if err := yaml.Unmarshal(data, &rawConfig); err != nil {
		return fmt.Errorf("failed to parse YAML: %w", err)
	}

	// Navigate to mcp.servers section
	mcpSection, ok := rawConfig["mcp"].(map[string]interface{})
	if !ok {
		return nil // No MCP section, nothing to fix
	}

	serversSection, ok := mcpSection["servers"].(map[string]interface{})
	if !ok {
		return nil // No servers section, nothing to fix
	}

	// For each MCP server in the config
	for serverName, serverConfig := range config.MCP.Servers {
		// Get the raw server config from YAML (preserves case)
		rawServerConfig, ok := serversSection[serverName].(map[string]interface{})
		if !ok {
			continue // Server not in YAML, skip
		}

		// Get the env section (preserves case)
		rawEnv, ok := rawServerConfig["env"].(map[string]interface{})
		if !ok {
			continue // No env section, skip
		}

		// Fix case for env vars from YAML while preserving vars from other sources
		// (e.g., environment variable overrides via Viper's AutomaticEnv)
		for originalKey, value := range rawEnv {
			// Convert value to string
			var strValue string
			switch v := value.(type) {
			case string:
				strValue = v
			case int, int64, float64, bool:
				strValue = fmt.Sprintf("%v", v)
			default:
				strValue = fmt.Sprintf("%v", v)
			}

			// Find and replace the lowercased version with correct case
			// Viper lowercases YAML keys, so we need to find the lowercased key
			lowercasedKey := strings.ToLower(originalKey)

			// If the lowercased key exists and is different from original, replace it
			if _, exists := serverConfig.Env[lowercasedKey]; exists && lowercasedKey != originalKey {
				delete(serverConfig.Env, lowercasedKey)
			}

			// Set with original case (updates value if key already exists with correct case)
			serverConfig.Env[originalKey] = strValue
		}

		// Update the config
		config.MCP.Servers[serverName] = serverConfig
	}

	return nil
}

// fixMCPEnabledDefault reads the raw YAML to determine whether each MCP server
// explicitly sets enabled: false. If the field is absent, it defaults to true,
// since listing a server in config implies the user wants it running.
// This works around Go's bool zero-value (false) conflating "unset" with "disabled".
func fixMCPEnabledDefault(config *Config, configFile string) error {
	if configFile == "" {
		return nil
	}

	cleanPath := filepath.Clean(configFile)
	if !filepath.IsAbs(cleanPath) {
		return fmt.Errorf("config file path must be absolute: %s", cleanPath)
	}

	// #nosec G304 -- same justification as fixMCPEnvCase
	data, err := os.ReadFile(cleanPath)
	if err != nil {
		return fmt.Errorf("failed to read config file: %w", err)
	}

	var rawConfig map[string]interface{}
	if err := yaml.Unmarshal(data, &rawConfig); err != nil {
		return fmt.Errorf("failed to parse YAML: %w", err)
	}

	mcpSection, ok := rawConfig["mcp"].(map[string]interface{})
	if !ok {
		return nil
	}

	serversSection, ok := mcpSection["servers"].(map[string]interface{})
	if !ok {
		return nil
	}

	for serverName, serverConfig := range config.MCP.Servers {
		rawServer, ok := serversSection[serverName].(map[string]interface{})
		if !ok {
			continue
		}

		// If "enabled" is not explicitly present in the YAML, default to true
		if _, hasEnabled := rawServer["enabled"]; !hasEnabled {
			serverConfig.Enabled = true
			config.MCP.Servers[serverName] = serverConfig
		}
	}

	return nil
}

// LoadConfig loads configuration from multiple sources with proper priority:
// 1. Command line flags (highest priority)
// 2. Config file
// 3. Environment variables
// 4. Defaults (lowest priority)
func LoadConfig(cfgFile string) (*Config, error) {
	// Set defaults
	setDefaults()

	// Setup config file
	if cfgFile != "" {
		// Use config file from flag
		viper.SetConfigFile(cfgFile)
	} else {
		// Search for config in standard locations
		// Config search paths (in order of priority)
		viper.AddConfigPath(loomconfig.GetLoomDataDir()) // Loom data directory (respects LOOM_DATA_DIR)
		viper.AddConfigPath(".")                         // Current directory
		viper.AddConfigPath("/etc/loom/")                // System-wide
		viper.SetConfigName(DefaultConfigFileName)       // looms.yaml
		viper.SetConfigType("yaml")
	}

	// Read config file (if it exists)
	if err := viper.ReadInConfig(); err != nil {
		if _, ok := err.(viper.ConfigFileNotFoundError); !ok {
			// Config file was found but another error occurred
			return nil, fmt.Errorf("error reading config file %s: %w", viper.ConfigFileUsed(), err)
		}
		// Config file not found; using defaults + env vars + flags
	}

	// Bind environment variables.
	// SetEnvKeyReplacer maps dots in config keys to underscores in env var names,
	// e.g. storage.postgres.dsn → LOOM_STORAGE_POSTGRES_DSN.
	viper.SetEnvPrefix("LOOM")
	viper.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
	viper.AutomaticEnv()

	// Unmarshal config
	// Note: Viper lowercases all keys, including map keys. This is fixed later
	// by fixMCPEnvCase() which restores original case from YAML for MCP env vars.
	var config Config
	if err := viper.Unmarshal(&config, withStringToStringMapHook); err != nil {
		if vars := malformedMapEnvVars(err); len(vars) > 0 {
			return nil, fmt.Errorf("failed to unmarshal config (check %s): %w", strings.Join(vars, ", "), err)
		}
		return nil, fmt.Errorf("failed to unmarshal config: %w", err)
	}

	// Set DataDir from environment or default
	// This must be done after unmarshal since it's not loaded from config file
	config.DataDir = loomconfig.GetLoomDataDir()

	// Provider aliases ("vercel") become canonical names here, once, so
	// nothing downstream sees an alias.
	normalizeProviderNames(&config)

	// Load secrets from keyring if not provided via CLI/env
	// Non-fatal: keyring might not be available - user can provide secrets via CLI/env
	_ = loadSecretsFromKeyring(&config)

	// Derive Supabase auth issuer/JWKS URL from the project ref when not set.
	deriveSupabaseAuthDefaults(&config)

	// Convenience env var for the Supabase storage DB password (shorter than the
	// nested LOOM_STORAGE_POSTGRES_SUPABASE_DATABASE_PASSWORD).
	if v := os.Getenv("LOOM_SUPABASE_DB_PASSWORD"); v != "" {
		config.Storage.Postgres.Supabase.DatabasePassword = v
	}

	// Fix MCP environment variable case (Viper lowercases all keys)
	// This must be done after unmarshal to restore original case from YAML
	configFile := viper.ConfigFileUsed()
	if configFile != "" {
		if err := fixMCPEnvCase(&config, configFile); err != nil {
			// Non-fatal: log warning but don't fail
			fmt.Fprintf(os.Stderr, "Warning: failed to restore MCP env var case: %v\n", err)
		}
	}

	// Fix MCP server enabled defaults: Go's bool zero-value is false, but servers
	// listed in config should default to enabled unless explicitly set to false.
	if configFile != "" {
		if err := fixMCPEnabledDefault(&config, configFile); err != nil {
			// Non-fatal: log warning but don't fail
			fmt.Fprintf(os.Stderr, "Warning: failed to fix MCP enabled defaults: %v\n", err)
		}
	}

	return &config, nil
}

// withStringToStringMapHook adds stringToStringMapHook to viper's default
// decode hooks (duration and string-slice parsing), keeping them intact.
func withStringToStringMapHook(c *mapstructure.DecoderConfig) {
	c.DecodeHook = mapstructure.ComposeDecodeHookFunc(c.DecodeHook, stringToStringMapHook)
}

// stringToStringMapHook decodes a string into a map[string]string field. The
// only way a string reaches such a field is an environment variable (e.g.
// LOOM_LLM_LITELLM_EXTRA_HEADERS) overriding a map key, and without this hook
// mapstructure either fails the whole load or silently decodes it to nil.
//
// Accepted forms:
//   - a JSON object: {"X-Team":"a","X-Trace":"b"} (use this when a value
//     contains a comma)
//   - comma-separated key=value pairs: X-Team=a,X-Trace=b (split on the first
//     '=', so values may contain '=', e.g. base64 padding)
//
// An empty or all-whitespace string decodes to an empty map. Any other
// string is an error, so a malformed value fails loudly instead of being
// dropped. The error never contains the value or any part of it: these maps
// hold HTTP headers, and a likely typo such as "Authorization: Bearer <token>"
// (colon instead of '=') would otherwise print the credential at startup. It
// names the entry's position instead; mapstructure adds the config key and
// LoadConfig adds the environment variable.
func stringToStringMapHook(from, to reflect.Type, data any) (any, error) {
	if from.Kind() != reflect.String || to != reflect.TypeOf(map[string]string(nil)) {
		return data, nil
	}
	raw := strings.TrimSpace(data.(string))
	out := map[string]string{}
	if raw == "" {
		return out, nil
	}
	if strings.HasPrefix(raw, "{") {
		if err := json.Unmarshal([]byte(raw), &out); err != nil {
			// Report only the byte offset of a syntax error: json error text
			// can quote parts of the input.
			var syntaxErr *json.SyntaxError
			if errors.As(err, &syntaxErr) {
				return nil, &malformedMapError{reason: fmt.Sprintf(
					"value is not a valid JSON object of strings (syntax error at byte %d)", syntaxErr.Offset)}
			}
			return nil, &malformedMapError{reason: "value is not a valid JSON object of strings (truncated, or an entry is not a string)"}
		}
		return out, nil
	}
	pairs := strings.Split(raw, ",")
	for i, pair := range pairs {
		k, v, ok := strings.Cut(pair, "=")
		k = strings.TrimSpace(k)
		if !ok || k == "" {
			return nil, &malformedMapError{reason: fmt.Sprintf(
				"entry %d of %d is not key=value (or use a JSON object)", i+1, len(pairs))}
		}
		out[k] = strings.TrimSpace(v)
	}
	return out, nil
}

// malformedMapError is returned by stringToStringMapHook. Its message
// describes what is wrong and where, and deliberately carries no part of the
// value (which may hold a credential) so it is safe to print and log.
type malformedMapError struct {
	reason string
}

func (e *malformedMapError) Error() string {
	return e.reason + "; the value is not shown because it may contain a credential"
}

// malformedMapEnvVars walks a config decode error and returns the environment
// variable name for every map key that stringToStringMapHook rejected, e.g.
// llm.litellm_extra_headers -> LOOM_LLM_LITELLM_EXTRA_HEADERS (same mapping
// as the env key replacer in LoadConfig).
func malformedMapEnvVars(err error) []string {
	var vars []string
	var walk func(error)
	walk = func(e error) {
		if e == nil {
			return
		}
		var malformed *malformedMapError
		if decErr, ok := e.(*mapstructure.DecodeError); ok && errors.As(decErr.Unwrap(), &malformed) {
			vars = append(vars, "LOOM_"+strings.ToUpper(strings.ReplaceAll(decErr.Name(), ".", "_")))
			return
		}
		switch u := e.(type) {
		case interface{ Unwrap() []error }:
			for _, inner := range u.Unwrap() {
				walk(inner)
			}
		case interface{ Unwrap() error }:
			walk(u.Unwrap())
		}
	}
	walk(err)
	return vars
}

// setDefaults sets default configuration values.
func setDefaults() {
	// Server defaults
	viper.SetDefault("server.port", 60051)
	viper.SetDefault("server.host", defaultServerHost)
	viper.SetDefault("server.enable_reflection", false)
	viper.SetDefault("server.insecure_admin", false)
	viper.SetDefault("server.allow_time_override", false)
	viper.SetDefault("server.allow_assistant_override", false)
	viper.SetDefault("skip_embedded_agents", false)
	viper.SetDefault("patterns_dir", "")

	// Decision layer server-level endpoint (registered so AutomaticEnv binds
	// LOOM_DECISION_BASE_URL and LOOM_DECISION_ALLOW_INSECURE_HTTP).
	viper.SetDefault("decision.base_url", "")
	viper.SetDefault("decision.allow_insecure_http", false)

	// Clarification defaults
	viper.SetDefault("server.clarification.rpc_timeout_seconds", 5)
	viper.SetDefault("server.clarification.channel_send_timeout_ms", 100)

	// A browser on the same machine can reach a loopback server.
	viper.SetDefault("server.cors.enabled", false)
	viper.SetDefault("server.cors.allowed_origins", []string{})
	viper.SetDefault("server.cors.allowed_methods", []string{"GET", "POST", "PUT", "DELETE", "OPTIONS", "PATCH"})
	viper.SetDefault("server.cors.allowed_headers", []string{"*"})
	viper.SetDefault("server.cors.exposed_headers", []string{"Content-Length", "Content-Type"})
	viper.SetDefault("server.cors.allow_credentials", false) // MUST be false with wildcard origins
	viper.SetDefault("server.cors.max_age", 86400)           // 24 hours

	// Auth (Supabase JWT). Keys are registered (even empty) so AutomaticEnv binds
	// e.g. LOOM_SERVER_AUTH_SUPABASE_JWT_SECRET on Unmarshal.
	viper.SetDefault("server.auth.enabled", false)
	viper.SetDefault("server.auth.provider", "supabase")
	viper.SetDefault("server.auth.mode", "required")
	viper.SetDefault("server.auth.supabase.project_ref", "")
	viper.SetDefault("server.auth.supabase.jwt_secret", "")
	viper.SetDefault("server.auth.supabase.jwks_url", "")
	viper.SetDefault("server.auth.supabase.audience", "authenticated")
	viper.SetDefault("server.auth.supabase.issuer", "")

	// LLM defaults
	viper.SetDefault("llm.provider", "anthropic")
	viper.SetDefault("llm.scheduler_enabled", false)
	viper.SetDefault("llm.max_active_conversations", 0)
	viper.SetDefault("llm.max_door_queue", 0)
	viper.SetDefault("llm.anthropic_model", "claude-sonnet-4-5-20250929")
	viper.SetDefault("llm.bedrock_region", "us-west-2")
	viper.SetDefault("llm.bedrock_model_id", "us.anthropic.claude-sonnet-4-5-20250929-v1:0") // Cross-region inference profile
	viper.SetDefault("llm.bedrock_mantle_region", "")                                        // empty = inherit llm.bedrock_region
	viper.SetDefault("llm.bedrock_mantle_endpoint", "")
	viper.SetDefault("llm.bedrock_mantle_model", bedrockmantle.DefaultModel)
	viper.SetDefault("llm.vercel_gateway_model", "") // no default: a default would go stale with the gateway catalog
	viper.SetDefault("llm.vercel_gateway_endpoint", "")
	viper.SetDefault("llm.vercel_gateway_oidc", false)
	viper.SetDefault("llm.vercel_gateway_oidc_token_file", "")
	viper.SetDefault("llm.ollama_endpoint", "http://localhost:11434")
	viper.SetDefault("llm.ollama_model", "llama3.1:8b")
	viper.SetDefault("llm.openai_model", "gpt-4.1")
	viper.SetDefault("llm.azure_openai_endpoint", "")
	viper.SetDefault("llm.azure_openai_deployment_id", "")
	viper.SetDefault("llm.mistral_model", "mistral-large-latest")
	viper.SetDefault("llm.gemini_model", "gemini-3-flash-preview")
	viper.SetDefault("llm.huggingface_model", "meta-llama/Meta-Llama-3.1-70B-Instruct")
	// 0 = not configured: each provider applies its own default, and Bedrock
	// leaves the field out of the request (some models reject it).
	viper.SetDefault("llm.temperature", 0)
	viper.SetDefault("llm.max_tokens", 4096)
	viper.SetDefault("llm.timeout_seconds", 0)
	viper.SetDefault("llm.concurrency_limit", 2)

	// LLM credentials (env/keyring/CLI only). Registered empty so AutomaticEnv
	// binds e.g. LOOM_LLM_BEDROCK_BEARER_TOKEN on Unmarshal; without a known key
	// viper silently drops the env var. An empty default is indistinguishable
	// from "unset" after Unmarshal, so the keyring fallback still applies.
	viper.SetDefault("llm.anthropic_api_key", "")
	viper.SetDefault("llm.bedrock_access_key_id", "")
	viper.SetDefault("llm.bedrock_secret_access_key", "")
	viper.SetDefault("llm.bedrock_session_token", "")
	viper.SetDefault("llm.bedrock_bearer_token", "")
	viper.SetDefault("llm.chatgpt_profile", "default")
	viper.SetDefault("llm.chatgpt_model", "")
	viper.SetDefault("llm.openai_api_key", "")
	viper.SetDefault("llm.azure_openai_api_key", "")
	viper.SetDefault("llm.azure_openai_entra_token", "")
	viper.SetDefault("llm.mistral_api_key", "")
	viper.SetDefault("llm.gemini_api_key", "")
	viper.SetDefault("llm.huggingface_token", "")
	viper.SetDefault("llm.litellm_api_key", "")
	viper.SetDefault("llm.vercel_gateway_api_key", "")

	// Non-secret LLM keys with no built-in value, registered for the same
	// reason: without a known key, LOOM_LLM_BEDROCK_PROFILE etc. are dropped.
	// Every consumer tests these with == "" / len() == 0, so an empty default
	// behaves exactly like an absent key. The headers env var is a string;
	// withStringToStringMapHook decodes it.
	viper.SetDefault("llm.bedrock_profile", "")
	viper.SetDefault("llm.litellm_endpoint", "")
	viper.SetDefault("llm.litellm_model", "")
	viper.SetDefault("llm.litellm_extra_headers", map[string]string{})

	// Database defaults (legacy - use loom data directory)
	defaultDBPath := filepath.Join(loomconfig.GetLoomDataDir(), "loom.db")
	viper.SetDefault("database.path", defaultDBPath)
	viper.SetDefault("database.driver", "sqlite")

	// Storage backend defaults
	viper.SetDefault("storage.backend", "sqlite")
	viper.SetDefault("storage.sqlite.path", defaultDBPath)
	viper.SetDefault("storage.sqlite.wal_mode", true)
	viper.SetDefault("storage.postgres.dsn", "")
	viper.SetDefault("storage.postgres.host", "")
	viper.SetDefault("storage.postgres.port", 5432)
	viper.SetDefault("storage.postgres.ssl_mode", "require")
	viper.SetDefault("storage.postgres.schema", "public")
	viper.SetDefault("storage.postgres.pool.max_connections", 25)
	viper.SetDefault("storage.postgres.pool.min_connections", 5)
	viper.SetDefault("storage.postgres.pool.max_idle_time_seconds", 300)
	viper.SetDefault("storage.postgres.pool.max_lifetime_seconds", 3600)
	viper.SetDefault("storage.postgres.pool.health_check_interval_seconds", 30)
	// Supabase storage keys (registered so AutomaticEnv binds them on Unmarshal).
	viper.SetDefault("storage.postgres.supabase.enabled", false)
	viper.SetDefault("storage.postgres.supabase.project_ref", "")
	viper.SetDefault("storage.postgres.supabase.database_password", "")
	viper.SetDefault("storage.postgres.supabase.region", "")
	viper.SetDefault("storage.postgres.supabase.pooler_host", "")
	viper.SetDefault("storage.postgres.supabase.database", "")
	viper.SetDefault("storage.migration.auto_migrate", true)
	viper.SetDefault("storage.postgres.soft_delete.grace_period_seconds", 2592000)   // 30 days
	viper.SetDefault("storage.postgres.soft_delete.cleanup_interval_seconds", 86400) // 1 day

	// Communication defaults (SQLite-backed, auto-promote enabled)
	viper.SetDefault("communication.store.backend", "sqlite")
	viper.SetDefault("communication.store.path", defaultDBPath) // Reuse same database as sessions
	viper.SetDefault("communication.gc.enabled", true)
	viper.SetDefault("execution_log.enabled", false)
	viper.SetDefault("communication.gc.strategy", "ref_counting")
	viper.SetDefault("communication.gc.interval", 300) // 5 minutes
	viper.SetDefault("communication.auto_promote.enabled", true)
	viper.SetDefault("communication.auto_promote.threshold", 10240) // 10KB
	viper.SetDefault("communication.policies.always_reference", []string{"session_state", "workflow_context", "collaboration_state"})
	viper.SetDefault("communication.policies.always_value", []string{"control", "pattern_ref"})

	// Observability defaults (enabled by default)
	viper.SetDefault("observability.enabled", true)
	viper.SetDefault("observability.provider", "hawk")

	// Logging defaults
	viper.SetDefault("logging.level", "info")
	viper.SetDefault("logging.format", "text")

	// Tool permissions defaults
	viper.SetDefault("tools.permissions.require_approval", false)
	viper.SetDefault("tools.permissions.yolo", true) // Default to YOLO mode for autonomous operation
	viper.SetDefault("tools.permissions.default_action", "deny")
	viper.SetDefault("tools.permissions.timeout_seconds", 300)

	// Tool injection defaults.
	//   tools.minimal=true suppresses the five always-on auto-injected tools
	//     (shell_execute, workspace, tool_search, graph_memory, task_board).
	//     Communication and UI app tools are still injected.
	//   tools.none=true is stricter: ALSO suppresses communication
	//     (send_message, publish, shared_memory_*) and UI app tools, so an
	//     agent ends up with EXACTLY what its YAML lists. tools.none implies
	//     tools.minimal semantics.
	// Default both false to preserve existing behavior.
	viper.SetDefault("tools.minimal", false)
	viper.SetDefault("tools.none", false)
	setLuaDefaults()

	// Sentinel defaults. Only Phoenix access is implemented; the tool is off
	// until sentinel.phoenix.assistant.enabled is set.
	viper.SetDefault("sentinel.phoenix.project", "default")
	viper.SetDefault("sentinel.phoenix.api_key_env", "PHOENIX_API_KEY")
	viper.SetDefault("sentinel.phoenix.request_timeout", "15s")
	viper.SetDefault("sentinel.phoenix.max_pages", 20)
	viper.SetDefault("sentinel.phoenix.max_response_bytes", 8<<20)
	viper.SetDefault("sentinel.phoenix.assistant.enabled", false)
	viper.SetDefault("sentinel.phoenix.assistant.model.provider_type", "builtin")
	viper.SetDefault("sentinel.phoenix.assistant.model.provider", "ANTHROPIC")
	viper.SetDefault("sentinel.phoenix.assistant.timeout", "120s")
	viper.SetDefault("sentinel.phoenix.assistant.max_approval_rounds", 4)
	viper.SetDefault("sentinel.phoenix.assistant.record_local_traces", true)
	// Check LOOM_YOLO environment variable
	if os.Getenv("LOOM_YOLO") == "true" || os.Getenv("LOOM_YOLO") == "1" {
		viper.Set("tools.permissions.yolo", true)
	}

	// Prompts defaults
	// Prompts are optional - agents use hardcoded fallbacks if not configured
	// Users must explicitly enable prompts in their config if desired
	viper.SetDefault("prompts.source", "") // Empty = disabled, agents use fallbacks
	viper.SetDefault("prompts.file_dir", "./prompts")
	viper.SetDefault("prompts.cache_size", 1000)
	viper.SetDefault("prompts.enable_reload", true)

	// Tools defaults
	viper.SetDefault("tools.web_search.default_provider", "tavily")
	viper.SetDefault("tools.web_search.timeout_seconds", 30)
	viper.SetDefault("tools.web_search.endpoints.brave", "https://api.search.brave.com/res/v1/web/search")
	viper.SetDefault("tools.web_search.endpoints.tavily", "https://api.tavily.com/search")
	viper.SetDefault("tools.web_search.endpoints.serpapi", "https://serpapi.com/search")
	viper.SetDefault("tools.web_search.endpoints.duckduckgo", "https://api.duckduckgo.com/")
	// Web search credentials (env/keyring only), registered so AutomaticEnv
	// binds LOOM_TOOLS_WEB_SEARCH_*_KEY on Unmarshal. The keyring fallback
	// tests != "", so an empty default leaves it unchanged.
	viper.SetDefault("tools.web_search.brave_api_key", "")
	viper.SetDefault("tools.web_search.tavily_api_key", "")
	viper.SetDefault("tools.web_search.serpapi_key", "")

	// Tool executor defaults
	viper.SetDefault("tools.executor.timeout_seconds", 30)
	viper.SetDefault("tools.executor.max_retries", 3)
	viper.SetDefault("tools.executor.retry_delay_ms", 100)
	viper.SetDefault("tools.executor.concurrent_limit", 10)

	// Learning agent defaults
	viper.SetDefault("learning.enabled", true)
	viper.SetDefault("learning.autonomy_level", "manual")
	viper.SetDefault("learning.analysis_interval", "1h")
	defaultLearningDir := filepath.Join(loomconfig.GetLoomDataDir(), "learning")
	viper.SetDefault("learning.config_dir", defaultLearningDir)

	// Docker defaults (platform-aware socket paths)
	viper.SetDefault("docker.cleanup_interval_seconds", 300)
	viper.SetDefault("docker.default_rotation_hours", 4)
	viper.SetDefault("docker.default_max_executions", 1000)
	// Socket paths are detected at runtime if not configured

	// TUI defaults
	viper.SetDefault("tui.server_addr", "localhost:60051")
	viper.SetDefault("tui.http_addr", "localhost:5006")
	viper.SetDefault("tui.theme", "auto")

	// Shared memory defaults (use temp dir, not hardcoded /tmp)
	defaultCachePath := filepath.Join(os.TempDir(), "loom", "cache")
	viper.SetDefault("shared_memory.enabled", true)
	viper.SetDefault("shared_memory.max_memory_bytes", 1024*1024*1024) // 1GB
	viper.SetDefault("shared_memory.threshold_bytes", 0)               // 0 bytes - all tool results stored as references
	viper.SetDefault("shared_memory.compression_threshold", 1024*1024) // 1MB
	viper.SetDefault("shared_memory.ttl_seconds", 3600)                // 1 hour
	viper.SetDefault("shared_memory.disk_overflow_enabled", true)      // CRITICAL: Prevent data loss on memory pressure
	viper.SetDefault("shared_memory.disk_cache_path", defaultCachePath)
	viper.SetDefault("shared_memory.max_disk_bytes", 10*1024*1024*1024) // 10GB

	// Artifacts defaults
	viper.SetDefault("artifacts.max_file_size", 100*1024*1024)      // 100MB
	viper.SetDefault("artifacts.max_total_size", 10*1024*1024*1024) // 10GB
	viper.SetDefault("artifacts.default_ttl", 0)                    // No expiration
	viper.SetDefault("artifacts.auto_cleanup", false)               // Manual cleanup
	viper.SetDefault("artifacts.soft_delete_days", 30)              // 30-day recovery window
	viper.SetDefault("artifacts.hot_reload", true)                  // Enable hot-reload
	viper.SetDefault("artifacts.session_namespacing", true)         // Enable session-based organization
	viper.SetDefault("artifacts.temp_cleanup_enabled", true)        // Enable temp cleanup
	viper.SetDefault("artifacts.temp_cleanup_age_days", 7)          // 7-day cleanup for temp artifacts
	viper.SetDefault("artifacts.session_metadata_enabled", false)   // Opt-in metadata.json integration

	// Shell execute tool defaults
	viper.SetDefault("tools.shell_execute.restrict_writes", true)        // Enforce write restrictions
	viper.SetDefault("tools.shell_execute.restrict_reads", "session")    // Session-only reads by default
	viper.SetDefault("tools.shell_execute.enable_path_validation", true) // Enable path validation
	viper.SetDefault("tools.shell_execute.mode", "bash")                 // jailed is opt-in
	viper.SetDefault("tools.shell_execute.policy", "readonly")           // the jail's runtime policy
	viper.SetDefault("tools.shell_execute.strict", true)                 // set -u in jailed mode (D10)

	// Embedding defaults
	viper.SetDefault("embedding.enabled", false)
	viper.SetDefault("embedding.provider", "openai")
	viper.SetDefault("embedding.model", "text-embedding-3-small")
	viper.SetDefault("embedding.dimensions", 0) // use model default
}

// SecretMapping defines how to load a secret from keyring into the config.
// The key is the keyring key name, and the setter is a function that applies the value to the config.
type SecretMapping struct {
	KeyringKey string
	Setter     func(*Config, string)
	IsSet      func(*Config) bool // Returns true if the value is already set (skip keyring lookup)
}

// mantleRegion returns the region the bedrock-mantle provider should use:
// llm.bedrock_mantle_region when set, otherwise llm.bedrock_region (which
// has a default), so a Bedrock user can switch provider without new config.
func mantleRegion(l LLMConfig) string {
	if l.BedrockMantleRegion != "" {
		return l.BedrockMantleRegion
	}
	return l.BedrockRegion
}

// GetSecretMappings returns all secret mappings for the application.
// Developers can extend this by adding new SecretMapping entries.
func GetSecretMappings() []SecretMapping {
	return []SecretMapping{
		{
			KeyringKey: "anthropic_api_key",
			Setter:     func(c *Config, val string) { c.LLM.AnthropicAPIKey = val },
			IsSet:      func(c *Config) bool { return c.LLM.AnthropicAPIKey != "" },
		},
		{
			KeyringKey: "bedrock_access_key_id",
			Setter:     func(c *Config, val string) { c.LLM.BedrockAccessKeyID = val },
			IsSet:      func(c *Config) bool { return c.LLM.BedrockAccessKeyID != "" },
		},
		{
			KeyringKey: "bedrock_secret_access_key",
			Setter:     func(c *Config, val string) { c.LLM.BedrockSecretAccessKey = val },
			IsSet:      func(c *Config) bool { return c.LLM.BedrockSecretAccessKey != "" },
		},
		{
			KeyringKey: "bedrock_session_token",
			Setter:     func(c *Config, val string) { c.LLM.BedrockSessionToken = val },
			IsSet:      func(c *Config) bool { return c.LLM.BedrockSessionToken != "" },
		},
		{
			KeyringKey: "bedrock_bearer_token",
			Setter:     func(c *Config, val string) { c.LLM.BedrockBearerToken = val },
			IsSet:      func(c *Config) bool { return c.LLM.BedrockBearerToken != "" },
		},
		{
			KeyringKey: "bedrock_mantle_api_key",
			Setter:     func(c *Config, val string) { c.LLM.BedrockMantleAPIKey = val },
			IsSet:      func(c *Config) bool { return c.LLM.BedrockMantleAPIKey != "" },
		},
		{
			KeyringKey: "vercel_gateway_api_key",
			Setter:     func(c *Config, val string) { c.LLM.VercelGatewayAPIKey = val },
			IsSet:      func(c *Config) bool { return c.LLM.VercelGatewayAPIKey != "" },
		},
		{
			KeyringKey: "hawk_api_key",
			Setter:     func(c *Config, val string) { c.Observability.HawkAPIKey = val },
			IsSet:      func(c *Config) bool { return c.Observability.HawkAPIKey != "" },
		},
		{
			KeyringKey: "supabase_jwt_secret",
			Setter:     func(c *Config, val string) { c.Server.Auth.Supabase.JWTSecret = val },
			IsSet:      func(c *Config) bool { return c.Server.Auth.Supabase.JWTSecret != "" },
		},
		{
			KeyringKey: "supabase_db_password",
			Setter:     func(c *Config, val string) { c.Storage.Postgres.Supabase.DatabasePassword = val },
			IsSet:      func(c *Config) bool { return c.Storage.Postgres.Supabase.DatabasePassword != "" },
		},
		{
			KeyringKey: "openai_api_key",
			Setter:     func(c *Config, val string) { c.LLM.OpenAIAPIKey = val },
			IsSet:      func(c *Config) bool { return c.LLM.OpenAIAPIKey != "" },
		},
		{
			KeyringKey: "azure_openai_api_key",
			Setter:     func(c *Config, val string) { c.LLM.AzureOpenAIAPIKey = val },
			IsSet:      func(c *Config) bool { return c.LLM.AzureOpenAIAPIKey != "" },
		},
		{
			KeyringKey: "azure_openai_entra_token",
			Setter:     func(c *Config, val string) { c.LLM.AzureOpenAIEntraToken = val },
			IsSet:      func(c *Config) bool { return c.LLM.AzureOpenAIEntraToken != "" },
		},
		{
			KeyringKey: "mistral_api_key",
			Setter:     func(c *Config, val string) { c.LLM.MistralAPIKey = val },
			IsSet:      func(c *Config) bool { return c.LLM.MistralAPIKey != "" },
		},
		{
			KeyringKey: "gemini_api_key",
			Setter:     func(c *Config, val string) { c.LLM.GeminiAPIKey = val },
			IsSet:      func(c *Config) bool { return c.LLM.GeminiAPIKey != "" },
		},
		{
			KeyringKey: "huggingface_token",
			Setter:     func(c *Config, val string) { c.LLM.HuggingFaceToken = val },
			IsSet:      func(c *Config) bool { return c.LLM.HuggingFaceToken != "" },
		},
		// Web search tool API keys
		{
			KeyringKey: "brave_search_api_key",
			Setter:     func(c *Config, val string) { c.Tools.WebSearch.BraveAPIKey = val },
			IsSet:      func(c *Config) bool { return c.Tools.WebSearch.BraveAPIKey != "" },
		},
		{
			KeyringKey: "tavily_api_key",
			Setter:     func(c *Config, val string) { c.Tools.WebSearch.TavilyAPIKey = val },
			IsSet:      func(c *Config) bool { return c.Tools.WebSearch.TavilyAPIKey != "" },
		},
		{
			KeyringKey: "serpapi_key",
			Setter:     func(c *Config, val string) { c.Tools.WebSearch.SerpAPIKey = val },
			IsSet:      func(c *Config) bool { return c.Tools.WebSearch.SerpAPIKey != "" },
		},
		// MCP-specific secrets (Teradata)
		{
			KeyringKey: "td_password",
			Setter: func(c *Config, val string) {
				injectMCPEnvSecret(c, "TD_PASSWORD", val)
			},
			IsSet: func(c *Config) bool {
				return checkMCPEnvSecret(c, "TD_PASSWORD")
			},
		},
		// MCP-specific secrets (GitHub)
		{
			KeyringKey: "github_token",
			Setter: func(c *Config, val string) {
				injectMCPEnvSecret(c, "GITHUB_TOKEN", val)
			},
			IsSet: func(c *Config) bool {
				return checkMCPEnvSecret(c, "GITHUB_TOKEN")
			},
		},
		// PostgreSQL password (for storage backend and MCP)
		{
			KeyringKey: "postgres_password",
			Setter: func(c *Config, val string) {
				// Set on storage config if using postgres backend
				if c.Storage.Backend == "postgres" && c.Storage.Postgres.Password == "" {
					c.Storage.Postgres.Password = val
				}
				// Also inject into MCP servers
				injectMCPEnvSecret(c, "POSTGRES_PASSWORD", val)
			},
			IsSet: func(c *Config) bool {
				if c.Storage.Backend == "postgres" && c.Storage.Postgres.Password != "" {
					return true
				}
				return checkMCPEnvSecret(c, "POSTGRES_PASSWORD")
			},
		},
		// MCP-specific secrets (DATABASE_URL for full connection strings)
		{
			KeyringKey: "database_url",
			Setter: func(c *Config, val string) {
				injectMCPEnvSecret(c, "DATABASE_URL", val)
			},
			IsSet: func(c *Config) bool {
				return checkMCPEnvSecret(c, "DATABASE_URL")
			},
		},
		// Add more MCP secrets as needed
	}
}

// bindHost keeps an empty configuration local. Passing an empty string to
// net.Listen would silently bind every interface.
func (s *ServerConfig) bindHost() string {
	if s.Host == "" {
		return defaultServerHost
	}
	return s.Host
}

// validateAuth checks the configuration of both listeners.
func (c *Config) validateAuth() error {
	a := c.Server.Auth
	if !isLoopbackHost(c.Server.bindHost()) && (!a.Enabled || a.Mode != "required") {
		return fmt.Errorf("non-loopback server.host %q requires server.auth.enabled=true, server.auth.mode=required and TLS. Use 127.0.0.1 for local access", c.Server.Host)
	}
	if !a.Enabled {
		return nil
	}
	if a.Provider != "supabase" {
		return fmt.Errorf("server.auth.provider %q not supported (only \"supabase\")", a.Provider)
	}
	if a.Mode != "required" && a.Mode != "optional" {
		return fmt.Errorf("server.auth.mode must be \"required\" or \"optional\" (got %q)", a.Mode)
	}
	if a.Supabase.JWTSecret == "" && a.Supabase.JWKSURL == "" {
		return fmt.Errorf("server.auth requires a verification source: set server.auth.supabase.jwt_secret (HS256) " +
			"via LOOM_SERVER_AUTH_SUPABASE_JWT_SECRET/keyring, or server.auth.supabase.project_ref (derives JWKS)")
	}
	if a.Supabase.Issuer == "" || a.Supabase.Audience == "" {
		return fmt.Errorf("server.auth requires issuer and audience: set server.auth.supabase.project_ref to derive them, or set them explicitly")
	}
	// Tokens must not traverse a non-loopback interface in plaintext.
	if !c.Server.TLS.Enabled && !isLoopbackHost(c.Server.bindHost()) {
		return fmt.Errorf("server.auth.enabled requires TLS when server.host is not loopback (got %q); "+
			"set server.tls.enabled=true or bind server.host to 127.0.0.1", c.Server.Host)
	}
	return nil
}

// isLoopbackHost reports whether a server host binds only the loopback interface.
// An empty host binds all interfaces and is therefore NOT loopback.
func isLoopbackHost(host string) bool {
	switch host {
	case "127.0.0.1", "::1", "localhost":
		return true
	case "":
		return false
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

// deriveSupabaseAuthDefaults fills in the Supabase JWKS URL and issuer from the
// project ref when they are not explicitly configured. Supabase exposes its
// JWKS at https://<ref>.supabase.co/auth/v1/.well-known/jwks.json and signs
// tokens with issuer https://<ref>.supabase.co/auth/v1.
func deriveSupabaseAuthDefaults(config *Config) {
	sb := &config.Server.Auth.Supabase
	if sb.ProjectRef == "" {
		return
	}
	if sb.JWKSURL == "" {
		sb.JWKSURL = fmt.Sprintf("https://%s.supabase.co/auth/v1/.well-known/jwks.json", sb.ProjectRef)
	}
	if sb.Issuer == "" {
		sb.Issuer = fmt.Sprintf("https://%s.supabase.co/auth/v1", sb.ProjectRef)
	}
}

// loadSecretsFromKeyring loads API keys from system keyring using the secret mappings.
// This is extensible - just add more entries to GetSecretMappings().
func loadSecretsFromKeyring(config *Config) error {
	for _, mapping := range GetSecretMappings() {
		// Skip if value is already set (from CLI/env/config file)
		if mapping.IsSet(config) {
			continue
		}

		// Try to load from keyring
		value, err := GetSecretFromKeyring(mapping.KeyringKey)
		if err == nil && value != "" {
			mapping.Setter(config, value)
		}
		// Non-fatal: if keyring doesn't have the key, just continue
	}

	return nil
}

// GetSecretFromKeyring retrieves a secret from the system keyring.
func GetSecretFromKeyring(key string) (string, error) {
	return keyring.Get(ServiceName, key)
}

// SaveSecretToKeyring saves a secret to the system keyring.
func SaveSecretToKeyring(key, value string) error {
	return keyring.Set(ServiceName, key, value)
}

// DeleteSecretFromKeyring removes a secret from the system keyring.
func DeleteSecretFromKeyring(key string) error {
	return keyring.Delete(ServiceName, key)
}

// ListAvailableSecretKeys returns all known secret keys that can be stored in the keyring.
// Useful for CLI commands that need to show available options.
func ListAvailableSecretKeys() []string {
	mappings := GetSecretMappings()
	keys := make([]string, len(mappings))
	for i, mapping := range mappings {
		keys[i] = mapping.KeyringKey
	}
	return keys
}

// injectMCPEnvSecret injects a secret into all MCP servers' environment variables.
// This allows secrets from the keyring to be passed to MCP servers automatically.
func injectMCPEnvSecret(config *Config, envKey, value string) {
	if config.MCP.Servers == nil {
		return
	}

	for name, serverConfig := range config.MCP.Servers {
		if serverConfig.Env == nil {
			serverConfig.Env = make(map[string]string)
		}
		// Only inject if not already set in config
		if _, exists := serverConfig.Env[envKey]; !exists {
			serverConfig.Env[envKey] = value
		}
		// Update the map (necessary because Go maps with struct values require this)
		config.MCP.Servers[name] = serverConfig
	}
}

// checkMCPEnvSecret checks if an environment variable is set in any MCP server.
// Returns true if at least one MCP server has this env var set.
func checkMCPEnvSecret(config *Config, envKey string) bool {
	if config.MCP.Servers == nil {
		return false
	}

	for _, serverConfig := range config.MCP.Servers {
		if serverConfig.Env != nil {
			if _, exists := serverConfig.Env[envKey]; exists {
				return true
			}
		}
	}
	return false
}

// Validate validates the configuration.
func (c *Config) Validate() error {
	// Validate server config
	if c.Server.Port < 1 || c.Server.Port > 65535 {
		return fmt.Errorf("invalid port: %d (must be 1-65535)", c.Server.Port)
	}

	if err := c.validateAuth(); err != nil {
		return err
	}

	if c.Server.TLS.Manual.RequireClientCert {
		manual := c.Server.TLS.Manual
		if !c.Server.TLS.Enabled || c.Server.TLS.Mode != "manual" || manual.CAFile == "" {
			return fmt.Errorf("require_client_cert needs manual TLS with a client ca_file")
		}
		if c.Server.HTTPPort > 0 && (manual.GatewayClientCertFile == "" || manual.GatewayClientKeyFile == "") {
			return fmt.Errorf("HTTP with required mTLS needs server.tls.manual.gateway_client_cert_file and gateway_client_key_file, or set server.http_port=0")
		}
	}

	if err := c.validateShellExecute(); err != nil {
		return err
	}

	if err := c.Decision.endpoint().Validate(); err != nil {
		return fmt.Errorf("%s: %w", decisionEndpointSources, err)
	}

	// Validate LLM config
	if c.LLM.Provider == "" {
		return fmt.Errorf("llm.provider is required")
	}

	switch c.LLM.Provider {
	case "anthropic":
		if c.LLM.AnthropicAPIKey == "" {
			return fmt.Errorf("anthropic API key is required (set via --anthropic-key, LOOM_LLM_ANTHROPIC_API_KEY, or save to keyring with 'looms config set-key anthropic_api_key')")
		}

	case "bedrock":
		if c.LLM.BedrockRegion == "" {
			return fmt.Errorf("bedrock region is required (set llm.bedrock_region in config or LOOM_LLM_BEDROCK_REGION env var)")
		}
		// Note: We don't require explicit credentials here because:
		// - User might be using AWS profile (BedrockProfile)
		// - User might be using IAM role (default credentials chain)
		// - User might be using environment variables (AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY)
		// The Bedrock client will handle auth validation at runtime

	case bedrockmantle.ProviderName:
		if mantleRegion(c.LLM) == "" {
			return fmt.Errorf("bedrock-mantle region is required (set llm.bedrock_mantle_region or llm.bedrock_region in config, or LOOM_LLM_BEDROCK_MANTLE_REGION env var)")
		}
		// Credentials are not required here for the same reasons as bedrock:
		// SigV4 may come from a profile, an IAM role or ambient AWS env vars, and
		// the Bedrock API key is optional. The client validates at construction.

	case "ollama":
		if c.LLM.OllamaEndpoint == "" {
			return fmt.Errorf("ollama endpoint is required (set llm.ollama_endpoint in config)")
		}
		if c.LLM.OllamaModel == "" {
			return fmt.Errorf("ollama model is required (set llm.ollama_model in config)")
		}

	case "chatgpt":
		if c.LLM.ChatGPTModel == "" {
			return fmt.Errorf("chatgpt_model is required; run loom chatgpt models after loom chatgpt login")
		}
	case "openai":
		if c.LLM.OpenAIAPIKey == "" {
			return fmt.Errorf("openai API key is required (set via --openai-key, LOOM_LLM_OPENAI_API_KEY, or save to keyring with 'looms config set-key openai_api_key')")
		}

	case "azure-openai", "azureopenai":
		if c.LLM.AzureOpenAIEndpoint == "" {
			return fmt.Errorf("azure openai endpoint is required (set llm.azure_openai_endpoint in config)")
		}
		if c.LLM.AzureOpenAIDeploymentID == "" {
			return fmt.Errorf("azure openai deployment ID is required (set llm.azure_openai_deployment_id in config)")
		}
		if c.LLM.AzureOpenAIAPIKey == "" && c.LLM.AzureOpenAIEntraToken == "" {
			return fmt.Errorf("azure openai API key or Entra token is required (set via keyring with 'looms config set-key azure_openai_api_key' or 'looms config set-key azure_openai_entra_token')")
		}

	case "mistral":
		if c.LLM.MistralAPIKey == "" {
			return fmt.Errorf("mistral API key is required (set via --mistral-key, LOOM_LLM_MISTRAL_API_KEY, or save to keyring with 'looms config set-key mistral_api_key')")
		}

	case "gemini":
		if c.LLM.GeminiAPIKey == "" {
			return fmt.Errorf("gemini API key is required (set LOOM_LLM_GEMINI_API_KEY, GEMINI_API_KEY, or save to keyring with 'looms config set-key gemini_api_key')")
		}

	case "huggingface":
		if c.LLM.HuggingFaceToken == "" {
			return fmt.Errorf("huggingface token is required (set LOOM_LLM_HUGGINGFACE_TOKEN, HUGGINGFACE_API_KEY, or save to keyring with 'looms config set-key huggingface_token')")
		}

	case "litellm":
		// endpoint and API key are optional — defaults apply

	case vercelgateway.ProviderName, vercelgateway.ProviderAlias:
		if err := validateVercelGatewayConfig(c.LLM); err != nil {
			return err
		}

	default:
		return fmt.Errorf("unsupported LLM provider: %s (must be anthropic, bedrock, bedrock-mantle, ollama, openai, chatgpt, azure-openai, mistral, gemini, huggingface, litellm, or vercel-ai-gateway)", c.LLM.Provider)
	}

	// Door admission knobs: a negative value is a configuration error, not a
	// silent disable (max_active_conversations) or an unbounded queue
	// (max_door_queue). Zero keeps its documented meaning: gate off /
	// unbounded queueing.
	if c.LLM.MaxActiveConversations < 0 {
		return fmt.Errorf("llm.max_active_conversations must be >= 0, got %d (0 disables the door gate)", c.LLM.MaxActiveConversations)
	}
	if c.LLM.MaxDoorQueue < 0 {
		return fmt.Errorf("llm.max_door_queue must be >= 0, got %d (0 means unbounded queueing)", c.LLM.MaxDoorQueue)
	}

	// Validate storage config
	switch c.Storage.Backend {
	case "sqlite", "":
		// SQLite: path is required (will be set from defaults or database.path)
		if c.resolveStoragePath() == "" {
			return fmt.Errorf("storage.sqlite.path or database.path is required")
		}
	case "postgres":
		pg := c.Storage.Postgres
		if pg.DSN == "" && pg.Host == "" {
			return fmt.Errorf("postgres backend requires dsn or host (set storage.postgres.dsn or storage.postgres.host)")
		}
		if pg.DSN == "" && pg.Database == "" {
			return fmt.Errorf("postgres backend requires database name (set storage.postgres.database)")
		}
		if pg.DSN == "" && pg.User == "" {
			return fmt.Errorf("postgres backend requires user (set storage.postgres.user)")
		}
		if pg.SSLMode != "" {
			validSSLModes := map[string]bool{
				"disable": true, "require": true, "verify-ca": true, "verify-full": true,
			}
			if !validSSLModes[pg.SSLMode] {
				return fmt.Errorf("invalid ssl_mode %q (must be disable, require, verify-ca, or verify-full)", pg.SSLMode)
			}
		}
	default:
		return fmt.Errorf("unsupported storage backend: %s (must be sqlite or postgres)", c.Storage.Backend)
	}

	// Validate observability config
	if c.Observability.PreviewMaxChars < 0 {
		return fmt.Errorf("observability.preview_max_chars must be >= 0")
	}
	if c.Observability.Enabled {
		mode := c.Observability.Mode
		if mode == "" {
			// Resolve an empty mode the same way the tracer builder does (see
			// cmd_serve.go): "service" only when a Hawk endpoint is configured,
			// otherwise "embedded". This keeps Validate() in step with what the
			// server actually runs, so enabling observability without an explicit
			// mode or endpoint validates as embedded instead of being rejected.
			if c.Observability.OTLPEndpoint != "" {
				mode = "otel"
			} else if c.Observability.HawkEndpoint != "" {
				mode = "service"
			} else {
				mode = "embedded"
			}
		}

		switch mode {
		case "embedded":
			// Embedded mode: validate storage config
			storageType := c.Observability.StorageType
			if storageType == "" {
				storageType = "memory" // Default to memory storage
			}
			// On a single-database install eval runs go to loom.db and
			// sqlite_path is not needed.
			if storageType == "sqlite" && c.Observability.SQLitePath == "" && !c.singleDatabase() {
				return fmt.Errorf("observability.sqlite_path is required when storage_type=sqlite")
			}
		case "service":
			// Service mode: validate Hawk endpoint
			if c.Observability.HawkEndpoint == "" {
				return fmt.Errorf("observability.hawk_endpoint is required when mode=service")
			}
			// Note: HawkAPIKey is optional - not required for local Hawk installations
		case "otel":
			// OTel mode: validate endpoint — also accept the platform env var
			// injected by AgentOpsCore at deploy time (OTEL_EXPORTER_OTLP_TRACES_ENDPOINT).
			// cmd_serve.go will apply this override before building the tracer.
			if c.Observability.OTLPEndpoint == "" && observability.ResolveOTLPEndpointEnv() == "" {
				return fmt.Errorf("observability.otlp_endpoint is required when mode=otel (set otlp_endpoint, OTEL_EXPORTER_OTLP_TRACES_ENDPOINT, OTEL_EXPORTER_OTLP_ENDPOINT, or LOOM_OTLP_ENDPOINT)")
			}
		case "none":
			// No-op mode: no validation needed
		default:
			return fmt.Errorf("observability.mode must be 'embedded', 'service', 'otel', or 'none' (got: %s)", mode)
		}
	}

	if err := c.Sentinel.Validate(); err != nil {
		return err
	}

	return nil
}

// Validate checks the Sentinel block. Phoenix fields are only required when
// the assistant tool is enabled.
func (s *SentinelConfig) Validate() error {
	p := &s.Phoenix
	if p.RequestTimeout != "" {
		if _, err := time.ParseDuration(p.RequestTimeout); err != nil {
			return fmt.Errorf("sentinel.phoenix.request_timeout: %w", err)
		}
	}
	if p.MaxPages < 0 {
		return fmt.Errorf("sentinel.phoenix.max_pages must be >= 0")
	}
	if p.MaxResponseBytes < 0 {
		return fmt.Errorf("sentinel.phoenix.max_response_bytes must be >= 0")
	}
	if p.ReadMaxValueChars < 0 {
		return fmt.Errorf("sentinel.phoenix.read_max_value_chars must be >= 0")
	}
	a := &p.Assistant
	if a.Timeout != "" {
		if _, err := time.ParseDuration(a.Timeout); err != nil {
			return fmt.Errorf("sentinel.phoenix.assistant.timeout: %w", err)
		}
	}
	if a.MaxApprovalRounds < 0 {
		return fmt.Errorf("sentinel.phoenix.assistant.max_approval_rounds must be >= 0")
	}
	if !a.Enabled {
		return nil
	}
	if p.BaseURL == "" {
		return fmt.Errorf("sentinel.phoenix.base_url is required when sentinel.phoenix.assistant.enabled is true")
	}
	if p.Project == "" {
		return fmt.Errorf("sentinel.phoenix.project is required when sentinel.phoenix.assistant.enabled is true")
	}
	if p.APIKeyEnv == "" {
		return fmt.Errorf("sentinel.phoenix.api_key_env is required when sentinel.phoenix.assistant.enabled is true")
	}
	switch a.Model.ProviderType {
	case "builtin":
		if a.Model.Provider == "" || a.Model.ModelName == "" {
			return fmt.Errorf("sentinel.phoenix.assistant.model needs provider and model_name for provider_type builtin")
		}
	case "custom":
		if a.Model.ProviderID == "" || a.Model.ModelName == "" {
			return fmt.Errorf("sentinel.phoenix.assistant.model needs provider_id and model_name for provider_type custom")
		}
	default:
		return fmt.Errorf("sentinel.phoenix.assistant.model.provider_type must be builtin or custom (got: %q)", a.Model.ProviderType)
	}
	return nil
}

// resolveStoragePath returns the SQLite database path, considering backward compatibility.
// Priority: storage.sqlite.path > database.path > default.
func (c *Config) resolveStoragePath() string {
	if c.Storage.SQLite.Path != "" {
		return c.Storage.SQLite.Path
	}
	if c.Database.Path != "" {
		return c.Database.Path
	}
	return ""
}

// BuildProtoStorageConfig converts the YAML config into a proto StorageConfig.
// This handles backward compatibility: if the storage: section is not configured
// but database: section is present, it constructs a SQLite config from legacy fields.
func (c *Config) BuildProtoStorageConfig() *loomv1.StorageConfig {
	switch c.Storage.Backend {
	case "postgres":
		pg := c.Storage.Postgres
		return &loomv1.StorageConfig{
			Backend: loomv1.StorageBackendType_STORAGE_BACKEND_TYPE_POSTGRES,
			Postgres: &loomv1.PostgresStorageConfig{
				Host:          pg.Host,
				Port:          pg.Port,
				Database:      pg.Database,
				User:          pg.User,
				Password:      pg.Password,
				Dsn:           pg.DSN,
				SslMode:       pg.SSLMode,
				DefaultUserId: pg.DefaultUserID,
				Schema:        pg.Schema,
				Pool: &loomv1.PostgresPoolConfig{
					MaxConnections:             pg.Pool.MaxConnections,
					MinConnections:             pg.Pool.MinConnections,
					MaxIdleTimeSeconds:         pg.Pool.MaxIdleTimeSeconds,
					MaxLifetimeSeconds:         pg.Pool.MaxLifetimeSeconds,
					HealthCheckIntervalSeconds: pg.Pool.HealthCheckIntervalSeconds,
				},
				SoftDelete: &loomv1.SoftDeleteConfig{
					Enabled:                pg.SoftDelete.Enabled,
					GracePeriodSeconds:     pg.SoftDelete.GracePeriodSeconds,
					CleanupIntervalSeconds: pg.SoftDelete.CleanupIntervalSeconds,
				},
				RequireUserId: pg.RequireUserID,
				Supabase: &loomv1.SupabaseConfig{
					Enabled:          pg.Supabase.Enabled,
					ProjectUrl:       pg.Supabase.ProjectURL,
					AnonKey:          pg.Supabase.AnonKey,
					ServiceRoleKey:   pg.Supabase.ServiceRoleKey,
					ProjectRef:       pg.Supabase.ProjectRef,
					DatabasePassword: pg.Supabase.DatabasePassword,
					Region:           pg.Supabase.Region,
					PoolerHost:       pg.Supabase.PoolerHost,
					Database:         pg.Supabase.Database,
				},
			},
			Migration: &loomv1.MigrationConfig{
				AutoMigrate:   c.Storage.Migration.AutoMigrate,
				TargetVersion: c.Storage.Migration.TargetVersion,
			},
		}

	default: // sqlite or empty
		return &loomv1.StorageConfig{
			Backend: loomv1.StorageBackendType_STORAGE_BACKEND_TYPE_SQLITE,
			Sqlite: &loomv1.SQLiteStorageConfig{
				Path:          c.resolveStoragePath(),
				Encrypt:       c.Storage.SQLite.Encrypt,
				EncryptionKey: c.Storage.SQLite.EncryptionKey,
				WalMode:       c.Storage.SQLite.WALMode,
			},
			Migration: &loomv1.MigrationConfig{
				AutoMigrate:   c.Storage.Migration.AutoMigrate,
				TargetVersion: c.Storage.Migration.TargetVersion,
			},
		}
	}
}

// GenerateExampleConfig generates an example configuration file.
func GenerateExampleConfig() string {
	return `# Loom Server Configuration
# Priority: CLI flags > config file > environment variables > defaults

server:
  port: 60051
  host: 127.0.0.1
  enable_reflection: false
  # insecure_admin: false  # Set to true to allow admin endpoints without LOOM_ADMIN_TOKEN (NOT recommended for production)
  # allow_time_override: false  # Set to true to honor WeaveRequest.occurred_at (replayed/imported conversations only)
  # allow_assistant_override: false  # Set to true to honor WeaveRequest.replay_assistant_message (generation-free conversation replay only)

llm:
  # Provider options: anthropic, bedrock, bedrock-mantle, ollama, openai, chatgpt, azure-openai, mistral, gemini, huggingface, litellm, vercel-ai-gateway
  provider: anthropic

  # Anthropic configuration
  anthropic_model: claude-sonnet-4-5-20250929
  # anthropic_api_key: set via keyring (looms config set-key anthropic_api_key)

  # AWS Bedrock configuration
  bedrock_region: us-west-2
  bedrock_model_id: anthropic.claude-sonnet-4-5-20250929-v1:0
  # bedrock_profile: default  # Use AWS profile instead of explicit credentials
  # bedrock_access_key_id: set via keyring or env (LOOM_LLM_BEDROCK_ACCESS_KEY_ID)
  # bedrock_secret_access_key: set via keyring or env (LOOM_LLM_BEDROCK_SECRET_ACCESS_KEY)
  # bedrock_session_token: set via keyring or env (LOOM_LLM_BEDROCK_SESSION_TOKEN)
  # bedrock_bearer_token: set via keyring or env (AWS_BEARER_TOKEN_BEDROCK)

  # AWS Bedrock Mantle configuration (bedrock-mantle endpoint; docs/reference/llm-bedrock-mantle.md)
  # bedrock_mantle_region: us-west-2  # defaults to bedrock_region
  # bedrock_mantle_model: anthropic.claude-haiku-4-5
  # bedrock_mantle_endpoint: https://bedrock-mantle.us-west-2.api.aws  # PrivateLink override only
  # bedrock_mantle_api_key: set via keyring (looms config set-key bedrock_mantle_api_key); empty = SigV4 via bedrock_profile or the AWS credential chain

  # Vercel AI Gateway configuration (provider: vercel-ai-gateway; docs/reference/llm-vercel-ai-gateway.md)
  # vercel_gateway_model: anthropic/claude-sonnet-4.5   # required; creator/model id from the gateway catalog
  # vercel_gateway_endpoint: https://ai-gateway.vercel.sh  # optional; regional hosts (eu./us.) go here
  # vercel_gateway_api_key: set via keyring (looms config set-key vercel_gateway_api_key) or AI_GATEWAY_API_KEY
  # vercel_gateway_oidc: false                          # true = Vercel OIDC token (VERCEL_OIDC_TOKEN) instead of a key
  # vercel_gateway_routing:
  #   order: [bedrock, anthropic]
  #   only: []
  #   sort: ""                # cost | ttft | tps
  #   fallback_models: [openai/gpt-5]
  #   zero_data_retention: false
  #   caching: ""             # auto

  # Ollama configuration (local inference)
  ollama_endpoint: http://localhost:11434
  ollama_model: llama3.1

  # OpenAI configuration
  openai_model: gpt-4o
  # openai_api_key: set via keyring (looms config set-key openai_api_key)

  # Azure OpenAI configuration
  # azure_openai_endpoint: https://your-resource.openai.azure.com
  # azure_openai_deployment_id: gpt-4o-deployment
  # azure_openai_api_key: set via keyring (looms config set-key azure_openai_api_key)
  # azure_openai_entra_token: set via keyring (looms config set-key azure_openai_entra_token)

  # Mistral AI configuration
  mistral_model: mistral-large-latest
  # mistral_api_key: set via keyring (looms config set-key mistral_api_key)

  # Google Gemini configuration
  gemini_model: gemini-3-flash-preview
  # gemini_api_key: set via keyring (looms config set-key gemini_api_key)

  # HuggingFace configuration
  huggingface_model: meta-llama/Meta-Llama-3.1-70B-Instruct
  # huggingface_token: set via keyring (looms config set-key huggingface_token)

  # LiteLLM proxy configuration
  # litellm_endpoint: http://litellm:4000/v1/chat/completions
  # litellm_model: anthropic/claude-sonnet-4-5-20250929
  # litellm_api_key: set via keyring (looms config set-key litellm_api_key)

  # Common generation parameters (apply to all providers)
  # temperature: omit to use each model's default. Some Bedrock models
  # (OpenAI's) reject the field, and Loom leaves it out when unset.
  max_tokens: 4096
  timeout_seconds: 60

database:
  path: ./loom.db
  driver: sqlite

# Storage backend configuration (takes precedence over database: section above)
# Uncomment and configure to use a specific storage backend.
storage:
  backend: sqlite  # sqlite (default) or postgres
  sqlite:
    path: ./loom.db
    wal_mode: true
  # postgres:
  #   host: localhost
  #   port: 5432
  #   database: loom
  #   user: loom
  #   # password: set via keyring (looms config set-key postgres_password)
  #   ssl_mode: require
  #   schema: public
  #   # dsn: "postgres://loom:password@localhost:5432/loom?sslmode=require"  # Alternative: full DSN
  #   pool:
  #     max_connections: 25
  #     min_connections: 5
  #     max_idle_time_seconds: 300
  #     max_lifetime_seconds: 3600
  #     health_check_interval_seconds: 30
  #   soft_delete:
  #     enabled: true
  #     grace_period_seconds: 2592000   # 30 days
  #     cleanup_interval_seconds: 86400 # 1 day
  migration:
    auto_migrate: true

observability:
  enabled: false
  provider: hawk
  hawk_endpoint: ""
  # hawk_api_key should be set via keyring - NOT in config file

tools:
  # Web search tool configuration
  web_search:
    default_provider: tavily  # tavily, brave, serpapi, duckduckgo
    # tavily_api_key: set via keyring (looms config set-key tavily_api_key)
    # brave_api_key: set via keyring (looms config set-key brave_search_api_key)
    # serpapi_key: set via keyring (looms config set-key serpapi_key)
    # Note: Tavily provides AI-optimized results (1000 searches/month FREE)
    # Brave Search also excellent (2000 searches/month FREE)
    # DuckDuckGo works without API key (factual queries only, limited results)

  # run_lua: lets the model run a short Lua script that calls its own tools
  # through the same admission hooks as direct calls. Off by default; an agent
  # must also list run_lua in tools.builtin, and must have tools.hooks or
  # tools.permissions configured. The default tools.permissions.yolo: true
  # counts as configured but admits every call the lua deny lists leave, so
  # set a restrictive permission policy or hook before enabling this.
  # lua:
  #   enabled: false
  #   limits:                       # zero = engine default; capped at the engine ceilings
  #     wall_seconds: 120
  #     cpu_ticks: 2000000000
  #     memory_bytes: 134217728     # 128 MiB per run (total allocation); ceiling 512 MiB
  #     max_tool_calls: 100
  #     max_concurrent_runs: 0      # 0 = derived from the process memory limit
  #     max_concurrent_runs_per_key: 2
  #   tools:
  #     allow: []                   # empty = every tool the model can see
  #     deny: [shell_execute, shell_execute_sandbox, agent_management, project_manager, git_contribute, propose_skill_edit]
  #     deny_for_shared: [http_request, web_browse, web_search, file_write, files, workspace]
  #   scripts_dir: ""               # default <LOOM_DATA_DIR>/lua_scripts
  #   scripts:
  #     save_enabled: true          # agents listing manage_lua_scripts may save scripts
  #     publish_as_tool_enabled: false  # allow publishing a script as a lua_<name> tool

logging:
  level: info  # debug, info, warn, error
  format: text # text, json

# Multi-agent configuration (optional - for no-code agent deployment)
agents:
  agents:
    # Example: SQL agent for database queries
    sql-agent:
      name: SQL Query Agent
      description: Executes SQL queries against configured databases
      backend_path: ./backends/postgres.yaml
      system_prompt_key: agent.system.sql
      max_turns: 25
      max_tool_executions: 50
      enable_tracing: true
      patterns_dir: ./patterns/sql

    # Example: File system agent
    file-agent:
      name: File System Agent
      description: Reads and analyzes files
      backend_path: ./backends/file.yaml
      system_prompt: "You are a helpful assistant that can read and analyze files."
      max_turns: 15
      max_tool_executions: 30
      enable_tracing: true

# MCP server configuration (optional - for Python tools and other MCP servers)
mcp:
  servers:
    # Example: Python-based data analysis tools
    python-tools:
      command: python3
      args:
        - -m
        - mcp_server.main
      env:
        PYTHONPATH: ./mcp_servers/python
      transport: stdio
      working_dir: ./mcp_servers/python

    # Example: Node.js-based web scraping tools
    node-tools:
      command: node
      args:
        - ./mcp_servers/node/index.js
      env:
        NODE_ENV: production
      transport: stdio
      working_dir: ./mcp_servers/node

# Note: Secrets should NEVER be committed to config files.
# Use the keyring for secure storage:
#   looms config set-key anthropic_api_key
#   looms config set-key bedrock_access_key_id
#   looms config set-key bedrock_secret_access_key
#   looms config set-key bedrock_mantle_api_key
#   looms config set-key vercel_gateway_api_key
#   looms config set-key hawk_api_key
#   looms config set-key brave_search_api_key
#   looms config set-key tavily_api_key
#   looms config set-key serpapi_key
`
}
