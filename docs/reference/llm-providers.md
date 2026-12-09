
# LLM Provider Support

Reference for all supported LLM providers and their configuration.

**Version**: v1.3.0
**Status**: ✅ 8 providers implemented (Anthropic, Bedrock, Ollama, OpenAI, Azure OpenAI, Mistral AI, Google Gemini, HuggingFace); ⚠️ AWS Bedrock Mantle and Vercel AI Gateway partial; 📋 Google Vertex AI planned


## Table of Contents

### Implemented Providers
- [Anthropic Claude](#1-anthropic-claude-recommended) - Direct API access
- [AWS Bedrock](#2-aws-bedrock) - Claude via AWS infrastructure
- [Ollama](#3-ollama-local) - Local inference
- [OpenAI](#4-openai) - GPT-5.x, GPT-4.1, and o-series reasoning models
- [Azure OpenAI](#5-azure-openai) - OpenAI models via Microsoft Azure
- [Mistral AI](#6-mistral-ai) - Open and commercial models
- [Google Gemini](#7-google-gemini) - Google AI Studio
- [HuggingFace](#8-huggingface) - Open-source models via the HF Inference API
- [AWS Bedrock Mantle](#9-aws-bedrock-mantle) - Claude and open-weight models via the `bedrock-mantle` endpoint
- [Vercel AI Gateway](#10-vercel-ai-gateway) - Many upstream providers behind one key (partial)

### Planned Providers
- [Google Vertex AI](#11-google-vertex-ai) - GCP integration (Planned)

### Reference
- [Tool Schema Compatibility](#tool-schema-compatibility) - Omitted tools and library-only strict validation
- [Provider Comparison](#provider-comparison) - Feature matrix and benchmarks
- [Usage and Cost Provenance](#usage-and-cost-provenance) - Reported, unreported and estimated usage; cost flags
- [Configuration Reference](#configuration-reference) - Common and provider-specific parameters
- [Security Best Practices](#security-best-practices) - Credential management
- [Troubleshooting](#troubleshooting) - Common issues and solutions
- [Migration Between Providers](#migration-between-providers) - Switching providers
- [Performance Considerations](#performance-considerations) - Latency and throughput
- [Observability](#observability) - Cost tracking and monitoring
- [Implementation Guide](#implementation-guide) - For developers adding new providers


## Quick Reference

### Provider Status Summary

| Provider | Status | Tool Calling | Context | Pricing Range | Best For |
|----------|--------|--------------|---------|---------------|----------|
| **Anthropic Claude** | ✅ Implemented | Native | 200k-1M | $1-$75/1M tokens | General agent tasks |
| **AWS Bedrock** | ✅ Implemented | Native | 200k-1M | $1-$75/1M tokens | AWS infrastructure |
| **Ollama** | ✅ Implemented | Auto-detect (native or prompt) | Varies | Free (local) | Development, privacy, offline |
| **OpenAI** | ✅ Implemented | Native | 128k-1.05M | $0.10-$180/1M tokens | GPT-5.x/4.1 tasks, reasoning models |
| **Azure OpenAI** | ✅ Implemented | Native | 128k-1.05M | $0.40-$15/1M tokens (catalog) | Microsoft infrastructure |
| **Mistral AI** | ✅ Implemented | Native | 128k-262k | $0.075-$8/1M tokens | Reasoning, code models |
| **Google Gemini** | ✅ Implemented | Native | 1.05M | $0-$12/1M tokens | Long context, multimodal |
| **HuggingFace** | ✅ Implemented | Native (model-dependent) | Varies | ~$0.20-$1.00/1M tokens (estimated) | Open-source models |
| **AWS Bedrock Mantle** | ⚠️ Partial (GPT-5.x/6.x unpriced; Responses API planned) | Native | 4k-1M | $0.04-$55/1M tokens (53 cataloged models) | Mantle-only models, OpenAI/Anthropic-compatible AWS endpoint |
| **Vercel AI Gateway** | ⚠️ Partial (live-tested 2026-11-16 on Haiku 4.5 and GPT-5 mini) | Native (both surfaces) | From live catalog | Upstream list price, from `GET /v1/models` | One key for many upstreams, provider routing and fallback |
| **Google Vertex AI** | 📋 Planned | TBD | TBD | TBD | GCP infrastructure |

### Authentication Methods

| Provider | Keyring Command | Environment Variable | Additional Methods |
|----------|----------------|----------------------|-------------------|
| **Anthropic** | `looms config set-key anthropic_api_key` | `LOOM_LLM_ANTHROPIC_API_KEY` / `ANTHROPIC_API_KEY` | CLI flag `--anthropic-key` |
| **Bedrock** | `looms config set-key bedrock_access_key_id` | `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY` | IAM role, AWS profile, bearer token |
| **Ollama** | None (local) | `OLLAMA_ENDPOINT` | N/A |
| **OpenAI** | `looms config set-key openai_api_key` | `LOOM_LLM_OPENAI_API_KEY` / `OPENAI_API_KEY` | None (no CLI flag) |
| **Azure OpenAI** | `looms config set-key azure_openai_api_key` | `LOOM_LLM_AZURE_OPENAI_API_KEY` / `AZURE_OPENAI_API_KEY` | Entra ID, Managed Identity |
| **Mistral** | `looms config set-key mistral_api_key` | `LOOM_LLM_MISTRAL_API_KEY` / `MISTRAL_API_KEY` | None (no CLI flag) |
| **Gemini** | `looms config set-key gemini_api_key` | `LOOM_LLM_GEMINI_API_KEY` / `GEMINI_API_KEY` | None (no CLI flag) |
| **HuggingFace** | `looms config set-key huggingface_token` | `LOOM_LLM_HUGGINGFACE_TOKEN` / `HUGGINGFACE_API_KEY` | None (no CLI flag) |
| **Vercel AI Gateway** | `looms config set-key vercel_gateway_api_key` | `LOOM_LLM_VERCEL_GATEWAY_API_KEY` / `AI_GATEWAY_API_KEY` | Vercel OIDC token (`llm.vercel_gateway_oidc`, `VERCEL_OIDC_TOKEN`) |
| **Bedrock Mantle** | `bedrock_mantle_api_key` (optional) | `BEDROCK_MANTLE_API_KEY` (optional), `LOOM_LLM_BEDROCK_MANTLE_REGION` or `llm.bedrock_region` | SigV4 from the AWS credential chain (default when no API key) |

**Note**: The only LLM-provider API-key CLI flag registered in the `looms` binary is `--anthropic-key` (`cmd/looms/root.go`). Some error messages reference `--openai-key` and `--mistral-key`, but those flags are not implemented — use the keyring or environment variable instead.

### Use Case Recommendations

| Use Case | Primary Recommendation | Alternative |
|----------|----------------------|-------------|
| **General Production** | Anthropic Claude | Bedrock |
| **AWS Infrastructure** | AWS Bedrock | Anthropic |
| **Azure Infrastructure** | Azure OpenAI | Anthropic |
| **GCP Infrastructure** | Vertex AI (planned) | Anthropic |
| **Development/Testing** | Ollama | Anthropic (small tasks) |
| **Complete Privacy** | Ollama | N/A |
| **Cost Optimization** | Ollama (local) or HuggingFace | Mistral |
| **Offline Work** | Ollama | N/A |
| **Maximum Quality** | Anthropic Claude | OpenAI GPT-5 |
| **Open Source Models** | HuggingFace or Ollama | N/A |


## Overview

Loom supports multiple LLM providers for different deployment scenarios. All providers implement the same `LLMProvider` interface (defined at `pkg/types/types.go:183`), enabling provider switching through configuration changes only - no code modifications required.

**Key Features**:
- Unified `LLMProvider` interface across all providers
- Token streaming via `StreamingLLMProvider` on 7 of 8 providers (Anthropic, Bedrock-Claude, Ollama, OpenAI, Azure OpenAI, Mistral, Gemini). HuggingFace does not implement streaming.
- Automatic tool calling conversion (native or fallback)
- Cost tracking and observability
- Secure credential management (system keyring)
- Provider-agnostic agent code


## Tool Schema Compatibility

Anthropic, Bedrock, OpenAI, Azure OpenAI, Gemini, and the OpenAI-compatible wrappers validate tool schemas before sending a request. An incompatible tool is omitted by default, while the remaining tools stay available. If every tool is omitted, the request proceeds without tools. A zap warning names the tool and reason once per tool/reason pair per provider-client lifetime, so a new failure after a schema reload is logged; every omission is also recorded as `llm.tool.schema.skipped` on the active request span when tracing is enabled.

Anthropic, Bedrock, OpenAI, and Azure normalize compatible object-root `allOf` schemas. Root alternatives and incompatible constraints are not approximated. OpenAI and Azure additionally reject normalized root `enum` and `not`. Gemini omits tools with root composites, root `enum`, or unsupported nested `oneOf`/`allOf`/`not`. Supported `anyOf` branch nodes keep absent types unspecified, while their properties/items resume Gemini's required type fill-in. Null nested schema nodes are incompatible on all these paths. Conflicting `default` annotations do not discard a tool: the root value wins, or the first branch value if the root has none.

To adapt a root alternative, place it inside a named property, such as `properties.input.anyOf`, and update the tool to read that wrapper. This does not guarantee every provider/model supports every nested keyword. Schema handling is limited to the keywords represented by `shuttle.JSONSchema`; it does not add `$ref`/`$defs` resolution or replace tool-side argument validation.

### Library-Only Strict Validation

Go embedders can set `StrictToolSchemas: true` on the Anthropic, Bedrock, OpenAI, Azure OpenAI, Gemini, LiteLLM, Mistral, or HuggingFace provider's `Config` to return an error before HTTP instead of omitting an incompatible tool:

```go
client := gemini.NewClient(gemini.Config{
  APIKey:            os.Getenv("GEMINI_API_KEY"),
  StrictToolSchemas: true,
})
```

This switch is **library-only**. It is not present in protobuf `LLMConfig`, the provider factory, YAML, or CLI flags; `loom` and `looms` therefore use the default omission policy. Do not add `strict_tool_schemas` to agent YAML expecting it to take effect. This switch is also separate from a provider's constrained-decoding or strict-mode API options.


## Implemented Providers

### 1. Anthropic Claude (Recommended)

**Status**: ✅ Implemented

The primary and recommended provider for Loom, offering the best balance of quality, tool calling support, and cost.

**Why Anthropic**:
- Native tool calling support (best agent performance)
- Claude 4.x family (Opus 4.7/4.6/4.5/4.1, Sonnet 4.6/4.5, Haiku 4.5)
- Direct API access (no intermediaries)
- Up to 1M context window (Opus 4.7/4.6, Sonnet 4.6)
- Pricing $1-$75 per 1M tokens
- Stable API

**Configuration**:
```yaml
llm:
  provider: anthropic
  anthropic_model: claude-sonnet-4-6  # or claude-opus-4-7, claude-sonnet-4-5-20250929
  temperature: 1.0
  max_tokens: 4096
```

**Authentication**:
- **System keyring** (recommended): `looms config set-key anthropic_api_key`
- **Environment variable**: `LOOM_LLM_ANTHROPIC_API_KEY`
- **CLI flag**: `--anthropic-key`

**Available Models** (7 models in catalog):
| Model | Context | Input Cost | Output Cost | Best For |
|-------|---------|------------|-------------|----------|
| `claude-opus-4-7` | 1M | $5/1M tokens | $25/1M tokens | Current flagship reasoning |
| `claude-opus-4-6` | 1M | $5/1M tokens | $25/1M tokens | High-capability reasoning |
| `claude-sonnet-4-6` | 1M | $3/1M tokens | $15/1M tokens | Balanced quality/cost |
| `claude-opus-4-5-20251101` | 200k | $5/1M tokens | $25/1M tokens | Complex reasoning |
| `claude-sonnet-4-5-20250929` | 200k | $3/1M tokens | $15/1M tokens | General tasks (recommended) |
| `claude-haiku-4-5-20251001` | 200k | $1/1M tokens | $5/1M tokens | Speed/cost optimization |
| `claude-opus-4-1-20250805` | 200k | $15/1M tokens | $75/1M tokens | Legacy complex reasoning |

**Tool Calling**:
- Native support via Anthropic's tool calling API
- Automatic conversion from Loom tool format
- Parallel tool execution supported

**When to Use**:
- Production agent deployments
- Tasks requiring native tool calling
- Direct API access preferred
- Cost-effective quality

**Limitations**:
- Requires internet connection
- Cloud-based (data sent to Anthropic servers)
- API rate limits (50-1000+ req/min depending on tier)

**Detailed Guide**: [llm-anthropic.md](./llm-anthropic/)

**Reference**: [Anthropic API Documentation](https://docs.anthropic.com/)


### 2. AWS Bedrock

**Status**: ✅ Implemented

Claude models through AWS infrastructure for enterprise deployments requiring AWS ecosystem integration.

**Why Bedrock**:
- Enterprise AWS integration (IAM, VPC, PrivateLink)
- Unified AWS billing
- Regional deployment options
- AWS compliance certifications (HIPAA, SOC 2, etc.)
- Same Claude models as Anthropic direct

**Configuration**:
```yaml
llm:
  provider: bedrock
  bedrock_region: us-west-2
  bedrock_model_id: us.anthropic.claude-sonnet-4-6-v1:0  # or other Bedrock model IDs
  bedrock_profile: default  # Optional: AWS profile
  temperature: 1.0
  max_tokens: 4096
```

**Authentication**:
- **IAM role** (recommended for EC2/ECS/Lambda)
- **AWS profile**: `~/.aws/credentials`
- **Environment variables**: `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`
- **System keyring**: `looms config set-key bedrock_access_key_id`

**Available Models** (8 catalog entries):
| Model ID | Model |
|----------|-------|
| `us.anthropic.claude-opus-4-7-v1:0` | Claude Opus 4.7 |
| `global.anthropic.claude-opus-4-7-v1:0` | Claude Opus 4.7 (global routing) |
| `us.anthropic.claude-opus-4-6-v1` | Claude Opus 4.6 |
| `us.anthropic.claude-sonnet-4-6-v1:0` | Claude Sonnet 4.6 |
| `us.anthropic.claude-opus-4-5-20251101-v1:0` | Claude Opus 4.5 |
| `us.anthropic.claude-sonnet-4-5-20250929-v1:0` | Claude Sonnet 4.5 |
| `us.anthropic.claude-haiku-4-5-20251001-v1:0` | Claude Haiku 4.5 |
| `us.anthropic.claude-opus-4-1-20250805-v1:0` | Claude Opus 4.1 |

Region availability varies; check the AWS Bedrock model-region documentation. See [llm-bedrock.md](./llm-bedrock.md) for details.

**Tool Calling**:
- Native support (same as Anthropic direct)
- Automatic conversion from Loom tool format

**When to Use**:
- AWS-native infrastructure
- Enterprise compliance requirements
- VPC isolation needed
- Unified AWS billing preferred

**Limitations**:
- Requires AWS account and permissions
- Model access must be enabled per region
- Slightly higher latency than direct Anthropic

**Detailed Guide**: [llm-bedrock.md](./llm-bedrock/)

**Reference**: [AWS Bedrock Documentation](https://docs.aws.amazon.com/bedrock/)


### 3. Ollama (Local)

**Status**: ✅ Implemented

Local LLM inference for development, privacy, and cost savings.

**Why Ollama**:
- Zero API costs (free local inference)
- Complete data privacy (never leaves your machine)
- Works offline
- Fast iteration during development
- Support for many open-source models (Llama, Qwen, Mistral, etc.)

**Configuration**:
```yaml
llm:
  provider: ollama
  ollama_endpoint: http://localhost:11434
  ollama_model: llama3.2  # default; also supports qwen3, deepseek-r1, etc.
  temperature: 0.8
  max_tokens: 4096
  timeout_seconds: 120
```

**Authentication**: None required (local server)

**Default Models** (14 static catalog defaults; `DiscoverOllamaModels()` replaces this list at runtime with whatever is installed locally):
| Model | Capabilities | Context | Best For |
|-------|-------------|---------|----------|
| `llama4` | text, vision, tool-use | 128k | Multimodal MoE |
| `llama3.3` | text, tool-use | 128k | General tasks |
| `llama3.2` | text, tool-use | 128k | General tasks (factory default) |
| `llama3.2-vision` | text, vision | 128k | Multimodal |
| `llama3.1` | text, tool-use | 128k | General tasks |
| `qwen3.5` | text, vision, tool-use, thinking | 128k | Multimodal reasoning |
| `qwen3` | text, tool-use, thinking | 128k | Reasoning |
| `qwen2.5` | text, tool-use | 128k | General tasks |
| `deepseek-r1` | text, thinking | 128k | Reasoning |
| `deepseek-v3` | text, tool-use | 128k | General tasks |
| `phi4-mini` | text, tool-use | 128k | Small/fast |
| `phi4` | text, tool-use | 16k | Small/fast |
| `gemma4` | text, vision, thinking | 256k | Vision + reasoning |
| `gemma3` | text, vision | 128k | Vision tasks |

**Tool Calling**:
- **Auto-detection** (default `ToolModeAuto`) probes the model via `/api/show` to check for native tool support
- **Native mode** supported on many models (Llama 3.x, Qwen 2.5/3, Mistral, Phi 4, etc.) via Ollama v0.12.3+
- **Prompt-based fallback** for models without native tool support
- Can be explicitly set: `auto` (default), `native`, or `prompt`

**When to Use**:
- Development and testing
- Privacy-sensitive data
- Offline work required
- Zero API cost desired
- Prototyping agent workflows

**Limitations**:
- Native tool calling depends on model support (auto-detected; prompt fallback available)
- Requires sufficient local hardware (GPU recommended)
- Quality varies by model size (7B << 70B)
- Slower inference on CPU

**Installation**:
```bash
# Install Ollama
curl -fsSL https://ollama.com/install.sh | sh

# Pull a model
ollama pull qwen2.5:7b

# Start server (runs automatically on install)
ollama serve
```

**Detailed Guide**: [llm-ollama.md](./llm-ollama/)

**Reference**: [Ollama Documentation](https://github.com/ollama/ollama)


### 4. OpenAI

**Status**: ✅ Implemented

Direct access to OpenAI's GPT and o-series reasoning models.

**Why OpenAI**:
- Native tool calling support (function calling)
- GPT-5.x family, GPT-4.1 family, and o-series reasoning models
- Reasoning models (o3-pro, o3, o3-mini, o4-mini)
- Up to 1.05M context window (GPT-5.4/GPT-5.4 Pro, GPT-4.1 family)
- Pricing $0.10-$180 per 1M tokens
- Mature API and ecosystem

**Configuration**:
```yaml
llm:
  provider: openai
  openai_model: gpt-4.1  # or gpt-5.4, gpt-5, o3, o4-mini
  temperature: 1.0
  max_tokens: 4096
```

**Authentication**:
- **System keyring** (recommended): `looms config set-key openai_api_key`
- **Environment variable**: `LOOM_LLM_OPENAI_API_KEY` or `OPENAI_API_KEY`
- **No CLI flag** (the `--openai-key` flag is not implemented despite being mentioned in some error text)

**Available Models** (16 in catalog; selected rows shown — see [llm-openai.md](./llm-openai.md) for the full list):
| Model | Context | Input Cost | Output Cost | Best For |
|-------|---------|------------|-------------|----------|
| `gpt-5.4` | 1.05M | $2.50/1M tokens | $15/1M tokens | High-capability reasoning |
| `gpt-5.4-mini` | 400k | $0.75/1M tokens | $4.50/1M tokens | Cost-effective general tasks |
| `gpt-5` | 400k | $1.25/1M tokens | $10/1M tokens | Reasoning + general |
| `gpt-4.1` | 1.05M | $2/1M tokens | $8/1M tokens | General tasks (Config default) |
| `gpt-4.1-mini` | 1.05M | $0.40/1M tokens | $1.60/1M tokens | Cost optimization |
| `gpt-4.1-nano` | 1.05M | $0.10/1M tokens | $0.40/1M tokens | Cheapest OpenAI |
| `o3` | 200k | $2/1M tokens | $8/1M tokens | Reasoning |
| `o3-mini` | 200k | $1.10/1M tokens | $4.40/1M tokens | Fast reasoning |
| `o4-mini` | 200k | $1.10/1M tokens | $4.40/1M tokens | Reasoning with vision |

**Tool Calling**:
- Native support via OpenAI's function calling API
- Automatic conversion from Loom tool format
- Parallel tool execution supported

**When to Use**:
- GPT-5 or GPT-4.1 model family preferred
- OpenAI ecosystem integration
- Advanced reasoning models needed (o3, o4-mini)
- Alternative to Claude

**Limitations**:
- Different models than Claude (different strengths)
- Reasoning models (o-series) don't support streaming
- Cloud-based (data sent to OpenAI servers)

**Detailed Guide**: [llm-openai.md](./llm-openai/)

**Reference**: [OpenAI API Documentation](https://platform.openai.com/docs/)


### 5. Azure OpenAI

**Status**: ✅ Implemented

OpenAI GPT models through Microsoft Azure infrastructure with enterprise security and multiple authentication options.

**Why Azure OpenAI**:
- Enterprise Microsoft integration (Azure Monitor, VNet)
- Deployment-based routing (models as named deployments)
- Multiple authentication methods (API key, Entra ID, Managed Identity)
- Regional data residency options
- Microsoft compliance certifications (HIPAA, SOC 2)
- Private endpoint support

**Configuration**:
```yaml
llm:
  provider: azure-openai
  azure_openai_endpoint: https://myresource.openai.azure.com
  azure_openai_deployment_id: gpt-4-1-deployment
  # azure_openai_api_key: set via keyring (looms config set-key azure_openai_api_key)
  # OR for Entra ID: azure_openai_entra_token set via keyring
  temperature: 1.0
  max_tokens: 4096
```

**Authentication Methods**:

1. **API Key** (via Azure Portal):
   - System keyring: `looms config set-key azure_openai_api_key`
   - Environment variable: `LOOM_LLM_AZURE_OPENAI_API_KEY`
   - Best for: Development, testing

2. **Microsoft Entra ID** (OAuth2 token):
   - System keyring: `looms config set-key azure_openai_entra_token`
   - Environment variable: `LOOM_LLM_AZURE_OPENAI_ENTRA_TOKEN`
   - Best for: Enterprise SSO, role-based access

3. **Managed Identity** (Azure resources):
   - Use Azure SDK to obtain token externally
   - Pass token as `EntraToken` to client
   - Best for: VM, App Service, AKS deployments
   - Automatic token refresh via Azure SDK

**Available Models** (8 catalog entries; catalog pricing):
- GPT-5.4 ($2.50/$15 per 1M tokens)
- GPT-5.4 Mini ($0.75/$4.50 per 1M tokens)
- GPT-5.3 Chat ($1.75/$14 per 1M tokens)
- GPT-5 ($1.25/$10 per 1M tokens)
- GPT-4.1 ($2/$8 per 1M tokens)
- GPT-4.1 Mini ($0.40/$1.60 per 1M tokens)
- o3 ($2/$8 per 1M tokens)
- o4-mini ($1.10/$4.40 per 1M tokens)

Azure routes by deployment name; the runtime cost calculator only prices the older gpt-4o family and defaults everything else to gpt-4o rates. See [llm-azure-openai.md](./llm-azure-openai.md).

**Tool Calling**:
- Native support (same as OpenAI direct)
- Automatic conversion from Loom tool format

**When to Use**:
- Azure-native infrastructure
- Microsoft compliance requirements
- Entra ID authentication needed
- Regional data residency required

**Limitations**:
- Requires Azure account and OpenAI resource
- Deployment-based model selection (not direct model IDs)
- Slightly higher latency than direct OpenAI

**Detailed Guide**: [llm-azure-openai.md](./llm-azure-openai/)

**Reference**: [Azure OpenAI Documentation](https://learn.microsoft.com/azure/ai-services/openai/)


### 6. Mistral AI

**Status**: ✅ Implemented

High-performance models from Mistral AI, including both open-source and commercial options with OpenAI-compatible API.

**Why Mistral**:
- OpenAI-compatible API (easy migration)
- Competitive pricing ($0.10-$8 per 1M tokens)
- Reasoning models (Magistral) and code models (Codestral, Devstral)
- Native function calling support
- Strong multilingual capabilities

**Configuration**:
```yaml
llm:
  provider: mistral
  mistral_model: mistral-large-latest  # or mistral-small-latest, codestral-latest
  temperature: 1.0
  max_tokens: 4096
```

**Authentication**:
- **System keyring** (recommended): `looms config set-key mistral_api_key`
- **Environment variable**: `LOOM_LLM_MISTRAL_API_KEY` or `MISTRAL_API_KEY`
- **No CLI flag** (the `--mistral-key` flag is not implemented despite being mentioned in some error text)
- API key from https://console.mistral.ai

**Available Models** (13 in catalog; selected rows shown — catalog pricing, which differs from the runtime cost calculator. See [llm-mistral.md](./llm-mistral.md)):
| Model | Type | Context | Input Cost | Output Cost | Best For |
|-------|------|---------|------------|-------------|----------|
| `mistral-large-latest` | Commercial | 262k | $0.50/1M tokens | $1.50/1M tokens | Complex tasks |
| `mistral-medium-latest` | Commercial | 131k | $0.40/1M tokens | $2.00/1M tokens | Mid-tier tasks |
| `mistral-small-latest` | Commercial | 131k | $0.075/1M tokens | $0.20/1M tokens | General tasks |
| `magistral-medium-latest` | Reasoning | 128k | $2/1M tokens | $8/1M tokens | Complex reasoning |
| `magistral-small-latest` | Reasoning | 128k | $0.50/1M tokens | $1.50/1M tokens | Fast reasoning |
| `codestral-latest` | Code | 256k | $0.30/1M tokens | $0.90/1M tokens | Code generation |
| `devstral-medium-latest` | Code | 131k | $0.40/1M tokens | $2.00/1M tokens | Development tasks |

**Tool Calling**:
- Native support via Mistral's function calling API
- OpenAI-compatible format
- Automatic conversion from Loom tool format

**When to Use**:
- OpenAI-compatible API desired
- Code-focused tasks (Codestral, Devstral)
- Reasoning tasks (Magistral)
- Cost optimization with quality
- Multilingual tasks

**Limitations**:
- Smaller context than Claude (32k-256k vs 200k-1M)
- Less established ecosystem than OpenAI/Anthropic

**Detailed Guide**: [llm-mistral.md](./llm-mistral/)

**Reference**: [Mistral AI Documentation](https://docs.mistral.ai/)


### 7. Google Gemini

**Status**: ✅ Implemented

Direct access to Google's latest Gemini models via Google AI Studio with native function calling support.

**Why Gemini**:
- Google AI models (Gemini 3.1/3 preview, 2.5 Pro, 2.5 Flash, 2.5 Flash-Lite)
- Single API key authentication (one key, no OAuth or SDK setup)
- Native function calling support
- Pricing $0-$12 per 1M tokens (Gemini 3 Flash is free during preview)
- ~1.05M token context windows
- Implicit caching for cost savings

**Configuration**:
```yaml
llm:
  provider: gemini
  gemini_model: gemini-3-flash-preview  # default; or gemini-3.1-pro-preview, gemini-2.5-pro, gemini-2.5-flash
  temperature: 1.0
  max_tokens: 4096
```

**Authentication**:
- **System keyring** (recommended): `looms config set-key gemini_api_key`
- **Environment variable**: `LOOM_LLM_GEMINI_API_KEY` or `GEMINI_API_KEY`
- **No CLI flag** (there is no `--gemini-key` flag; use keyring or environment variable)
- API key from https://makersuite.google.com/

**Available Models** (7 in catalog; catalog pricing — see [llm-gemini.md](./llm-gemini.md)):
| Model | Context | Input Cost | Output Cost | Best For |
|-------|---------|------------|-------------|----------|
| `gemini-3.1-pro-preview` | 1.05M | $2.00/1M tokens | $12/1M tokens | Most intelligent (preview) |
| `gemini-3.1-flash-lite-preview` | 1.05M | $0.25/1M tokens | $1.50/1M tokens | Fast/cheap (preview) |
| `gemini-3-pro-preview` | 1.05M | $2.00/1M tokens | $12/1M tokens | High intelligence (preview) |
| `gemini-3-flash-preview` | 1.05M | Free (preview) | Free (preview) | Balanced (default) |
| `gemini-2.5-pro` | 1.05M | $1.25/1M tokens | $10/1M tokens | Complex reasoning (GA) |
| `gemini-2.5-flash` | 1.05M | $0.30/1M tokens | $2.50/1M tokens | Stable workhorse (GA) |
| `gemini-2.5-flash-lite` | 1.05M | $0.10/1M tokens | $0.40/1M tokens | Fastest/cheapest (GA) |

Note: the catalog lists `gemini-3-pro-preview` input/output as $2.00/$12.00 (single tier). The runtime cost calculator uses tiered/averaged rates ($3.00/$15.00 for 3 Pro) — see [llm-gemini.md](./llm-gemini.md).

**Tool Calling**:
- Native support via Gemini's function calling API
- Different format from OpenAI (uses "model" role, not "assistant")
- Automatic conversion from Loom tool format

**When to Use**:
- Very long context required (1M tokens)
- Google ecosystem integration
- Cost-effective quality (2.5 Flash at $0.30/1M input)

**Limitations**:
- Different API format than OpenAI (not compatible)
- Less established ecosystem
- API key in query parameter (not header)

**Detailed Guide**: [llm-gemini.md](./llm-gemini/)

**Reference**: [Google AI Studio](https://makersuite.google.com/)


### 8. HuggingFace

**Status**: ✅ Implemented

Access to open-source models hosted on the HuggingFace Inference API via an OpenAI-compatible endpoint.

**Why HuggingFace**:
- Any model on the HF Inference API that speaks the OpenAI chat-completions format (Llama, Mixtral, Qwen, Gemma, etc.)
- OpenAI-compatible API (easy migration)
- Backend inference providers vary (Together AI, Cohere, Groq, etc.)
- Free tier available for development
- Function calling support (model-dependent)
- Cost estimates ~$0.20-$1.00 per 1M tokens (client-side estimate, not exact)

**Configuration**:
```yaml
llm:
  provider: huggingface
  huggingface_model: meta-llama/Meta-Llama-3.1-70B-Instruct
  temperature: 1.0
  max_tokens: 4096
```

**Authentication**:
- **System keyring** (recommended): `looms config set-key huggingface_token`
- **Environment variable**: `LOOM_LLM_HUGGINGFACE_TOKEN` or `HUGGINGFACE_API_KEY`
- **No CLI flag** (there is no `--huggingface-token` flag despite the error message referencing one)
- Token from https://huggingface.co/settings/tokens

**Available Models** (models with explicit cost entries; estimates from `pkg/llm/huggingface/client.go`):
| Model | Size | Estimated Cost | Best For |
|-------|------|----------------|----------|
| `meta-llama/Meta-Llama-3.1-70B-Instruct` | 70B | $0.80/$0.80 per 1M tokens | General tasks (default) |
| `meta-llama/Meta-Llama-3.1-8B-Instruct` | 8B | $0.20/$0.20 per 1M tokens | Faster, lower cost |
| `mistralai/Mixtral-8x7B-Instruct-v0.1` | 47B | $0.60/$0.60 per 1M tokens | MoE architecture |
| `Qwen/Qwen2.5-72B-Instruct` | 72B | $0.80/$0.80 per 1M tokens | Quality + cost |
| `google/gemma-2-27b-it` | 27B | $0.30/$0.30 per 1M tokens | Cost optimization |

Any other model on the HF Inference API can be used; unlisted models fall back to a $1.00/$1.00 estimate.

**Tool Calling**:
- Native support via OpenAI-compatible format
- Automatic conversion from Loom tool format
- Depends on backend provider support

**When to Use**:
- Open-source models preferred
- Cost optimization with quality
- Access to latest research models
- OpenAI-compatible API desired
- Multiple backend providers needed

**Limitations**:
- Pricing varies by backend provider
- Quality varies by model
- Backend provider selection automatic (not configurable)
- Some models don't support function calling

**Detailed Guide**: [llm-huggingface.md](./llm-huggingface/)

**Reference**: [HuggingFace Inference API](https://huggingface.co/docs/api-inference/index)

### 9. AWS Bedrock Mantle

**Status**: ⚠️ Partial. Implemented: provider (`pkg/llm/bedrockmantle`), provider factory, agent registry, `looms` server config (`llm.bedrock_mantle_*`), `looms` CLI, `loom-standalone`, `quickstart.sh` (option 4) and `pkg/builder` (`WithBedrockMantleLLM`). The catalog prices 11 Claude and 42 open-weight Mantle models. Not done: GPT-5.x/6.x are served but have no published rate yet, and the OpenAI Responses API is planned (📋).

Amazon Bedrock's second endpoint surface (`https://bedrock-mantle.{region}.api.aws`). It speaks the Anthropic Messages API for Claude and the OpenAI Chat Completions API for every other vendor; it does not speak Converse or InvokeModel, so the `bedrock` provider cannot reach it. Loom reuses its anthropic and openai clients behind one provider.

**Why Mantle**:
- Models served only on Mantle (Gemma 4, GPT-5.x/6.x, Claude Mythos 5 per AWS)
- SigV4 or Bedrock API key auth; no `anthropic-beta` header (Mantle rejects it)
- Same per-token rates as `bedrock-runtime` for the same endpoint type; a bare Mantle id is a regional (single-Region) endpoint, so Claude 4.5+ bills the 10% regional premium over `global.*` profiles

**Configuration** (`looms.yaml`, factory fields or environment):

```yaml
# looms.yaml
llm:
  provider: bedrock-mantle
  bedrock_mantle_model: anthropic.claude-haiku-4-5
  # bedrock_mantle_region defaults to bedrock_region; SigV4 via bedrock_profile or the AWS credential chain
  # bedrock_mantle_api_key: looms config set-key bedrock_mantle_api_key (optional; bearer instead of SigV4)
```

```go
factory.FactoryConfig{
    BedrockMantleRegion: "us-west-2",          // or BEDROCK_MANTLE_REGION / AWS_REGION
    BedrockMantleAPIKey: "",                   // empty = SigV4 from the AWS credential chain
    BedrockMantleModel:  "anthropic.claude-haiku-4-5",
}
```

```go
// pkg/builder: SigV4 from the AWS credential chain, model from
// LOOM_LLM_BEDROCK_MANTLE_MODEL (default anthropic.claude-haiku-4-5)
agent, err := builder.NewAgentBuilder().
    WithBackend(backend).
    WithBedrockMantleLLM("us-west-2").
    Build()
```

```yaml
# agent YAML
llm:
  provider: bedrock-mantle
  model: anthropic.claude-haiku-4-5
```

**Limitations**:
- Under `looms serve`, an agent whose Mantle client cannot be built is not started (no fallback LLM)
- No Guardrails, cross-region inference profiles (`us.`/`global.` ids return 404), or prompt routing on Mantle
- Model listing is not an entitlement check; unsubscribed models fail with a marketplace-subscription 401/403
- GPT-5.x/6.x ids are served on Mantle but have no published AWS rate, so they are costed by the openai client's fallback rates; service tiers other than standard (flex, priority, batch) are not modelled

**Detailed Guide**: [llm-bedrock-mantle.md](./llm-bedrock-mantle.md)

**Reference**: [Bedrock endpoints](https://docs.aws.amazon.com/bedrock/latest/userguide/endpoints.html)

### 10. Vercel AI Gateway

**Status**: ⚠️ Partial. Implemented and unit-tested against a fake gateway: provider (`pkg/llm/vercelgateway`), provider factory, agent registry, `looms` server config (`llm.vercel_gateway_*`), agent YAML `gateway_routing`, `looms workflow`, `looms config init` (option 5), `loom-standalone`, `loom decision replay`, `pkg/builder` (`WithVercelGatewayLLM`) and memory embeddings (`embedding.provider: vercel-ai-gateway`). Live-tested 2026-11-16 (Haiku 4.5, GPT-5 mini, embeddings). Not done: the Responses surface (📋), tiered long-context prices.

One host (`https://ai-gateway.vercel.sh`) in front of many upstream providers. Claude ids (`anthropic/*`) go to the gateway's Anthropic Messages surface; every other id goes to its OpenAI Chat Completions surface.

**Why the gateway**:
- One key for Anthropic, OpenAI, Google, and other upstreams, billed at upstream list price
- Typed routing: `order`, `only`, `sort`, `fallback_models`, `zero_data_retention`, `caching`
- Model metadata and prices from the live `GET /v1/models` catalog

**Configuration**:

```yaml
# looms.yaml
llm:
  provider: vercel-ai-gateway        # alias: vercel
  vercel_gateway_model: anthropic/claude-sonnet-4.5   # required; no default
  vercel_gateway_routing:
    order: [bedrock, anthropic]
  # vercel_gateway_api_key: looms config set-key vercel_gateway_api_key (or AI_GATEWAY_API_KEY)
```

```yaml
# agent YAML
llm:
  provider: vercel-ai-gateway
  model: openai/gpt-5
  gateway_routing:
    sort: ttft
```

**Limitations**:
- Under `looms serve`, an agent whose gateway client cannot be built is not started (no fallback LLM)
- Gateway cost and routing metadata are read from every response (verified live); 402, 429 and mid-stream failure bodies are not yet verified live
- Default limiter is loom's generic 2 req/s per credential+model; raise `llm.rate_limit` for large fleets

**Detailed Guide**: [llm-vercel-ai-gateway.md](./llm-vercel-ai-gateway.md)

**Reference**: [Vercel AI Gateway docs](https://vercel.com/docs/ai-gateway)


## Planned Providers

### 11. Google Vertex AI

**Status**: 📋 Planned

Claude and Gemini models through Google Cloud infrastructure.

**Why Vertex AI**:
- Enterprise Google Cloud integration
- Google compliance certifications
- Regional deployment options
- Unified GCP billing
- Integration with Google ecosystem

**Planned Configuration**:
```yaml
llm:
  provider: vertex-ai
  vertex_project_id: my-project
  vertex_location: us-central1
  vertex_model: claude-sonnet-4-6@latest
  temperature: 1.0
  max_tokens: 4096
```

**Planned Authentication**:
- Google Cloud service account
- Application Default Credentials (ADC)
- Workload Identity Federation
- System keyring: `looms config set-key gcp_credentials`

**Implementation Status**:
- Interface design: Planned
- Authentication: Planned
- Model support: Claude 4.x and Gemini 2.5 models planned
- Tool calling: Will support Vertex AI function calling

**Target Release**: TBD

**Reference**: [Vertex AI Documentation](https://cloud.google.com/vertex-ai)


## Provider Comparison

### Feature Matrix

| Feature | Anthropic | Bedrock | Bedrock Mantle | Ollama | OpenAI | Azure OpenAI | Mistral | Gemini | HuggingFace | Vertex AI |
|---------|-----------|---------|----------------|--------|--------|--------------|---------|--------|-------------|-----------|
| **Status** | ✅ | ✅ | ⚠️ Partial | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ | 📋 Planned |
| **Native Tool Calling** | ✅ | ✅ | ✅ | ✅ (auto-detect) | ✅ | ✅ | ✅ | ✅ | ✅ (model-dependent) | 📋 |
| **Streaming** | ✅ | ✅ (Claude) | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ | ❌ | 📋 |
| **Cost** | $1-$75/1M | $1-$75/1M | $0.04-$55/1M | Free | $0.10-$180/1M | $0.40-$15/1M | $0.075-$8/1M | $0-$12/1M | ~$0.20-$1/1M | TBD |
| **Context Window** | 200k-1M | 200k-1M | 4k-1M | Varies | 128k-1.05M | 128k-1.05M | 128k-262k | 1.05M | Varies | TBD |
| **Latency** | Medium | Low-Medium | Low-Medium (queued) | Very Low (GPU) | Medium | Medium | Medium | Medium | Medium | TBD |
| **Privacy** | Cloud | Cloud | Cloud | 100% Local | Cloud | Cloud | Cloud | Cloud | Cloud | Cloud |
| **Internet Required** | ✅ | ✅ | ✅ | ❌ | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ |
| **Hardware Required** | ❌ | ❌ | ❌ | GPU rec'd | ❌ | ❌ | ❌ | ❌ | ❌ | ❌ |
| **Enterprise Integration** | Basic | AWS | AWS | None | Basic | Azure | Basic | Basic | Basic | GCP |
| **Compliance** | Anthropic | AWS | AWS | N/A | OpenAI | Microsoft | Mistral | Google | Varies | Google |


### Cost Comparison

Based on similar quality tiers (as of 2026):

| Provider | Model | Input (per 1M) | Output (per 1M) | Typical Task* |
|----------|-------|----------------|-----------------|---------------|
| **Anthropic** | Sonnet 4.6 | $3.00 | $15.00 | $0.0165 |
| **Bedrock** | Sonnet 4.6 | $3.00 | $15.00 | $0.0165 |
| **Bedrock Mantle** | Sonnet 5 | $2.20 | $11.00 | $0.0121 |
| **Ollama** | Qwen 3 | $0 | $0 | $0 |
| **OpenAI** | GPT-4.1 | $2.00 | $8.00 | $0.009 |
| **Azure OpenAI** | GPT-4.1 | $2.00 | $8.00 | $0.009 |
| **Mistral** | Large (catalog) | $0.50 | $1.50 | $0.00175 |
| **Gemini** | 2.5 Flash | $0.30 | $2.50 | $0.0027 |
| **HuggingFace** | Llama 3.1 70B (estimate) | $0.80 | $0.80 | $0.0012 |

\* Typical task = 500 input tokens, 1000 output tokens

**Note**: Prices vary by region and are subject to change. Ollama is free but requires local hardware.


## Usage and Cost Provenance

**Status**: ✅ Implemented for every provider listed above, on the unary path and, where the client streams, the streaming path (HuggingFace has no streaming path). Architecture and rationale: [OTLP Integration, Usage and Cost Provenance](../architecture/otlp-integration.md#usage-and-cost-provenance).

Each client states, per usage counter, whether the provider reported it, and marks a cost it computed from usage. `types.Usage` values do not change; the information is in `LLMResponse.Metadata` and on the `llm.completion` span.

**Span attributes** (set by `InstrumentedProvider`):

| Attribute | Value | When |
|---|---|---|
| `llm.tokens.input` / `.output` / `.total` / `.cache_read` / `.cache_write` | count, `0` included | the provider reported the counter |
| `llm.usage_unreported.<counter>` | `true` | the provider defines the counter and the response did not contain it (also set for an estimated counter) |
| `llm.usage_estimated.<counter>` | `true` | the client computed the value: the stream chunk count, or a total summed over parts some of which were not reported |
| `llm.usage_estimate.<counter>` | count | the client's estimate; not a token count, and exporters map it to none |
| `llm.usage_stored_total` | count | the total in `types.Usage`, which the embedded store records (the figure the span carried as `llm.tokens.total` before usage provenance); exporters map it to no token count |
| `llm.cost_unpriced` | `true` | no rate, a substitute or estimated rate, or a cost computed from an unreported or estimated counter, or from a `types.Usage` figure other than the reported value |
| `llm.cost_estimated` | `true` | a substitute or estimated rate, with every counter the cost uses reported |

`<counter>` is `input`, `output`, `total`, `cache_read` or `cache_write`. A response metadata key `llm.usage_reported.<counter>` marks a reported counter; it is not copied to the span. When `types.Usage` holds a figure other than the reported one for a reported counter (a stream fallback or a count the client takes from one event only), the metadata key `llm.usage_value.<counter>` (int) holds the reported value; `InstrumentedProvider` records it as `llm.tokens.<counter>`, and it is not copied to the span. A provider that declares nothing (a test double, a third-party `LLMProvider`) is recorded as before: input, output and total always, cache buckets when non-zero.

**Per provider**:

| Provider | Counters declared | Chunk-count estimate | Substitute rate (unpriced + estimated) | No rate (unpriced, cost 0) | Counters the cost uses |
|---|---|---|---|---|---|
| Anthropic (and Vercel AI Gateway Messages surface, Bedrock Mantle Anthropic route) | input, output, total (sum), cache read, cache write | stream whose output count is missing or 0 while text arrived | Sonnet 4 card for an unrecognised model | – | all five but total |
| AWS Bedrock (InvokeModel, SDK) | input, output, total (sum), cache read, cache write | – | – | uncatalogued model | all five but total |
| AWS Bedrock (Converse) | input, output, total, cache read, cache write | – | – | uncatalogued model | all five but total |
| OpenAI-compatible (OpenAI, LiteLLM, Vercel AI Gateway Chat surface, Bedrock Mantle OpenAI route) | input, output, total, cache read; cache write when the response has `cache_creation_input_tokens` | stream whose `total_tokens` is missing or 0 | gpt-4o guess; ReportUnpriced creator median | ReportUnpriced with no priced catalog model | input, output, cache read, cache write |
| Azure OpenAI | input, output, total | stream whose total is missing or 0 | gpt-4o rate for an unlisted deployment | – | input, output |
| Gemini | input, output, total, cache read | stream whose `totalTokenCount` is missing or 0 | 2.5 Flash rate for an unlisted model | – | input, output |
| Mistral, HuggingFace | input, output, total (their APIs define no cache counter) | as OpenAI-compatible (Mistral; HuggingFace has no streaming path) | Mistral large rate; HuggingFace 1/1, and the `Qwen/Qwen2.5-72B-Instruct` rate, documented as an estimate | – | input, output |
| Ollama | input, output, total (sum) | – | – (free) | – | none: `CostUSD` 0 is a known zero |

**Limitations**:
- Presence is decided from the response structure. An optional field the response leaves out is unreported, even when the provider omits it only because it is zero (Gemini omits `cachedContentTokenCount`; Ollama omits `prompt_eval_count` for a fully cached prompt). When the cost formula uses that counter, the cost is flagged unpriced.
- The flags do not change `types.Usage`, so budgets, quotas and session totals count the same `CostUSD` as before, including `0` for an unpriced Bedrock call. What a budget does with a flagged cost is tracked in #235.
- The embedded store records `llm.usage_stored_total` (the `types.Usage` total) when it is present, so its token counts and aggregates are unchanged from before usage provenance, including where the reported total differs from `types.Usage` (an Anthropic stream whose later delta has no output count, a Bedrock SDK stream whose `message_delta` has input or cache counts). Spans without that key fall back to `llm.tokens.total`, then `llm.usage_estimate.total`.
- A stream whose usage chunk has input and output but no total (OpenAI-compatible and Azure OpenAI) now carries `llm.tokens.total` as the sum of the two reported counts. Gemini does not: its total also counts thinking and tool-use prompt tokens, so its total stays estimated when `totalTokenCount` is absent. Before, the total was absent from the span and `types.Usage` held the chunk count. `types.Usage` and `CostUSD` are unchanged.

## Configuration Reference

### Common Parameters

These parameters work across all providers:

```yaml
llm:
  provider: <provider>        # Required: anthropic | bedrock | ollama | openai | azure-openai | mistral | gemini | huggingface
  temperature: 1.0            # Optional: Creativity (0.0-2.0, default 1.0)
  max_tokens: 4096            # Optional: Max response length (default 4096)
  timeout_seconds: 60         # Optional: Request timeout (default 60)
```

### Provider-Specific Parameters

**Anthropic**:
```yaml
anthropic_model: claude-sonnet-4-6
```

**Bedrock**:
```yaml
bedrock_region: us-west-2
bedrock_model_id: us.anthropic.claude-sonnet-4-6-v1:0
bedrock_profile: default  # Optional AWS profile
```

**Ollama**:
```yaml
ollama_endpoint: http://localhost:11434
ollama_model: llama3.2
```

**OpenAI**:
```yaml
openai_model: gpt-4.1
```

**Azure OpenAI**:
```yaml
azure_openai_endpoint: https://your-resource.openai.azure.com
azure_openai_deployment_id: gpt-4-1-deployment
```

**Mistral**:
```yaml
mistral_model: mistral-large-latest
```

**Gemini**:
```yaml
gemini_model: gemini-3-flash-preview
```

**HuggingFace**:
```yaml
huggingface_model: meta-llama/Meta-Llama-3.1-70B-Instruct
```

**Vertex AI** (planned):
```yaml
vertex_project_id: your-gcp-project
vertex_location: us-central1
vertex_model: claude-sonnet-4-6@latest
```


## Security Best Practices

### For All Providers

1. **Use System Keyring**: Store all API keys/credentials in system keyring
   ```bash
   looms config set-key <provider>_api_key
   ```

2. **Never Commit Secrets**: Add to `.gitignore`:
   ```
   # Never commit these!
   *.key
   *credentials*.yaml
   .env
   ```

3. **Least Privilege**: Grant minimum permissions needed
4. **Rotate Credentials**: Regularly rotate API keys and access credentials
5. **Monitor Usage**: Enable observability to detect anomalies
6. **Audit Logs**: Keep logs of all LLM API calls (Hawk integration)

### For Cloud Providers (Bedrock, Azure, Vertex AI)

7. **Use Managed Identities**: Prefer IAM roles over static credentials
8. **Enable VPC Endpoints**: Use private network connections where available
9. **Set Up Billing Alerts**: Monitor costs in real-time
10. **Enable Compliance Features**: Use encryption, audit logs, data residency

### For Local Providers (Ollama)

11. **Secure the Endpoint**: Don't expose Ollama port to public network
12. **Firewall Rules**: Only allow connections from localhost
13. **No Authentication**: Ollama has no built-in auth - use network isolation


## Troubleshooting

### Common Issues Across Providers

#### "Provider not found" or "Unknown provider"

**Cause**: Invalid provider name in config.

**Solution**:
```yaml
# Check spelling (case-sensitive)
provider: anthropic  # Correct
provider: Anthropic  # Wrong - case matters
```


#### "Authentication failed"

**Cause**: Missing or invalid credentials.

**Solution**:
1. Verify credentials are set:
   ```bash
   looms config get-key <provider>_api_key
   ```
2. Check environment variables:
   ```bash
   env | grep -i <provider>
   ```
3. Test with explicit credentials via CLI flag


#### "Model not found"

**Cause**: Invalid model ID or no access.

**Solution**:
- **Anthropic**: Check model ID matches documentation
- **Bedrock**: Request model access in AWS Console
- **Ollama**: Run `ollama pull <model>` first
- **Azure/OpenAI**: Check deployment name and region


#### "Timeout" or "Request took too long"

**Cause**: Request exceeded timeout limit.

**Solution**:
```yaml
timeout_seconds: 120  # Increase timeout
```

For Ollama (CPU inference can be very slow):
```yaml
timeout_seconds: 300  # 5 minutes
```


## Migration Between Providers

### Switching Providers

Configuration change only - no code changes needed:

**Before** (Anthropic):
```yaml
llm:
  provider: anthropic
  anthropic_model: claude-sonnet-4-6
```

**After** (Bedrock):
```yaml
llm:
  provider: bedrock
  bedrock_region: us-west-2
  bedrock_model_id: us.anthropic.claude-sonnet-4-6-v1:0
```

Loom automatically handles provider differences (authentication, API format, tool calling).

### Limitations

Not all providers are equal:

- **Ollama**: Native tool calling auto-detected per model (prompt fallback for unsupported models)
- **Azure/Vertex**: May have different rate limits
- **OpenAI/Gemini**: Different models than Claude

Test thoroughly after switching providers.


## Performance Considerations

### Latency

Typical latency by provider (500 input / 1000 output tokens):

| Provider | Typical Latency | P95 Latency |
|----------|----------------|-------------|
| **Anthropic** | 2-4s | 6-8s |
| **Bedrock** | 2-3s | 5-7s |
| **Ollama (GPU)** | 1-2s | 3-5s |
| **Ollama (CPU)** | 10-30s | 60s+ |
| **OpenAI** | 2-4s | 6-8s |
| **Azure OpenAI** | 2-4s | 6-8s |
| **Mistral** | 2-4s | 6-8s |
| **Gemini** | 2-4s | 6-8s |
| **HuggingFace** | 2-5s | 7-10s |

**Note**: Latency depends on network, region, model size, and load.

### Throughput

Requests per minute (approximate):

| Provider | Default Limit | Enterprise Limit |
|----------|---------------|------------------|
| **Anthropic** | 50 req/min | 1000+ req/min |
| **Bedrock** | 100 req/min | Request quota increase |
| **Ollama** | Unlimited | N/A (local) |
| **OpenAI** | 60 req/min | 5000+ req/min |
| **Azure OpenAI** | 60 req/min | Request quota increase |
| **Mistral** | 60 req/min | Request quota increase |
| **Gemini** | 60 req/min | Request quota increase |
| **HuggingFace** | Varies | Varies by backend |


## Observability

### Cost Tracking

All providers report cost through Loom's observability layer:

```go
// Automatic cost tracking in every LLM response (pkg/types/types.go Usage struct)
resp.Usage = types.Usage{
    InputTokens:  500,
    OutputTokens: 1000,
    TotalTokens:  1500,
    CostUSD:      0.0165,
    CacheReadInputTokens:     0, // Anthropic/Gemini prompt caching
    CacheCreationInputTokens: 0, // Anthropic cache write tokens
}
```

Enable Hawk integration to track costs:
```yaml
observability:
  enabled: true
  hawk_endpoint: http://localhost:9090
```

### Token Usage

Monitor token usage to optimize costs:
- Track input/output token ratios
- Identify high-cost requests
- Optimize prompts and patterns
- Set token limits per request


## Implementation Guide

### For Developers Adding New Providers

All LLM providers in Loom implement the `LLMProvider` interface. 7 of the 8 also implement `StreamingLLMProvider` (HuggingFace does not):

```go
// pkg/types/types.go:183
type LLMProvider interface {
    Chat(ctx context.Context, messages []Message, tools []shuttle.Tool) (*LLMResponse, error)
    Name() string
    Model() string
}

// pkg/types/types.go:209 - implemented by all providers except HuggingFace
type StreamingLLMProvider interface {
    LLMProvider
    ChatStream(ctx context.Context, messages []Message, tools []shuttle.Tool,
        tokenCallback TokenCallback) (*LLMResponse, error)
}
```

**Implementation Steps**:

1. **Create provider package**: `pkg/llm/<provider>/`
2. **Implement LLMProvider interface**:
   ```go
   type <Provider>Client struct {
       config Config
       httpClient *http.Client
   }

   func (c *<Provider>Client) Chat(ctx context.Context, messages []Message, tools []shuttle.Tool) (*LLMResponse, error) {
       // Convert Loom format to provider API format
       // Make API call
       // Convert provider response to Loom format
       // Return LLMResponse
   }
   ```

3. **Handle authentication**: Support multiple auth methods (keyring, env, config)
4. **Implement tool calling**: Convert Loom tools to provider's function calling format
5. **Add tests**: Unit tests with mocked API, integration tests with real API
6. **Document**: Create `docs/reference/llm-<provider>.md` following existing structure

**Reference Implementations**:
- Direct API client: `pkg/llm/anthropic/client.go`
- AWS SDK integration: `pkg/llm/bedrock/client.go`
- HTTP-only client: `pkg/llm/ollama/client.go`

**Testing Requirements**:
- Unit tests with `-race` detector
- Integration tests with actual API calls
- Error handling tests (auth failures, rate limits, timeouts)
- Tool calling tests (native and fallback methods)


## Roadmap

### Completed (v1.3.0)
- ✅ Anthropic Claude (Opus 4.7/4.6/4.5/4.1, Sonnet 4.6/4.5, Haiku 4.5)
- ✅ AWS Bedrock (Claude 4.7/4.6/4.5/4.1 variants, including a global-routing Opus 4.7 ID)
- ✅ Ollama (local inference, 14 static catalog defaults, native tool auto-detect)
- ✅ OpenAI (GPT-5.x family, GPT-4.1 family, o3-pro/o3/o3-mini/o4-mini reasoning)
- ✅ Azure OpenAI (GPT-5.x, GPT-4.1, o3/o4-mini; API key and Entra ID auth)
- ✅ Mistral AI (Large/Medium/Small, Ministral, Magistral, Codestral, Devstral)
- ✅ Google Gemini (3.1/3 preview, 2.5 Pro/Flash/Flash-Lite)
- ✅ HuggingFace Inference API (no streaming)

### Planned
- 📋 Google Vertex AI integration
- 📋 Provider fallback/failover
- 📋 Multi-provider load balancing
- 📋 Custom provider plugins
- 📋 Provider-specific optimizations

### Future Considerations
- Cohere (command models)
- Custom model endpoints
- Provider A/B testing
- Cost optimization engine


## See Also

- [Anthropic Integration](./llm-anthropic/) - Claude models direct
- [AWS Bedrock Integration](./llm-bedrock/) - Claude via AWS
- [Ollama Integration](./llm-ollama/) - Local inference
- [OpenAI Integration](./llm-openai/) - GPT models
- [Azure OpenAI Integration](./llm-azure-openai/) - GPT via Azure
- [Mistral AI Integration](./llm-mistral/) - Mistral models
- [Google Gemini Integration](./llm-gemini/) - Gemini models
- [HuggingFace Integration](./llm-huggingface/) - Open-source models
- [Agent Configuration](./agent-configuration/) - Agent YAML spec
- [Observability Guide](../guides/integration/observability/) - Hawk integration
