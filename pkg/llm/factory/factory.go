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
package factory

import (
	"context"
	"fmt"
	"log"
	"os"
	"time"

	loomconfig "github.com/teradata-labs/loom/pkg/config"
	"github.com/teradata-labs/loom/pkg/llm/anthropic"
	"github.com/teradata-labs/loom/pkg/llm/azureopenai"
	"github.com/teradata-labs/loom/pkg/llm/bedrock"
	"github.com/teradata-labs/loom/pkg/llm/bedrockmantle"
	"github.com/teradata-labs/loom/pkg/llm/catalog"
	"github.com/teradata-labs/loom/pkg/llm/chatgpt"
	"github.com/teradata-labs/loom/pkg/llm/gemini"
	"github.com/teradata-labs/loom/pkg/llm/huggingface"
	"github.com/teradata-labs/loom/pkg/llm/litellm"
	"github.com/teradata-labs/loom/pkg/llm/mistral"
	"github.com/teradata-labs/loom/pkg/llm/ollama"
	"github.com/teradata-labs/loom/pkg/llm/openai"
	"github.com/teradata-labs/loom/pkg/llm/vercelgateway"
)

// fallbackMaxOutputTokens is used when neither the caller configured MaxTokens
// nor the built-in catalog has an entry for the selected model. Kept deliberately
// conservative so unknown models don't trip provider-side token-count errors.
const fallbackMaxOutputTokens = 4096

// ProviderFactory creates LLM providers dynamically based on configuration.
type ProviderFactory struct {
	// Current configuration
	config FactoryConfig
}

// FactoryConfig holds configuration for creating LLM providers.
type FactoryConfig struct {
	ChatGPTProfile string
	ChatGPTModel   string
	// Default provider to use
	DefaultProvider string
	DefaultModel    string

	// ThinkingLevel requests extended thinking from providers that support it
	// ("", "none" = off). Passed through to anthropic/bedrock client configs.
	ThinkingLevel string

	// Anthropic configuration
	AnthropicAPIKey string
	AnthropicModel  string

	// Bedrock configuration
	BedrockRegion          string
	BedrockAccessKeyID     string
	BedrockSecretAccessKey string
	BedrockSessionToken    string
	BedrockProfile         string
	BedrockBearerToken     string
	BedrockModelID         string

	// Bedrock Mantle configuration (bedrock-mantle endpoint). Region or
	// Endpoint is required. APIKey selects bearer auth; when empty, requests
	// are SigV4-signed with the Bedrock credential settings above
	// (BedrockAccessKeyID/SecretAccessKey/SessionToken, BedrockProfile) or
	// the default AWS credential chain.
	BedrockMantleRegion   string
	BedrockMantleEndpoint string
	BedrockMantleAPIKey   string
	BedrockMantleModel    string

	// Ollama configuration
	OllamaEndpoint string
	OllamaModel    string

	// OpenAI configuration
	OpenAIAPIKey string
	OpenAIModel  string

	// Azure OpenAI configuration
	AzureOpenAIEndpoint     string
	AzureOpenAIDeploymentID string
	AzureOpenAIAPIKey       string
	AzureOpenAIEntraToken   string

	// Mistral configuration
	MistralAPIKey string
	MistralModel  string

	// Gemini configuration
	GeminiAPIKey string
	GeminiModel  string

	// HuggingFace configuration
	HuggingFaceToken string
	HuggingFaceModel string

	// LiteLLM configuration
	LiteLLMEndpoint     string
	LiteLLMAPIKey       string
	LiteLLMModel        string
	LiteLLMExtraHeaders map[string]string

	// VercelGateway configures the vercel-ai-gateway provider (endpoint, API
	// key, OIDC, routing). Its Model is the default when CreateProvider gets
	// none; MaxTokens, Temperature and Timeout come from the common settings
	// below. An empty APIKey falls back to LOOM_LLM_VERCEL_GATEWAY_API_KEY,
	// then AI_GATEWAY_API_KEY.
	VercelGateway vercelgateway.Config

	// Common settings
	MaxTokens       int
	Temperature     float64
	Timeout         int  // seconds
	TimeoutExplicit bool // true when timeout_seconds was explicitly configured
}

