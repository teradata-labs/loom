
# Memory System Architecture

Architecture of Loom's 5-layer segmented memory system with profile-based adaptive compression, tiered storage, and optional learned layer for DSPy optimization results.

**Target Audience**: Architects, academics, and advanced developers

**Version**: v1.3.0


## Table of Contents

- [Overview](#overview)
- [Design Goals](#design-goals)
- [System Context](#system-context)
- [Architecture Overview](#architecture-overview)
- [Components](#components)
  - [ROM Layer](#rom-layer-read-only-memory)
  - [Kernel Layer](#kernel-layer-session-context)
  - [L1 Cache](#l1-cache-recent-conversation)
  - [L2 Cache](#l2-cache-compressed-history)
  - [Swap Layer](#swap-layer-long-term-storage)
  - [Learned Layer](#learned-layer-optional)
  - [Shared Memory](#shared-memory-large-data-storage)
- [Key Interactions](#key-interactions)
  - [Context Building](#context-building)
  - [Adaptive Compression](#adaptive-compression)
  - [Memory Eviction](#memory-eviction)
  - [Session Restore](#session-restore)
  - [The Automatic Fold: Its Switch and Its Notice](#the-automatic-fold-its-switch-and-its-notice)
  - [Manual Compaction and the Request-Size Log](#manual-compaction-and-the-request-size-log)
- [Data Structures](#data-structures)
- [Algorithms](#algorithms)
  - [Token Budget Calculation](#token-budget-calculation)
  - [Adaptive Compression Triggers](#adaptive-compression-triggers)
  - [LRU Schema Cache](#lru-schema-cache)
- [Design Trade-offs](#design-trade-offs)
- [Constraints and Limitations](#constraints-and-limitations)
- [Performance Characteristics](#performance-characteristics)
- [Concurrency Model](#concurrency-model)
- [Error Handling](#error-handling)
- [Security Considerations](#security-considerations)
- [Related Work](#related-work)
- [References](#references)
- [Further Reading](#further-reading)


## Overview

The Memory System implements a **5-layer segmented memory hierarchy** inspired by CPU cache architectures, designed to manage finite LLM context windows (200K tokens for Claude Sonnet 4.5) while maintaining conversation continuity across long sessions.

The system combines:
1. **Immutable knowledge** (ROM: system prompt, patterns, schema)
2. **Stable session context** (Kernel: user identity, goals)
3. **Recent conversation** (L1: verbatim recent messages, compacted when overall token budget usage crosses the profile's warning threshold)
4. **Compressed history** (L2: LLM-powered summarization)
5. **Long-term storage** (Swap: database-backed persistence)
6. **Learned optimizations** (Learned: DSPy compiled signatures, optional, via gRPC API)

Additionally, **Shared Memory** provides tiered storage (memory → disk) for large tool results, preventing context window overflow.


## Design Goals

1. **Bounded Token Usage**: Hold total context near MaxContextTokens - OutputReserve by compacting on budget pressure (predictable cost)
2. **Conversation Continuity**: Maintain coherent multi-turn conversations despite memory eviction
3. **Long-Term Context**: Preserve summary of conversation history beyond sliding window
4. **Hot-Reload Support**: Enable pattern updates without session restart (ROM immutability)
5. **Crash Recovery**: Persist memory state for session recovery after failures
6. **Zero-Copy Large Data**: Store large tool results outside context window (Shared Memory)

**Non-goals**:
- Perfect recall of full conversation history (lossy L2 compression acceptable)
- Real-time memory retrieval from external stores (RAG adds 100-500ms latency)
- Unbounded memory growth (controlled eviction required)


## System Context

```mermaid
graph TB
    subgraph External["External Environment"]
        LLM[LLM Provider<br/>200K context]
        Backend[Backend<br/>SQL/REST]
        SessionDB[Session DB<br/>SQLite]
        DiskCache[Disk Cache<br/>Shared Mem]
    end

    subgraph MemSystem["Memory System"]
        subgraph Segmented["5-Layer Segmented Memory"]
            ROM[ROM 5k<br/>System prompt, patterns]
            Kernel[Kernel 2k<br/>Tool defs, schema cache, tool results]
            L1[L1<br/>Recent messages verbatim]
            L2[L2 3k<br/>Summarized history LLM]
            Swap[Swap cold<br/>Database-backed storage]
            Learned[Learned<br/>DSPy optimizations optional]
        end

        subgraph SharedMem["Shared Memory (Tiered Storage)"]
            MemTier[Memory Tier 1GB<br/>LRU eviction]
            DiskTier[Disk Tier 10GB<br/>TTL cleanup]
        end
    end

    LLM --> Segmented
    Backend --> Segmented
    SessionDB --> Swap
    DiskCache --> SharedMem
```

**External Dependencies**:
- **LLM Provider**: Context window size constraint (200K tokens typical)
- **Backend**: Schema metadata, tool execution results
- **Session DB**: SQLite persistence for crash recovery
- **Disk Cache**: Filesystem storage for large tool results


## Architecture Overview

```
┌──────────────────────────────────────────────────────────────────────────────┐
│                         Memory System                                        │
│                                                                              │
│  ┌────────────────────────────────────────────────────────────────────────┐  │
│  │                  Memory Controller                           │         │  │
│  │                                                              │         │  │
│  │  Sessions (map[string]*Session)      RWMutex                │          │  │
│  │  Store (SessionStore)                 Persistence            │         │  │
│  │  SharedMemory (SharedMemoryStore)    Large Data             │          │  │
│  └────────────────────────────────────────────────────────────────────────┘  │
│               │                                                              │
│               ▼                                                              │
│  ┌────────────────────────────────────────────────────────────────────────┐  │
│  │              Session (per conversation)                      │         │  │
│  │                                                              │         │  │
│  │  ID: session_abc123                                          │         │  │
│  │  Messages: []Message (full history, append-only)            │          │  │
│  │  Context: map[string]interface{} (session metadata)         │          │  │
│  │  SharedMemRef: *SharedMemoryRef (large data pointer)        │          │  │
│  │                                                              │         │  │
│  │  ┌──────────────────────────────────────────────────────────────────┐  │  │
│  │  │     SegmentedMemory (5 Layers + Learned)           │     │          │  │
│  │  │                                                    │     │          │  │
│  │  │  ┌──────────────────────────────────────────┐     │     │           │  │
│  │  │  │ ROM (Read-Only Memory)                   │     │     │           │  │
│  │  │  │ - System prompt (never changes)          │     │     │           │  │
│  │  │  │ - Pattern library (hot-reloadable)       │     │     │           │  │
│  │  │  │ - Bound-skill menu (names + descriptions)│     │     │           │  │
│  │  │  │ - Backend schema                         │     │     │           │  │
│  │  │  │ Size: ~5k tokens                         │     │     │           │  │
│  │  │  │ Mutability: Immutable per session        │     │     │           │  │
│  │  │  └──────────────────────────────────────────┘     │     │           │  │
│  │  │                                                    │     │          │  │
│  │  │  ┌──────────────────────────────────────────┐     │     │           │  │
│  │  │  │ Kernel (Session Context)                 │     │     │           │  │
│  │  │  │ - Tool definitions (available tools)     │     │     │           │  │
│  │  │  │ - Schema cache (LRU, max 10 schemas)     │     │     │           │  │
│  │  │  │ - Tool results (sliding window, max 5)    │     │     │           │  │
│  │  │  │ Size: ~2k tokens                         │     │     │           │  │
│  │  │  │ Mutability: Updated per conversation     │     │     │           │  │
│  │  │  └──────────────────────────────────────────┘     │     │           │  │
│  │  │                                                    │     │          │  │
│  │  │  ┌──────────────────────────────────────────┐     │     │           │  │
│  │  │  │ L1 Cache (Hot - Recent Messages)         │     │     │           │  │
│  │  │  │ - Verbatim messages, no size cap         │     │     │           │  │
│  │  │  │ - Trigger: budget usage > warning%       │     │     │           │  │
│  │  │  │   * Warning%: Compress N msgs (profile)  │     │     │           │  │
│  │  │  │   * Critical%: Compress N msgs (profile) │     │     │           │  │
│  │  │  │ - Recency floor: minL1Messages kept      │     │     │           │  │
│  │  │  │ - Tool pair preservation (never split)   │     │     │           │  │
│  │  │  │ Eviction: FIFO to L2                     │     │     │           │  │
│  │  │  └──────────────────────────────────────────┘     │     │           │  │
│  │  │                                                    │     │          │  │
│  │  │  ┌──────────────────────────────────────────┐     │     │           │  │
│  │  │  │ L2 Cache (Warm - Compressed History)     │     │     │           │  │
│  │  │  │ - LLM-powered summarization              │     │     │           │  │
│  │  │  │ - Fallback: Heuristic compression        │     │     │           │  │
│  │  │  │ - Cumulative (summaries accumulate)      │     │     │           │  │
│  │  │  │ Size: up to maxL2Tokens (default 5000)   │     │     │           │  │
│  │  │  │ Eviction: To swap when > maxL2Tokens     │     │     │           │  │
│  │  │  └──────────────────────────────────────────┘     │     │           │  │
│  │  │                                                    │     │          │  │
│  │  │  ┌──────────────────────────────────────────┐     │     │           │  │
│  │  │  │ Swap (Cold - Long-Term Storage)          │     │     │           │  │
│  │  │  │ - Database-backed (SQLite)               │     │     │           │  │
│  │  │  │ - Full message history + L2 snapshots    │     │     │           │  │
│  │  │  │ - BM25 + LLM reranking semantic search   │     │     │           │  │
│  │  │  │ Status: ✅ Implemented                   │     │     │           │  │
│  │  │  └──────────────────────────────────────────┘     │     │           │  │
│  │  │                                                    │     │          │  │
│  │  │  ┌──────────────────────────────────────────┐     │     │           │  │
│  │  │  │ Learned Layer (Optional)                 │     │     │           │  │
│  │  │  │ - Optimized prompts (via gRPC API)       │     │     │           │  │
│  │  │  │ - Demonstrations (few-shot examples)     │     │     │           │  │
│  │  │  │ - Versioned, rollbackable                │     │     │           │  │
│  │  │  │ Status: ⚠️ Partial (API defined)        │     │     │           │  │
│  │  │  └──────────────────────────────────────────┘     │     │           │  │
│  │  └──────────────────────────────────────────────────────────────────┘  │  │
│  └────────────────────────────────────────────────────────────────────────┘  │
│                                                                              │
│  ┌────────────────────────────────────────────────────────────────────────┐  │
│  │           Shared Memory (Large Data Storage)                 │         │  │
│  │                                                              │         │  │
│  │  Memory Tier:                                                │         │  │
│  │    LRU cache (1GB default)                                   │         │  │
│  │    Gzip compression (>1MB)                                   │         │  │
│  │    SHA-256 checksums                                         │         │  │
│  │    Reference counting                                        │         │  │
│  │                                                              │         │  │
│  │  Disk Tier:                                                  │         │  │
│  │    Filesystem cache (10GB default)                           │         │  │
│  │    TTL cleanup (1 hour default)                              │         │  │
│  │    Auto-promotion on access                                  │         │  │
│  └────────────────────────────────────────────────────────────────────────┘  │
└──────────────────────────────────────────────────────────────────────────────┘
```


## Components

### ROM Layer (Read-Only Memory)

**Responsibility**: Immutable knowledge base that remains constant throughout session.

**Content**:
- System prompt (agent instructions, persona, constraints)
- Pattern library (domain knowledge, hot-reloadable)
- Bound-skill menu: each bound skill's name and description, rendered once at session creation so ROM stays byte-stable for the whole session. Skill *bodies* are never in ROM — a skill's instructions enter the conversation only when the agent calls `manage_skills` with the load action, and they arrive as ordinary conversation messages that live in L1 like any other message.
- Backend schema (tables, columns, types)

**Size**: ~5,000 tokens

**Mutability**: Immutable per session (patterns hot-reload creates new ROM for new turns)

**Rationale**:
- **Immutability ensures consistency**: System prompt cannot be manipulated by user input
- **Hot-reload without restart**: New patterns loaded into ROM for next turn, existing sessions unaffected
- **Schema caching**: Backend schema expensive to fetch, cached in ROM

**Invariant**:
```
∀ t ∈ [session_start, session_end]: ROM(t) = ROM(session_start)
```

**Implementation** (`pkg/agent/segmented_memory.go:67`):
```go
type SegmentedMemory struct {
    // ROM Layer (never changes during session)
    romContent string // Static documentation content
    // ...
}
```


### Kernel Layer (Session Context)

**Responsibility**: Session-specific context that rarely changes but can be updated.

**Content**:
- Tool definitions (available tools for this agent)
- Schema cache (LRU, max 10 schemas)
- Tool results (sliding window, max 5 in memory)

**Size**: ~2,000 tokens

**Mutability**: Updated on explicit requests (e.g., "add tool X", "switch to database Y")

**Key Features**:

**LRU Schema Cache** (max 10 schemas):
```
Schema Request → Check Cache
                    │                                                           
                    ├─ Hit → Return cached schema                               
                    │                                                           
                    └─ Miss → Fetch from backend                                
                              │                                                 
                              ├─ If cache full, evict LRU                       
                              └─ Insert new schema                              
```

**Tool Results** (sliding window):
- Last 5 tool results kept in kernel for context
- Large tool results (>threshold) can be stored in Shared Memory
- DataReference kept in Kernel when shared memory threshold is exceeded

**Rationale**:
- **Tool definitions stable**: Rarely change during conversation
- **Schema cache**: Avoids repeated backend metadata queries (50-100ms each)
- **Tool results sliding window**: Keeps recent context without unbounded growth

**Not a context block**: Kernel state is session bookkeeping and budget accounting. It is counted against the token budget (`recountKernel`), but it is not emitted as its own message in the compiled context — tool definitions reach the provider through the API's tool-definition field, and tool results reach it as ordinary L1 messages.


### L1 Cache (Recent Conversation)

**Responsibility**: Recent conversation turns with adaptive compression.

**Content**: Recent messages, verbatim.

**Size**: Uncapped. L1 is not bounded by a message count or by an L1 token ceiling — it grows until overall token budget pressure triggers compaction, and shrinks by whole batches when it does. The floor is `protectedRecentTurns`, the recency window relief will not compress below; `minL1Messages` is a per-profile figure that gates nothing.

**Eviction Policy**: FIFO (First-In-First-Out) to L2, driven by budget pressure

**Compression Profiles** (workload-dependent thresholds):
```
Profile          │ MinMsgs │ Warning% │ Critical% │ Batch (Warning/Critical)
─────────────────┼─────────┼──────────┼───────────┼─────────────────────────
data_intensive   │ 3       │ 45%      │ 80%       │ 4/6
balanced         │ 4       │ 60%      │ 90%       │ 5/7
conversational   │ 6       │ 70%      │ 92%       │ 6/8
```

`MaxL1Tokens` also exists per profile — 4000 / 6400 / 9600 as static fallbacks, or derived from the real window by dynamic memory allocation — but it gates nothing. It is validated at profile load and reported as a stat and log field (`GetStats` as `l1_max_tokens`, profile-init logs); no code path compares L1 size against it.

**Adaptive Compression Triggers** (balanced profile as example):
```
Token Budget %    │ Action
──────────────────┼────────────────────────────────────
≤ 60%             │ No compression
> 60% (warning)   │ Compress oldest 5 messages (warning batch)
> 75% (critical)  │ Compress oldest 7 messages (critical batch)
```

The trigger is a single condition: overall token budget usage above the profile's warning threshold. `NormalBatchSize` is configured and validated per profile but selects no batch — compaction only runs once usage is already above the warning threshold, so the warning or critical batch always wins.

The same trigger runs at two sites: `AddMessage` (per message, during a live turn) and `ReplayMessages` (once, after a session restore has bulk-loaded the full history — replaying through `AddMessage` would fire compaction between a `tool_use` and its not-yet-replayed `tool_result` and orphan the pair).

**Tool Pair Preservation**:
- `tool_use` and `tool_result` messages are atomic pairs; parallel tool calls form a group (one assistant message with N `tool_use` blocks and its N `tool_result` messages)
- Never split across the L1/L2 boundary — compression converts messages to text and would lose the block structure the Bedrock/Anthropic API requires
- `adjustCompressionBoundary` walks the proposed boundary backwards until it no longer falls inside a group. A group wholly inside the batch is compressed as a unit; a group straddling the boundary stays in L1 in full

**Active-Objective Pin**: the most recent user message is never evicted. If it falls inside the eviction window, the window widens by one and the pinned message is spliced out and kept at the head of L1, so a mid-task objective is never replaced by its own summary.

**Rationale**:
- **Recent conversation most relevant**: Chain-of-thought reasoning requires immediate history
- **Adaptive compression**: Gradual degradation under token pressure, not sudden cutoff
- **Tool pair atomicity**: LLMs cannot understand `tool_result` without corresponding `tool_use`

**Algorithm** (`pkg/agent/segmented_memory.go`, inside `AddMessage`):

Compression is triggered inline during `AddMessage()` on one criterion: overall token budget usage exceeds the profile's warning threshold.

```go
// Simplified from AddMessage()
budgetUsage := sm.tokenBudget.UsagePercentage()
warningThreshold := float64(sm.compressionProfile.WarningThresholdPercent)

if budgetUsage > warningThreshold && len(sm.l1Messages) > sm.minL1Messages {
    headroom := len(sm.l1Messages) - sm.minL1Messages // recency floor
    var toCompressCount int
    if budgetUsage > float64(sm.compressionProfile.CriticalThresholdPercent) {
        toCompressCount = min(sm.compressionProfile.CriticalBatchSize, headroom)
    } else {
        toCompressCount = min(sm.compressionProfile.WarningBatchSize, headroom)
    }
    // evictL1Prefix pins the newest user message and calls
    // adjustCompressionBoundary so tool groups are never split
    if toCompress := sm.evictL1Prefix(toCompressCount); len(toCompress) > 0 {
        sm.compressToL2(ctx, toCompress)
    }
}
```


### L2 Cache (Compressed History)

**Responsibility**: Long-term memory via LLM-powered summarization.

**Content**: Compressed summaries of evicted L1 messages

**Size**: Up to maxL2Tokens (default 5000 tokens); evicts to swap when exceeded

**Compression Strategy**:
1. **Primary**: LLM summarization via the `MemoryCompressor` interface. The shipped compressor calls the LLM under a prompt loaded from the prompt registry under key `memory.compaction` — loom takes no hardcoded prompts. The registry prompt is sent as a system instruction and the batch as user content, so the conversation reaches the model unescaped. Compression runs under a 5-second timeout derived from the caller's context.
2. **Fallback**: Heuristic summariser (`simpleCompress`) — used when no compressor is wired, when the registry or LLM provider is absent, and whenever the LLM call errors, times out, or returns empty. It preserves the user's question and reduces assistant and tool turns to short markers.

**Cumulative Summary**: L2 is a single string. Each compaction appends its summary, so L2 accumulates across the session until it crosses `maxL2Tokens`, at which point the whole summary is snapshotted to swap and L2 is cleared to start fresh.

**What the compaction prompt preserves**: decisions and approvals *with their exact scope* (the approval plus the precise question it answered — an approval without its scope is not preserved), open commitments and pending actions with their conditions, reference and reload pointers (identifiers, paths, session/result handles, tool references needed to retrieve full detail later), and constraints, requirements and preferences that still bind. It compresses aggressively in the other direction: reasoning and intermediate exploration keep the outcome and drop the derivation; data reproducible from a preserved reference or a re-run keeps the pointer and drops the payload.

**Rationale**:
- **LLM summarization preserves semantics**: Better than simple truncation
- **Scope-bound decisions**: a summary that loses what an approval applied to is worse than no summary — the agent acts on a decision it cannot bound
- **Pointers over payloads**: anything reachable through a stored handle costs one line in L2 instead of its full size

**Performance**:
- Summarization latency: 500-800ms (depends on configured LLM), capped by the 5-second compression timeout
- Compression ratio: 5-10x typical


### Swap Layer (Long-Term Storage)

**Responsibility**: Database-backed long-term conversation history and L2 summary archival.

**Status**: ✅ Implemented

**Content**:
- Full message history (via SessionStore)
- L2 summary snapshots (evicted when L2 exceeds maxL2Tokens)

**Storage**: SQLite (same DB as session persistence)

**Schema**:
```sql
-- Full message history (existing SessionStore)
CREATE TABLE messages (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    session_id TEXT NOT NULL,
    role TEXT NOT NULL,
    content TEXT,
    tool_calls_json TEXT,
    tool_use_id TEXT,
    tool_result_json TEXT,
    session_context TEXT DEFAULT 'direct',
    timestamp INTEGER NOT NULL,
    token_count INTEGER DEFAULT 0,
    cost_usd REAL DEFAULT 0,
    FOREIGN KEY (session_id) REFERENCES sessions(id) ON DELETE CASCADE
);

-- L2 summary snapshots (swap layer)
CREATE TABLE memory_snapshots (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    session_id TEXT NOT NULL,
    snapshot_type TEXT NOT NULL,  -- 'l2_summary'
    content TEXT NOT NULL,
    token_count INTEGER DEFAULT 0,
    created_at INTEGER NOT NULL,
    FOREIGN KEY (session_id) REFERENCES sessions(id) ON DELETE CASCADE
);
```

**Automatic Eviction**:
- Triggered when L2 summary exceeds `maxL2Tokens` (default: 5000)
- L2 summary saved to `memory_snapshots` table
- L2 cleared to start fresh
- Eviction latency: 3-10ms (SQLite write + observability tracing)

**Manual Retrieval API**:
```go
// Retrieve old messages with pagination
messages, err := memory.RetrieveMessagesFromSwap(ctx, offset, limit)

// Retrieve L2 summary history
snapshots, err := memory.RetrieveL2Snapshots(ctx, limit)

// Promote retrieved messages to active context (checks token budget)
err := memory.PromoteMessagesToContext(messages)

// Clear promoted context to reclaim tokens
memory.ClearPromotedContext()
```

**Rationale**:
- **Unbounded conversation length**: Supports 1000+ turn conversations
- **Token budget enforcement**: L2 never exceeds maxL2Tokens, preventing budget violations
- **Selective retrieval**: Manual API allows user-controlled context retrieval
- **Integration with existing persistence**: Extends SessionStore schema

**Trade-offs**:
- ✅ Unbounded conversation support
- ✅ Bounded memory usage (L2 ≤ 5000 tokens)
- ✅ Low eviction latency (3-10ms)
- ✅ Semantic search via BM25 + LLM reranking
- ❌ Retrieval latency (80-150ms for semantic search, 12-28ms for offset-based)

**Agent Tool**:

Agents automatically receive a single `conversation_memory` tool with an `action` parameter for swap layer access:

1. **`conversation_memory`** (action=`recall`): Retrieve older conversation history from swap (offset-based)
   - Parameters: `action` (required), `offset` (int), `limit` (int, max 50)
   - Returns: Message previews and promotes messages to context
   - Use case: "Show me messages 20-30"
   - Latency: 12-28ms (database pagination query)

2. **`conversation_memory`** (action=`search`): Semantic search over conversation history (BM25 + LLM reranking)
   - Parameters: `action` (required), `query` (string), `limit` (int, max 20), `session_scope` (string: current/agent/all)
   - Returns: Most relevant messages ranked by semantic similarity
   - Use case: "What did we discuss about database optimization?"
   - Latency: 80-150ms (p50-p99, BM25 20-30ms + reranking 50-100ms)
   - Algorithm: BM25 top-50 candidates -> LLM reranks to top-N
   - Cross-session search: `session_scope=agent` searches all sessions for the agent, `session_scope=all` searches all sessions

3. **`conversation_memory`** (action=`clear`): Remove promoted messages from context
   - Parameters: `action` (required)
   - Returns: Count of cleared messages
   - Use case: Free up token budget after using recalled context

These tools are automatically registered when swap is enabled (opt-out design).


#### Semantic Search (BM25 + LLM Reranking)

**Status**: ✅ Implemented

**Problem**: Offset-based retrieval (`conversation_memory`) requires knowing the approximate position of relevant messages. Agents often need to find conceptually related messages without knowing their chronological position.

**Solution**: Two-stage semantic search pipeline:

1. **Stage 1 - BM25 Full-Text Search (FTS5)**:
   - SQLite FTS5 virtual table indexes message content
   - Porter stemming + Unicode normalization
   - BM25 ranking algorithm for keyword relevance
   - Retrieves top-50 candidates (over-fetch for reranking)
   - Latency: 20-30ms

2. **Stage 2 - LLM Reranking**:
   - LLM scores top-50 candidates for semantic relevance (0-10)
   - Considers conceptual similarity beyond keyword matching
   - Returns top-N most relevant (default 10, max 20)
   - Latency: 50-100ms

**FTS5 Schema**:
```sql
CREATE VIRTUAL TABLE messages_fts5 USING fts5(
    message_id UNINDEXED,           -- FK to messages.id
    session_id UNINDEXED,           -- For filtering by session
    role UNINDEXED,                 -- user, assistant, system
    content,                        -- Message text (searchable)
    timestamp UNINDEXED,            -- For sorting
    tokenize='porter unicode61'     -- Porter stemming + Unicode
);

-- Sync triggers keep FTS5 current. Each index row is keyed by the id of its
-- message (rowid = messages.id). The insert trigger first removes a stale
-- row at that rowid, so such a row cannot fail the save of a message.
CREATE TRIGGER messages_fts5_insert AFTER INSERT ON messages
BEGIN
    DELETE FROM messages_fts5 WHERE rowid = NEW.id;
    INSERT INTO messages_fts5(rowid, message_id, session_id, role, content, timestamp)
    VALUES (NEW.id, NEW.id, NEW.session_id, NEW.role, NEW.content, NEW.timestamp);
END;

-- Runs only when a column the index row holds is in the SET list.
CREATE TRIGGER messages_fts5_update AFTER UPDATE OF id, session_id, role, content, timestamp ON messages
BEGIN
    DELETE FROM messages_fts5 WHERE rowid = OLD.id;
    INSERT INTO messages_fts5(rowid, message_id, session_id, role, content, timestamp)
    VALUES (NEW.id, NEW.id, NEW.session_id, NEW.role, NEW.content, NEW.timestamp);
END;

CREATE TRIGGER messages_fts5_delete AFTER DELETE ON messages
BEGIN
    DELETE FROM messages_fts5 WHERE rowid = OLD.id;
END;
```

**Index rows are keyed by message id** (✅ Implemented). `message_id` is an `UNINDEXED` column, so FTS5 can find a row by it only by reading every index row. A lookup by `rowid` is a primary-key lookup. The triggers therefore write each row at `rowid = messages.id` and delete by `rowid`, and the cost of one updated or deleted message does not grow with the index. The update trigger names the indexed columns, so an update of `folded`, `task_id` or a cost column does not touch the index. The search queries still join on `message_id`.

Measured on a file database of 40,000 messages of about 1 KB each (Apple M4 Pro, no race detector): a fold of 1,000 messages took 14.0 s with the earlier triggers (`DELETE ... WHERE message_id = OLD.id`, no column list) and 17 ms with these.

**The session store is the one owner of the shape of this index** (`pkg/agent/session_store_fts.go`). Every statement that writes a `messages` row or reads `messages_fts5` is a method of `SessionStore`, and every `SessionStore` is made by `NewSessionStoreWithConfig`, which runs the upgrade below. The SQLite migrator has no migration for it. Migration `000001` still creates the earlier triggers on a database that the migrator makes first; the session store replaces them when it first opens that database.

On every open the store reads the three triggers from `sqlite_master` (three rows, no index row) and compares them with the definitions above:
- **They are the definitions above**: no work.
- **They are an earlier form of the keyed triggers**: the store replaces the triggers and leaves the index rows as they are (measured: 1.7 ms for 40,000 messages).
- **Anything else** (a database written before the keyed index, or one the migrator made): the store takes the write lock, drops the triggers and the index table, creates the table, writes one row for each message with `rowid = id` and creates the triggers. This is one transaction.

`InspectMessagesFTS` (same file) reads the same three rows and decides with the same functions, and changes nothing. `looms upgrade --dry-run` calls it on a read-only connection and prints when a rebuild is due; see `docs/reference/sqlite-guidance.md`.

**Search results after the rebuild.** A search finds the same messages. Hits with equal BM25 scores can come back in a different order, and a search with a limit can return a different one of several equally scored messages. `SearchMessages` and `SearchMessagesByAgent` sort by `bm25(messages_fts5)` only and apply a `LIMIT`; SQLite returns hits with equal scores in the order of their index rows (observed; SQL does not promise an order for equal sort keys).
- **Any database in which a message was updated on the earlier triggers.** Each update of a message (a fold, a task attribution, a tool-result rewrite) deleted its index row and wrote it again at a new rowid, behind the rows of later messages. The rebuild puts each row at `rowid = messages.id`. No backfill and no stale row is needed for the order to change (`TestMessagesFTS_RebuildReordersEquallyScoredHits`).
- **A database whose index was filled by the earlier backfill, or holds stale rows.** The scores can change too. The earlier backfill wrote no row for a message with no content, and the rebuilt index has one row for each message; BM25 scores depend on the number and the length of the rows.

**Cost of the rebuild.** Measured: 3.0 s for 40,000 messages of about 1 KB each (Apple M4 Pro); the file was 143.6 MB before and 143.8 MB after. Only that size was measured; the time grows with the number and the size of the messages. The store holds the write lock of the database file for the whole rebuild. Another process that writes to the file waits, and fails with `database is locked` when it has waited for its busy timeout (5 s in Loom's stores).

**A failed upgrade** (the disk is full, or another process holds the write lock for more than 5 s) rolls back. On a database that still has its three earlier triggers, the earlier triggers and index stay, the store opens, and it logs a warning (`message search index upgrade failed`, also on stderr). Search works. Updates and deletes of messages keep the earlier cost, so folds stay slow in a large database. The next open tries again. `looms serve` then runs its storage migrations as usual: none of them touches this index. On a database that has no complete set of triggers the store does not open, because nothing would maintain the index.

**Limits.**
- No setting postpones or skips the rebuild, and the open shows no progress: one line (`Message search index rebuilt once, keyed by message id (N messages, T)`) is printed when it is done.
- The upgrade under concurrent opens is tested with several connection pools in one process, not with several operating-system processes.
- A database that only the migrator opens (`loom decision replay` on a file that no build with the keyed index has opened) keeps the earlier triggers until a session store opens it. They are correct, only slow.

**Limitation**: the other FTS5 indexes (`artifacts_fts5`, `graph_entities_fts`, `graph_memories_fts`, `tasks_fts`) still delete by an `UNINDEXED` id column. Their ids are text, so they cannot be keyed by `rowid` the same way.

**Reranking Prompt**:
```
Given the search query: "[user query]"

Rank the following conversation messages by relevance (0-10, where 10 is most relevant).
Consider semantic similarity, not just keyword matching.

Messages:
[0] user: "How to optimize SQL queries?"
[1] assistant: "Use indexes and analyze execution plans."
[2] user: "Tell me about Python programming."

Respond with JSON array: [{"index": 0, "score": 10}, {"index": 1, "score": 8}, {"index": 2, "score": 2}]
Order by score descending (most relevant first).
```

**Algorithm Complexity**:
- BM25 search: O(log n) where n = message count (B-tree index lookup)
- LLM reranking: O(k) where k = candidate count (50), single LLM call
- Total: O(log n + k) ≈ O(log n) for fixed k

**Performance**:
- **End-to-end latency**: 80-150ms (p50-p99)
- **BM25 search**: 20-30ms
- **LLM reranking**: 50-100ms (uses configured LLM provider, 50 message previews ≈ 3K tokens)
- **FTS5 index overhead**: ~10% storage, <1ms insert penalty

**Graceful Degradation**:
- If LLM reranking fails → fallback to BM25 ordering
- If LLM provider not configured → BM25-only search
- If query empty/invalid → return empty results (no DB query)

**Design Trade-offs**:

**Chosen**: BM25 + LLM reranking hybrid
- ✅ Fast BM25 retrieval (20-30ms)
- ✅ Semantic understanding via LLM (finds conceptually similar messages)
- ✅ Leverages existing SQLite infrastructure (no new dependencies)
- ✅ Graceful fallback to BM25 if LLM unavailable
- ❌ LLM reranking adds latency (50-100ms)
- ❌ LLM reranking adds cost (~$0.001 per search)
- ❌ Less accurate than embeddings + vector DB (~5-10% lower recall)

**Alternative 1: Pure BM25 (rejected)**
- ✅ Very fast (20-30ms)
- ❌ Keyword-only matching misses semantic similarity
- ❌ Fails on queries with different terminology ("database" vs "SQL" vs "table")

**Alternative 2: Embeddings + Vector DB (future consideration)**
- ✅ Higher accuracy (~5-10% better recall than BM25+reranking)
- ✅ Pure semantic matching (not keyword-dependent)
- ❌ Requires external vector DB (pgvector, Qdrant, etc.)
- ❌ Embedding generation adds latency (100-300ms)
- ❌ Infrastructure complexity (separate service, migrations)
- **Decision**: Deferred to v1.1.0+ after validating BM25+reranking sufficiency

**Alternative 3: Hybrid (BM25 + Embeddings + Reranking)**
- ✅ Best accuracy (combines keyword and semantic signals)
- ❌ Highest complexity and latency (200-400ms)
- ❌ Overkill for conversation search use case

**Future Enhancements** (v1.1.0+):
- Embeddings-based retrieval for higher accuracy (5-10% improvement)
- Query expansion (LLM rewrites query into multiple variations)
- Result caching for repeated queries (semantic similarity cache hits)
- Async eviction to reduce conversation latency


### Learned Layer (Optional)

**Responsibility**: Store DSPy optimization results for pattern improvement.

**Content**:
- Optimized prompts from DSPy teleprompters (Bootstrap, MIPRO)
- Demonstrations (few-shot examples) from optimization runs
- Versioned pattern improvements

**Mutability**: Updated by learning agent via gRPC `UpdateLearnedLayer` API, versioned for rollback

**Status**: ⚠️ Partial (gRPC API defined in proto, teleprompter integration exists, no standalone `learned_layer.go` file)

**Integration**: The learned layer is exposed via the `MemoryLayerService` gRPC API (`proto/loom/v1/memory.proto`):
- `GetLearnedLayer(agent_id, pattern_name)` - Retrieves optimized prompts and demonstrations
- `UpdateLearnedLayer(agent_id, optimized_prompts, demonstrations, source)` - Applies optimization results

The teleprompter package (`pkg/metaagent/teleprompter/`) implements the `AgentMemory` interface:
```go
// From pkg/metaagent/teleprompter/teleprompter.go
type AgentMemory interface {
    UpdateLearnedLayer(optimizedPrompts map[string]string,
        demonstrations []*loomv1.Demonstration) error
    GetLearnedLayer() (map[string]string, []*loomv1.Demonstration, error)
}
```

**Rationale**:
- **Persistent optimization**: Learning agent improvements not lost on session end
- **Versioning**: gRPC response includes `learned_version` for tracking
- **Per-session**: Different sessions can use different learned optimizations

**See**: [Learning Agent Architecture](learning-agent.md)


### Shared Memory (Large Data Storage & Agent Communication)

**Status**: ✅ Implemented

**Responsibilities**:
1. Tiered storage for large tool results outside context window
2. Zero-copy data sharing between agents in multi-agent workflows
3. Agent-private state isolation (character sheets, goals, internal context)

**Problem 1: Token Overflow**: Tool results can be massive:
- 10K-row SQL result = 1.3MB JSON = ~15,000 tokens (8% of 180K context)
- MCP filesystem listing = 29MB = ~35,000 tokens (19% of context)

**Problem 2: Agent Identity Confusion**: In multi-agent scenarios (5+ agents), agents using workflow-scoped shared memory inadvertently overwrite each other's private state (e.g., character sheets, personal goals).

**Solutions**:
1. **Large Data**: Store data in Shared Memory, pass only lightweight references in context
2. **Agent Isolation**: AGENT namespace with automatic key scoping prevents cross-agent access

**Architecture**:
```
┌──────────────────────────────────────────────────────────────────────────────┐
│                  Shared Memory Store                                         │
│                                                                              │
│  ┌────────────────────────────────────────────────────────────────────────┐  │
│  │      Namespace Layer (Automatic Key Scoping)       │                   │  │
│  │                                                    │                   │  │
│  │  Namespaces:                                       │                   │  │
│  │    - GLOBAL:   shared across all agents           │                   │  │
│  │    - WORKFLOW: scoped to workflow_id              │                   │  │
│  │    - SWARM:    scoped to swarm_id                 │                   │  │
│  │    - AGENT:    scoped to agent_id (isolated)      │                   │  │
│  │                                                    │                   │  │
│  │  AGENT namespace key transformation:               │                   │  │
│  │    user_key → "agent:{agent_id}:{user_key}"       │                   │  │
│  │    Example: "character_sheet" → "agent:player1:character_sheet"       │  │
│  └────────────────────────────────────────────────────────────────────────┘  │
│                        │                                                     │
│                        ▼                                                     │
│  ┌────────────────────────────────────────────────────────────────────────┐  │
│  │         Memory Tier (1GB default)                  │                   │  │
│  │                                                    │                   │  │
│  │  LRU Cache:                                        │                   │  │
│  │    - In-memory map[string][]byte (scoped keys)     │                   │  │
│  │    - Gzip compression (>1MB)                       │                   │  │
│  │    - SHA-256 checksums                             │                   │  │
│  │    - Reference counting (prevent eviction)         │                   │  │
│  │    - Thread-safe (RWMutex)                         │                   │  │
│  └────────────────────────────────────────────────────────────────────────┘  │
│                        │ overflow                                            │
│                        ▼                                                     │
│  ┌────────────────────────────────────────────────────────────────────────┐  │
│  │         Disk Tier (10GB default)                   │                   │  │
│  │                                                    │                   │  │
│  │  Filesystem Cache (DiskOverflowManager):            │                   │  │
│  │    - Files: {os.TempDir()}/loom/cache/{ref_id}    │                    │  │
│  │    - TTL-based cleanup (1 hour default)            │                   │  │
│  │    - Auto-promotion on access                      │                   │  │
│  │    - Atomic writes (temp + rename)                 │                   │  │
│  └────────────────────────────────────────────────────────────────────────┘  │
└──────────────────────────────────────────────────────────────────────────────┘
```

**DataReference Proto**:
```protobuf
message DataReference {
  string id = 1;                    // Unique identifier (ref_abc123)
  int64 size_bytes = 2;             // Original size (before compression)
  StorageLocation location = 3;     // MEMORY or DISK
  string checksum = 4;              // SHA-256 for integrity
  bool compressed = 5;              // Gzip compression flag
  string content_type = 6;          // MIME type (application/json, text/csv)
  map<string, string> metadata = 7; // Custom metadata
  int64 stored_at = 8;              // Unix timestamp
}
```

**Token Optimization**:
```
Before (inline):
  10K rows JSON = 1.3MB = ~15,000 tokens

After (reference):
  DataReference = ~50 tokens (99.67% reduction)
```

**Namespace Isolation**:

The AGENT namespace provides strict isolation for agent-private data:

```
Agent 1 writes:
  shared_memory_write(key="character_sheet", value="Eldrin the Elf", namespace="agent")
  → Storage key: "agent:player1:character_sheet"

Agent 2 writes:
  shared_memory_write(key="character_sheet", value="Luna the Human", namespace="agent")
  → Storage key: "agent:player2:character_sheet"

Agent 1 reads:
  shared_memory_read(key="character_sheet", namespace="agent")
  → Retrieves only "agent:player1:character_sheet" (Eldrin the Elf)

Agent 2 reads:
  shared_memory_read(key="character_sheet", namespace="agent")
  → Retrieves only "agent:player2:character_sheet" (Luna the Human)

Cross-agent access (blocked):
  Agent 1 cannot read "agent:player2:character_sheet"
  Agent 2 cannot read "agent:player1:character_sheet"
```

**Key Properties**:
- **Automatic scoping**: Storage layer automatically prefixes keys with `agent:{agent_id}:`
- **Clean API**: Agents use simple keys like "character_sheet", scoping is transparent
- **Complete isolation**: List, Get, Delete, Watch all filter by agent ID
- **Zero cross-agent leakage**: Agents cannot access other agents' AGENT namespace data

**Use Cases**:
- D&D character sheets (each player agent stores their own character)
- Agent-specific goals and strategies (private to each agent)
- Internal context that shouldn't be shared (private notes, internal state)
- Temporary computation results (agent-local caching)

**Large Tool Result Bounding**:

A tool result is bounded once, at arrival (`appendMessage`, `pkg/agent/agent.go`). Above the threshold it enters the conversation as its first bytes plus a tail that says how much was cut and names the result's `tool_use_id`, with which `query_tool_result` pages the whole of it this turn (registered by default; when it is suppressed, the tail says to narrow the call and re-run). The in-memory row, the stored row and the bytes the model is sent are the same, so a session reloaded from the store renders exactly what the producing session did. An in-loop fold keeps the last turns' words and removes their tool calls in memory, while the stored rows keep the calls and store their results folded; on reload, a call whose result is stored folded is removed from its row (`dropFoldedCalls`, `pkg/agent/memory.go`), so the reload sends what the live session sends. Only a call with no stored result (the process stopped before the result was written) is sent with the synthetic "did not complete" result, so the model can run it again. The one exception is a step whose results together do not fit the window the model is served with (`max_model_context_tokens` when set, else the model's listed window): the send is counted before it goes, a cheap byte count first and the tokenizer when that is over, and past that window less the output reservation the results are replaced by a note telling the model to call fewer tools at once, in memory and in the store. A provider refusal does the same.

Compile applies no size bound of its own and never rewrites a row: a tool row renders with the bytes it holds. Because no row is ever rewritten behind the prompt-cache breakpoint, a compiled prefix stays valid for the life of the session, and the fold is the only thing that invalidates it. The fold, not the threshold, is what controls context size.

**Large parameters**: the tool executor's shared-memory site applies to tool *inputs* (`handleLargeParameters`, `pkg/shuttle/executor.go`): a parameter strictly over the threshold is stored in the `SharedMemoryStore` as a `DataReference` and dereferenced transparently before the tool executes.

**Session partitioning**: `SharedMemoryStore.Store` records the owning session, and `Get`/`GetMetadata` resolve a handle only for a caller carrying that same session. The metadata/describe path is scoped like the read path — there is no unscoped way to learn about another session's stored data.

**Concurrency**:
- **RWMutex**: Protects memory tier map
- **Atomic file writes**: Temp file + rename for disk tier
- **Reference counting**: Prevents eviction of in-use data

**Performance**:
- Memory tier: <1ms read, <5ms write
- Disk tier: 5-15ms read, 10-30ms write
- Compression: ~3-5x for JSON/CSV, 1.5-2x for binary
- **AGENT namespace scoping**: <0.1ms overhead (string prefix operation)
- **AGENT namespace filtering** (List/Watch): O(n) where n = keys in namespace, negligible for <1000 keys


## Key Interactions

### Context Building

`GetMessagesForLLM` (`pkg/agent/segmented_memory.go`) compiles the message list that is dispatched to the provider. It is a fixed, four-part concatenation:

```
  [system]  ROM                       — if romContent != ""
  [system]  "Previous conversation summary: " + l2Summary
                                      — if l2Summary != ""
  [system]  "Retrieved conversation history (N messages):"
  […]       promotedContext           — both only if promotedContext is non-empty
  […]       l1Messages                — always, in order
```

These four parts are the whole context. Nothing else is injected per turn: everything an agent knows beyond ROM arrives as conversation. A skill's instructions, in particular, enter as ordinary messages when `manage_skills(load)` returns them, and from that point live in L1 and age like any other message — which is what makes a loaded skill subject to the same compaction as the rest of the turn.

**Order and why**: ROM first because it is the byte-stable prefix a provider can cache; L2 next because it is the compressed past; promoted swap context after it because it is older-but-recalled material that must not be mistaken for the live turn (hence its own labelling system message); L1 last so the newest turn sits closest to the model's generation point.

Kernel state does not appear here — see [Kernel Layer](#kernel-layer-session-context).

**Token accounting**: `updateTokenCount` counts what is actually dispatched — message text plus tool-call blocks — layered as ROM + kernel + L1 + L2 + promoted, with per-layer caches so a single `AddMessage` need not re-run tiktoken over untouched layers. The raw tool-result record attached to a message is kept for restore and telemetry, is never sent, and carries no token weight. The total is written to the budget with `Set`, not `Use`: an over-window count must report above 100% so the compaction trigger fires, where `Use` would reject it and leave usage reading zero.


### Adaptive Compression

```
Memory          Compressor      LLM (if available)
  │                 │               │
  ├─ Budget exceeds ▶│               │
  │  warning %      ├─ Identify     │
  │                 │  oldest N msgs│
  │                 │  (batch size) │
  │                 │               │
  │                 ├─ Summarize ───▶│
  │                 │◀─ Summary ────┤
  │                 │               │
  │                 ├─ Append       │
  │                 │  summary to L2│
  │                 │               │
  │◀─ Compressed ───┤               │
  │  (N msgs → L2)  │               │
  │                 │               │
```

**Compression Levels** (profile-dependent, balanced profile shown):
- **budget > 60% (warning)**: Compress warning batch (5 messages) to L2
- **budget > 75% (critical)**: Compress critical batch (7 messages) to L2
- **L2 > maxL2Tokens**: Evict L2 summary to swap storage (SQLite)

Each batch is clamped to the headroom above the recency floor (`len(l1Messages) - minL1Messages`), then pair-adjusted, so a batch never eats into the floor and never splits a tool group.


### Memory Eviction

```
Memory          L1 Cache        L2 Cache        Swap DB
  │                │               │              │                             
  ├─ Budget > W% ──▶│               │              │                            
  │                ├─ Select       │              │                             
  │                │  oldest N     │              │                             
  │                │  (FIFO)       │              │                             
  │                │               │              │                             
  │                ├─ Summarize ───▶│              │                            
  │                │  (LLM)        ├─ Append      │                             
  │                │               │  summary     │                             
  │                │               │              │                             
  │                ├─ Remove from  │              │                             
  │                │  L1           │              │                             
  │                │               │              │                             
  │                ├─ Archive ─────┼──────────────▶│                            
  │                │  (optional)   │              │                             
  │                │               │              │                             
```

**FIFO Eviction**:
1. Overall token budget usage exceeds the profile's warning threshold
2. Select oldest N messages (N = profile batch size, clamped to the headroom above `minL1Messages`, pair-adjusted, with the newest user message pinned out of the batch)
3. Summarize with the LLM compressor (if wired), otherwise heuristic extraction
4. Append summary to the cumulative L2 string
5. Remove messages from L1
6. If L2 exceeds maxL2Tokens (default 5000), snapshot the L2 summary to swap (SQLite `memory_snapshots` table) and clear L2


### Session Restore

Restoring a session rebuilds two things: the messages, and the runtime state those messages implied.

**Messages** are replayed through `ReplayMessages`, which bulk-loads the whole history into L1 and then runs a single compaction pass. Replaying through `AddMessage` instead would compact per message and could fire between an assistant `tool_use` and its not-yet-replayed `tool_result` — leaving an orphaned `tool_result` in L1 whose `tool_use` is already L2 prose, which the Anthropic/Bedrock API rejects.

**Runtime state** is re-fired from durable markers found in the replayed messages (`reFireOnRestore`), so a restored session advertises the same tools and reports the same active skills as a live one:

| Marker in the replayed message | Re-fired |
|---|---|
| `manage_skills` load result carrying a `{skill, …}` metadata marker | Re-activate the skill and re-register its tools. A blocked, approval-required load carries `activated=false` and never touched the active set, so it is not re-fired |
| Tool result naming `get_error_details` | Re-register `get_error_details` |
| A stored `DataReference`, or the offload summary text | Re-register `query_tool_result` |

Re-firing a skill load re-activates and re-registers only. It does not re-inject the skill body: the body is already in the replayed messages, at whatever position and compaction state it had reached.


**Calls and results after a fold.** The in-loop fold keeps a recent
assistant row for its words and stores its results folded. On reload,
`dropFoldedCalls` removes each call whose own result is stored folded. A result
is paired with its call by position (`pairToolResults`): it answers the first
unanswered call with its ID in the nearest preceding assistant row. Call IDs
are not unique: Gemini uses the function name as the ID, and Ollama before
v0.12.10 sends none (an empty ID pairs with an empty ID). A call with no stored
result is kept, and the compile answers it with the synthetic "did not
complete" result. In one call batch the compile counts results per ID, so each
of two calls with the same ID gets a result.

**A failed load.** When the store fails to load a session (an outage), the
session is served as an empty stand-in. No turn runs on it (`Chat` returns
`ErrSessionNotLoaded`), and no save writes it over the stored row. The turn
that holds the session lease loads it again (`Memory.ReloadPendingSession`).
With the execution log on, the lease row references the session row, so a new
session first seen during the outage has no row to take a lease on. Before the
lease, the turn creates that row (`ensurePendingSessionRow`) when the store now
answers that the session does not exist. The step asks with `SessionExists`
and does not load the session; the lease holder loads it once, afterwards. It
creates the row with `SessionRowCreator.CreateSessionIfAbsent` when the store
has it (SQLite and Postgres do), which never changes an existing row. Another
store is saved with `SaveSession`, which does write over a row, so the step
loads the session first on that path and saves nothing when the session
loads: a store whose `SessionExists` wrongly answers "no row" keeps its
stored session, and one warning line names the session. A store that cannot
answer is left alone, and the lease attempt reports the failure. The step
runs at every entry into the conversation loop (`holdSessionLease`), also
without the execution log; there the turn then loads the row it created.

**A failed first save.** A new session is saved when it is created, and that
save creates its row. When the save fails (a locked or unreachable database),
the session is cached with no row. The failure is logged at error level with
the session ID, and the session is marked (`rowPending`). It is a real
session, not a stand-in. The turn creates the row before it writes anything
else, in the same step as above (`ensurePendingSessionRow`), with or without
the execution log, and the mark is cleared when the row exists. The lease row
and the message rows both reference the session row:

- With the execution log on, the turn needs the row to take the lease. When
  the row cannot be created, the turn is refused.
- Without the execution log, the turn needs the row to store its messages.
  Before the step ran on this path, every message save of that turn failed on
  the foreign key with a warning, and the messages of the turn were never
  stored. When the row cannot be created, the turn still runs, one error line
  says that the messages of the turn will not be stored, and the save at the
  end of the turn (`Memory.PersistSession`) creates the row and clears the
  mark.

### The Automatic Fold: Its Switch and Its Notice

**Status**: ✅ Implemented (`pkg/agent/fold_switch_test.go`, `pkg/agent/inloop_fold_report_test.go`, `pkg/agent/inloop_fold_notice_test.go`, `pkg/server/stream_context_fold_test.go`)

loom folds on its own at three places of a turn, all in `pkg/agent/agent.go`:

1. **The in-loop fold** (`inloop_fold.go`). At the start mark G, the next call of `runConversationLoop` carries the fold ask and its reply becomes the summary. A reply that is not a usable summary (no JSON summary, or tool calls) is discarded and the fold is asked again once. After two such replies in a row (one failed round) the fold stays off for the rest of the turn (`memory_compression.max_failed_fold_rounds`, default 1, 0 = never; `SegmentedMemory.MaxFailedFoldRounds`, `fold.disarmed` span event). The next turn arms the fold again.
2. **The relief pass in the loop.** After a provider refuses a prompt as too long, one pass folds through the compressor (`SegmentedMemory.ReleasePressure`) and the prompt is sent once more. It runs whether or not the fold is disarmed.
3. **The relief pass of the synthesis send** that ends a turn at its budget (`synthesizeFinalResponse`), the same way.

A fourth fold is not automatic: a compaction the caller asks for (`CompactSession`, below). `Compact` and `ReleasePressure` are the only callers of `foldBoundedLocked`, which is the only caller of `foldLocked`.

**The switch.** `memory_compression.disable_auto_fold` (`Config.DisableAutoFold`, read by `Agent.autoFoldOff`) turns the three automatic folds off. The zero value keeps them on.

| Place | Switch off |
|---|---|
| Start mark | No fold arms, so no request carries the fold ask. `max_failed_fold_rounds` has no effect: no round can fail |
| Provider refusal in the loop | No relief pass and no resend. A step in flight is replaced with its note and sent once more; otherwise the turn ends with `context_exhausted`, with the estimate and the release mark in its payload (`SegmentedMemory.pressureFigures`) |
| Provider refusal at synthesis | No relief pass and no resend. The response is the budget message |

The step check (`fitStepToWindow`), `CompactSession` and the session load do not read the switch. A turn with the switch off has `fold.auto_disabled` on its `agent.conversation_loop` span, and a skipped relief pass adds the `turn.relief_skipped` event with `reason: auto_fold_disabled` and `at: loop` or `at: synthesis`.

A provider that cuts an over-long prompt and does not refuse it (Ollama, to `num_ctx`) triggers none of the rows above: the turn goes on with the oldest context cut and reports no error. The conversation loop therefore logs the first send of a turn whose estimate is above the usable window (`SegmentedMemory.overUsableWindow`), once per turn, at `Warn`, with `estimate_tokens` and `usable_window_tokens`, and adds the `fold.off_over_window` span event. The line is the smaller of the memory's usable window and the provider's prompt ceiling (`Agent.promptCeiling`, the figure the step check uses: `max_model_context_tokens`, else the model's listed window, less the reply reservation), so an agent that states only the served window is warned too. With neither figure right, nothing warns. The warning does not shorten anything.

`RegistryAgentConfig` reads the switch from the agent's proto config, not from the `CompressionProfile`: a registry agent with no session store builds no profile. An agent rebuilt by a hot reload has the new value.

**The notice.** The fold's reply is never stored, streamed or returned, so a host learns of a fold from two signals. `foldNotice` (`inloop_fold.go`) holds the turn's figures, and `foldNotice.announce` is the one place a committed fold is counted and announced.

- `Response.Metadata["auto_compaction"]` (`MetadataAutoCompaction`), set only on a turn in which a fold committed, so its presence means "the context was compacted". Seven entries:

  | Entry | Type | Meaning |
  |---|---|---|
  | `tokens_before` | `int` | The estimate when the first fold of the turn armed (before the relief pass, when that was the first) |
  | `tokens_after` | `int` | The estimate after the last fold of the turn |
  | `tokens_saved` | `int` | `tokens_before` less `tokens_after`, never below 0 |
  | `turns_folded` | `bool` | Always `true` |
  | `tool_results_stubbed` | `bool` | Always `false`: a fold stubs no tool result |
  | `folds_applied` | `int` | Folds that committed in the turn |
  | `folds_unusable` | `int` | Fold replies of the turn that were not a usable summary; each was a billed call |

  The first five are the keys the nightly-20261117 end-of-turn compaction set. The `fold.armed` and `fold.applied` span events carry the same estimates (`estimate_tokens`), and a relief pass that sheds adds `fold.relief_applied` (`before_tokens`, `estimate_tokens`). A turn that ends on an error returns no response, so it reports nothing here.
- One `ProgressEvent` with `Stage` `StageContextFold` for each committed fold, sent when it commits, on the turn's progress callback. `StreamWeave` sends it as `EXECUTION_STAGE_CONTEXT_FOLD`. A turn without a progress callback gets the metadata only.

| Path | Commits a fold | Counted in `folds_applied` | Sends the event |
|---|---|---|---|
| In-loop fold reply that is applied | Yes | Yes | Yes |
| In-loop fold reply that is unusable | No | No (counted in `folds_unusable`) | No |
| Failed-round cap (`max_failed_fold_rounds`) reached | No: it stops the fold arming for the turn | No | No |
| Relief pass in the loop that sheds | Yes (one pass counts once) | Yes | Yes |
| Relief pass of the synthesis send that sheds | Yes | Yes | Yes, with the synthesis stage's progress figure |
| Relief pass that sheds nothing | No | No | No |
| Requested compaction (`CompactSession`) | Yes, between turns | No: it is not part of a turn | No. It reports through `CompactResult` (`CompactSessionResponse`) and the `agent.compact_session` span |

A turn whose fold replies were all unusable, and in which no relief pass shed, has no key: the `fold.unusable` and `fold.disarmed` span events say what happened.

**What a fold call costs.** A fold call is a billed provider call with no row of its own. `Response.TurnUsage` and `Response.TurnLLMCalls` count it, applied or unusable. In the session's rows its cost rides on the next row the loop writes; when the fold call is the last loop pass before the turn budget, it rides on the synthesis row; when the turn ends on an error, it goes on the turn's last stored row (`billOnLastRow`).

### Manual Compaction and the Request-Size Log

The in-loop fold and the step check (`fitStepToWindow`) keep every send inside the provider's window during a turn; the section above describes the fold, its switch and what a turn reports of it. Two mechanisms sit beside them. Both are in `pkg/agent`.

**Request-size log.** Every provider call logs one `llm request: part sizes` line (`request_breakdown.go`). It gives byte-derived token figures for the system prompt, the summary (the user-role summary reminder row), tool schemas, history, tool calls, whole tool results, tool results bounded at arrival, skill bodies, other reminders and thinking blocks, next to the provider-reported prompt size. A result counts as bounded when it ends with a write-rule §4.1 tail (`pageableTailFormat`, or `truncationTailFormat` when the threshold is too small) whose first figure is the bytes in front of it. Sizes only, never content.

**Manual compaction** (`compact.go`): `Agent.CompactSession`, the `CompactSession` RPC and `loom sessions compact`. It runs between turns, under the session lease and the parked-tail guard. The turns older than the newest `keep_turns` (default 2) fold into the running summary through the relief fold (`foldBoundedLocked`, then `foldLocked`). No compressor input is larger than the usable window: when the older turns are larger, they fold in chunks, oldest first, each chunk on top of the summary the previous one wrote. The relief ladder (`ReleasePressure`) uses the same bound. A chunk that fails after an earlier one folded leaves the earlier chunks folded, and `turns_kept` is then the number of turns that stay verbatim. The summary is the same user-role `<system-reminder>` row that the in-loop fold writes. Its first line and its closing caveat are the registry prompts `memory.summary_row_heading` and `memory.summary_row_caveat` (`prompts/memory/compaction.yaml`), resolved when the memory's compressor is set (`SetCompressor`); the fold trigger and the request log recognise the row by the heading the memory sends. A compaction folds only: no tool result is stubbed, so the proto's `tool_results_stubbed` is always false (deprecated). `CompactResult` has no such field. The figures before and after are both the tokenizer's count of the compiled context (`compiledTokensLocked`), so they are comparable. A compaction never folds without a real summary (`foldRequireSummary`). With no compressor, or a failing one, it fails with `ErrSummaryUnavailable` (gRPC `UNAVAILABLE`) and history is unchanged. A store write that fails leaves history unchanged and fails with `ErrCompactionNotSaved` (`UNAVAILABLE`). A session the store cannot load yet (it is served as an empty stand-in after a failed load) is refused with `ErrSessionNotLoaded` (`UNAVAILABLE`); the turn that holds the session lease retries the load (`Memory.ReloadPendingSession`), and a stand-in is never saved over the stored row. A turn or another compaction in progress gives `ABORTED`; a pending human decision gives `FAILED_PRECONDITION`. An optional focus (at most 2000 bytes, else `INVALID_ARGUMENT`) goes to the compressor after the `memory.compaction_focus_preface` prompt. The call runs under an `agent.compact_session` span.

**Retired keys.** `behavior.preflight_fit` (a pre-flight guard with a narrower fallback view) and `behavior.auto_compact_percent` (end-of-turn compaction) are superseded by the in-loop fold and the step check. A file that sets either key loads with a warning that names the setting that does its job now, and the key has no effect. `AutoCompactLedger`, `NewAutoCompactLedger` and `WithAutoCompactLedger` are removed.


## Data Structures

### SegmentedMemory

**Definition** (`pkg/agent/segmented_memory.go`):
```go
type SegmentedMemory struct {
    // ROM Layer (never changes during session)
    romContent string // Static documentation content

    // Kernel Layer (changes per conversation)
    tools           []string             // Available tool names
    toolResults     []CachedToolResult   // Recent tool execution results
    schemaCache     map[string]string    // Cached schema discoveries
    schemaAccessLog map[string]time.Time // LRU tracking for schema cache
    maxSchemas      int                  // Maximum schemas to cache (default: 10)

    // L1 Cache (hot - recent messages)
    l1Messages []Message // Recent messages, verbatim, uncapped

    // L2 Cache (warm - summarized history)
    l2Summary string // Cumulative compressed summary of older conversation

    // Swap Layer (cold - database-backed long-term storage)
    sessionStore       SessionStorage // Database for persistent storage (optional)
    sessionID          string         // Session identifier for swap operations
    swapEnabled        bool           // Whether swap layer is configured
    maxL2Tokens        int            // Maximum tokens in L2 before eviction to swap (default: 5000)
    promotedContext    []Message      // Messages retrieved from swap and promoted to context

    // Token management
    tokenCounter    *TokenCounter  // tiktoken-based token counting
    tokenBudget     *TokenBudget   // Token budget accounting
    tokenCount      int            // Current total across all layers
    tokenCountDirty bool           // Whether a full recount is owed

    // Per-layer token caches (avoid re-running tiktoken over untouched layers)
    cachedROMTokens, cachedKernelTokens, cachedL1Tokens int
    cachedL2Tokens, cachedPromotedTokens                int
    kernelDirty, l1Dirty                                bool

    compressor      MemoryCompressor           // LLM-powered compression (optional)
    sharedMemory    *storage.SharedMemoryStore // For large tool results (optional)
    llmProvider     LLMProvider                // For reranking search results (optional)

    // Configuration
    maxL1Tokens        int                // Profile L1 token target; stats/logging only, gates nothing
    minL1Messages      int                // Recency floor: messages compaction will not go below
    maxToolResults     int                // Max tool results kept in kernel
    compressionProfile CompressionProfile // Profile-based compression behavior

    mu sync.RWMutex
}
```

**Invariants**:
```
Budget usage is the compaction control signal, not a hard ceiling:
∀ t: tokenBudget.usage(t) = tokens(ROM) + tokens(kernel) + tokens(L1)
                          + tokens(L2) + tokens(promoted)
  (recorded with Set, so it may read >100%; that is what fires compaction)

∀ m ∈ L1: m.Timestamp > ∀ m' ∈ L2: m'.Timestamp
  (L1 messages always newer than L2)

ROM immutable per session:
∀ t1, t2 ∈ [session_start, session_end]: ROM(t1) = ROM(t2)

Recency floor:
len(L1) ≥ minL1Messages after any compaction that found work to do

Tool groups atomic:
∀ group (assistant with N tool_use, its N tool_result) ∈ L1:
  all in L1 or all evicted

Active objective pinned:
the newest user message in L1 is never evicted
```


### SharedMemoryStore

**Definition** (`pkg/storage/shared_memory.go:63`):
```go
type SharedMemoryStore struct {
    mu                   sync.RWMutex
    data                 map[string]*SharedData   // In-memory LRU cache
    lruList              *list.List               // LRU ordering
    currentSize          int64                    // Current memory usage
    maxSize              int64                    // Memory tier limit (default 1GB)
    compressionThreshold int64                    // Gzip threshold (default 1MB)
    ttl                  time.Duration            // TTL for cleanup (default 1 hour)
    overflowHandler      OverflowHandler          // Disk tier (DiskOverflowManager)
    logger               *zap.Logger

    // Metrics (atomic)
    hits, misses, evictions, compressions atomic.Int64
}

type SharedData struct {
    ID          string
    Data        []byte
    Compressed  bool
    Size        int64
    Checksum    string     // SHA-256
    ContentType string
    Metadata    map[string]string
    StoredAt    time.Time
    AccessedAt  time.Time  // For LRU
    RefCount    int32      // Prevent eviction (atomic)
    lruElement  *list.Element
}
```

**Disk Overflow** (`pkg/storage/overflow_manager.go`):

The disk tier is implemented as a separate `DiskOverflowManager` that implements the `OverflowHandler` interface.
Default disk cache path: `{os.TempDir()}/loom/cache/`, max 10GB (`DefaultMaxDiskBytes`).


## Algorithms

### Token Budget Calculation

**Problem**: Accurately estimate token count to prevent context overflow.

**Solution**: Tiktoken-based `TokenCounter` singleton (`pkg/agent/token_counter.go`).

**Algorithm**: The `TokenCounter` uses the tiktoken library (cl100k_base encoding) to estimate token counts. It provides methods for counting string tokens and estimating message/tool-result tokens.

```go
// TokenCounter uses a fixed-size channel pool of tiktoken encoders so
// concurrent goroutines can count tokens without contending on a single
// mutex. Pool size is resolved once at startup from GOMAXPROCS (floored
// at 16), with LOOM_TOKEN_ENCODER_POOL_SIZE as an explicit override.
type TokenCounter struct {
    encoders chan *tiktoken.Tiktoken
    encoder  *tiktoken.Tiktoken
}

// updateTokenCount sums the per-layer caches, recounting only dirty layers.
// ROM is counted once at construction; kernel and L1 are recounted when their
// dirty flags are set; L2 and promoted are updated by whoever mutates them.
func (sm *SegmentedMemory) updateTokenCount() {
    if sm.kernelDirty {
        sm.recountKernel() // tools + tool results + schema cache
        sm.kernelDirty = false
    }
    if sm.l1Dirty {
        sm.cachedL1Tokens = sm.tokenCounter.EstimateMessagesTokens(sm.l1Messages)
        sm.l1Dirty = false
    }

    sm.tokenCount = sm.cachedROMTokens + sm.cachedKernelTokens +
        sm.cachedL1Tokens + sm.cachedL2Tokens + sm.cachedPromotedTokens

    // Set, not Use: an over-window count must report >100% so the compaction
    // trigger fires. Use would reject it and leave usage reading 0.
    sm.tokenBudget.Set(sm.tokenCount)
}
```

**What is counted**: what is dispatched to the provider — message text plus tool-call blocks, at 10 tokens of per-message overhead. The raw tool-result record hanging off a message (`Message.ToolResult`) is retained for restore and telemetry, is never sent, and is therefore not counted.

**Accuracy**: ±5% error margin (acceptable for budget management)

**Performance**: <1ms for 100 messages. Under concurrent load, throughput is
bounded by the encoder pool size — a caller whose goroutines exceed the pool
blocks on `<-encoders` until one is returned. On a 32 vCPU Xeon 8473C the
default pool (sized to GOMAXPROCS) sustained ~380k `CountTokens` ops/s at 32
concurrent goroutines; the previous hardcoded pool of 16 dropped to ~99k
ops/s at the same concurrency (measured 2026-04-23).

**Tuning**: `LOOM_TOKEN_ENCODER_POOL_SIZE` overrides the default when
GOMAXPROCS doesn't match the effective CPU quota (e.g. some older
cgroup-limited deploys on pre-Go 1.25 runtimes). Each additional encoder
costs ~45 KB of heap; the cl100k_base BPE rank map is shared across the
pool via tiktoken's internal `encodingMap` cache.


### Adaptive Compression Triggers

**Problem**: Gradual context degradation under token pressure, not sudden cutoff.

**Solution**: A single trigger — overall token budget usage above the profile's warning threshold — with the batch size scaling by how far past the threshold usage has gone. Compression runs inline during `AddMessage()` (not as a separate function), and once more in `ReplayMessages()` after a restore. Thresholds and batch sizes are configured per workload profile (see `CompressionProfile` in `pkg/agent/compression_profiles.go`).

**Algorithm**: See the code example in the [L1 Cache section](#l1-cache-recent-conversation) for the actual compression logic inside `AddMessage()`.

**Rationale**: Gradual degradation preserves more context longer than sudden truncation. Profile-based thresholds allow tuning for different workload types (data-intensive vs conversational).


### LRU Schema Cache

**Problem**: Backend schema queries expensive (50-100ms), frequently repeated.

**Solution**: Kernel-layer LRU cache with max 10 schemas.

**Algorithm**: The schema cache is built into `SegmentedMemory` using two maps (not a separate struct):

```go
// Part of SegmentedMemory (pkg/agent/segmented_memory.go)
schemaCache     map[string]string    // key → schema string
schemaAccessLog map[string]time.Time // key → last access time (LRU tracking)
maxSchemas      int                  // default: 10

func (sm *SegmentedMemory) CacheSchema(key, schema string) {
    sm.schemaCache[key] = schema
    sm.schemaAccessLog[key] = time.Now()

    if len(sm.schemaCache) > sm.maxSchemas {
        // Find and evict least recently used schema
        var lruKey string
        var lruTime time.Time
        for k, accessTime := range sm.schemaAccessLog {
            if accessTime.Before(lruTime) || lruKey == "" {
                lruKey = k
                lruTime = accessTime
            }
        }
        delete(sm.schemaCache, lruKey)
        delete(sm.schemaAccessLog, lruKey)
    }
}
```

**Complexity**:
- Get: O(1) (map lookup)
- Put: O(n) worst-case where n = maxSchemas (linear scan for LRU eviction, acceptable for n=10)
- Space: O(maxSchemas)

**Performance**: <1ms cache operations


## Design Trade-offs

### Decision 1: 5-Layer Segmented Memory vs. Alternatives

**Chosen**: ROM/Kernel/L1/L2/Swap (5 layers)

**Rationale**:
- **ROM**: Immutable knowledge (patterns, schema) never changes → hot-reload without session restart
- **Kernel**: Tool defs/schema cache stable → avoid repeated queries
- **L1**: Recent messages → coherence for chain-of-thought
- **L2**: Compressed history → long-term context without verbatim storage
- **Swap**: Long-term storage → unbounded conversation support (implemented)

**Alternatives Considered**:

1. **Full History (no eviction)**:
   - ✅ Perfect recall
   - ❌ Unbounded token growth → rejected for cost
   - ❌ Latency increases with history size

2. **Fixed Sliding Window (no L2)**:
   - ✅ Simple implementation
   - ❌ Loses all context beyond window → rejected for long conversations
   - ❌ Cannot maintain long-term goals

3. **External RAG Memory**:
   - ✅ Unbounded storage
   - ❌ Retrieval adds 100-500ms latency → rejected for real-time interaction
   - ❌ Relevance matching is hard (semantic drift)

4. **4 Layers Only (ROM/Kernel/L1/L2)**:
   - ✅ Simpler than 5 layers
   - ❌ No long-term storage for 100+ turn conversations → rejected
   - ❌ No support for "recall last week's discussion"

**Consequences**:
- ✅ Bounded token budget (predictable cost)
- ✅ Long-term context via L2 summaries
- ✅ Hot-reload support via ROM immutability
- ✅ Unbounded conversations via Swap (implemented)
- ❌ Lossy L2 compression (summaries drop detail)
- ❌ Implementation complexity (5 layers to manage)


### Decision 2: Adaptive Compression vs. Fixed Thresholds

**Chosen**: Profile-based adaptive compression (configurable thresholds per workload)

**Rationale**:
- **Gradual degradation**: Progressive compression preserves more context than sudden truncation
- **Responsive to pressure**: Compression intensity scales with token usage
- **Workload-aware**: Different profiles (data_intensive, balanced, conversational) tune thresholds appropriately
- **Tool pair preservation**: Prevents splitting atomic tool_use/tool_result pairs

**Alternatives**:
1. **Fixed threshold (e.g., always at 80%)**:
   - ✅ Simpler implementation
   - ❌ Either too aggressive (wastes tokens) or too late (sudden truncation)

2. **No compression (evict directly)**:
   - ✅ Simplest implementation
   - ❌ Loses all evicted context (no L2 summaries)

**Consequences**:
- ✅ Smooth token usage curve (no spikes)
- ✅ Preserves more conversation context
- ❌ Added complexity (two active batch sizes per profile, 3 workload profiles)
- ❌ Requires LLM calls for summarization (500-800ms latency), falls back to heuristic


### Decision 3: LLM Summarization vs. Heuristic Compression

**Chosen**: LLM summarization (primary), heuristic fallback

**Rationale**:
- **Semantic preservation**: LLM summarization preserves meaning, not just keywords
- **Context-aware**: Summarization considers conversation flow, not isolated messages
- **Compression ratio**: 5-10x typical (better than heuristics)

**Alternatives**:
1. **Heuristic only (keyword extraction, truncation)**:
   - ✅ Fast (<10ms)
   - ❌ Loses semantic meaning (just keywords)
   - ❌ Poor compression ratio (2-3x)

2. **Embedding-based retrieval (RAG)**:
   - ✅ Semantic search capability
   - ❌ Requires vector DB (added dependency)
   - ❌ Retrieval latency (100-500ms)

**Consequences**:
- ✅ High-quality summaries (>90% key fact retention)
- ✅ 5-10x compression ratio
- ❌ Summarization latency (500-800ms per eviction)
- ❌ Added LLM cost (~$0.001 per summarization, varies by provider)


### Decision 4: Shared Memory Tiered Storage vs. Context Inline

**Chosen**: Tiered storage (Memory → Disk) with reference-based access

**Rationale**:
- **Token savings**: 10K-row SQL result = 15K tokens inline, ~50 tokens as reference (99.67% reduction)
- **Prevents overflow**: Large tool results no longer cause context budget violations
- **Zero-copy sharing**: Multi-agent workflows pass data via references, not copies

**Alternatives**:
1. **Always inline (no shared memory)**:
   - ✅ Simple implementation
   - ❌ Large results overflow context window
   - ❌ Wastes tokens on repeated large data

2. **External storage only (S3, database)**:
   - ✅ Unbounded storage
   - ❌ Network latency (50-200ms)
   - ❌ External dependency

**Consequences**:
- ✅ 99%+ token savings for large results
- ✅ Fast local access (memory tier <1ms, disk tier 10-30ms)
- ✅ Supports multi-agent data sharing
- ❌ Added complexity (LRU eviction, TTL cleanup)
- ❌ Disk space usage (10GB default)


### Decision 5: AGENT Namespace with Automatic Key Scoping

**Chosen**: AGENT namespace with automatic key scoping at storage layer

**Rationale**:
- **Agent identity confusion**: In multi-agent scenarios (5+ agents), agents using WORKFLOW namespace inadvertently overwrite each other's private data
- **Clean API**: Agents use simple keys ("character_sheet"), scoping is transparent
- **Storage-level enforcement**: Isolation enforced at lowest layer, cannot be bypassed
- **Complete isolation**: All CRUD operations (Put, Get, Delete, List, Watch) enforce agent-based filtering

**Problem Scenario** (D&D Adventure):
```
5 player agents each call:
  shared_memory_write(key="character_sheet", value="...", namespace="workflow")

Result: All 5 agents overwrite each other's character sheets
Last writer wins → only 1 character sheet survives

Agent confusion: "I'm Eldrin the Elf, why is my character sheet showing Luna the Human?"
```

**Alternatives Considered**:

1. **Manual key prefixing (user responsibility)**:
   - Agent prompt: "Always prefix keys with your agent ID: shared_memory_write(key='{agent_id}:character_sheet', ...)"
   - ✅ No storage layer changes
   - ❌ Relies on LLM following instructions (unreliable)
   - ❌ Prompt pollution (adds complexity to every agent prompt)
   - ❌ Easy to forget or misuse
   - **Rejected**: Too error-prone for production use

2. **Separate storage per agent (agent-specific SharedMemoryStore instances)**:
   - Each agent gets its own SharedMemoryStore
   - ✅ Perfect isolation
   - ❌ Cannot share data between agents (breaks WORKFLOW/SWARM namespaces)
   - ❌ High memory overhead (N stores for N agents)
   - ❌ Complex coordination for shared data
   - **Rejected**: Breaks multi-agent collaboration use cases

3. **Access control lists (ACLs)**:
   - Store ACLs per key: "character_sheet" → allowed_agents=[agent1]
   - ✅ Fine-grained permissions
   - ❌ Complex API (agents must manage ACLs)
   - ❌ Storage overhead (ACL metadata per key)
   - ❌ Performance penalty (ACL checks on every operation)
   - **Rejected**: Over-engineered for the agent isolation use case

**Chosen Approach**: AGENT namespace with automatic key scoping
- ✅ Transparent to agents (simple API: `namespace="agent"`)
- ✅ Enforced at storage layer (cannot be bypassed)
- ✅ Minimal overhead (<0.1ms string prefix operation)
- ✅ Complete isolation (List, Watch, Get, Delete all filter by agent)
- ✅ Coexists with shared namespaces (GLOBAL, WORKFLOW, SWARM still work)
- ❌ Storage layer complexity (scoping logic, filtering)
- ❌ Not cross-agent readable (by design - this is the feature)

**Implementation Details**:

Automatic key scoping:
```go
func scopeKey(namespace SharedMemoryNamespace, agentID string, key string) string {
    if namespace == SHARED_MEMORY_NAMESPACE_AGENT {
        return fmt.Sprintf("agent:%s:%s", agentID, key)
    }
    return key
}
```

All operations use scoped keys:
- **Put**: `scopedKey := scopeKey(req.Namespace, req.AgentId, req.Key)` before storage
- **Get**: `scopedKey := scopeKey(req.Namespace, req.AgentId, req.Key)` for lookup
- **Delete**: Same scoping before deletion
- **List**: Filter returned keys by agent prefix, strip prefix from results
- **Watch**: Filter initial values and notifications by agent prefix

**Formal Properties**:

**Invariant 1: Agent Isolation**
```
∀ agent1, agent2, key:
  agent1 ≠ agent2 →
  Get(AGENT, agent1, key) ∩ Get(AGENT, agent2, key) = ∅
```

**Invariant 2: Key Scoping Bijection**
```
∀ agentID, key:
  scopeKey(AGENT, agentID, key) = "agent:{agentID}:{key}"

  List(AGENT, agentID) returns keys without "agent:{agentID}:" prefix
  (bijection between user-visible keys and storage keys)
```

**Invariant 3: Namespace Coexistence**
```
∀ namespace ∈ {GLOBAL, WORKFLOW, SWARM}:
  scopeKey(namespace, agentID, key) = key
  (non-AGENT namespaces unchanged)
```

**Performance Impact**:
- **Scoping overhead**: <0.1ms (string concatenation + format)
- **Filtering overhead** (List/Watch): O(n) where n = keys in namespace
- **Typical case**: <1ms for <1000 keys per namespace
- **Worst case**: ~10ms for 10,000 keys (rare)

**Security Properties**:
- **No cross-agent leakage**: Agent cannot craft keys to access other agents' data
- **Storage-level enforcement**: Scoping happens before storage, cannot bypass
- **Watch isolation**: Watchers only receive notifications for their own agent's keys
- **List isolation**: List never returns other agents' keys (even if storage contains them)

**Use Case**: D&D Adventure Multi-Agent Scenario

**Before AGENT namespace**:
```
5 player agents + 1 DM agent
Each player stores character_sheet in WORKFLOW namespace
→ All 5 players overwrite each other's character sheets
→ Agent identity confusion: "I'm player 1, why do I have player 5's character?"
```

**After AGENT namespace**:
```
5 player agents + 1 DM agent
Each player: shared_memory_write(key="character_sheet", value="...", namespace="agent")
→ Storage keys: "agent:player1:character_sheet", "agent:player2:character_sheet", ...
→ Perfect isolation: Each agent maintains its own character sheet
→ No cross-agent access: Player 1 cannot read player 2's character sheet
```

**Consequences**:
- ✅ Solves agent identity confusion in multi-agent scenarios
- ✅ Clean API (simple `namespace="agent"` parameter)
- ✅ Minimal performance overhead (<0.1ms)
- ✅ Complete isolation (all CRUD operations enforce filtering)
- ✅ Coexists with shared namespaces (WORKFLOW, SWARM still work for shared data)
- ❌ Storage layer complexity (scoping and filtering logic)
- ❌ Agents cannot share AGENT namespace data (by design)


## Constraints and Limitations

### Constraint 1: Total Token Budget

**Description**: ROM + Kernel + L1 + L2 + promoted is held near MaxContextTokens - ReservedOutputTokens by compaction. The budget is a control signal, not a hard gate: the count is recorded even when it exceeds the window, and exceeding the warning threshold is what fires compaction on the next `AddMessage`.

**Value**: 200K - 20K = 180K tokens typical (Claude Sonnet 4.5)

**Rationale**: LLM providers enforce context window limits

**Impact**: Long conversations must compress/evict old messages. A single message larger than the remaining headroom cannot be compacted away — the recency floor and tool-group atomicity both bound how much one pass can remove.

**Workaround**: Increase MaxContextTokens (if provider supports) or reduce ReservedOutputTokens (risk truncated outputs)


### Constraint 2: L2 Lossy Compression

**Description**: Summaries drop detail compared to verbatim messages

**Impact**: Agent may miss subtle context from early conversation. The compaction prompt bounds the loss deliberately — decisions with scope, open commitments and reload pointers survive; derivations and reproducible payloads do not.

**Workaround**: Raise the profile's warning threshold or pick the `conversational` profile (both compact later and less often), or recall full history from the Swap layer


### Constraint 3: Swap Retrieval is Agent-Initiated

**Description**: Swap layer is operational with BM25 + LLM reranking semantic search. However, retrieval is agent-initiated via the `conversation_memory` tool (not automatically triggered).

**Impact**: Agent must decide to use the `conversation_memory` tool to retrieve old context. It does not automatically retrieve relevant history.

**Workaround**: The `conversation_memory` tool supports three actions: `recall` (offset-based), `search` (semantic, with session scopes: current/agent/all), and `clear` (free token budget).

**Future**: Automatic context injection based on query relevance could reduce manual retrieval


### Constraint 4: Summarization Latency

**Description**: LLM summarization adds 500-800ms latency per eviction

**Impact**: Eviction blocks conversation turn (user waits)

**Workaround**: Use heuristic fallback (fast but lower quality) or pre-emptive summarization (async)


### Constraint 5: Shared Memory Disk Space

**Description**: Disk tier limited to MaxDiskBytes (10GB default)

**Impact**: Very large datasets may exceed disk cache

**Workaround**: Increase MaxDiskBytes or integrate with external storage (S3)


## Performance Characteristics

### Latency (P50/P99)

| Operation | P50 | P99 | Notes |
|-----------|-----|-----|-------|
| Session load | 12ms | 28ms | SQLite read + deserialization |
| Session persist | 3ms | 8ms | Serialization + SQLite write |
| Context build | 5ms | 12ms | Concatenate ROM + L2 + promoted + L1 + token count |
| Adaptive compression | 550ms | 850ms | LLM summarization (configured provider) |
| L1 eviction | 600ms | 900ms | Summarize + move to L2 |
| **L2 eviction to swap** | **3ms** | **10ms** | **SQLite write + tracing** |
| **Swap retrieval** | **12ms** | **28ms** | **SQLite query + deserialization** |
| **Context promotion** | **<1ms** | **2ms** | **Token budget check + append** |
| Schema cache hit | <1ms | <1ms | Map lookup |
| Schema cache miss | 65ms | 120ms | Backend query + cache insert |
| Shared mem write (memory) | <1ms | 5ms | In-memory map + compression |
| Shared mem write (disk) | 15ms | 35ms | Filesystem write + fsync |
| Shared mem read (memory) | <1ms | 2ms | Map lookup + decompression |
| Shared mem read (disk) | 8ms | 20ms | Filesystem read + promotion |

### Memory Usage (Per Session)

| Component | Size |
|-----------|------|
| ROM | ~5KB (system prompt + patterns + skill menu) |
| Kernel | ~2KB (tool defs + schema cache) |
| L1 | Uncapped; bounded in practice by the token budget — compaction starts once total usage passes the warning threshold, so L1 tends toward (window − ROM − kernel − L2 − promoted) |
| L2 | up to ~5KB (summaries, evicts to swap at maxL2Tokens) |
| Session struct | ~1KB (metadata) |

**Sizing implication**: per-session footprint is dominated by L1 and therefore by the configured context window, not by a fixed layer budget. A 180K-token window sustains an L1 approaching the low hundreds of KB of message text at steady state.

### Shared Memory Usage

| Tier | Size | Eviction |
|------|------|----------|
| Memory tier | 1GB default | LRU (evict to disk) |
| Disk tier | 10GB default | TTL (1 hour default) |


## Concurrency Model

### Memory Controller

**Model**: One goroutine per agent conversation

**Synchronization**: `sync.RWMutex` protects sessions map
- **Readers**: Concurrent reads (GetSession)
- **Writer**: Exclusive writes (CreateSession, Persist, Delete)

**Rationale**: Read-heavy workload (most operations fetch existing sessions), RWMutex optimizes for concurrent reads


### Shared Memory Store

**Model**: Shared singleton across all agents in multi-agent server

**Synchronization**:
- **Memory tier**: `sync.RWMutex` protects in-memory map
- **Disk tier**: Atomic file writes (temp + rename)
- **Reference counting**: Atomic increments/decrements

**Race Prevention**:
- All tests run with `-race` detector
- Zero race conditions (tested with `-race` detector)


### Adaptive Compression

**Model**: Single goroutine per session (compression triggered inline during turn)

**Blocking**: Compression blocks turn completion (user waits 500-800ms)

**Future Optimization**: Async pre-emptive compression (background goroutine monitors token budget, compresses proactively)


## Error Handling

### Strategy

1. **Fail Fast**: Memory errors propagate immediately (no silent data loss)
2. **Idempotent Persistence**: Session writes are idempotent (safe to retry)
3. **Fallback Compression**: If LLM summarization fails, use heuristic compression
4. **Graceful Degradation**: If Shared Memory full, fall back to inline data (log warning)

### Error Propagation

```
Summarization Error ───▶ Fallback to Heuristic ───▶ Continue Turn               
      │                       │                                                 
      ▼                       ▼
   Log Error              Degraded Quality (acceptable)


Shared Memory Full ───▶ Inline Data ───▶ Context Budget Warning                 
      │                    │                                                    
      ▼                    ▼
   Log Warning         Continue (may trigger compression)


Session Persist Failure ───▶ Retry (idempotent) ───▶ Return Error               
      │                           │                                             
      ▼                           ▼
   Log Error                 User Notified
```


## Security Considerations

### Threat Model

1. **Memory Injection**: Malicious user input manipulating system prompt
2. **Context Overflow**: Adversarial inputs causing memory exhaustion
3. **Data Exfiltration**: Shared memory access across sessions

### Mitigations

**Memory Injection**:
- ROM immutable per session (user input cannot modify)
- User messages isolated in separate Message struct (role: user)

**Context Overflow**:
- Token budget enforced (hard limit at MaxContextTokens)
- Adaptive compression prevents gradual overflow
- Shared Memory tier limits (1GB memory, 10GB disk)

**Data Exfiltration**:
- Every store is partitioned by session: `SharedMemoryStore` records the owning session at `Store` and validates it on `Get`; `SQLResultStore` partitions rows by the session id on the context and resolves an id only within that partition
- The metadata/describe path is scoped identically to the read path, so a handle from another session cannot even be characterized
- Error records are held per session by `ErrorStore` and surfaced only through the session's own `get_error_details`
- SHA-256 checksums detect tampering

**Stored message text**:
- A message row holds the reply's text, its tool calls, its tool results and the thinking text of the reply (`thinking_content`). All four are stored as they were produced: nothing is redacted on write, so a session reads back as it ran
- The thinking text has the readers of its message and no others: it is a column of the same row, read by the same queries, and on Postgres under the same row policy (`messages_user_isolation`)
- It has the lifetime of its message: it is removed when the row is, and no separate retention applies to it
- It is never sent back to a provider
- Redaction applies where text leaves the store's readers for a tracer: the thinking text in `llm.thinking` and `turn.llm_response` is redacted before any tracer sees it, as the reply's preview is


## Related Work

### Memory Architectures

1. **MemGPT** (Berkeley): Virtual context management
   - **Similar**: Tiered memory (main/archival), eviction policy
   - **Loom differs**: ROM/Kernel split for hot-reload, adaptive compression, Shared Memory for large data

2. **LangChain ConversationBufferMemory**: Simple sliding window
   - **Similar**: Recent message retention
   - **Loom differs**: L2 summarization for long-term context, 5-layer hierarchy

3. **Google Gemini Long Context**: 1M token context window
   - **Similar**: Reduces need for aggressive eviction
   - **Loom differs**: Works with 200K context models, cost-optimized via compression

### Compression Techniques

1. **LongLLMLingua** (Microsoft): Prompt compression via information theory
   - **Similar**: Token reduction via compression
   - **Loom differs**: Semantic summarization (LLM) vs. syntactic compression, online vs. offline

2. **Anthropic Prompt Caching**: Cache common prompt prefixes
   - **Similar**: Reduce repeated token sending
   - **Loom differs**: ROM immutability enables caching, L1/L2 handle conversation uniqueness


## References

1. Packer, C., et al. (2023). *MemGPT: Towards LLMs as Operating Systems*. arXiv:2310.08560.

2. Jiang, H., et al. (2023). *LongLLMLingua: Accelerating and Enhancing LLMs in Long Context Scenarios via Prompt Compression*. arXiv:2310.06201.

3. Anthropic (2024). *Prompt Caching Documentation*. https://docs.anthropic.com/claude/docs/prompt-caching

4. Shinn, N., et al. (2023). *Reflexion: Language Agents with Verbal Reinforcement Learning*. arXiv:2303.11366.


## Graph Memory (Cross-Session Knowledge)

In addition to the 5-layer segmented memory (which manages within-session context), Loom provides **Graph Memory** -- a salience-driven, graph-backed episodic memory system for persistent, cross-session knowledge.

Graph memory operates alongside the segmented memory system. While segmented memory manages the LLM context window for a single conversation, graph memory persists knowledge across sessions as a directed graph of entities, relationships, and immutable memory records.

**Key Differences from Segmented Memory**:

| Property | Segmented Memory | Graph Memory |
|----------|-----------------|--------------|
| Scope | Single session | Cross-session (persistent) |
| Structure | Linear message history | Graph (entities + edges + memories) |
| Mutability | Messages evicted/compressed | Memories immutable; entities mutable |
| Retrieval | Chronological (L1/L2/Swap) | Salience-ranked + FTS search |
| Budget | Manages full context window | Consumes ~20% of context budget (default) |

**Integration**: Graph memory context is recalled once per turn and sent as a `<system-reminder>` user message pinned after the turn's user message for every LLM call of that turn (`SegmentedMemory.PinTurnNotes`, so a later call never removes what an earlier one sent before the model's thinking); it is never stored in the session. It is not a system message: providers such as Anthropic move system messages into the request's `system` field ahead of the conversation, where a note that changes every turn would make every cache breakpoint miss. The token budget for graph memory injection is configurable (default 20% of context window via `DefaultGraphMemoryConfig()`).

See [Graph Memory Architecture](graph-memory.md) for the full design.


## Further Reading

### Architecture Deep Dives

- [Graph Memory Architecture](graph-memory.md) - Cross-session salience-driven knowledge graph
- [Agent System Architecture](agent-system-design.md) - Conversation loop and session persistence
- [Loom System Architecture](loom-system-architecture.md) - Overall system design
- [Learning Agent Architecture](learning-agent.md) - Learned layer integration
- [Communication System Architecture](communication-system-design.md) - Shared Memory integration

### Reference Documentation

- [Agent Configuration Reference](/docs/reference/agent-configuration.md) - Memory configuration options

### Guides

- [Getting Started](/docs/guides/quickstart.md) - Quick start guide
- [Memory Management Guide](/docs/guides/memory-management.md) - Memory management
