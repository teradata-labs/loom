
# SQLite Best Practices Reference

**Version**: v1.3.0

Best practices for SQLite usage in Loom - session storage, HITL persistence, reference storage, and performance optimization.


## Table of Contents

- [Quick Reference](#quick-reference)
- [Overview](#overview)
- [Multi-Tenancy Limitations](#multi-tenancy-limitations)
- [Prerequisites](#prerequisites)
- [Use Cases](#use-cases)
- [Session Storage](#session-storage)
- [HITL Request Storage](#hitl-request-storage)
- [Reference Storage](#reference-storage)
- [PRAGMA Configuration](#pragma-configuration)
- [Schema Design](#schema-design)
- [Performance Optimization](#performance-optimization)
- [Concurrency Management](#concurrency-management)
- [Backup Strategies](#backup-strategies)
- [Maintenance](#maintenance)
- [Monitoring](#monitoring)
- [Troubleshooting](#troubleshooting)
- [Best Practices](#best-practices)
- [Error Codes](#error-codes)
- [See Also](#see-also)


## Quick Reference

### Common PRAGMAs

| PRAGMA | Default | Recommended | Purpose |
|--------|---------|-------------|---------|
| `journal_mode` | `DELETE` | `WAL` | Write-ahead logging for concurrency |
| `foreign_keys` | `OFF` | `ON` | Enforce referential integrity |
| `synchronous` | `FULL` | `NORMAL` | Balance safety and performance |
| `cache_size` | `2000` | `10000` | In-memory page cache (pages) |
| `busy_timeout` | `0` | `5000` | Wait time for locks (ms) |
| `temp_store` | `DEFAULT` | `MEMORY` | Store temporary tables in RAM |
| `mmap_size` | `0` | `268435456` | Memory-mapped I/O (256MB) |

All of these except `journal_mode` are **per-connection** settings, so on a
pooled `*sql.DB` they must be set in the DSN — see
[Essential PRAGMAs](#essential-pragmas).

### Loom Storage Implementations

| Storage Type | Package | Database File | Purpose |
|--------------|---------|---------------|---------|
| Session Store | `pkg/agent` | `loom.db` | Conversation history, messages, tool executions, artifacts |
| HITL Store | `pkg/shuttle` | `hitl.db` | Human-in-the-loop approval requests |
| Reference Store | `pkg/communication` | configurable | Large content reference counting |

### File Paths

```bash
# Default storage locations
$LOOM_DATA_DIR/
├── loom.db             # Agent sessions, messages, artifacts (SessionStore)
├── loom.db-wal         # WAL file (auto-created)
├── loom.db-shm         # Shared memory (auto-created)
├── hitl.db             # HITL requests (SQLiteHumanRequestStore)
├── agents.db           # Agent registry (Registry)
└── tools.db            # Tool registry
```

**Note**: The default session database path is `$LOOM_DATA_DIR/loom.db` (from `pkg/storage.GetDefaultLoomDBPath()`). This can be overridden via the `sqlite.path` storage configuration field.


## Overview

Loom uses **SQLite** for persistent storage of agent sessions, human-in-the-loop requests, and large content references. SQLite provides:

- **Zero-configuration**: Embedded database, no server process
- **ACID compliance**: Transactional integrity
- **Cross-platform**: Works on Linux, macOS, Windows
- **High performance**: ~10x faster than file I/O for structured data
- **Concurrency**: WAL mode enables concurrent readers + single writer

**Implementation**:
- `pkg/agent/session_store.go` (~1600 lines) - Session persistence (includes FTS5, artifacts, cross-session memory)
- `pkg/shuttle/human_store_sqlite.go` (~520 lines) - HITL persistence
- `pkg/communication/sqlite_store.go` (~370 lines) - Reference storage

**Available Since**: v0.7.0


## Multi-Tenancy Limitations

SQLite operates in **single-tenant mode only**. This is by design, not a bug.

### What This Means

When Loom runs with a SQLite storage backend:

1. **No user isolation**: All sessions share a single `"default-user"` identity regardless of the `x-user-id` gRPC metadata header.
2. **No Row Level Security (RLS)**: SQLite does not support RLS. All data is accessible to all callers.
3. **`require_user_id` is ignored**: Even if `require_user_id` is set to `true` in configuration, the SQLite backend forces it to `false`. A warning is logged at startup: `"SQLite backend does not support user ID requirement; require_user_id ignored"`.
4. **All sessions visible to all users**: Any caller can list, read, and modify any session.
5. **Graph memory and lessons are per user only when callers send a user ID**: the SQLite graph-memory store scopes every row and query to the request's user ID, so callers that send `x-user-id` keep their entities, memories and lessons apart (two users can each have an entity named `mom`). Callers that send none all share `default-user`, and a lesson mined in one of their sessions is recalled, as verified guidance, in the others' sessions of the same agent; it can quote that user's SQL, table names or values. The header is not authenticated on SQLite. An agent with `share_lessons_across_users` shares its lessons among all its users whether or not they send an ID. With `fleet_lesson_sharing` on, a lesson reaches every agent on the server as well. A deployment that starts sending user IDs after running without them can give the older memory to one person with `looms graph-memory adopt --to <user>`. On PostgreSQL the store applies the same scope in addition to row-level security.

### When to Use SQLite

- Single-user local development
- Single-tenant deployments where all users share data
- Prototyping and testing
- Embedded single-process applications

### When to Use PostgreSQL Instead

- Multi-tenant deployments requiring per-user data isolation
- Environments where `x-user-id` header-based identity is needed
- Compliance scenarios requiring audit trails per user
- Production deployments serving multiple users concurrently

PostgreSQL supports Row Level Security (RLS) with `SET LOCAL` session variables, providing per-user data isolation at the database level. See the PostgreSQL storage documentation for configuration details.

### Implementation Details

The SQLite single-tenant behavior is enforced in `cmd/looms/cmd_serve.go` at the user ID interceptor configuration. When the storage backend is not PostgreSQL:

```go
userIDCfg.RequireUserID = false
userIDCfg.DefaultUserID = "default-user"
```

This means the `UserIDUnaryInterceptor` and `UserIDStreamInterceptor` will inject `"default-user"` into every request's context, and the storage layer will use this single identity for all operations.

**Available Since**: v1.1.0 (PostgreSQL multi-tenant support)


## Prerequisites

### System Requirements

- **SQLite Version**: 3.8.0+ (Loom requires 3.24+ for UPSERT support)
- **Go Driver (CGO)**: `github.com/mutecomm/go-sqlcipher/v4` - provides SQLCipher encryption support
- **Go Driver (no CGO)**: `modernc.org/sqlite` - pure Go, no CGO required (no encryption)
- **Driver abstraction**: `internal/sqlitedriver` - build-tag-based driver selection
- **Disk Space**: 100MB minimum (sessions grow ~1MB per 1000 messages)
- **File System**: POSIX-compliant (ext4, APFS, NTFS)

### Verification

```bash
# Check SQLite version
sqlite3 --version

# Expected: 3.24.0 or later
```

**Note**: Loom supports both CGO and non-CGO builds. With CGO, `go-sqlcipher` provides optional database encryption via SQLCipher. Without CGO, `modernc.org/sqlite` is used automatically (pure Go, no encryption support).


## Use Cases

### 1. Session Persistence

**Purpose**: Store agent conversations with full message history, tool executions, and cost tracking.

**Use When**:
- Users need to resume conversations across restarts
- Cost tracking requires historical data
- Audit trails for compliance
- Multi-turn conversations exceed memory limits

**Implementation**: `pkg/agent/session_store.go`


### 2. HITL Request Storage

**Purpose**: Persist human-in-the-loop approval requests with priority, timeout, and response tracking.

**Use When**:
- Sensitive operations require human approval
- Audit trail for approved/rejected actions
- Querying pending requests across sessions
- Compliance requires approval history

**Implementation**: `pkg/shuttle/human_store_sqlite.go`


### 3. Reference Storage

**Purpose**: Store large content (documents, images, query results) with reference counting and garbage collection.

**Use When**:
- LLM context exceeds token limits (>200k tokens)
- Documents shared across multiple messages
- Automatic cleanup of unused references
- Cost optimization (avoid re-sending large content)

**Implementation**: `pkg/communication/sqlite_store.go`


## Session Storage

### Schema

**File**: `loom.db` (default: `$LOOM_DATA_DIR/loom.db`)

```sql
-- Sessions table
CREATE TABLE sessions (
    id TEXT PRIMARY KEY,                 -- Session identifier (sess_abc123)
    name TEXT,                           -- Human-readable session name (optional)
    agent_id TEXT,                       -- Owning agent ID (for cross-session memory)
    parent_session_id TEXT,              -- Links sub-agent sessions to coordinator
    context_json TEXT,                   -- Session context (user, goals)
    created_at INTEGER NOT NULL,         -- Unix timestamp
    updated_at INTEGER NOT NULL,         -- Unix timestamp
    total_cost_usd REAL DEFAULT 0,       -- Cumulative cost
    total_tokens INTEGER DEFAULT 0,      -- Cumulative tokens
    FOREIGN KEY (parent_session_id) REFERENCES sessions(id) ON DELETE SET NULL
);

-- Messages table
CREATE TABLE messages (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    session_id TEXT NOT NULL,            -- Foreign key to sessions
    role TEXT NOT NULL,                  -- user | assistant | tool
    content TEXT,                        -- Message content
    tool_calls_json TEXT,                -- Tool calls (if assistant role)
    tool_use_id TEXT,                    -- Tool use ID (if tool role)
    tool_result_json TEXT,               -- Tool result (if tool role)
    session_context TEXT DEFAULT 'direct', -- direct | coordinator | shared
    agent_id TEXT,                       -- Which agent created this message
    timestamp INTEGER NOT NULL,          -- Unix timestamp
    token_count INTEGER DEFAULT 0,       -- Tokens in this message
    cost_usd REAL DEFAULT 0,             -- Cost of this message
    FOREIGN KEY (session_id) REFERENCES sessions(id) ON DELETE CASCADE
);

-- Tool executions table
CREATE TABLE tool_executions (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    session_id TEXT NOT NULL,
    tool_name TEXT NOT NULL,
    input_json TEXT,                     -- Tool input parameters
    result_json TEXT,                    -- Tool result
    error TEXT,                          -- Error message (if failed)
    execution_time_ms INTEGER,           -- Execution duration
    timestamp INTEGER NOT NULL,
    FOREIGN KEY (session_id) REFERENCES sessions(id) ON DELETE CASCADE
);

-- Memory snapshots table (L2 summary archival)
CREATE TABLE memory_snapshots (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    session_id TEXT NOT NULL,
    snapshot_type TEXT NOT NULL,
    content TEXT NOT NULL,
    token_count INTEGER DEFAULT 0,
    created_at INTEGER NOT NULL,
    FOREIGN KEY (session_id) REFERENCES sessions(id) ON DELETE CASCADE
);

-- FTS5 virtual table for semantic search (BM25 ranking)
CREATE VIRTUAL TABLE messages_fts5 USING fts5(
    message_id UNINDEXED,
    session_id UNINDEXED,
    role UNINDEXED,
    content,
    timestamp UNINDEXED,
    tokenize='porter unicode61'
);

-- Artifacts table (user-provided and agent-generated files)
CREATE TABLE artifacts (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    path TEXT NOT NULL,
    source TEXT NOT NULL,
    source_agent_id TEXT,
    purpose TEXT,
    content_type TEXT NOT NULL,
    size_bytes INTEGER NOT NULL,
    checksum TEXT NOT NULL,
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,
    last_accessed_at INTEGER,
    access_count INTEGER DEFAULT 0,
    tags TEXT,
    metadata_json TEXT,
    deleted_at INTEGER,
    session_id TEXT,
    FOREIGN KEY (session_id) REFERENCES sessions(id) ON DELETE CASCADE
);

-- Indexes
CREATE INDEX idx_messages_session ON messages(session_id);
CREATE INDEX idx_tool_executions_session ON tool_executions(session_id);
CREATE INDEX idx_sessions_updated ON sessions(updated_at);
CREATE INDEX idx_snapshots_session ON memory_snapshots(session_id, created_at);
CREATE INDEX idx_sessions_agent ON sessions(agent_id);
CREATE INDEX idx_sessions_parent ON sessions(parent_session_id);
CREATE INDEX idx_messages_context ON messages(session_context);
CREATE INDEX idx_messages_agent ON messages(agent_id);
CREATE INDEX idx_artifacts_name ON artifacts(name);
CREATE INDEX idx_artifacts_source ON artifacts(source);
CREATE INDEX idx_artifacts_content_type ON artifacts(content_type);
CREATE INDEX idx_artifacts_created ON artifacts(created_at DESC);
CREATE INDEX idx_artifacts_deleted ON artifacts(deleted_at);
CREATE INDEX idx_artifacts_session ON artifacts(session_id);
```

**Note**: The schema also includes FTS5 sync triggers (insert/update/delete) and an artifacts FTS5 virtual table. The `-tags fts5` build tag is required for FTS5 support.

**Message search index** (✅ Implemented): each `messages_fts5` row is keyed by the id of its message (`rowid = messages.id`). The update and delete triggers find the row with `WHERE rowid = OLD.id`, a primary-key lookup, and the update trigger runs only for `id`, `session_id`, `role`, `content` and `timestamp`. The trigger definitions are in `docs/architecture/memory-systems.md`.

**One-time rebuild at the first start after an upgrade**: a database written by a build before this change has triggers that delete by `message_id` and index rows with other rowids. The session store upgrades the index when it opens the database; there is no storage migration for it. Every command that opens the storage backend does the upgrade, for example `looms serve` and `looms workflow run`. `looms upgrade` opens it too and makes no backup for it: with no pending migration it reports that the database is up to date and stops before its backup step, and with a pending migration it makes its backup after the rebuild. `looms upgrade --backup-only` and `looms upgrade --dry-run` do not open the session store. Run `--backup-only` first for a copy of the database from before the rebuild. Run `--dry-run` to see if a rebuild is due (below). What an operator must know before the first start:

- **How long.** The store replaces the triggers and rebuilds the index from `messages` in one transaction, then prints `Message search index rebuilt once, keyed by message id (N messages, T)` to stderr. Measured on an Apple M4 Pro: 3.0 s for 40,000 messages of about 1 KB each. Only that size was measured; the time grows with the number and the size of the messages.
- **The write lock.** The store holds the write lock of the database file for the whole rebuild. Other processes that write to the same file wait, and a writer that has waited for its busy timeout (5 s) fails with `database is locked`. Start the new build while no other process writes to the file.
- **No setting and no progress.** No setting postpones or skips the rebuild. The start prints nothing until the rebuild is done.
- **If it fails** (the disk is full, or another process holds the write lock for more than 5 s): the earlier triggers and index stay, the server starts, and it logs `message search index upgrade failed` (also `WARNING: message search index upgrade failed (non-fatal): ...` on stderr). Search works. Folds and other updates and deletes of messages stay slow in a large database. The next start tries again.
- **Search results.** A search finds the same messages after the rebuild. Hits with equal scores can come back in a different order, and a search with a limit can return a different one of several equally scored messages. This applies to every database in which a message was updated (a fold, a task attribution, a tool-result rewrite) before the rebuild; the cause is in `docs/architecture/memory-systems.md`.
- **Later starts** read three rows of `sqlite_master` and do not rebuild.
- **A database that only the migrator opens** (`loom decision replay` on a file that no build with the keyed index has opened) keeps the earlier triggers until a session store opens it.

**`looms upgrade --dry-run` changes nothing** (✅ Implemented): the dry run does not build the stores. It opens the database file read-only (SQLite `mode=ro`, with the key of an encrypted database), reads the applied migration versions and the three index triggers, and prints what an upgrade would do. When the database still has the earlier triggers and holds messages it prints:

```
The message search index will be rebuilt once on the next upgrade or server start (N messages).
The rebuild holds the write lock of the database file. See docs/reference/sqlite-guidance.md.
```

- **No lock wait.** The dry run takes no write lock. It runs while a server has the database open, also while another process holds the write lock.
- **No new database.** When the file does not exist, the dry run says so, lists every migration as pending and creates nothing.
- **Files beside the database.** For a database in WAL mode SQLite creates the `-wal` (empty) and `-shm` files for the read when no process has the database open, as it does for every reader. The database file is not written. The next process that opens the database uses these files.
- **What it does not list.** The other schema statements the stores run when they open a database (`CREATE ... IF NOT EXISTS`, columns added to the tables of an earlier build).

### Usage

```go
import (
    "github.com/teradata-labs/loom/pkg/agent"
    "github.com/teradata-labs/loom/pkg/observability"
)

// Create session store
tracer := observability.NewNoOpTracer()
store, err := agent.NewSessionStore("loom.db", tracer)
if err != nil {
    log.Fatalf("Failed to create session store: %v", err)
}
defer store.Close()

// Save session
session := &agent.Session{
    ID:        "sess_abc123",
    Context:   map[string]interface{}{"user": "john"},
    CreatedAt: time.Now(),
    UpdatedAt: time.Now(),
}
err = store.SaveSession(ctx, session)

// Load session
session, err := store.LoadSession(ctx, "sess_abc123")

// Save message
msg := agent.Message{
    Role:      "user",
    Content:   "Show sales by region",
    Timestamp: time.Now(),
}
err = store.SaveMessage(ctx, "sess_abc123", msg)

// Load messages
messages, err := store.LoadMessages(ctx, "sess_abc123")

// Get statistics
stats, err := store.GetStats(ctx)
fmt.Printf("Sessions: %d, Messages: %d, Cost: $%.2f\n",
    stats.SessionCount, stats.MessageCount, stats.TotalCostUSD)
```

**Expected Output**:
```
Sessions: 42, Messages: 1,234, Cost: $12.45
```


### Performance Characteristics

| Operation | Latency (P50) | Latency (P99) | Notes |
|-----------|---------------|---------------|-------|
| `SaveSession` | 5ms | 15ms | Upsert with WAL |
| `LoadSession` | 8ms | 20ms | Includes message load |
| `SaveMessage` | 3ms | 10ms | Insert only |
| `LoadMessages` | 10ms | 30ms | 100 messages |
| `DeleteSession` | 15ms | 40ms | CASCADE delete |

**Scaling**: Tested with 10,000 sessions, 1M messages, <100ms load time per session.


## HITL Request Storage

### Schema

**File**: `hitl.db`

```sql
CREATE TABLE human_requests (
    id TEXT PRIMARY KEY,                 -- Request identifier
    agent_id TEXT NOT NULL,              -- Requesting agent
    session_id TEXT NOT NULL,            -- Session context
    question TEXT NOT NULL,              -- Approval question
    context_json TEXT,                   -- Additional context
    request_type TEXT NOT NULL,          -- approval | decision | input | review
    priority TEXT NOT NULL,              -- low | normal | high | critical
    timeout_ms INTEGER NOT NULL,         -- Timeout duration
    created_at INTEGER NOT NULL,         -- Unix timestamp (ms)
    expires_at INTEGER NOT NULL,         -- Unix timestamp (ms)
    status TEXT NOT NULL,                -- pending | approved | rejected | timeout | responded
    response TEXT,                       -- User response
    response_data_json TEXT,             -- Structured response data
    responded_at INTEGER,                -- Response timestamp (ms)
    responded_by TEXT                    -- User identifier
);

-- Indexes
CREATE INDEX idx_human_requests_status ON human_requests(status);
CREATE INDEX idx_human_requests_session ON human_requests(session_id);
CREATE INDEX idx_human_requests_agent ON human_requests(agent_id);
CREATE INDEX idx_human_requests_priority ON human_requests(priority);
CREATE INDEX idx_human_requests_created ON human_requests(created_at);
CREATE INDEX idx_human_requests_expires ON human_requests(expires_at);
```

### Usage

```go
import "github.com/teradata-labs/loom/pkg/shuttle"

// Create HITL store
config := shuttle.SQLiteConfig{
    Path:   "hitl.db",
    Tracer: tracer,
}
store, err := shuttle.NewSQLiteHumanRequestStore(config)
if err != nil {
    log.Fatalf("Failed to create HITL store: %v", err)
}
defer store.Close()

// Store request
req := &shuttle.HumanRequest{
    ID:          "req_xyz789",
    AgentID:     "sql-agent",
    SessionID:   "sess_abc123",
    Question:    "Approve DELETE query?",
    RequestType: "approval",
    Priority:    "high",
    Timeout:     5 * time.Minute,
    Status:      "pending",
    CreatedAt:   time.Now(),
    ExpiresAt:   time.Now().Add(5 * time.Minute),
}
err = store.Store(ctx, req)

// List pending requests
requests, err := store.ListPending(ctx)

// Respond to request
err = store.RespondToRequest(ctx, "req_xyz789", "approved", "yes", "john", nil)

// List by session
requests, err := store.ListBySession(ctx, "sess_abc123")
```


## Reference Storage

### Schema

**File**: User-specified path (e.g., `references.db`)

```sql
CREATE TABLE reference_store (
    id TEXT PRIMARY KEY,                 -- SHA-256 hash of content
    type INTEGER NOT NULL,               -- content | image | tool_result
    store INTEGER NOT NULL,              -- REFERENCE_STORE_SQLITE
    data BLOB NOT NULL,                  -- Stored content
    ref_count INTEGER NOT NULL DEFAULT 1, -- Reference count
    created_at INTEGER NOT NULL,         -- Unix timestamp
    expires_at INTEGER NOT NULL DEFAULT 0, -- Expiration (0 = never)
    size_bytes INTEGER NOT NULL          -- Content size
);

-- Indexes
CREATE INDEX idx_expires_at ON reference_store(expires_at);
CREATE INDEX idx_ref_count ON reference_store(ref_count);
```

### Usage

```go
import (
    "github.com/teradata-labs/loom/pkg/communication"
    loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
)

// Create reference store with garbage collection
store, err := communication.NewSQLiteStore("references.db", 5*time.Minute)
if err != nil {
    log.Fatalf("Failed to create reference store: %v", err)
}
defer store.Close()

// Store content
data := []byte("Large document content...")
opts := communication.StoreOptions{
    Type: loomv1.ReferenceType_REFERENCE_TYPE_CONTENT,
    TTL:  3600, // 1 hour expiration
}
ref, err := store.Store(ctx, data, opts)

// Resolve reference
data, err := store.Resolve(ctx, ref)

// Retain reference (increment ref_count)
err = store.Retain(ctx, ref.Id)

// Release reference (decrement ref_count, GC if 0)
err = store.Release(ctx, ref.Id)

// Get statistics
stats, err := store.Stats(ctx)
fmt.Printf("Active refs: %d, Size: %d bytes\n",
    stats.ActiveRefs, stats.CurrentBytes)
```

**Garbage Collection**: Runs every 5 minutes (configurable), removes:
- References with `ref_count <= 0`
- References with `expires_at < now()`


## PRAGMA Configuration

### Essential PRAGMAs

**Set them in the DSN at open time, not with `db.Exec` afterwards.**

`busy_timeout`, `foreign_keys` and the SQLCipher `key` are *per-connection*
settings. A `*sql.DB` is a connection pool, so `db.Exec("PRAGMA busy_timeout
= 5000")` configures only the one connection that happens to run the
statement; every other connection the pool opens keeps the driver default.
That defect cost a 512-agent fleet run 291 lost conversation rows and ~27,000
dropped trace writes before it was fixed (#366).

`internal/sqlitedriver.DSN` renders these into the DSN so the driver applies
them as each connection is opened, in whichever parameter syntax the active
driver uses (mattn-style under CGO, `_pragma=` under modernc):

```go
import "github.com/teradata-labs/loom/internal/sqlitedriver"

db, err := sql.Open("sqlite3", sqlitedriver.DSN(path, sqlitedriver.Options{
    BusyTimeoutMS: 5000,
    WAL:           true,
    ForeignKeys:   true,
}))
if err != nil {
    return err
}
```

`journal_mode` is the exception: it is a persistent, database-level setting
stored in the file header, so a single post-open
`db.Exec("PRAGMA journal_mode=WAL")` also works. `SessionStore` still does it
that way because `OpenDB()` is shared with callers whose databases must not
be converted to WAL; everywhere else it rides in the DSN.

**What each store sets** (verified against the code):

| Store | WAL | `busy_timeout` | `foreign_keys` |
|---|---|---|---|
| `SessionStore` (`pkg/agent/session_store.go`) | post-open Exec | DSN (via `OpenDB`) | DSN (via `OpenDB`) |
| `SQLiteHumanRequestStore` (`pkg/shuttle/human_store_sqlite.go`) | DSN | DSN | DSN |
| Artifact store (`pkg/artifacts/store.go`) | DSN | DSN | DSN |
| Observability trace store (`pkg/observability/storage/sqlite.go`) | DSN | DSN | not set |

**Encrypted databases** (SQLCipher, CGO builds only) have the same problem in
a louder form: an unkeyed connection to an encrypted database fails outright
with `file is not a database`. Use `sqlitedriver.EncryptedDSN(path, key,
opts)`, which carries the key in the DSN so every pooled connection is keyed.
`OpenDB()` in `pkg/agent/db_config.go` does this for you.


### Performance PRAGMAs

**Recommended for deployed environments**:

```sql
-- Increase cache size (default: 2000 pages = ~8MB)
PRAGMA cache_size = 10000;  -- 40MB cache

-- Memory-mapped I/O (faster reads)
PRAGMA mmap_size = 268435456;  -- 256MB

-- Busy timeout (wait for locks)
PRAGMA busy_timeout = 5000;  -- 5 seconds

-- Synchronous mode (balance safety/speed)
PRAGMA synchronous = NORMAL;  -- Not FULL (too slow) or OFF (unsafe)

-- Temporary tables in memory
PRAGMA temp_store = MEMORY;

-- Automatic index creation
PRAGMA automatic_index = ON;
```

**Apply at startup**:

These are all per-connection settings, so on a pooled `*sql.DB` they belong in
the DSN for the same reason `busy_timeout` does — a `db.Exec` loop reaches one
connection only. `sqlitedriver.Options` covers `busy_timeout` (plus
`journal_mode` and `foreign_keys`); add DSN parameters for the rest, or pin
the pool to a single connection if you must Exec them:

```go
db, err := sql.Open("sqlite3", sqlitedriver.DSN(path, sqlitedriver.Options{
    BusyTimeoutMS: 5000,
    WAL:           true,
    ForeignKeys:   true,
})+"&_pragma=cache_size(10000)&_pragma=synchronous(NORMAL)&_pragma=temp_store(MEMORY)")
```

Note that the parameter syntax above is modernc's; the CGO driver
(go-sqlcipher) uses mattn-style keys such as `_cache_size=10000`. That
difference is exactly why the shared options go through
`sqlitedriver.Options`, which renders whichever syntax the active build needs.


### Query Current Settings

```go
func checkPragmas(db *sql.DB) error {
    pragmas := []string{
        "journal_mode",
        "foreign_keys",
        "synchronous",
        "cache_size",
        "busy_timeout",
        "mmap_size",
    }

    for _, pragma := range pragmas {
        var value string
        query := fmt.Sprintf("PRAGMA %s", pragma)
        err := db.QueryRow(query).Scan(&value)
        if err != nil {
            return err
        }
        fmt.Printf("%s: %s\n", pragma, value)
    }

    return nil
}
```

**Expected Output**:
```
journal_mode: wal
foreign_keys: 1
synchronous: 1
cache_size: 10000
busy_timeout: 5000
mmap_size: 268435456
```


## Schema Design

### Best Practices

#### 1. Use Appropriate Primary Keys

```sql
-- Good: Natural key (session ID from application)
CREATE TABLE sessions (
    id TEXT PRIMARY KEY,  -- sess_abc123
    ...
);

-- Good: Auto-increment for temporal data
CREATE TABLE messages (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    session_id TEXT NOT NULL,
    ...
);

-- Avoid: UUIDs as PRIMARY KEY (poor locality, bloated indexes)
-- Use TEXT with application-generated IDs instead
```


#### 2. Create Indexes for Query Patterns

```sql
-- Query: Load all messages for a session
CREATE INDEX idx_messages_session ON messages(session_id);

-- Query: Find pending HITL requests
CREATE INDEX idx_human_requests_status ON human_requests(status);

-- Query: Find sessions by update time (for listing recent)
CREATE INDEX idx_sessions_updated ON sessions(updated_at);

-- Composite index for multi-column queries
CREATE INDEX idx_messages_session_timestamp
    ON messages(session_id, timestamp);
```

**Verification**:
```sql
EXPLAIN QUERY PLAN
SELECT * FROM messages WHERE session_id = 'sess_abc123';

-- Expected: SEARCH TABLE messages USING INDEX idx_messages_session
```


#### 3. Use Foreign Keys for Integrity

```sql
CREATE TABLE messages (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    session_id TEXT NOT NULL,
    ...,
    FOREIGN KEY (session_id)
        REFERENCES sessions(id)
        ON DELETE CASCADE
);
```

**Requires**: `PRAGMA foreign_keys=ON` at database open.

**Benefits**:
- Automatic CASCADE delete (messages deleted when session deleted)
- Prevents orphaned records
- Database-level integrity (not application-level)


#### 4. Store JSON for Flexible Data

```sql
-- Store nested structures as JSON
CREATE TABLE sessions (
    id TEXT PRIMARY KEY,
    context_json TEXT,  -- {"user": "john", "goals": [...]}
    ...
);

-- Store tool calls as JSON array
CREATE TABLE messages (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    tool_calls_json TEXT,  -- [{"name": "query", "input": {...}}]
    ...
);
```

**Access JSON fields** (SQLite 3.38+):
```sql
-- Extract JSON field
SELECT json_extract(context_json, '$.user') AS user
FROM sessions
WHERE id = 'sess_abc123';

-- Filter by JSON field
SELECT * FROM sessions
WHERE json_extract(context_json, '$.user') = 'john';

-- Note: JSON queries are slower than indexed columns
```


#### 5. Use INTEGER for Timestamps

```sql
-- Store Unix timestamps (seconds or milliseconds)
CREATE TABLE sessions (
    created_at INTEGER NOT NULL,  -- Unix seconds
    updated_at INTEGER NOT NULL,  -- Unix seconds
    ...
);

-- Go code
createdAt := time.Now().Unix()  // Seconds
createdAtMs := time.Now().UnixMilli()  // Milliseconds

// Load timestamp
t := time.Unix(createdAt, 0)
tMs := time.UnixMilli(createdAtMs)
```

**Why not TEXT?** Integers are smaller (8 bytes vs 20+ bytes), faster to compare, and index-friendly.


## Performance Optimization

### 1. Batch Inserts with Transactions

**Problem**: Individual inserts are slow (disk sync per insert).

**Solution**: Wrap multiple inserts in a transaction.

```go
// Bad: Individual inserts (100 inserts = 100 disk syncs)
for _, msg := range messages {
    store.SaveMessage(ctx, sessionID, msg)  // Slow!
}

// Good: Batch in transaction (100 inserts = 1 disk sync)
tx, err := db.BeginTx(ctx, nil)
if err != nil {
    return err
}
defer tx.Rollback()  // Rollback on error

for _, msg := range messages {
    _, err := tx.ExecContext(ctx,
        "INSERT INTO messages (session_id, role, content, timestamp) VALUES (?, ?, ?, ?)",
        sessionID, msg.Role, msg.Content, msg.Timestamp.Unix())
    if err != nil {
        return err
    }
}

err = tx.Commit()  // Single disk sync
if err != nil {
    return err
}
```

**Performance**: 100x faster for bulk inserts (5000 inserts/sec → 500,000 inserts/sec).


### 2. Use Prepared Statements

```go
// Bad: Repeated query parsing
for _, msg := range messages {
    db.ExecContext(ctx, "INSERT INTO messages (...) VALUES (?, ?, ?)", msg...)
}

// Good: Prepare once, execute many times
stmt, err := db.PrepareContext(ctx,
    "INSERT INTO messages (session_id, role, content, timestamp) VALUES (?, ?, ?, ?)")
if err != nil {
    return err
}
defer stmt.Close()

for _, msg := range messages {
    _, err := stmt.ExecContext(ctx, sessionID, msg.Role, msg.Content, msg.Timestamp.Unix())
    if err != nil {
        return err
    }
}
```

**Performance**: 30% faster for repeated inserts.


### 3. Optimize Queries with EXPLAIN

```sql
-- Check query plan
EXPLAIN QUERY PLAN
SELECT * FROM messages
WHERE session_id = 'sess_abc123'
ORDER BY timestamp DESC
LIMIT 100;

-- Expected plan (using index)
SEARCH TABLE messages USING INDEX idx_messages_session (session_id=?)
USE TEMP B-TREE FOR ORDER BY

-- Bad plan (full table scan)
SCAN TABLE messages
```

**Fix**: Create composite index for common query patterns.

```sql
-- Optimize: session + timestamp queries
CREATE INDEX idx_messages_session_timestamp
    ON messages(session_id, timestamp DESC);
```


### 4. Limit Result Sets

```sql
-- Bad: Load all messages (unbounded memory)
SELECT * FROM messages WHERE session_id = ?;

-- Good: Paginate with LIMIT and OFFSET
SELECT * FROM messages
WHERE session_id = ?
ORDER BY timestamp DESC
LIMIT 100 OFFSET 0;

-- Better: Use cursor-based pagination (faster than OFFSET)
SELECT * FROM messages
WHERE session_id = ?
AND timestamp < ?  -- Last seen timestamp
ORDER BY timestamp DESC
LIMIT 100;
```

**Implementation**:
```go
func LoadMessagesPaginated(ctx context.Context, sessionID string, lastTimestamp time.Time, limit int) ([]Message, error) {
    query := `
        SELECT role, content, timestamp
        FROM messages
        WHERE session_id = ? AND timestamp < ?
        ORDER BY timestamp DESC
        LIMIT ?
    `
    rows, err := db.QueryContext(ctx, query, sessionID, lastTimestamp.Unix(), limit)
    // ... scan rows
}
```


### 5. Vacuum Regularly

**Problem**: Deleted records leave empty pages (fragmentation).

**Solution**: Run `VACUUM` periodically to reclaim space.

```go
// Manual vacuum (blocks writes)
_, err := db.ExecContext(ctx, "VACUUM")

// Incremental vacuum (less blocking)
_, err := db.ExecContext(ctx, "PRAGMA incremental_vacuum(1000)")  // Pages
```

**When to vacuum**:
- After bulk deletes (e.g., delete old sessions)
- When file size exceeds expected size by >30%
- During maintenance window (low traffic)

**Check fragmentation**:
```sql
PRAGMA page_count;
PRAGMA freelist_count;
-- fragmentation_ratio = freelist_count / page_count
```


## Concurrency Management

### WAL Mode (Write-Ahead Logging)

**Enabled by default in all Loom storage implementations**.

```go
_, err := db.Exec("PRAGMA journal_mode=WAL")
```

**Benefits**:
- **Concurrent reads**: Multiple readers + 1 writer simultaneously
- **Faster writes**: Append-only writes (no random seeks)
- **Crash-safe**: WAL file ensures durability

**Files created**:
- `loom.db-wal` - Write-ahead log
- `loom.db-shm` - Shared memory for coordination

**Checkpointing**: WAL merged into main database periodically.

```go
// Manual checkpoint (optional, automatic by default)
_, err := db.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
```


### Busy Timeout

**Problem**: Writer blocks when another transaction is active.

**Solution**: Wait for the lock with `PRAGMA busy_timeout`, set in the DSN so
every pooled connection gets it (see [Essential PRAGMAs](#essential-pragmas) —
a `db.Exec` sets it on one connection only).

```go
// Wait up to 5 seconds for the lock, on every connection the pool opens
db, err := sql.Open("sqlite3", sqlitedriver.DSN(path, sqlitedriver.Options{
    BusyTimeoutMS: 5000,
}))
```

**Without timeout**: `database is locked` error immediately.

**With timeout**: Retry automatically for 5 seconds before failing.


### Thread Safety

**All Loom storage implementations are thread-safe**:

```go
type SessionStore struct {
    db           *sql.DB
    mu           sync.RWMutex  // Protects concurrent access
    tracer       observability.Tracer
    cleanupHooks []SessionCleanupHook
}

func (s *SessionStore) SaveSession(ctx context.Context, session *Session) error {
    s.mu.Lock()
    defer s.mu.Unlock()
    // ... database operations
}

func (s *SessionStore) LoadSession(ctx context.Context, sessionID string) (*Session, error) {
    s.mu.RLock()
    defer s.mu.RUnlock()
    // ... database operations
}
```

**Pattern**:
- **Write operations**: `mu.Lock()` (exclusive)
- **Read operations**: `mu.RLock()` (shared)
- **Database transactions**: Additional SQLite-level locking


## Backup Strategies

### 1. Online Backup (Hot Backup)

**Using SQLite Backup API**:

```go
import "database/sql"

func BackupDatabase(srcPath, dstPath string) error {
    src, err := sql.Open("sqlite3", srcPath)
    if err != nil {
        return err
    }
    defer src.Close()

    dst, err := sql.Open("sqlite3", dstPath)
    if err != nil {
        return err
    }
    defer dst.Close()

    // Use backup API (not a raw file copy!)
    // Note: The backup API requires driver-specific extensions.
    // With go-sqlcipher (CGO), backup is available via the C API.
    // With modernc.org/sqlite (pure Go), use VACUUM INTO as an alternative.

    return nil
}
```

**Advantages**:
- No downtime
- Consistent snapshot
- Safe during writes


### 2. Filesystem Backup (Cold Backup)

**Copy database files** (requires database closed or WAL checkpoint):

```bash
# Stop the Loom server process (e.g., Ctrl+C or kill the process)

# Copy database files
cp $LOOM_DATA_DIR/loom.db $LOOM_DATA_DIR/backups/loom-2025-12-11.db
cp $LOOM_DATA_DIR/hitl.db $LOOM_DATA_DIR/backups/hitl-2025-12-11.db

# Restart Loom
looms serve
```

**⚠️ Warning**: Do not copy `.db-wal` and `.db-shm` files. They are transient.


### 3. Export to SQL

```bash
# Export schema and data to SQL
sqlite3 loom.db .dump > loom-backup.sql

# Restore from SQL
sqlite3 restored.db < loom-backup.sql
```

**Advantages**:
- Human-readable
- Version control friendly
- Cross-platform

**Disadvantages**:
- Large file size
- Slower restore


### 4. Automated Backup Script

```bash
#!/bin/bash
# backup-loom.sh

BACKUP_DIR=$LOOM_DATA_DIR/backups
TIMESTAMP=$(date +%Y%m%d-%H%M%S)

mkdir -p $BACKUP_DIR

# Checkpoint WAL (merge into main database)
sqlite3 $LOOM_DATA_DIR/loom.db "PRAGMA wal_checkpoint(TRUNCATE)"

# Copy databases
cp $LOOM_DATA_DIR/loom.db $BACKUP_DIR/loom-$TIMESTAMP.db
cp $LOOM_DATA_DIR/hitl.db $BACKUP_DIR/hitl-$TIMESTAMP.db

# Delete backups older than 7 days
find $BACKUP_DIR -name "*.db" -mtime +7 -delete

echo "Backup completed: $TIMESTAMP"
```

**Cron job** (daily at 2 AM):
```bash
0 2 * * * /path/to/backup-loom.sh
```


## Maintenance

### 1. Database Integrity Check

```go
func CheckIntegrity(db *sql.DB) error {
    var result string
    err := db.QueryRow("PRAGMA integrity_check").Scan(&result)
    if err != nil {
        return err
    }

    if result != "ok" {
        return fmt.Errorf("integrity check failed: %s", result)
    }

    return nil
}
```

**Run periodically** (weekly):
```bash
sqlite3 loom.db "PRAGMA integrity_check"
# Expected: ok
```


### 2. Analyze Statistics

**Update query planner statistics**:

```sql
ANALYZE;
```

**Run after**:
- Bulk inserts
- Schema changes
- Index creation

**Effect**: Improves query optimization (query planner uses accurate statistics).


### 3. Reindex

**Rebuild all indexes**:

```sql
REINDEX;
```

**Run after**:
- Index corruption (rare)
- Collation changes
- Database recovered from backup


### 4. Monitor Database Size

```go
func GetDatabaseSize(path string) (int64, error) {
    info, err := os.Stat(path)
    if err != nil {
        return 0, err
    }
    return info.Size(), nil
}

func main() {
    size, _ := GetDatabaseSize("loom.db")
    fmt.Printf("Database size: %.2f MB\n", float64(size)/(1024*1024))
}
```

**Expected growth**:
- Sessions: ~1KB per session
- Messages: ~500 bytes per message
- References: Size of stored content


## Monitoring

### Database Statistics

```go
func MonitorDatabase(store *agent.SessionStore) {
    ctx := context.Background()
    stats, err := store.GetStats(ctx)
    if err != nil {
        log.Printf("Failed to get stats: %v", err)
        return
    }

    log.Printf("Sessions: %d", stats.SessionCount)
    log.Printf("Messages: %d", stats.MessageCount)
    log.Printf("Tool executions: %d", stats.ToolExecutionCount)
    log.Printf("Total cost: $%.2f", stats.TotalCostUSD)
    log.Printf("Total tokens: %d", stats.TotalTokens)
}
```


### Connection Pool Metrics

```go
func MonitorConnectionPool(db *sql.DB) {
    stats := db.Stats()

    log.Printf("Open connections: %d", stats.OpenConnections)
    log.Printf("In use: %d", stats.InUse)
    log.Printf("Idle: %d", stats.Idle)
    log.Printf("Wait count: %d", stats.WaitCount)
    log.Printf("Wait duration: %s", stats.WaitDuration)
    log.Printf("Max idle closed: %d", stats.MaxIdleClosed)
    log.Printf("Max lifetime closed: %d", stats.MaxLifetimeClosed)
}

// Configure connection pool
db.SetMaxOpenConns(25)
db.SetMaxIdleConns(10)
db.SetConnMaxLifetime(5 * time.Minute)
```


### Query Performance

```go
import "time"

func measureQuery(db *sql.DB, query string, args ...interface{}) time.Duration {
    start := time.Now()
    _, err := db.ExecContext(context.Background(), query, args...)
    duration := time.Since(start)

    if err != nil {
        log.Printf("Query failed: %v", err)
    }

    log.Printf("Query duration: %s", duration)
    return duration
}
```


## Troubleshooting

### Issue: "database is locked"

**Symptoms**:
- `database is locked` error during writes
- High contention on writes

**Causes**:
1. Multiple writers (SQLite only supports 1 writer at a time)
2. Long-running transactions
3. WAL mode not enabled

**Resolution**:
```go
// 1 + 2. Enable WAL and a busy timeout on EVERY pooled connection.
//        (Both are already set this way by Loom's stores.)
db, err := sql.Open("sqlite3", sqlitedriver.DSN(path, sqlitedriver.Options{
    BusyTimeoutMS: 5000,
    WAL:           true,
}))

// 3. Keep transactions short
tx, _ := db.Begin()
// ... quick operations only
tx.Commit()  // Commit ASAP

// 4. Reduce connection pool size (avoid contention)
db.SetMaxOpenConns(1)  // Single writer
```


### Issue: Slow Queries

**Symptoms**:
- Queries take >100ms
- High CPU usage

**Diagnosis**:
```sql
-- Check query plan
EXPLAIN QUERY PLAN
SELECT * FROM messages WHERE session_id = ?;

-- Look for "SCAN TABLE" (bad, full table scan)
-- Want "SEARCH TABLE ... USING INDEX" (good)
```

**Resolution**:
```sql
-- Create missing indexes
CREATE INDEX idx_messages_session ON messages(session_id);

-- Analyze query planner statistics
ANALYZE;

-- Check if index is used
EXPLAIN QUERY PLAN SELECT ...;
```


### Issue: Database File Growing Large

**Symptoms**:
- Database file exceeds expected size
- Disk space running out

**Causes**:
1. No cleanup of old sessions
2. Fragmentation from deletes
3. Large content in reference storage

**Resolution**:
```bash
# 1. Delete old sessions
sqlite3 loom.db "DELETE FROM sessions WHERE updated_at < strftime('%s', 'now', '-30 days')"

# 2. Vacuum to reclaim space
sqlite3 loom.db "VACUUM"

# 3. Check fragmentation
sqlite3 loom.db "PRAGMA page_count; PRAGMA freelist_count;"

# 4. Monitor reference storage garbage collection
# (automatic in reference store every 5 minutes)
```


### Issue: WAL File Growing Large

**Symptoms**:
- `.db-wal` file exceeds database file size
- Slow reads

**Causes**:
- No checkpoint for long time
- Long-running transactions

**Resolution**:
```go
// Manual checkpoint
db.Exec("PRAGMA wal_checkpoint(TRUNCATE)")

// Check WAL size
info, _ := os.Stat("loom.db-wal")
fmt.Printf("WAL size: %d bytes\n", info.Size())

// Configure auto-checkpoint threshold
db.Exec("PRAGMA wal_autocheckpoint = 1000")  // Pages
```


### Issue: Foreign Key Violations

**Symptoms**:
- `FOREIGN KEY constraint failed` error
- Orphaned records

**Cause**:
- Foreign keys not enabled

**Resolution**:
```go
// Enable at database open (required!)
db.Exec("PRAGMA foreign_keys=ON")

// Verify enabled
var fk int
db.QueryRow("PRAGMA foreign_keys").Scan(&fk)
if fk != 1 {
    log.Fatal("Foreign keys not enabled!")
}
```


## Best Practices

### 1. Always Enable WAL Mode

```go
// REQUIRED: Enable WAL at database open
db, err := sql.Open("sqlite3", sqlitedriver.DSN(path, sqlitedriver.Options{
    WAL: true,
}))
if err != nil {
    return err
}
```

**Why**: Readers never block the writer, so a long-running read cannot starve
writes. Without it, every writer takes an EXCLUSIVE lock on the whole file:
issue #370 measured ~1,486 dropped trace writes in a single fleet run from
exactly that.


### 2. Enable Foreign Keys

```go
// REQUIRED: Enable foreign keys at database open — in the DSN, because
// PRAGMA foreign_keys is per-connection and defaults to OFF.
db, err := sql.Open("sqlite3", sqlitedriver.DSN(path, sqlitedriver.Options{
    ForeignKeys: true,
}))
```

**Why**: Prevents orphaned records, ensures referential integrity.


### 3. Use Transactions for Batch Operations

```go
// Bad: 1000 individual inserts
for i := 0; i < 1000; i++ {
    db.Exec("INSERT INTO messages (...) VALUES (...)")
}

// Good: 1 transaction with 1000 inserts
tx, _ := db.Begin()
for i := 0; i < 1000; i++ {
    tx.Exec("INSERT INTO messages (...) VALUES (...)")
}
tx.Commit()
```

**Why**: 100x faster (1 disk sync instead of 1000).


### 4. Create Indexes for Query Patterns

```sql
-- Index foreign keys (for JOINs)
CREATE INDEX idx_messages_session ON messages(session_id);

-- Index query filters
CREATE INDEX idx_human_requests_status ON human_requests(status);

-- Composite indexes for common queries
CREATE INDEX idx_messages_session_timestamp
    ON messages(session_id, timestamp DESC);
```

**Why**: 1000x faster queries (index seek vs full table scan).


### 5. Set Busy Timeout

```go
db, err := sql.Open("sqlite3", sqlitedriver.DSN(path, sqlitedriver.Options{
    BusyTimeoutMS: 5000,
}))
```

**Why**: Automatic retry on lock contention instead of immediate error — and
in the DSN, so it applies to every connection the pool opens rather than the
one that ran a `db.Exec`.


### 6. Configure Connection Pool

```go
db.SetMaxOpenConns(25)    // Limit concurrent connections
db.SetMaxIdleConns(10)    // Keep 10 idle connections
db.SetConnMaxLifetime(5 * time.Minute)  // Recycle connections
```

**Why**: Prevents resource exhaustion, ensures connection freshness.


### 7. Checkpoint WAL Periodically

```go
// Manual checkpoint (during low traffic)
db.Exec("PRAGMA wal_checkpoint(TRUNCATE)")

// Or configure auto-checkpoint
db.Exec("PRAGMA wal_autocheckpoint = 1000")  // Every 1000 pages
```

**Why**: Prevents `.db-wal` file from growing too large.


### 8. Run Integrity Check Regularly

```bash
# Weekly cron job
0 3 * * 0 sqlite3 $LOOM_DATA_DIR/loom.db "PRAGMA integrity_check"
```

**Why**: Detect corruption early before data loss.


### 9. Backup Before Schema Changes

```bash
# Backup before migration
cp loom.db loom.db.backup

# Apply schema change
sqlite3 loom.db "ALTER TABLE sessions ADD COLUMN new_field TEXT"

# Test
# If OK, delete backup
# If fail, restore: mv loom.db.backup loom.db
```

**Why**: Schema changes cannot be rolled back.


### 10. Use Observability Tracing

**All Loom storage implementations trace operations to Hawk**:

```go
ctx, span := s.tracer.StartSpan(ctx, "session_store.save_message")
defer s.tracer.EndSpan(span)

span.SetAttribute("session_id", sessionID)
span.SetAttribute("role", msg.Role)

_, err := s.db.ExecContext(ctx, ...)
if err != nil {
    span.RecordError(err)
    return err
}

span.SetAttribute("tokens", fmt.Sprintf("%d", msg.TokenCount))
span.SetAttribute("cost_usd", fmt.Sprintf("%.4f", msg.CostUSD))
```

**Why**: Monitor performance, debug errors, audit operations.


## Error Codes

### ERR_DATABASE_LOCKED

**Code**: `database_locked`
**SQLite Error**: `SQLITE_BUSY` (5)
**HTTP Status**: 503 Service Unavailable
**gRPC Code**: `UNAVAILABLE`

**Cause**: Another process/thread holds exclusive lock.

**Example**:
```
Error: database is locked
```

**Resolution**:
1. Enable WAL mode: `PRAGMA journal_mode=WAL`
2. Set busy timeout: `PRAGMA busy_timeout = 5000`
3. Reduce transaction duration
4. Check for long-running transactions

**Retry behavior**: Retryable (wait and retry)


### ERR_FOREIGN_KEY_CONSTRAINT

**Code**: `foreign_key_constraint`
**SQLite Error**: `SQLITE_CONSTRAINT_FOREIGNKEY` (787)
**HTTP Status**: 400 Bad Request
**gRPC Code**: `INVALID_ARGUMENT`

**Cause**: Foreign key violation (referencing non-existent record).

**Example**:
```
Error: FOREIGN KEY constraint failed
```

**Resolution**:
1. Verify foreign key is enabled: `PRAGMA foreign_keys=ON`
2. Check parent record exists before insert
3. Use CASCADE for automatic cleanup

**Retry behavior**: Not retryable (fix data)


### ERR_DATABASE_CORRUPT

**Code**: `database_corrupt`
**SQLite Error**: `SQLITE_CORRUPT` (11)
**HTTP Status**: 500 Internal Server Error
**gRPC Code**: `DATA_LOSS`

**Cause**: Database file corruption.

**Example**:
```
Error: database disk image is malformed
```

**Resolution**:
1. Run integrity check: `PRAGMA integrity_check`
2. Restore from backup
3. If no backup, export with `.recover`: `sqlite3 db.db ".recover" | sqlite3 recovered.db`

**Retry behavior**: Not retryable (restore from backup)


### ERR_DISK_FULL

**Code**: `disk_full`
**SQLite Error**: `SQLITE_FULL` (13)
**HTTP Status**: 507 Insufficient Storage
**gRPC Code**: `RESOURCE_EXHAUSTED`

**Cause**: No disk space available.

**Example**:
```
Error: database or disk is full
```

**Resolution**:
1. Free disk space
2. Delete old sessions: `DELETE FROM sessions WHERE updated_at < ...`
3. Vacuum database: `VACUUM`

**Retry behavior**: Retryable after freeing space


### ERR_SCHEMA_MISMATCH

**Code**: `schema_mismatch`
**SQLite Error**: N/A (application-level)
**HTTP Status**: 500 Internal Server Error
**gRPC Code**: `FAILED_PRECONDITION`

**Cause**: Database schema doesn't match expected version.

**Example**:
```
Error: schema version mismatch: expected 2, got 1
```

**Resolution**:
1. Run database migrations
2. Update Loom to compatible version

**Retry behavior**: Not retryable (run migrations)


## See Also

### Reference Documentation
- [Agent Configuration](./agent-configuration.md) - Agent configuration options
- [Backend Reference](./backend.md) - ExecutionBackend interface and implementations
- [CLI Reference](./cli.md) - `looms` commands for database management

### Guides
- [Human-in-the-Loop Guide](../guides/human-in-the-loop.md) - Configure HITL persistence
- [Memory Management Guide](../guides/memory-management.md) - Session and memory configuration

### Architecture Documentation
- [Communication System Design](../architecture/communication-system-design.md) - Reference storage protocol design
- [Memory Systems](../architecture/memory-systems.md) - Memory and storage architecture

### External Resources
- [SQLite Documentation](https://www.sqlite.org/docs.html) - Official SQLite docs
- [SQLite WAL Mode](https://www.sqlite.org/wal.html) - Write-ahead logging details
- [modernc.org/sqlite](https://pkg.go.dev/modernc.org/sqlite) - Pure Go SQLite driver (no CGO)
- [go-sqlcipher](https://github.com/mutecomm/go-sqlcipher) - SQLCipher Go driver (CGO, encryption)
- [SQLite Performance Tuning](https://www.sqlite.org/speed.html) - Performance guide