// NewProviderFactory creates a new provider factory.
//
// MaxTokens is deliberately left at zero when the caller did not configure it,
// so that per-provider creation can consult the built-in catalog for the
// model-specific MaxOutputTokens. A non-zero MaxTokens is treated as an
// explicit user override and honored as-is.
//
// Config values may contain ${VAR} env-var placeholders (used by
// avmo-tera-cloud runtime pods that write looms.yaml with placeholders and
// supply real values via pod env vars). These are expanded eagerly so that
// every factory-created provider sees the resolved value.
func NewProviderFactory(config FactoryConfig) *ProviderFactory {
	// Temperature 0 means not configured: each provider applies its own
	// default, and Bedrock leaves the field out (some models reject it).

	// Expand ${VAR} references in all credential/endpoint fields so the
	// factory code paths that check `if field == ""` see the resolved value
	// (matching the behavior of cmd_serve.go's createProviderWithRateLimit).
	config.AnthropicAPIKey = loomconfig.ExpandEnvPlaceholders(config.AnthropicAPIKey)
	config.BedrockRegion = loomconfig.ExpandEnvPlaceholders(config.BedrockRegion)
	config.BedrockAccessKeyID = loomconfig.ExpandEnvPlaceholders(config.BedrockAccessKeyID)
	config.BedrockSecretAccessKey = loomconfig.ExpandEnvPlaceholders(config.BedrockSecretAccessKey)
	config.BedrockSessionToken = loomconfig.ExpandEnvPlaceholders(config.BedrockSessionToken)
	config.BedrockBearerToken = loomconfig.ExpandEnvPlaceholders(config.BedrockBearerToken)
	config.BedrockMantleRegion = loomconfig.ExpandEnvPlaceholders(config.BedrockMantleRegion)
	config.BedrockMantleEndpoint = loomconfig.ExpandEnvPlaceholders(config.BedrockMantleEndpoint)
	config.BedrockMantleAPIKey = loomconfig.ExpandEnvPlaceholders(config.BedrockMantleAPIKey)
	config.BedrockMantleModel = loomconfig.ExpandEnvPlaceholders(config.BedrockMantleModel)
	config.OllamaEndpoint = loomconfig.ExpandEnvPlaceholders(config.OllamaEndpoint)
	config.OpenAIAPIKey = loomconfig.ExpandEnvPlaceholders(config.OpenAIAPIKey)
	config.AzureOpenAIEndpoint = loomconfig.ExpandEnvPlaceholders(config.AzureOpenAIEndpoint)
	config.AzureOpenAIDeploymentID = loomconfig.ExpandEnvPlaceholders(config.AzureOpenAIDeploymentID)
	config.AzureOpenAIAPIKey = loomconfig.ExpandEnvPlaceholders(config.AzureOpenAIAPIKey)
	config.AzureOpenAIEntraToken = loomconfig.ExpandEnvPlaceholders(config.AzureOpenAIEntraToken)
	config.MistralAPIKey = loomconfig.ExpandEnvPlaceholders(config.MistralAPIKey)
	config.GeminiAPIKey = loomconfig.ExpandEnvPlaceholders(config.GeminiAPIKey)
	config.HuggingFaceToken = loomconfig.ExpandEnvPlaceholders(config.HuggingFaceToken)
	config.LiteLLMEndpoint = loomconfig.ExpandEnvPlaceholders(config.LiteLLMEndpoint)
	config.LiteLLMAPIKey = loomconfig.ExpandEnvPlaceholders(config.LiteLLMAPIKey)
	config.LiteLLMModel = loomconfig.ExpandEnvPlaceholders(config.LiteLLMModel)
	config.VercelGateway.Endpoint = loomconfig.ExpandEnvPlaceholders(config.VercelGateway.Endpoint)
	config.VercelGateway.APIKey = loomconfig.ExpandEnvPlaceholders(config.VercelGateway.APIKey)
	config.VercelGateway.Model = loomconfig.ExpandEnvPlaceholders(config.VercelGateway.Model)
	// Copy LiteLLMExtraHeaders before mutating so the caller's map is not
	// modified in place (shared-map mutation is a race if the caller holds the
	// original and another goroutine concurrently reads it).
	if len(config.LiteLLMExtraHeaders) > 0 {
		expanded := make(map[string]string, len(config.LiteLLMExtraHeaders))
		for key, value := range config.LiteLLMExtraHeaders {
			expanded[key] = loomconfig.ExpandEnvPlaceholders(value)
		}
		config.LiteLLMExtraHeaders = expanded
	}

	return &ProviderFactory{
		config: config,
	}
}

