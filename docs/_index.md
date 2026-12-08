
# Loom Documentation

**Version**: v1.3.0


## Getting Started

**[Quick Start →](guides/quickstart/)**
Install Loom and create your first agent in 5 minutes.

**[Features Overview →](guides/features/)**
Core features and how to use them.


## User Guides

**[Zero-Code Setup →](guides/zero-code-implementation-guide/)**
Create agents without writing code.

**[Pattern Library →](guides/pattern-library-guide/)**
Use domain patterns to improve agent responses.

**[Multi-Agent Workflows →](guides/meta-agent-usage/)**
Create agents that work together using the weaver.

**[Evaluation →](guides/judge_cli_guide/)**
Evaluate agent responses with judges.

**[Human-in-the-Loop →](guides/human-in-the-loop/)**
Add approval workflows to agents.

**[All Guides →](guides/)**


## Integration

**[MCP Integration →](guides/integration/mcp-readme/)**
Connect to Model Context Protocol servers.

**[Observability (Hawk) →](guides/integration/observability/)**
Trace agent operations and track costs.

**[Arize Phoenix →](guides/integration/phoenix-observability/)**
Export traces to a local Phoenix over OTLP/HTTP and confirm they arrive.

**[Prompt Management (Promptio) →](guides/integration/prompt-management/)**
Manage prompts with YAML files, hot-reload, and A/B testing.

**[All Integrations →](guides/integration/)**


## Architecture

System design documentation for architects, academics, and developers extending Loom.

**[System Architecture →](architecture/loom-system-architecture/)**
Overall system design and components.

**[Agent Runtime →](architecture/agent-runtime/)**
How agents execute conversations.

**[Pattern System →](architecture/pattern-system/)**
Pattern matching and loading.

**[Multi-Agent System →](architecture/multi-agent/)**
Agent communication and orchestration.

**[Graph Memory →](architecture/graph-memory/)** ✅
Cross-session salience-driven knowledge graph. Enabled by default for all agents.

**[Memory Systems →](architecture/memory-systems/)**
5-layer segmented memory hierarchy.

**[All Architecture Docs →](architecture/)**


## Reference

API specifications and command documentation.

**[LLM Providers →](reference/llm-providers/)**
8 providers including Anthropic, Bedrock, Ollama, OpenAI, Azure OpenAI, Gemini, Mistral, and HuggingFace.

**[CLI Commands →](reference/cli/)**
`looms` (server) and `loom` (client) command reference.

**[Workflow Output Retry →](reference/workflow-output-retry/)**
Retry agent output that fails a schema or format check, with feedback in the retry prompt.

**[Capability Leveling →](reference/workflow-leveling/)**
Escalate a weak model's failed stage output up a ladder of stronger models.

**[State Machine Workflows →](reference/workflow-state-machine/)**
The `state-machine` pattern: states, signals, routes, the manager seat, parks and resume.

**[All Reference Docs →](reference/)**
