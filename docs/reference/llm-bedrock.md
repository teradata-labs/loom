
# AWS Bedrock Integration

Technical reference for connecting Loom to AWS Bedrock for Claude models.

**Version**: v1.3.0


## Table of Contents

1. [Quick Reference](#quick-reference)
2. [Overview](#overview)
3. [Prerequisites](#prerequisites)
4. [Authentication Methods](#authentication-methods)
5. [Configuration](#configuration)
6. [Available Models](#available-models)
7. [Available Regions](#available-regions)
8. [Testing Your Setup](#testing-your-setup)
9. [Cost Estimation](#cost-estimation)
10. [Security Best Practices](#security-best-practices)
11. [Advanced Configuration](#advanced-configuration)
12. [Monitoring and Observability](#monitoring-and-observability)
13. [Error Codes](#error-codes)
14. [Comparison: Bedrock vs Direct Anthropic](#comparison-bedrock-vs-direct-anthropic)
15. [See Also](#see-also)


## Quick Reference

### Configuration Summary

```yaml
llm:
  provider: bedrock
  bedrock_region: us-west-2
  bedrock_model_id: us.anthropic.claude-sonnet-4-5-20250929-v1:0
  temperature: 1.0
  max_tokens: 4096
  timeout_seconds: 60
```

### Available Models

| Model | Bedrock Model ID | Context | Max Output | Best For |
|-------|------------------|---------|------------|----------|
| **Claude Opus 4.7** | `us.anthropic.claude-opus-4-7-v1:0` | 1M | 128k | Latest, maximum intelligence |
| **Claude Opus 4.7 (global)** | `global.anthropic.claude-opus-4-7-v1:0` | 1M | 128k | Opus 4.7 via dynamic global routing |
| **Claude Opus 4.6** | `us.anthropic.claude-opus-4-6-v1` | 1M | 128k | Maximum intelligence |
| **Claude Sonnet 4.6** | `us.anthropic.claude-sonnet-4-6-v1:0` | 1M | 64k | Best balance |
| **Claude Opus 4.5** | `us.anthropic.claude-opus-4-5-20251101-v1:0` | 200k | 64k | Maximum intelligence |
| **Claude Sonnet 4.5** | `us.anthropic.claude-sonnet-4-5-20250929-v1:0` | 200k | 64k | Best performance (recommended) |
| **Claude Haiku 4.5** | `us.anthropic.claude-haiku-4-5-20251001-v1:0` | 200k | 64k | Fast, cost-effective |
| **Claude Opus 4.1** | `us.anthropic.claude-opus-4-1-20250805-v1:0` | 200k | 32k | Complex reasoning |

### Authentication Methods (Priority Order)

| Method | When to Use | Configuration |
|--------|-------------|---------------|
| **Bearer Token** | Corporate SSO, Identity Center | `AWS_BEARER_TOKEN_BEDROCK` env var |
| **IAM Role** | EC2/ECS/Lambda (recommended) | No config needed - automatic |
| **AWS Profile** | Local development with named profile | `bedrock_profile: my-profile` |
| **Environment Variables** | CI/CD, containers | `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY` |
| **Keyring** | Local development with explicit credentials | `looms config set-key bedrock_access_key_id` |

### Supported Regions

| Region | Code | Latency (US East) |
|--------|------|-------------------|
| **US West (Oregon)** | `us-west-2` | ~40ms (recommended) |
| **US East (N. Virginia)** | `us-east-1` | ~5ms |
| **Europe (Frankfurt)** | `eu-central-1` | ~90ms |
| **Asia Pacific (Tokyo)** | `ap-northeast-1` | ~150ms |
| **Asia Pacific (Singapore)** | `ap-southeast-1` | ~180ms |

### Pricing (US East - us-east-1)

| Model | Input (per 1M tokens) | Output (per 1M tokens) | Typical Task* |
|-------|----------------------|------------------------|---------------|
| **Opus 4.7** | $5.00 | $25.00 | $0.0275 |
| **Opus 4.6** | $5.00 | $25.00 | $0.0275 |
| **Sonnet 4.6** | $3.00 | $15.00 | $0.0165 |
| **Opus 4.5** | $5.00 | $25.00 | $0.0275 |
| **Sonnet 4.5** | $3.00 | $15.00 | $0.0165 |
| **Haiku 4.5** | $1.00 | $5.00 | $0.0055 |
| **Opus 4.1** | $15.00 | $75.00 | $0.0825 |

\* Typical task = 500 input tokens, 1000 output tokens

### Common Commands

```bash
# Authentication check
aws sts get-caller-identity

# List available Claude models
aws bedrock list-foundation-models --region us-east-1 \
  --query "modelSummaries[?contains(modelId, 'claude')].modelId"

# Store credentials in keyring
looms config set-key bedrock_access_key_id
looms config set-key bedrock_secret_access_key

# Configure Bedrock
looms config set llm.bedrock_region us-west-2
looms config set llm.bedrock_model_id us.anthropic.claude-sonnet-4-5-20250929-v1:0

# Test connection
grpcurl -plaintext -d '{"query": "Hello from Bedrock!"}' \
  localhost:60051 loom.v1.LoomService/Weave
```


## Overview

AWS Bedrock provides Claude models through AWS infrastructure:
- AWS security and compliance
- AWS IAM integration
- VPC and PrivateLink support
- Unified AWS billing
- Regional availability

**Use Bedrock when**:
- You need AWS ecosystem integration
- You require VPC/PrivateLink isolation
- You want unified AWS billing
- You need enterprise compliance (HIPAA, SOC 2, etc.)


## Prerequisites

1. **AWS Account**: Active AWS account with Bedrock access
2. **Model Access**: Request access to Claude models in AWS Console
3. **IAM Permissions**: Appropriate IAM permissions for Bedrock
4. **AWS Region**: Choose a region where Bedrock is available

### Required IAM Permissions

Your IAM user/role needs:

```json
{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Effect": "Allow",
      "Action": [
        "bedrock:InvokeModel",
        "bedrock:InvokeModelWithResponseStream"
      ],
      "Resource": "arn:aws:bedrock:*::foundation-model/anthropic.claude-*"
    }
  ]
}
```

### Request Model Access

1. Go to AWS Console → Bedrock
2. Click "Model access" in left sidebar
3. Click "Request model access"
4. Select Anthropic Claude models
5. Accept terms and submit request
6. Wait for approval (usually instant for Claude models)

**Verify access**:
```bash
aws bedrock list-foundation-models --region us-east-1 \
  --query "modelSummaries[?contains(modelId, 'claude')]" \
  --output table
```


## Authentication Methods

Bedrock supports multiple authentication methods (in order of priority):

### Method 1: Bearer Token (Corporate SSO / Identity Center)

Use a bearer token for environments where teams get API access to Bedrock via AWS IAM Identity Center (formerly AWS SSO) without needing full IAM credentials.

```bash
export AWS_BEARER_TOKEN_BEDROCK="your-bearer-token"
```

No other AWS credential fields are required. Region and model defaults still apply (`us-west-2` and `us.anthropic.claude-sonnet-4-5-20250929-v1:0`).

```yaml
llm:
  provider: bedrock
  # Optional: override region/model if needed
  bedrock_region: us-west-2
  bedrock_model_id: us.anthropic.claude-sonnet-4-5-20250929-v1:0
  # No credentials needed - bearer token from env var bypasses SigV4
```

**When to use**:
- Corporate SSO / AWS IAM Identity Center environments
- API-key-style access to Bedrock without IAM credentials
- Environments where SigV4 credential management is impractical

**How it works**:
- The AWS SDK's `bedrockruntime` client auto-detects `AWS_BEARER_TOKEN_BEDROCK` at initialization
- Sets `AuthSchemePreference` to `httpBearerAuth`, bypassing SigV4 signing entirely
- No `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`, `AWS_PROFILE`, or IAM role is needed

**Limitations**:
- The token is a static string from the env var — no automatic refresh/rotation
- For rotating tokens, use IAM roles or AWS profiles with SSO instead

**Available since**: `bedrockruntime v1.35.0` (Loom ships `v1.50.4`)


### Method 2: IAM Role (Recommended for EC2/ECS/Lambda)

No configuration needed - Loom automatically uses the instance/task IAM role:

```yaml
llm:
  provider: bedrock
  bedrock_region: us-west-2
  bedrock_model_id: us.anthropic.claude-sonnet-4-5-20250929-v1:0
  # No credentials needed - uses IAM role
```

**When to use**:
- EC2 instances
- ECS/Fargate tasks
- Lambda functions
- Any AWS compute with IAM role

**Advantages**:
- No credentials to manage
- Automatic credential rotation
- Audit trail via CloudTrail


### Method 3: AWS Profile

Use a named profile from `~/.aws/credentials`:

```yaml
llm:
  provider: bedrock
  bedrock_region: us-west-2
  bedrock_profile: my-profile
  bedrock_model_id: us.anthropic.claude-sonnet-4-5-20250929-v1:0
```

Your `~/.aws/credentials`:
```ini
[my-profile]
aws_access_key_id = AKIAIOSFODNN7EXAMPLE
aws_secret_access_key = wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY
```

**When to use**:
- Local development
- Multiple AWS accounts
- Switching between projects


### Method 4: Environment Variables

```bash
export AWS_ACCESS_KEY_ID="AKIAIOSFODNN7EXAMPLE"
export AWS_SECRET_ACCESS_KEY="wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"
export AWS_DEFAULT_REGION="us-west-2"
```

**When to use**:
- CI/CD pipelines
- Docker containers
- Serverless deployments


### Method 5: Keyring (for Explicit Credentials)

For security, store AWS credentials in system keyring:

```bash
# Store access key ID
looms config set-key bedrock_access_key_id

# Store secret access key
looms config set-key bedrock_secret_access_key

# (Optional) Store session token for temporary credentials
looms config set-key bedrock_session_token
```

Then in config:
```yaml
llm:
  provider: bedrock
  bedrock_region: us-west-2
  bedrock_model_id: us.anthropic.claude-sonnet-4-5-20250929-v1:0
  # Keys loaded from keyring automatically
```

**When to use**:
- Local development without AWS CLI
- Explicit credential management
- Sharing workstation with multiple users


## Configuration

### Option 1: CLI Commands (Recommended for Novices)

Configure Bedrock using CLI commands (no YAML editing required):

```bash
# Initialize config and choose Bedrock when prompted
looms config init

# Set Bedrock-specific values
looms config set llm.bedrock_region us-west-2
looms config set llm.bedrock_model_id us.anthropic.claude-sonnet-4-5-20250929-v1:0

# Optional: Set AWS profile (or use IAM role)
looms config set llm.bedrock_profile default

# Optional: Store credentials in keyring (if not using IAM role/profile)
looms config set-key bedrock_access_key_id
looms config set-key bedrock_secret_access_key
```


### Option 2: Direct YAML Editing

Edit `$LOOM_DATA_DIR/looms.yaml` directly:

```yaml
llm:
  provider: bedrock

  # Required
  bedrock_region: us-west-2
  bedrock_model_id: us.anthropic.claude-sonnet-4-5-20250929-v1:0

  # Optional - choose ONE authentication method:
  # bedrock_profile: default           # Use AWS profile
  # bedrock_access_key_id: ...         # From keyring/env
  # bedrock_secret_access_key: ...     # From keyring/env
  # bedrock_session_token: ...         # For temporary credentials

  # Common parameters
  temperature: 1.0
  max_tokens: 4096
  timeout_seconds: 60
```


### Configuration Parameters

#### provider

**Type**: `string`
**Required**: Yes
**Value**: `bedrock`

Set this to `bedrock` to use AWS Bedrock.


#### bedrock_region

**Type**: `string`
**Required**: Yes
**Common values**: `us-west-2`, `us-east-1`, `eu-central-1`, `ap-northeast-1`, `ap-southeast-1`

AWS region where Bedrock is deployed. Any valid AWS region with Bedrock availability can be used; the values listed above are common choices. See [AWS Bedrock documentation](https://docs.aws.amazon.com/bedrock/latest/userguide/models-regions.html) for the full list.

**Environment variables** (checked in order): `AWS_DEFAULT_REGION`, `LOOM_LLM_BEDROCK_REGION`

**Example**:
```yaml
bedrock_region: us-west-2
```

**See**: [Available Regions](#available-regions)


#### bedrock_model_id

**Type**: `string`
**Required**: Yes

Bedrock model identifier for Claude.

**Environment variables** (checked in order): `AWS_BEDROCK_MODEL_ID`, `LOOM_LLM_BEDROCK_MODEL_ID`

**Examples**:
- `us.anthropic.claude-opus-4-7-v1:0` - Claude Opus 4.7 (1M context, 128k output)
- `global.anthropic.claude-opus-4-7-v1:0` - Claude Opus 4.7 via global dynamic routing
- `us.anthropic.claude-opus-4-6-v1` - Claude Opus 4.6 (1M context, 128k output)
- `us.anthropic.claude-sonnet-4-6-v1:0` - Claude Sonnet 4.6 (1M context, 64k output)
- `us.anthropic.claude-sonnet-4-5-20250929-v1:0` - Claude Sonnet 4.5 (recommended)
- `us.anthropic.claude-haiku-4-5-20251001-v1:0` - Claude Haiku 4.5 (cost-effective)
- `us.anthropic.claude-opus-4-5-20251101-v1:0` - Claude Opus 4.5
- `us.anthropic.claude-opus-4-1-20250805-v1:0` - Claude Opus 4.1

**Note**: Most Bedrock model IDs use the `us.` regional prefix for cross-region inference; a `global.` prefix is also available for some models (e.g. Opus 4.7) for dynamic global routing. The factory routes any model ID containing `anthropic` or `claude` through the Anthropic SDK client (`pkg/llm/factory/factory.go`).

**See**: [Available Models](#available-models)


#### bedrock_profile

**Type**: `string`
**Required**: No
**Default**: None

AWS profile name from `~/.aws/credentials`.

**Example**:
```yaml
bedrock_profile: default
```

**When to use**: Local development with AWS CLI configured


#### bedrock_access_key_id

**Type**: `string`
**Required**: No
**Default**: None
**Source**: Keyring, environment variable, or explicit value

AWS access key ID.

**Recommended**: Store in keyring via `looms config set-key bedrock_access_key_id`

**Environment variables**: `AWS_ACCESS_KEY_ID` (via default AWS credential chain), `LOOM_LLM_BEDROCK_ACCESS_KEY_ID` (Loom-specific)


#### bedrock_secret_access_key

**Type**: `string`
**Required**: No
**Default**: None
**Source**: Keyring, environment variable, or explicit value

AWS secret access key.

**Recommended**: Store in keyring via `looms config set-key bedrock_secret_access_key`

**Environment variables**: `AWS_SECRET_ACCESS_KEY` (via default AWS credential chain), `LOOM_LLM_BEDROCK_SECRET_ACCESS_KEY` (Loom-specific)


#### bedrock_session_token

**Type**: `string`
**Required**: No
**Default**: None
**Source**: Keyring, environment variable, or explicit value

AWS session token for temporary credentials (STS).

**When to use**: Temporary credentials from `aws sts assume-role`

**Environment variables**: `AWS_SESSION_TOKEN` (via default AWS credential chain), `LOOM_LLM_BEDROCK_SESSION_TOKEN` (Loom-specific)


#### temperature

**Type**: `float64`
**Default**: `1.0` under `looms serve` (the server's `llm.temperature`); none for a Bedrock client built without one
**Range**: `0.0` - `1.0`
**Required**: No

Sampling temperature for creativity control.

The Bedrock client itself fills in no temperature: `bedrock.Config.Temperature` left at 0 sends none and the model's own default applies. The server's `llm.temperature` and the provider factory default to 1.0, and both read 0 as unset, so an agent under `looms serve` is always handed a temperature: 1.0 unless another value is set. `AgentBuilder.WithBedrockLLM`, the `looms workflow` fallback client, and an agent whose own `llm` block names Bedrock without a temperature (when `looms workflow` or an embedder's registry builds it) send none. A configured value is left out for Claude when thinking is on. The OpenAI GPT models on Bedrock (`us.openai.gpt-5.4` and later) refuse any request that carries a temperature, so the client sends them none whatever is configured, under `looms serve` too; the open-weight `gpt-oss` models are sent a configured value as every other model is (the [Bedrock user guide](https://docs.aws.amazon.com/bedrock/latest/userguide/model-parameters-openai.html) maps `temperature` to Converse's `inferenceConfig.temperature` for them).

A value other than 1.0 that is left out for a GPT model is logged once per client at warn level, and is a `llm.temperature.left_out` event on the span of each request. 1.0 is not reported: it is what the server hands over when none was set.

An OpenAI model is recognised by "openai" in its model id: a plain id, a cross-region inference profile, or an ARN that carries the id. An ARN that names no model (an application inference profile, a provisioned model) is not recognised, so a GPT model behind one is still sent the configured temperature and refuses the request. The same recognition decides which tool schemas lose a `maxLength` above 10000: every OpenAI id, `gpt-oss` included. Each tool that loses one is logged once per client at info level and is a `llm.tool.schema.max_length_left_out` event on the span of each request.

**Temperature guide**:
- **0.0-0.3**: Deterministic, focused responses
- **0.7-1.0**: Balanced creativity (recommended)

**Example**:
```yaml
temperature: 1.0
```


#### max_tokens

**Type**: `int`
**Default**: `4096`
**Range**: `1` - `128000` (model-dependent)
**Required**: No

Maximum response length in tokens. Maximum depends on model: 128k (Opus 4.6), 64k (Sonnet 4.6, Opus 4.5, Sonnet 4.5, Haiku 4.5), 32k (Opus 4.1).

**Example**:
```yaml
max_tokens: 4096
```


#### timeout_seconds

**Type**: `int`
**Default**: `60`
**Range**: `1` - `600`
**Required**: No

Request timeout in seconds.

**Example**:
```yaml
timeout_seconds: 60
```


## Available Models

| Model | Bedrock Model ID | Context | Max Output | Best For |
|-------|------------------|---------|------------|----------|
| **Claude Opus 4.7** | `us.anthropic.claude-opus-4-7-v1:0` | 1M | 128k | Latest, maximum intelligence |
| **Claude Opus 4.7 (global)** | `global.anthropic.claude-opus-4-7-v1:0` | 1M | 128k | Opus 4.7 via dynamic global routing |
| **Claude Opus 4.6** | `us.anthropic.claude-opus-4-6-v1` | 1M | 128k | Maximum intelligence |
| **Claude Sonnet 4.6** | `us.anthropic.claude-sonnet-4-6-v1:0` | 1M | 64k | Best balance |
| **Claude Opus 4.5** | `us.anthropic.claude-opus-4-5-20251101-v1:0` | 200k | 64k | Maximum intelligence |
| **Claude Sonnet 4.5** | `us.anthropic.claude-sonnet-4-5-20250929-v1:0` | 200k | 64k | Best performance (recommended) |
| **Claude Haiku 4.5** | `us.anthropic.claude-haiku-4-5-20251001-v1:0` | 200k | 64k | Fast, cost-effective |
| **Claude Opus 4.1** | `us.anthropic.claude-opus-4-1-20250805-v1:0` | 200k | 32k | Complex reasoning |

**List available models**:
```bash
aws bedrock list-foundation-models --region us-east-1 \
  --query "modelSummaries[?contains(modelId, 'claude')].modelId"
```


## Available Regions

Claude on Bedrock is available in:

| Region | Code | Description | Latency (from US East) |
|--------|------|-------------|------------------------|
| **US West (Oregon)** | `us-west-2` | Recommended for most US users | ~40ms |
| **US East (N. Virginia)** | `us-east-1` | Lowest latency for US East Coast | ~5ms |
| **Europe (Frankfurt)** | `eu-central-1` | EU data residency | ~90ms |
| **Asia Pacific (Tokyo)** | `ap-northeast-1` | Japan, Asia Pacific | ~150ms |
| **Asia Pacific (Singapore)** | `ap-southeast-1` | Southeast Asia | ~180ms |

Check [AWS Bedrock documentation](https://docs.aws.amazon.com/bedrock/latest/userguide/models-regions.html) for current availability.

**Select nearest region** for lowest latency:
```yaml
# US East Coast
bedrock_region: us-east-1

# US West Coast
bedrock_region: us-west-2

# Europe
bedrock_region: eu-central-1

# Asia Pacific
bedrock_region: ap-northeast-1  # Tokyo
# or
bedrock_region: ap-southeast-1  # Singapore
```


## Testing Your Setup

### Step 1: Verify IAM Permissions

```bash
# Check your AWS identity
aws sts get-caller-identity
```

**Expected output**:
```json
{
    "UserId": "AIDAI...",
    "Account": "123456789012",
    "Arn": "arn:aws:iam::123456789012:user/myuser"
}
```


### Step 2: Verify Model Access

```bash
aws bedrock list-foundation-models \
  --region us-east-1 \
  --query "modelSummaries[?contains(modelId, 'claude')]" \
  --output table
```

**Expected output**: List of Claude models

If empty, see [ERR_ACCESS_DENIED](#err_access_denied).


### Step 3: Start Loom Server

```bash
looms serve
```

**Expected output** (abridged):
```
INFO  Starting Loom Server  {"version": "1.2.0"}
INFO  LLM provider created with rate limiting  {"provider": "bedrock", ...}
INFO  Server listening  {"address": "0.0.0.0:60051"}
```


### Step 4: Test with gRPC

```bash
grpcurl -plaintext -d '{"query": "Hello from Bedrock!"}' \
  localhost:60051 loom.v1.LoomService/Weave
```

**Expected output** (fields vary per session):
```json
{
  "text": "Hello! How can I help you today?",
  "sessionId": "sess_...",
  "cost": {
    "llmCost": {
      "inputTokens": 12,
      "outputTokens": 20,
      "costUsd": 0.000336,
      "model": "us.anthropic.claude-sonnet-4-5-20250929-v1:0",
      "provider": "bedrock"
    }
  }
}
```


## Cost Estimation

Bedrock pricing varies by region. US East (us-east-1) pricing:

### Claude Opus 4.7
- **Input**: $5.00 per 1M tokens
- **Output**: $25.00 per 1M tokens

### Claude Opus 4.6
- **Input**: $5.00 per 1M tokens
- **Output**: $25.00 per 1M tokens

### Claude Sonnet 4.6
- **Input**: $3.00 per 1M tokens
- **Output**: $15.00 per 1M tokens

### Claude Opus 4.5
- **Input**: $5.00 per 1M tokens
- **Output**: $25.00 per 1M tokens

### Claude Sonnet 4.5
- **Input**: $3.00 per 1M tokens
- **Output**: $15.00 per 1M tokens

### Claude Haiku 4.5
- **Input**: $1.00 per 1M tokens
- **Output**: $5.00 per 1M tokens

### Claude Opus 4.1
- **Input**: $15.00 per 1M tokens
- **Output**: $75.00 per 1M tokens

### Example Costs (Claude Sonnet 4.5)

| Task | Input Tokens | Output Tokens | Cost |
|------|--------------|---------------|------|
| Simple query | 50 | 100 | $0.0017 |
| Medium task | 500 | 1000 | $0.0165 |
| Large task | 5000 | 10000 | $0.165 |
| Data analysis | 50000 | 5000 | $0.225 |

**Note**: Prices vary by region. Check [AWS Bedrock Pricing](https://aws.amazon.com/bedrock/pricing/) for your region.

### How Loom estimates Bedrock cost

`SDKClient.calculateCost` and `Client.calculateCost` (`pkg/llm/bedrock`) share one function,
`bedrockClaudeCost`:

1. Base rates come from the catalog, then `catalog.ClaudeFamilyPricing` (`catalog.RequestPricing`).
   A model that is neither reports a cost of 0 and logs a warning, rather than guessing a rate.
   Haiku 5.5's published long-context card ($0.50/$2.50 above a 100K-token prompt) replaces only
   published rates; a rate a registered pricing `Source` returns is kept at every prompt length.
2. Cache writes bill at 1.25x input; cache reads at the model's own multiplier
   (`catalog.ClaudeCacheReadMultiplier`: 0.025x on Fable 5.1, 0.05x on Opus 5.5 and Sonnet 5.5,
   0.10x otherwise).
3. For Claude 4.5 and later, regional endpoints — geographic inference profiles (`us.`, `eu.`,
   `apac.`, …) and in-region ids (`anthropic.…`) — are priced 10% above global endpoints
   (`global.…`), on every token bucket (`catalog.BedrockEndpointMultiplier`). Opus 4.1 and earlier
   are priced the same on both. A model configured by ARN is classified by the id after the
   resource type: `inference-profile/global.…` is global, `inference-profile/us.…` (or another
   geography) is regional, and `foundation-model/anthropic.…` is in-region. An
   `application-inference-profile/` ARN carries an opaque id that names no model, so it gets no
   family rate and reports a cost of 0 (step 1).

The per-model tables above are base (global-endpoint) rates. The estimate is computed from
Anthropic's published card; your AWS bill is authoritative.

Every base rate is read as a global-endpoint rate, including one returned by a pricing `Source`
an embedder registers with `catalog.Register`; the regional premium in step 3 is applied on top
of it. Register the global rate for a model, not the regional one, or regional calls are
estimated 10% high a second time.

The `cost_usd` field in `WeaveResponse` is this estimate.


## Security Best Practices

1. **Use IAM Roles**: Prefer EC2/ECS instance roles over static credentials
2. **Least Privilege**: Grant only `bedrock:InvokeModel` permission
3. **Resource Restrictions**: Limit IAM policy to specific model ARNs
4. **Keyring for Secrets**: Never commit AWS credentials to config files
5. **Enable CloudTrail**: Log all Bedrock API calls for audit
6. **VPC Endpoints**: Use AWS PrivateLink for network isolation
7. **Session Tokens**: Use temporary credentials (STS AssumeRole)

### Example: Least Privilege IAM Policy

```json
{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Effect": "Allow",
      "Action": "bedrock:InvokeModel",
      "Resource": [
        "arn:aws:bedrock:us-east-1::foundation-model/anthropic.claude-sonnet-4-*",
        "arn:aws:bedrock:us-east-1::foundation-model/anthropic.claude-haiku-4-*",
        "arn:aws:bedrock:us-east-1::foundation-model/anthropic.claude-opus-4-*",
        "arn:aws:bedrock:us-west-2::foundation-model/anthropic.claude-sonnet-4-*",
        "arn:aws:bedrock:us-west-2::foundation-model/anthropic.claude-haiku-4-*",
        "arn:aws:bedrock:us-west-2::foundation-model/anthropic.claude-opus-4-*"
      ]
    }
  ]
}
```

**Benefits**:
- Limits access to specific models only
- Restricts to specific regions
- No wildcard permissions


## Advanced Configuration

### Cross-Region Failover

Configure multiple regions for high availability:

```yaml
# Primary region
bedrock_region: us-east-1

# Implement failover in your infrastructure
# Loom currently uses single region
```

**Note**: Multi-region failover requires external orchestration (e.g., Route 53, load balancer).


### VPC Endpoints (PrivateLink)

For network isolation:

1. Create VPC endpoint for Bedrock in AWS Console:
   - Service name: `com.amazonaws.{region}.bedrock-runtime`
   - VPC: Select your VPC
   - Subnets: Select private subnets
   - Security groups: Allow HTTPS (443)

2. Use same config - SDK automatically uses VPC endpoint

3. No internet gateway required

**Benefits**:
- Traffic never leaves AWS network
- No public internet exposure
- Lower latency
- Enhanced security


### Temporary Credentials

Using AWS STS for temporary access:

```bash
# Get temporary credentials
aws sts assume-role --role-arn arn:aws:iam::123456789012:role/LoomRole \
  --role-session-name loom-session \
  --duration-seconds 3600
```

**Expected output**:
```json
{
  "Credentials": {
    "AccessKeyId": "ASIATEMP...",
    "SecretAccessKey": "...",
    "SessionToken": "FwoGZXIv...",
    "Expiration": "2025-01-01T12:00:00Z"
  }
}
```

**Use credentials**:
```bash
# Export credentials
export AWS_ACCESS_KEY_ID="ASIATEMP..."
export AWS_SECRET_ACCESS_KEY="..."
export AWS_SESSION_TOKEN="FwoGZXIv..."

# Or store in keyring
looms config set-key bedrock_session_token
```

**Benefits**:
- Time-limited access
- Automatic expiration
- Enhanced audit trail
- Role-based access control


## Monitoring and Observability

### CloudWatch Metrics

Bedrock automatically logs metrics to CloudWatch:
- **Invocation count**: Number of API calls
- **Latency**: P50, P90, P99 response times
- **Error rate**: Failed invocations
- **Token usage**: Input/output token consumption

**View metrics**:
```bash
aws cloudwatch get-metric-statistics \
  --namespace AWS/Bedrock \
  --metric-name Invocations \
  --dimensions Name=ModelId,Value=us.anthropic.claude-sonnet-4-5-20250929-v1:0 \
  --start-time 2025-01-01T00:00:00Z \
  --end-time 2025-01-01T23:59:59Z \
  --period 3600 \
  --statistics Sum
```


### CloudTrail Logging

Enable CloudTrail for audit logs:
- API call history
- IAM principal used
- Request parameters (without sensitive data)
- Response metadata

**Enable CloudTrail**:
1. Go to AWS Console → CloudTrail
2. Create trail
3. Select "Bedrock" as data event source
4. Enable logging


### Cost Tracking

Use AWS Cost Explorer with tags:

```bash
# Tag your IAM role or user
aws iam tag-user --user-name loom-user \
  --tags Key=Project,Value=Loom Key=Environment,Value=Production
```

**View costs**:
1. Go to AWS Console → Cost Explorer
2. Filter by tag: `Project=Loom`
3. Group by service: Bedrock


## Error Codes

### ERR_ACCESS_DENIED

**Code**: `access_denied`
**HTTP Status**: 403 Forbidden
**AWS Error**: `AccessDeniedException`

**Cause**: Insufficient IAM permissions or model access not granted.

**Example**:
```
Error: access_denied: User: arn:aws:iam::123456789012:user/myuser is not authorized to perform: bedrock:InvokeModel on resource: arn:aws:bedrock:us-east-1::foundation-model/us.anthropic.claude-sonnet-4-5-20250929-v1:0
```

**Resolution**:

**Step 1: Check IAM permissions**:
```bash
# Test your credentials
aws sts get-caller-identity

# List accessible models
aws bedrock list-foundation-models --region us-east-1
```

**Step 2: Add IAM policy**:
```json
{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Effect": "Allow",
      "Action": [
        "bedrock:InvokeModel",
        "bedrock:InvokeModelWithResponseStream"
      ],
      "Resource": "arn:aws:bedrock:*::foundation-model/anthropic.claude-*"
    }
  ]
}
```

**Step 3: Request model access**:
1. Go to AWS Console → Bedrock → Model access
2. Select Claude models
3. Accept terms and submit

**Retry behavior**: Loom will not automatically retry. Fix permissions and retry request.


### ERR_MODEL_NOT_FOUND

**Code**: `model_not_found`
**HTTP Status**: 404 Not Found
**AWS Error**: `ResourceNotFoundException`

**Cause**: Model ID incorrect, not available in region, or access not granted.

**Example**:
```
Error: model_not_found: Could not find foundation model identifier us.anthropic.claude-sonnet-4-5-20250929-v1:0 in region us-east-1
```

**Resolution**:

**Option 1: Verify model ID**:
```bash
# List available models in your region
aws bedrock list-foundation-models --region us-east-1 \
  --query "modelSummaries[?contains(modelId, 'claude')].modelId"
```

**Option 2: Check region availability**:
- Model may not be available in selected region
- Try `us-west-2` or `us-east-1` (most models available)

**Option 3: Request model access**:
1. Go to AWS Console → Bedrock → Model access
2. Check if model access is "Available" (not "Pending")

**Prevention**: Always verify model ID matches AWS documentation exactly (case-sensitive).


### ERR_CREDENTIALS_NOT_LOADED

**Code**: `credentials_not_loaded`
**HTTP Status**: 401 Unauthorized
**AWS Error**: `UnrecognizedClientException`

**Cause**: Loom tried all authentication methods and failed to load credentials.

**Example**:
```
Error: credentials_not_loaded: failed to load AWS credentials from any source (IAM role, profile, environment, keyring)
```

**Resolution**:

**Step 1: Check AWS CLI**:
```bash
aws sts get-caller-identity
```

If this fails, AWS CLI is not configured.

**Step 2: Verify environment variables**:
```bash
env | grep AWS
```

Should show `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`.

**Step 3: Check AWS credentials file**:
```bash
cat ~/.aws/credentials
```

Should contain profile with access key.

**Step 4: Check keyring**:
```bash
looms config get-key bedrock_access_key_id
```

**Step 5: Test with explicit credentials via keyring**:
```bash
looms config set-key bedrock_access_key_id
looms config set-key bedrock_secret_access_key
looms config set llm.bedrock_region us-east-1
looms serve
```

**Retry behavior**: Loom will not automatically retry. Configure credentials and retry request.


### ERR_THROTTLING

**Code**: `throttling`
**HTTP Status**: 429 Too Many Requests
**AWS Error**: `ThrottlingException`

**Cause**: Bedrock rate limit exceeded.

**Example**:
```
Error: throttling: Rate exceeded for model us.anthropic.claude-sonnet-4-5-20250929-v1:0 in region us-west-2
```

**Bedrock Default Quotas**:
- **Requests per minute**: 100-1000 (varies by model/region)
- **Tokens per minute**: 100,000-400,000 (varies by model/region)

**Resolution**:

**Option 1: Request quota increase**:
1. Go to AWS Console → Service Quotas
2. Search "Bedrock"
3. Select quota (e.g., "Requests per minute for Claude Sonnet 4.5")
4. Request quota increase

**Option 2: Use built-in exponential backoff** (enabled by default):
```yaml
# Rate limiting with automatic retry is enabled by default.
# To customize, add to looms.yaml:
llm:
  rate_limit:
    max_retries: 5           # Default: 5
    retry_backoff_ms: 1000   # Default: 1000ms
```

**Option 3: Reduce request rate**:
- Add delays between requests
- Use batching where possible
- Distribute load across multiple regions

**Option 4: Use multiple regions**:
```yaml
# Deploy Loom instances in multiple regions
# Load balance across regions
```

**Retry behavior**: Loom automatically retries with exponential backoff (up to 6 total attempts: 1 initial + 5 retries, per `DefaultRateLimiterConfig.MaxRetries`). Rate limiting is enabled by default.


### ERR_INVALID_REGION

**Code**: `invalid_region`
**HTTP Status**: 400 Bad Request
**AWS Error**: `ValidationException`

**Cause**: Claude is not available in specified AWS region.

**Example**:
```
Error: invalid_region: Invalid region 'us-west-1'. Claude is not available in this region.
```

**Resolution**:

Use supported regions:
- `us-west-2` (US West - Oregon) - **Recommended**
- `us-east-1` (US East - N. Virginia)
- `eu-central-1` (Europe - Frankfurt)
- `ap-northeast-1` (Asia Pacific - Tokyo)
- `ap-southeast-1` (Asia Pacific - Singapore)

**Fix configuration**:
```yaml
bedrock_region: us-west-2  # Change to supported region
```

**Verify region availability**:
```bash
aws bedrock list-foundation-models --region us-west-2 \
  --query "modelSummaries[?contains(modelId, 'claude')]"
```

**Prevention**: Always use regions from [Available Regions](#available-regions) section.


### ERR_TIMEOUT

**Code**: `timeout`
**HTTP Status**: 504 Gateway Timeout
**gRPC Code**: `DEADLINE_EXCEEDED`

**Cause**: Request took longer than configured timeout.

**Example**:
```
Error: timeout: request exceeded timeout of 60s (Bedrock response time: 65s)
```

**Resolution**:

**Option 1: Increase timeout**:
```yaml
timeout_seconds: 120  # 2 minutes for complex tasks
```

**Option 2: Reduce response length**:
```yaml
max_tokens: 2048  # Faster completion
```

**Option 3: Use faster model**:
```yaml
# Switch to Haiku for speed
bedrock_model_id: us.anthropic.claude-haiku-4-5-20251001-v1:0
```

**Option 4: Check network latency**:
```bash
# Test latency to Bedrock endpoint
time aws bedrock list-foundation-models --region us-west-2
```

**Retry behavior**: Loom will not automatically retry timeout errors. Increase timeout or optimize request, then retry.


## Comparison: Bedrock vs Direct Anthropic

| Feature | Bedrock | Direct Anthropic |
|---------|---------|------------------|
| **Pricing** | Varies by region ($1-$75/1M) | Fixed global pricing ($1-$75/1M) |
| **Authentication** | AWS IAM (roles, keys, bearer token) | API key |
| **Network** | VPC/PrivateLink support | Public internet only |
| **Compliance** | AWS compliance (HIPAA, SOC 2) | Anthropic compliance |
| **Latency** | Regional (5-180ms) | Global (varies) |
| **Features** | May lag behind | Latest features first |
| **Billing** | Consolidated AWS bill | Separate Anthropic invoice |
| **Setup Complexity** | Moderate (IAM, model access) | Simple (API key only) |
| **Multi-region** | AWS regions | Single global endpoint |
| **Tool Calling** | Native support | Native support |
| **Streaming** | Supported for Claude models (Anthropic SDK client, `ChatStream`). Non-Anthropic Bedrock models (DeepSeek, Qwen) use the Converse client, whose streaming is disabled pending an AWS SDK fix | Supported |

**Choose Bedrock for**:
- Enterprise AWS integration
- VPC isolation required
- Unified AWS billing preferred
- AWS compliance needs (HIPAA, SOC 2)
- Multi-region deployment

**Choose Direct Anthropic for**:
- Latest features first
- Simpler setup (no AWS account)
- Non-AWS environments
- Global deployment
- Single invoice preferred


## See Also

### Loom Documentation
- [LLM Providers Overview](./llm-providers/) - All supported LLM providers
- [Anthropic Direct](./llm-anthropic/) - Direct Anthropic integration
- [Agent Configuration](./agent-configuration/) - Agent YAML configuration
- [CLI Reference](./cli/) - Command-line interface

### AWS Documentation
- [AWS Bedrock Documentation](https://docs.aws.amazon.com/bedrock/) - Official Bedrock docs
- [Bedrock Pricing](https://aws.amazon.com/bedrock/pricing/) - Regional pricing
- [Bedrock Best Practices](https://docs.aws.amazon.com/bedrock/latest/userguide/best-practices.html) - AWS recommendations
- [Model Access](https://docs.aws.amazon.com/bedrock/latest/userguide/model-access.html) - Requesting model access
- [IAM Permissions](https://docs.aws.amazon.com/bedrock/latest/userguide/security-iam.html) - IAM policy examples

### Monitoring & Security
- [CloudWatch Metrics](https://docs.aws.amazon.com/bedrock/latest/userguide/monitoring-cloudwatch.html) - Bedrock metrics
- [CloudTrail Logging](https://docs.aws.amazon.com/bedrock/latest/userguide/logging-using-cloudtrail.html) - Audit logging
- [VPC Endpoints](https://docs.aws.amazon.com/bedrock/latest/userguide/vpc-interface-endpoints.html) - PrivateLink setup
- [Cost Alerts](https://docs.aws.amazon.com/AmazonCloudWatch/latest/monitoring/monitor_estimated_charges_with_cloudwatch.html) - Cost monitoring

### Support
- [AWS Support](https://console.aws.amazon.com/support/) - AWS technical support
- [Loom Issues](https://github.com/teradata-labs/loom/issues) - Report Loom bugs