// resolveMaxOutput returns the per-request output token cap to use when
// constructing a provider client. Precedence:
//  1. Explicit FactoryConfig.MaxTokens (user override, wins over everything)
//  2. Built-in catalog MaxOutputTokens for the resolved provider+model
//  3. fallbackMaxOutputTokens (conservative default for unknown models)
func (f *ProviderFactory) resolveMaxOutput(provider, model string) int {
	if f.config.MaxTokens > 0 {
		return f.config.MaxTokens
	}
	if info := catalog.Lookup(provider, model); info != nil && info.MaxOutputTokens > 0 {
		return int(info.MaxOutputTokens)
	}
	return fallbackMaxOutputTokens
}

// CreateProvider creates an LLM provider for the specified provider type and model.
// Returns interface{} to avoid import cycles (caller should type assert to agent.LLMProvider).
func (f *ProviderFactory) CreateProvider(provider, model string) (interface{}, error) {
	// Use defaults if not specified
	if provider == "" {
		provider = f.config.DefaultProvider
	}
	if model == "" {
		if provider == chatgpt.ProviderName {
			model = f.config.ChatGPTModel
			if model == "" && f.config.DefaultProvider == chatgpt.ProviderName {
				model = f.config.DefaultModel
			}
		} else {
			model = f.config.DefaultModel
		}
	}

	switch vercelgateway.NormalizeProviderName(provider) {
	case vercelgateway.ProviderName:
		return f.createVercelGatewayProvider(model)
	case "anthropic":
		return f.createAnthropicProvider(model)
	case "bedrock":
		return f.createBedrockProvider(model)
	case "bedrock-mantle":
		return f.createBedrockMantleProvider(model)
	case "ollama":
		return f.createOllamaProvider(model)
	case chatgpt.ProviderName:
		return chatgpt.NewClient(chatgpt.Config{Profile: f.config.ChatGPTProfile, Model: model, Timeout: time.Duration(f.config.Timeout) * time.Second})
	case "openai":
		return f.createOpenAIProvider(model)
	case "azure-openai", "azureopenai":
		return f.createAzureOpenAIProvider(model)
	case "mistral":
		return f.createMistralProvider(model)
	case "gemini":
		return f.createGeminiProvider(model)
	case "huggingface":
		return f.createHuggingFaceProvider(model)
	case "litellm":
		return f.createLiteLLMProvider(model)
	default:
		return nil, fmt.Errorf("unsupported provider: %s", provider)
	}
}

func (f *ProviderFactory) createAnthropicProvider(model string) (interface{}, error) {
	apiKey := f.config.AnthropicAPIKey
	if apiKey == "" {
		apiKey = os.Getenv("ANTHROPIC_API_KEY")
	}
	if apiKey == "" {
		return nil, fmt.Errorf("anthropic API key not configured (set llm.anthropic_api_key or ANTHROPIC_API_KEY)")
	}

	if model == "" {
		model = f.config.AnthropicModel
	}
	if model == "" {
		model = "claude-sonnet-4-5-20250929"
	}

	return anthropic.NewClient(anthropic.Config{
		APIKey:        apiKey,
		Model:         model,
		MaxTokens:     f.resolveMaxOutput("anthropic", model),
		Temperature:   f.config.Temperature,
		ThinkingLevel: f.config.ThinkingLevel,
	}), nil
}

func (f *ProviderFactory) createBedrockProvider(model string) (interface{}, error) {
	if model == "" {
		model = f.config.BedrockModelID
	}
	if model == "" {
		model = "us.anthropic.claude-sonnet-4-5-20250929-v1:0"
	}

	region := f.config.BedrockRegion
	if region == "" {
		region = os.Getenv("AWS_REGION")
	}
	if region == "" {
		region = "us-east-1"
	}

	cfg := bedrock.Config{
		ThinkingLevel:   f.config.ThinkingLevel,
		Region:          region,
		AccessKeyID:     f.config.BedrockAccessKeyID,
		SecretAccessKey: f.config.BedrockSecretAccessKey,
		SessionToken:    f.config.BedrockSessionToken,
		Profile:         f.config.BedrockProfile,
		BearerToken:     f.config.BedrockBearerToken,
		ModelID:         model,
		MaxTokens:       f.resolveMaxOutput("bedrock", model),
		Temperature:     f.config.Temperature,
	}

	// Anthropic Claude models stream + cache via the Anthropic SDK client;
	// others use the AWS Converse client. Routing is centralized in the bedrock
	// package so every construction site behaves identically (NewClientForModel).
	return bedrock.NewClientForModel(cfg)
}

// createBedrockMantleProvider builds a client for the bedrock-mantle endpoint.
// Region falls back to BEDROCK_MANTLE_REGION then AWS_REGION; the API key to
// BEDROCK_MANTLE_API_KEY. An ambient AWS_BEARER_TOKEN_BEDROCK is deliberately
// not used: Mantle rejected long-term keys in the organizations probed, so
// bearer auth is opt-in and SigV4 is the default.
func (f *ProviderFactory) createBedrockMantleProvider(model string) (interface{}, error) {
	if model == "" {
		model = f.config.BedrockMantleModel
	}
	if model == "" {
		model = bedrockmantle.DefaultModel
	}

	region := f.config.BedrockMantleRegion
	if region == "" {
		region = os.Getenv("BEDROCK_MANTLE_REGION")
	}
	if region == "" {
		region = os.Getenv("AWS_REGION")
	}
	endpoint := f.config.BedrockMantleEndpoint
	if endpoint == "" {
		endpoint = os.Getenv("BEDROCK_MANTLE_ENDPOINT")
	}
	if region == "" && endpoint == "" {
		return nil, fmt.Errorf("bedrock-mantle region not configured (set BEDROCK_MANTLE_REGION or AWS_REGION, or BEDROCK_MANTLE_ENDPOINT)")
	}

	apiKey := f.config.BedrockMantleAPIKey
	if apiKey == "" {
		apiKey = os.Getenv("BEDROCK_MANTLE_API_KEY")
	}

	client, err := bedrockmantle.NewClientForModel(bedrockmantle.Config{
		Region:          region,
		Endpoint:        endpoint,
		APIKey:          apiKey,
		AccessKeyID:     f.config.BedrockAccessKeyID,
		SecretAccessKey: f.config.BedrockSecretAccessKey,
		SessionToken:    f.config.BedrockSessionToken,
		Profile:         f.config.BedrockProfile,
		Model:           model,
		MaxTokens:       f.resolveMaxOutput("bedrock-mantle", model),
		Temperature:     f.config.Temperature,
		Timeout:         time.Duration(f.config.Timeout) * time.Second,
		ThinkingLevel:   f.config.ThinkingLevel,
	})
	if err != nil {
		return nil, err
	}
	return client, nil
}

func (f *ProviderFactory) createOllamaProvider(model string) (interface{}, error) {
	endpoint := f.config.OllamaEndpoint
	if endpoint == "" {
		endpoint = os.Getenv("OLLAMA_ENDPOINT")
	}
	if endpoint == "" {
		endpoint = "http://localhost:11434"
	}

	if model == "" {
		model = f.config.OllamaModel
	}
	if model == "" {
		model = "llama3.2"
	}

	var timeout time.Duration
	if f.config.TimeoutExplicit {
		timeout = time.Duration(f.config.Timeout) * time.Second
	}

	return ollama.NewClient(ollama.Config{
		Endpoint:    endpoint,
		Model:       model,
		MaxTokens:   f.resolveMaxOutput("ollama", model),
		Temperature: f.config.Temperature,
		Timeout:     timeout,
	}), nil
}

func (f *ProviderFactory) createOpenAIProvider(model string) (interface{}, error) {
	apiKey := f.config.OpenAIAPIKey
	if apiKey == "" {
		apiKey = os.Getenv("OPENAI_API_KEY")
	}
	if apiKey == "" {
		return nil, fmt.Errorf("openai API key not configured (set llm.openai_api_key or OPENAI_API_KEY)")
	}

	if model == "" {
		model = f.config.OpenAIModel
	}
	if model == "" {
		model = openai.DefaultOpenAIModel
	}

	return openai.NewClient(openai.Config{
		APIKey:      apiKey,
		Model:       model,
		MaxTokens:   f.resolveMaxOutput("openai", model),
		Temperature: f.config.Temperature,
		Timeout:     time.Duration(f.config.Timeout) * time.Second,
	}), nil
}

func (f *ProviderFactory) createAzureOpenAIProvider(model string) (interface{}, error) {
	endpoint := f.config.AzureOpenAIEndpoint
	if endpoint == "" {
		endpoint = os.Getenv("AZURE_OPENAI_ENDPOINT")
	}
	if endpoint == "" {
		return nil, fmt.Errorf("azure openai endpoint not configured (set llm.azure_openai_endpoint or AZURE_OPENAI_ENDPOINT)")
	}

	deploymentID := f.config.AzureOpenAIDeploymentID
	if deploymentID == "" {
		deploymentID = os.Getenv("AZURE_OPENAI_DEPLOYMENT_ID")
	}
	if deploymentID == "" {
		return nil, fmt.Errorf("azure openai deployment ID not configured (set llm.azure_openai_deployment_id or AZURE_OPENAI_DEPLOYMENT_ID)")
	}

	apiKey := f.config.AzureOpenAIAPIKey
	if apiKey == "" {
		apiKey = os.Getenv("AZURE_OPENAI_API_KEY")
	}

	entraToken := f.config.AzureOpenAIEntraToken
	if entraToken == "" {
		entraToken = os.Getenv("AZURE_OPENAI_ENTRA_TOKEN")
	}

	if apiKey == "" && entraToken == "" {
		return nil, fmt.Errorf("azure openai authentication not configured (set llm.azure_openai_api_key or llm.azure_openai_entra_token)")
	}

	return azureopenai.NewClient(azureopenai.Config{
		Endpoint:     endpoint,
		DeploymentID: deploymentID,
		APIKey:       apiKey,
		EntraToken:   entraToken,
		MaxTokens:    f.resolveMaxOutput("azure-openai", model),
		Temperature:  f.config.Temperature,
		Timeout:      time.Duration(f.config.Timeout) * time.Second,
	})
}

func (f *ProviderFactory) createMistralProvider(model string) (interface{}, error) {
	apiKey := f.config.MistralAPIKey
	if apiKey == "" {
		apiKey = os.Getenv("MISTRAL_API_KEY")
	}
	if apiKey == "" {
		return nil, fmt.Errorf("mistral API key not configured (set llm.mistral_api_key or MISTRAL_API_KEY)")
	}

	if model == "" {
		model = f.config.MistralModel
	}
	if model == "" {
		model = "mistral-large-latest"
	}

	return mistral.NewClient(mistral.Config{
		APIKey:      apiKey,
		Model:       model,
		MaxTokens:   f.resolveMaxOutput("mistral", model),
		Temperature: f.config.Temperature,
		Timeout:     time.Duration(f.config.Timeout) * time.Second,
	}), nil
}

func (f *ProviderFactory) createGeminiProvider(model string) (interface{}, error) {
	apiKey := f.config.GeminiAPIKey
	if apiKey == "" {
		apiKey = os.Getenv("GEMINI_API_KEY")
	}
	if apiKey == "" {
		return nil, fmt.Errorf("gemini API key not configured (set llm.gemini_api_key or GEMINI_API_KEY)")
	}

	if model == "" {
		model = f.config.GeminiModel
	}
	if model == "" {
		model = "gemini-3-flash-preview"
	}

	return gemini.NewClient(gemini.Config{
		APIKey:      apiKey,
		Model:       model,
		MaxTokens:   f.resolveMaxOutput("gemini", model),
		Temperature: f.config.Temperature,
		Timeout:     time.Duration(f.config.Timeout) * time.Second,
	}), nil
}

func (f *ProviderFactory) createHuggingFaceProvider(model string) (interface{}, error) {
	token := f.config.HuggingFaceToken
	if token == "" {
		token = os.Getenv("HUGGINGFACE_API_KEY")
	}
	if token == "" {
		token = os.Getenv("HUGGINGFACE_TOKEN") // backward compat
	}
	if token == "" {
		return nil, fmt.Errorf("huggingface token not configured (set llm.huggingface_token or HUGGINGFACE_API_KEY)")
	}

	if model == "" {
		model = f.config.HuggingFaceModel
	}
	if model == "" {
		model = huggingface.DefaultHuggingFaceModel
	}

	return huggingface.NewClient(huggingface.Config{
		Token:       token,
		Model:       model,
		MaxTokens:   f.resolveMaxOutput("huggingface", model),
		Temperature: f.config.Temperature,
		Timeout:     time.Duration(f.config.Timeout) * time.Second,
	}), nil
}

func (f *ProviderFactory) createLiteLLMProvider(model string) (interface{}, error) {
	endpoint := f.config.LiteLLMEndpoint
	if unresolved := loomconfig.UnresolvedEnvPlaceholders(endpoint); len(unresolved) > 0 {
		log.Printf("warning: litellm_endpoint contains unresolved placeholder(s) %v; falling back to LITELLM_ENDPOINT/LITELLM_BASE_URL", unresolved)
		endpoint = ""
	}
	if endpoint == "" {
		endpoint = os.Getenv("LITELLM_ENDPOINT")
	}
	if endpoint == "" {
		endpoint = os.Getenv("LITELLM_BASE_URL") // injected by avmo-tera-cloud runtime pods
	}
	// endpoint is optional — litellm.NewClient defaults to http://litellm:4000/v1/chat/completions

	apiKey := f.config.LiteLLMAPIKey
	if unresolved := loomconfig.UnresolvedEnvPlaceholders(apiKey); len(unresolved) > 0 {
		log.Printf("warning: litellm_api_key contains unresolved placeholder(s); the literal placeholder string will be sent as the key")
	}
	if apiKey == "" {
		apiKey = os.Getenv("LITELLM_API_KEY")
	}

	if model == "" {
		model = f.config.LiteLLMModel
	}
	if unresolved := loomconfig.UnresolvedEnvPlaceholders(model); len(unresolved) > 0 {
		log.Printf("warning: litellm_model contains unresolved placeholder(s) %v; the literal placeholder string will be used as the model name", unresolved)
	}
	// model is optional — litellm.NewClient defaults to anthropic/claude-sonnet-4-5-20250929

	return litellm.NewClient(litellm.Config{
		Endpoint:     endpoint,
		APIKey:       apiKey,
		Model:        model,
		MaxTokens:    f.resolveMaxOutput("litellm", model),
		Temperature:  f.config.Temperature,
		Timeout:      time.Duration(f.config.Timeout) * time.Second,
		ExtraHeaders: f.config.LiteLLMExtraHeaders,
	}), nil
}

// createVercelGatewayProvider builds a client for the Vercel AI Gateway. The
// model has no default: an empty model is a configuration error.
func (f *ProviderFactory) createVercelGatewayProvider(model string) (interface{}, error) {
	cfg := f.config.VercelGateway
	if model != "" {
		cfg.Model = model
	}
	cfg.APIKey = vercelgateway.ResolveAPIKey(cfg.APIKey)
	cfg.MaxTokens = f.resolveMaxOutput(vercelgateway.ProviderName, cfg.Model)
	cfg.Temperature = f.config.Temperature
	if cfg.ThinkingLevel == "" {
		cfg.ThinkingLevel = f.config.ThinkingLevel
	}
	if f.config.Timeout > 0 {
		cfg.Timeout = time.Duration(f.config.Timeout) * time.Second
	}
	// Same limiter as every other gateway path; unset fields take the
	// gateway client's defaults.
	cfg.RateLimiterConfig.Enabled = true
	return vercelgateway.NewClient(cfg)
}

// IsProviderAvailable checks if a provider is available (credentials/config present).
func (f *ProviderFactory) IsProviderAvailable(provider string) bool {
	if provider == chatgpt.ProviderName {
		a, err := chatgpt.NewAuth(f.config.ChatGPTProfile)
		if err != nil {
			return false
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_, _, connected, err := a.Account(ctx)
		if err != nil || !connected {
			return false
		}
		_, err = f.CreateProvider(provider, "")
		return err == nil
	}
	_, err := f.CreateProvider(provider, "")
	return err == nil
}
