# DSH trajectories in Loom and the Tauri IDE — investigation and implementation specification

Date: 2026-12-03. Scope: investigation + specification only. No gateway, harness, database, or IDE feature was implemented.

## Current status

The requested investigation and implementation plan are complete in this document. The proposed trajectory feature has not been built yet.

Craft Anything's repeated failures are from checking Loom's existing application: compilation passes, but the test suite fails. The recorded test output includes missing SQLite FTS5 support when tests run without Loom's required `-tags fts5`, and this sandbox blocks local test servers. Repeating the same checks does not implement the feature or resolve those environment requirements.

For application verification, use the repository's `just test` recipe (FTS5, race detector, short tests) in an environment that permits local test servers. A passing build alone does not mean all tests passed. This checkout keeps the application at the repository root, rather than in an `app/` subfolder.

## Decision

Extend **pkg/eventlog with a separate retained TrajectoryStore**, and expose it through a thin TrajectoryService in the existing Loom process. Keep execution_events as the crash-recovery write-ahead log. Keep pkg/feed as the project collaboration ledger; put only trajectory discovery links there. Add a dedicated read-only Trajectories view to the Tauri IDE.

This is an extension of Loom's execution-recording capability, not a replacement recovery engine or an independently deployed service. Separate archival tables are necessary: current execution events are deliberately deleted after successful execution and do not contain complete LLM inputs. Putting every token/tool event in the feed would mix high-volume technical detail with project decisions. [F5, F6]

The first implementation must capture an actual DSH session, restart the bridge without duplicates, retain completed history, and display parent/child sessions and tool details. It must not claim that importing a trajectory enables replay or re-execution.

## 1. Investigation boundaries and evidence

Inspected the installed npm packages and the two local source trees. DSH package version is 0.2.2-rc.5; its current logical session format is **4**, a separate version number. Loom HEAD at inspection: fc7b62bbf30b86c78f472b4d40eca42adf546696. IDE HEAD: e20899b51cd84303c7dd973718359a9f56c02054. These identify local checkouts, not remote GitHub parity.

Path aliases used below:

- D = /home/ed/.npm/_npx/1e7f6d9597241db0/node_modules/@deepseek-ai
- L = /home/ed/work/loom
- I = /home/ed/loom-ide-tauri

All observations below are **static source observations**. Package source import records fingerprint the inspected files; they are not runtime captures or a proof that a running process has this profile loaded. No private session contents, credentials, or personal context were opened. No external GitHub lookup was necessary to determine the locally installed implementation.

The checkout advanced independently during inspection; final verification saw Loom HEAD 074cd47bfdddb72569c64b61cc9e42f6f8a8c7b9. This investigation did not edit runtime files. Implementers must preserve concurrent work and use the current ReadPage signature rather than an older snippet. Migration numbers below are the next numbers observed, and must be checked for collisions immediately before implementation.

### Evidence index

The short labels below refer to full Craft Anything evidence IDs. Findings F1–F7 are also recorded in investigation memory.

| Label | Evidence ID | What it fingerprints |
|---|---|---|
| E1 | ev_ad68350eafbe4920cf5515c6d1560805c7f45b1cf47b5e991e03cbf2fe435e65 | D/dsh-session/src, types, append/commit, surface and fork handling |
| E2 | ev_63530b8cf6544cbf714706ffaac81de4d2d785c5e4dc211e2f13981daf3ab2b0 | D/dsh-agent-loop/src emitters |
| E3 | ev_1d946b4d993d92e42322c162ffd357b275661302b1940abed71f09d71a8f48e7 | D/dsh-session-persistence-jsonl/src codec/path/writer/routing |
| E4 | ev_b7e8b36365865d40e9eb3e34b27efd850fda4785aacdd4b568f2ebe8ff4c0c24 | D/dsh-session-persistence/src handle contracts |
| E5 | ev_b449da12c6d2f2058b8036bbf03304ba2347db90e692e5406a7824b581e29e66 | D/dsh-session-format-catalog/src |
| E6 | ev_2ea29a237909a9379e7c4f05ef8755da63c71bf2e417ac70956b042082c1ee29 | D/dsh-session-format-v3-to-v4 |
| E7 | ev_6bdc51de9b34346074af3e8c0152a88d84240de312a2e9ccc3c94f52b98cf9ed | D/dsh-tools, including BatchSettlement |
| E8 | ev_d3bdeb60d89f93ff63ccf323a4b95dd152f32f7666d917da9de62a9fcab737cf | D/dsh-llm, message and compact stream types; bounded import |
| E9 | ev_dbef2b57fd3318394fd14d48f807a845953f2285e9f74421712a90b2bf33342f | D/dsh-subagent/src catalog, descriptors and child headers |
| E10 | ev_87575f502d57b6f446eca47510126d5df9cda9338c79bc18b1b9a3c496da1feb | D/dsh-tool-executor-ptc/src nested dispatch types/emitters |
| E11 | ev_bc8c4b21ae8d1cd840ff2cdce34ba4827c776893926541cf96c539b1b045239a | Shipped D/dsh-base profile, including persistence root |
| E12 | ev_8158c10998481aa2eb5633f95294d72ef5b9c5c1b8e2a3d64c1bd6ab2d92b803 | D/dsh-home-paths resolver |
| E13 | ev_2fd6501ca8d128b2355c235db8e320e68706223117ea58c4c3909f6822f6be3a | L/pkg/eventlog |
| E14 | ev_8af192dd80dfe7c2d89e963f3331bccf725d1316c670e1750371947fe70eb502 | L/pkg/agent recording and pruning |
| E15 | ev_5ce3157cad9430f327e50577836275e1a611836d8138c928a9df45d2e779b499 | L/pkg/storage/sqlite, migrations and stores |
| E16 | ev_59b86c2236bfab995efde6184e1cc43c87f882180f0b1a2a3b4205804dad05d2 | L/proto/loom/v1, including feed.proto |
| E17 | ev_ee75e620df9b7bb4adc8b52e34431872e56c1bc1babf503027314371b328173c | L/pkg/feed initial snapshot; working tree later changed |
| E18 | ev_9f39c8ca2ffde7f550f5721553b4975b786599def5a1b91a8f9c03063631f1d2 | L/pkg/server, feed service and HTTP registration |
| E19 | ev_4624d738ef699dc1e76c76fad76c5b6df68187221ca31c4da672a75c2eb9e32e | I/src feed state, API bridge and main view |
| E20 | ev_897352df6f2ea34ba959c1f8780f93504a7daff33156b3c8d0f3930da7bb3837 | I/src-tauri/src feed reader and command registration |
| E21 | ev_ac7106a8605828970c970e0738a5809aee4bd90cb47515bdd5dd3efb9a482f85 | D/dsh-client-ui-trajectory; bounded import of projection/view code |

Source import may report Go/Rust files as zero scripts analyzed: those files are fingerprinted, and their relevant text was read directly. Do not mistake the script-parser count for code coverage. DSH source and selected compiled modules are shipped together; no full source-to-bundle equivalence check was performed.

## 2. What DSH actually records

### 2.1 Identity and the schema of a record

There is no single flat "trajectory step" object with all facts embedded. The durable source is a **per-session event stream**, and the trajectory UI projects it into turn/step/call rows. A step is one model request plus the tool executions it requests. A session can contain many turns and resumed lifecycles. [F1, F3; E1, E2, E21]

D/dsh-session/src/types.ts:90 declares SESSION_FORMAT_VERSION=4. Lines 95–136 define the immutable header:

| Field | Meaning |
|---|---|
| version | Current logical format, 4 |
| id | Session ID; event identity is (session id, seq) |
| createdAt | Nonnegative safe-integer Unix milliseconds |
| cwd? | Working directory; useful mapping evidence, not a Loom project ID |
| parentSession? | Direct creator for a child session; not sufficient alone to classify old forks |
| isSeeded | Whether a fork-inherited event prefix exists |
| origin? | 'subagent' for subagent classification |
| delegationDepth? | Persisted child nesting depth |
| agentPreset? | Composition/preset ID |

D/dsh-session/src/types.ts:506–529 defines each logical event:

~~~typescript
{
  type: string;
  seq: number;             // contiguous, zero-based, session-local
  time: number;            // Unix milliseconds
  data: JsonValue;
  ignorable?: true;
  surfaceOp?: "append" | { op: "replace"; startSeq: number; endSeq: number };
  sourceEventSeqs?: number[];
}
~~~

Surface metadata belongs only to eligible message events. Unknown required event types cannot safely be ignored when reconstructing model history. Preserve them; a display may show their raw JSON without pretending to understand them. These numbers are safe integers in DSH; Loom's own larger sequence/cursor values must travel to TypeScript as decimal strings. [E1, types.ts:438–529]

An illustrative logical tool record, not copied from a private run:

~~~json
{"type":"tool/call","seq":12,"time":1796328000000,"data":{"turn":1,"step":2,"callId":"call_example","name":"read_file","arguments":"{\"path\":\"README.md\"}"}}
~~~

The JSON string in arguments is deliberate. Keep original whitespace and invalid JSON argument text visible; a failure to parse tool arguments must not discard the event. [E1, types.ts:365–369]

### 2.2 Important payloads and emitters

| Event | Exact important data fields | Source evidence |
|---|---|---|
| turn/start | turn | E1 types.ts:294; E2 agent.ts:342 |
| turn/end | turn, reason (completed/aborted/blocked/error/max-tokens/interrupted/forked) | E1 types.ts:206–238,303; E2 agent.ts:428 |
| step/start, step/end | turn, step | E1 types.ts:305–307; E2 agent.ts:367,394 |
| user/message | UserMessage, including role/content/source and message identity | E1 types.ts:309–315; E2 agent.ts:473–482 |
| system/message | turn, step, message | E1 types.ts:338; E2 agent.ts:466 |
| developer/message | turn, step, message, optional headerSeq | E1 types.ts:317–323; E2 agent.ts:706 |
| request/header | header:{config,adapterDefaults?,tools?}, reason, startsSeries? | E1 types.ts:246–257,398–403; E2 agent.ts:683–696 |
| request/context | provider, model, contextWindow?, systemPromptUpdate? | E1 types.ts:260–269,410; E2 agent.ts:728 |
| assistant/message | turn, step, message, stream, usage?, interrupted? | E1 types.ts:349–357; E2 agent.ts:511–518,581–592 |
| assistant/attempt | turn, step, stream; attempt committed no model-visible surface message | E1 types.ts:358–363; E2 agent.ts:528–552 |
| tool/call | turn, step, callId, name, arguments (raw string) | E1 types.ts:369; E7 batch.ts:243–249 |
| tool/result | turn, step, message:{role:'tool',toolCallId,content,source,isError?,...}, error?:{name,code,reason?}, meta? | E1 types.ts:383–393; E7 batch.ts:252–265; E8 message.ts:173 |
| session/end-seed | inherited? | E1 types.ts:410–435 |

Session.append snapshots/freezes JSON, assigns seq from log length and time from Date.now, then commits and notifies session/event observers. See E1 index.ts:540–543,868–869,972–984. Observer publication alone is **not** a persistence acknowledgment.

LLM inputs are reconstructed from message surface events, replacements, and the latest effective request header. request/header is not a full copy of every prompt and is not necessarily emitted on every step. Preserve surfaceOp/sourceEventSeqs and compaction events. Do not reconstruct prompts by simply concatenating every historical message. Exact provider HTTP bytes, credentials, and provider-specific transformations are not established by this log. Show "recorded model context" rather than "exact wire request" unless separately captured. [E1; E2 agent.ts:650–728]

Assistant output embeds timed stream records: text-chunks/reasoning-chunks with time0,index,dt,texts; tool-call-chunks with time0,index,dt,id,name?,args; or chunk with time,chunk. Delta times accumulate from time0. Raw chunks include usage and finish facts. See E8 assistant-stream.ts:20–44,202–231 and types.ts:496–514. Therefore do not manufacture a separate durable event for each token. Requests with no surface output may still have assistant/attempt records.

Timing derived from event timestamps is recorded lifecycle timing, not guaranteed exclusive tool-body CPU time. DSH's scheduler can commit tool results in order; tool result append time can include waiting. Missing ends and clock anomalies remain visible as unknown/interrupted, never fabricated zero duration.

### 2.3 Nested tools and subagents are different

**Nested PTC tools:** E10 types.ts:12–27,30–61 defines tool/ptc-dispatch-start and tool/ptc-dispatch. Both have rootCallId,parentCallId,subCallId,name,arguments (normalized JSON value). Settlement adds isError,content,meta?,error?. Emitters are ptc.ts:560–595. Pair on subCallId within the owning session and enclosing parent call; use the recorded parent IDs, not punctuation in an ID. Start/result times are the nested dispatch interval. Queued calls never started may have no start record.

**Subagents:** children have their own sessions and local sequences. E9 child-agent.ts:146–150 sets parentSession and origin:'subagent'. A child records subagent/descriptor (manager.ts:836; descriptor.ts:50–91): version,mode,provider,label? and continuation composition fields where present. Parent subagent/catalog (catalog.ts:32–44,149–180) records childId,childCreatedAt, version,mode,label?, and current v3 name. External mode may have no locally readable child log.

Do not represent child seq=5 as the next event after parent seq=4. Show separate streams in a run tree. Durable header/catalog lineage does not universally identify the exact initiating parent tool span; leave that attachment unknown unless another explicit record proves it. Older ordinary forks may have parentSession without origin:'subagent'; do not classify them as children. Fork-inherited events must be marked inherited and not counted as new child work. [F4; E1, E9, E10]

### 2.4 Persistence and paths

The Session store is in memory unless persistence is mounted. JSONL is the shipped first-party persistence backend. Its root is required; the shipped base profile sets it to dshHomePath('sessions'): D/dsh-base/cordis.patch.yml:138–141 [E11]. The resolver defaults to ~/.dsh, with DSH_HOME override: E12 index.ts:12–18,70–71,101–109. Active profile/home overrides were not inspected; **~/.dsh/sessions is a shipped default, not a verified active root**.

Current layout [E3 format.ts:199–304]:

~~~
<configured root>/<projectKey(cwd) or _no-cwd>/<encodeSegment(session id)>/session.v4.jsonl.zstd
~~~

With compression:'none', the final name is session.v4.jsonl. projectKey maps separators to hyphens, escapes unsafe UTF-16 units, truncates the readable slug, and wraps it in "--"; it is intentionally lossy and must not become a project identity. encodeSegment is a reversible escape for session IDs.

The first decoded row is the physical session header; event rows follow. Current sourceEventSeqs can be physically compressed into inclusive ranges. V4 delegates physical framing to the released v2 codec: E6 codec.ts:23–52; D/dsh-session-format-v1-to-v2/src/codec.ts:178–183 implements range encoding. Use the DSH persistence API to obtain logical events; do not treat compressed files as ordinary tail-able JSONL.

E3 storage.ts:535–568 routes session/event to enqueueLive, session/flush to drainLive+flush, and disposal to close/drain. E3 index.ts:1413–1448 appends and fsyncs, rolling back partial failed appends. E4 handle.ts:73–109 distinguishes contiguous read prefixes, accepted append, and flush durability. Read handles do not take write ownership and cannot flush. Historical format generations are retained during migration; do not concatenate multiple generations.

## 3. Loom storage and API specification (proposed)

Everything in sections 3–6 is a **design contract**, not a claim about current implementation.

### 3.1 Why this mechanism

| Option | Decision |
|---|---|
| Reuse execution_events rows or stop pruning them | Reject: changes crash-recovery behavior, step indexes can be reused after pruning, only four event types, no complete prompt input or chronological sequence |
| Put every trace event in feed_events | Reject: large technical payloads pollute the collaboration feed; project sequence is not DSH causal order; existing feed read scoping is not a sufficient private-trace authorization boundary |
| Extend pkg/eventlog with retained archival tables and a thin RPC service | Choose: same storage/provider conventions; independent lifetime and schema; does not change recovery semantics |
| Deploy a separate trace backend | Unnecessary for this version |

Evidence: L/pkg/eventlog/event_log.go:33–40,55–65,92–97,125–134; L/pkg/agent/event_log_recording.go:101–103,190–205,209–288; SQLite migration 000011. These establish the limits behind this decision. [E13–E15]

Add pkg/eventlog/trajectory.go and trajectory_test.go. Do not add methods to existing EventLogStore: its implementations, fakes, replay code and leases remain compatible. Define a sibling TrajectoryStore with AppendBatch, Get, List, ReadPage methods. Add an optional backend.TrajectoryProvider interface returning it, following backend.go:112–127.

### 3.2 Identity model

One **trajectory stream = one DSH session**. One **run group = a root stream and explicitly related subagent streams**. A resumed DSH session keeps its stream; turns delimit interactions. This version does not invent a new process-invocation run ID absent from DSH's durable model.

Server derives trace_id as "trj_" + lowercase SHA-256 hex of the UTF-8 JSON array [owner,project,source_instance_id,source_session_id]. Identity serialization is exactly compact JSON array encoding; IDs are opaque to clients. owner comes only from authenticated context. source_instance_id is an operator-assigned persistent UUID for a DSH installation/root; retain it through restarts. A cloned independent installation gets a new ID.

root_trace_id uses the same derivation with the root DSH session ID. Only walk parentSession when origin='subagent'; reject ancestry cycles. An ordinary fork starts a separate group. No FK to Loom sessions is required: an imported DSH session may never execute inside Loom. Optional loom_session_id is an explicit association verified against the same owner; never infer it from equal strings.

project is an explicit configured Loom project key. The bridge binds an exact allowed workspace root to that project and may include explicitly discovered descendants. Do not derive project from cwd basename, DSH projectKey, or a browser-selected arbitrary folder. A child's different cwd does not silently grant a different project binding.

### 3.3 Archival schema and migration

Add SQLite 000016_trajectories.up.sql / .down.sql and PostgreSQL 000031_trajectories.up.sql / .down.sql (renumber only if another migration landed). No changes to migrations 000011 or 000015.

Two tables suffice:

**trajectory_streams**

| Column | Type / rule |
|---|---|
| owner_id | TEXT NOT NULL; context-derived |
| project | TEXT NOT NULL |
| trace_id | TEXT NOT NULL |
| source_instance_id | TEXT NOT NULL |
| source_session_id | TEXT NOT NULL |
| root_source_session_id | TEXT NOT NULL |
| root_trace_id | TEXT NOT NULL; no FK, parent may arrive later |
| parent_source_session_id | nullable TEXT; only subagent relationship |
| source_format_version | INTEGER NOT NULL; initially exactly 4 |
| schema_version | INTEGER NOT NULL; exactly 1 |
| header_json | TEXT NOT NULL; complete logical immutable DSH header |
| inherited_event_count | BIGINT/INTEGER NOT NULL >=0 |
| loom_session_id | nullable TEXT; verified association |
| next_seq | BIGINT/INTEGER NOT NULL DEFAULT 0; next expected source seq |
| created_at | server commit timestamp |
| updated_at | server last successful new-event commit timestamp |

PK(owner_id,project,trace_id). UNIQUE(owner_id,project,source_instance_id,source_session_id).
Index(owner_id,project,root_trace_id,trace_id); index(owner_id,project,created_at,trace_id).
Require inherited_event_count=0 for unseeded headers. Keep declared inherited count in metadata until the imported prefix reaches it; do not reject an initial small batch merely because it has not reached the cut.

**trajectory_events**

| Column | Type / rule |
|---|---|
| owner_id,project,trace_id | scope and composite FK to trajectory_streams, ON DELETE CASCADE |
| source_seq | BIGINT/INTEGER NOT NULL CHECK >=0 |
| event_type | TEXT NOT NULL; extracted from event_json |
| occurred_at_ms | BIGINT/INTEGER NOT NULL; extracted DSH time |
| event_json | TEXT NOT NULL; complete logical event, including extensions |
| content_hash | TEXT NOT NULL; server SHA-256 of exact UTF-8 event_json |
| recorded_at | server commit timestamp |

PK(owner_id,project,trace_id,source_seq). This PK is the page-read index. No separate opaque event-ID column needed: expose event_id as trace_id + ":" + decimal source_seq.

SQLite every query scopes owner_id AND project; enable FK checks as the surrounding backend does. PostgreSQL adds RLS USING/WITH CHECK owner_id=loom_current_user_id(), following execution-event migration 000026 and existing transaction identity setup. Composite keys prevent cross-owner foreign-key associations. New archival tables are never touched by pruneResolvedStep/pruneFinishedTurn. Down migrations drop only these tables.

Do not add speculative span, token, or materialized projection tables. Raw events are authoritative; turns, tools and timing are derived.

### 3.4 Exact wire contract

Add proto/loom/v1/trajectory.proto (loom.v1, existing go_package). Use google.api.http annotations and normal generated gRPC gateway. Fields below list name=tag:type; integer sequence values use int64 and therefore protojson decimal strings. Full DSH JSON is a **string**, not protobuf Struct: this avoids losing unknown fields or changing numeric values through a float-backed representation.

**TrajectoryMetadata:** project=1:string, trace_id=2:string (read-only), source_instance_id=3:string, source_session_id=4:string, root_source_session_id=5:string, parent_source_session_id=6:optional string, source_format_version=7:int32, schema_version=8:int32, header_json=9:string, inherited_event_count=10:int64, loom_session_id=11:optional string, root_trace_id=12:string (read-only), next_seq=13:int64 (read-only), created_at=14:string (read-only), updated_at=15:string (read-only).

**TrajectoryEventInput:** event_json=1:string.
**TrajectoryEvent:** source_seq=1:int64, event_type=2:string, occurred_at_ms=3:int64, event_json=4:string, content_hash=5:string, recorded_at=6:string, event_id=7:string.
**AppendTrajectoryRequest:** metadata=1:TrajectoryMetadata, events=2:repeated TrajectoryEventInput.
**AppendTrajectoryResponse:** metadata=1:TrajectoryMetadata, accepted_count=2:int32 (new events only), deduplicated_count=3:int32. metadata.next_seq is authoritative acknowledgment.
**GetTrajectoryRequest:** project=1:string, trace_id=2:string.
**GetTrajectoryResponse:** metadata=1:TrajectoryMetadata.
**ListTrajectoriesRequest:** project=1:string, root_trace_id=2:string (empty means roots only), cursor=3:string, limit=4:int32.
**ListTrajectoriesResponse:** trajectories=1:repeated TrajectoryMetadata, next_cursor=2:string, has_more=3:bool.
**ReadTrajectoryRequest:** project=1:string, trace_id=2:string, cursor=3:string, limit=4:int32.
**ReadTrajectoryResponse:** metadata=1:TrajectoryMetadata, events=2:repeated TrajectoryEvent, next_cursor=3:string, has_more=4:bool, snapshot_high_watermark=5:int64, coverage=6:string (initial value "contiguous").

| RPC | HTTP |
|---|---|
| AppendTrajectory | POST /v1/projects/{metadata.project}/trajectories:append ; body "*" |
| ListTrajectories | GET /v1/projects/{project}/trajectories |
| GetTrajectory | GET /v1/projects/{project}/trajectories/{trace_id} |
| ReadTrajectory | GET /v1/projects/{project}/trajectories/{trace_id}/events |

Empty events creates/checks metadata and returns next_seq, enabling restart reconciliation. Source IDs and header identity are immutable. Server ignores body trace_id/root_trace_id/next_seq/time fields marked read-only and derives them. Reusing a stream key with different immutable metadata returns AlreadyExists/409. Empty strings cannot substitute for missing required identity fields.

Append validation: valid lossless JSON object, required type/seq/time/data, nonnegative safe-integer seq, integer nonnegative time, supported envelope schema and format; enforce header id/version match, parent/root consistency, allowed project binding and optional Loom session ownership. Preserve all data/unknown extension fields. Match recognized surface metadata types; malformed records cause batch failure, never partial silent acceptance. Unknown event types are retained as opaque facts. They may disable model-context reconstruction but not raw history display.

Limits: max 100 events and 8 MiB combined event_json UTF-8 per batch; one event max 8 MiB; metadata max 64 KiB; project 1–256 ASCII [A-Za-z0-9._-]; source/session IDs 1–1024 UTF-8 bytes; identifiers are data, never filesystem paths. Configure TrajectoryService gRPC receive limit 16 MiB and HTTP request cap 64 MiB (JSON-string escaping expands payload). Event read pages also stop before 8 MiB raw data, always returning at least one permitted event. Return ResourceExhausted/429 for configured ingest quota, ResourceExhausted/413 for payload size at HTTP boundary; document gateway mapping. Never truncate a record to fit. Oversize remains a visible blocked sync, with local durable DSH history intact.

### 3.5 Atomic append, idempotency and ordering

For one stream, inside a single database transaction:

1. Resolve authenticated owner and configured project access. Insert immutable metadata if absent; otherwise compare it. Lock the stream row (Postgres FOR UPDATE; SQLite serialized write transaction).
2. Events must be increasing and contiguous within the request. For seq < next_seq, exact event_json equality/hash is a no-op; different content is AlreadyExists/409 and rolls back the whole batch.
3. For seq == next_seq, insert, then increment next_seq. A seq > next_seq is FailedPrecondition/400 with expected next_seq in structured error details. Bridge reconciles with Get/empty Append, not a guessed skip.
4. Commit events and updated next_seq together; return acknowledgment only after commit. Lost response can be retried. No source timestamp determines order.

Bridge serializer v1 recursively sorts object keys, preserves arrays and string values, and uses JSON.stringify numeric/string encoding. Reuse these exact event_json strings on retry. Historical reads use the same serializer. The server stores and hashes the bytes, never reserializes them for equality. Pin this serializer contract with fixtures; changing it requires an explicit import namespace/version decision to avoid false conflicts. This is a transport encoding, not a claim that source JSON whitespace is preserved; raw tool argument strings remain exact.

Read cursor v1 is base64url UTF-8 compact JSON [1,project,trace_id,last_seq]. Validate scope, types, size <=4096 bytes and last_seq >= -1. Empty cursor means last_seq=-1. A page captures watermark=next_seq-1, then reads last_seq < source_seq <= watermark ASC. next_cursor always retains the last successfully returned boundary, including empty polls; never reset to start. has_more means rows remain below that page watermark. The watermark may advance on the next page/poll; each response states its own boundary. No global order across streams is promised.

List cursor uses [1,project,root_filter,created_at,trace_id], sorted created_at then trace_id ascending; filter root_trace_id="" lists rows where trace_id=root_trace_id, otherwise all streams of that root. Cursor is scoped to request and current owner context. Defaults: 50, max 100. No sequence Number conversion in TypeScript.

### 3.6 Capture bridge: required, not just an upload endpoint

Add **integrations/dsh-trajectory/package.json, index.mjs, index.test.mjs, README.md** to Loom. A small Cordis ESM plugin is the adapter; peer dependencies are the installed compatible DSH/Cordis packages, not a copied harness or a modification of the npm cache. Node's fetch, crypto and test runner suffice. Include an example profile patch in this directory. The implementer must mount it in an explicitly chosen DSH profile; do not modify every installed profile.

Required config: gateway loopback URL, token environment-variable name, persistent source_instance_id, project, exact allowed workspace root, explicit DSH persistence root, explicit retention acknowledgment, and optional explicit historical session IDs. No token in profile YAML, logs, browser, or report. Reject an unconfigured project binding. Require sessionPersistence for durable capture; fail bridge startup clearly if absent.

#### Explicit deployment configuration (proposed contract)

“Root” means two different folders: `workspace_root` selects the project whose sessions may be uploaded; `persistence_root` selects where DSH stores its saved sessions. Neither means the application install folder. The following is a proposed bridge configuration, not a supported setting in the current application or a claim about the active private profile:

```yaml
enabled: false
profile_path: null # Required: absolute path of the single profile to mount.
persistence_root: null # Required: verified effective sessionPersistence root.
workspace_root: /home/ed/work/loom
project: loom
gateway_url: http://127.0.0.1:9090 # Example only; verify the actual gateway port.
token_env: LOOM_TRAJECTORY_TOKEN
source_instance_id: null # Required: generate once and persist; never regenerate on restart.
historical_session_ids: []
retention: null # Required: explicitly set to keep_until_manual_deletion for v1.
```

The workspace/project pair is an example for this checkout, not permission to import its history. Leave capture disabled in the delivered example. When enabled, reject null/blank required fields, invalid UUIDs, non-absolute roots, unreadable profiles, a missing token, or a persistence root that differs from the selected profile's effective sessionPersistence root. Compare canonical paths and use path containment, not string-prefix matching, for workspace checks. Do not fall back to `~/.dsh/sessions`, infer a private profile, or silently switch sources; that path is only the shipped default described in §2.

For v1 the only supported retention value is `keep_until_manual_deletion`: Loom keeps imported history without automatic expiry. Require that literal acknowledgment before upload; missing or unsupported values stop startup with “Choose whether to keep imported history until you delete it; automatic expiry is not available in this version.” This specifies behavior without claiming the person has chosen it. Source DSH logs keep their own policy; the bridge never deletes them or changes recovery pruning. Automated expiry needs a separate design and is outside this version.

Add configuration checks to `index.test.mjs`: disabled configuration performs no discovery or upload; enabled configuration rejects missing roots/retention and mismatched persistence roots before opening sessions or making requests; an explicitly configured synthetic profile succeeds. Document the effective non-secret roots/project/retention at startup and keep credentials out of diagnostics.

Lifecycle:

1. Register global session/created and session/event listeners before scanning sessions. Callbacks only mark a session dirty; do not await network inside synchronous append or reenter Session.append. Scope all processing to configured root plus explicitly catalogued descendants.
2. Enumerate already-live ctx.sessions.list(), so entering restored sessions without replayed session/event does not lose history. On each dirty live session, read snapshotEvents() to capture target prefix length, await ctx.sessions.flush(session), then open ctx.sessionPersistence.open(id,'read') and read that captured prefix using read(offset,length). The flush requires the live Session object and must return true; false means no durability listener participated and blocks upload. The captured watermark is fixed before the flush; never mark later concurrently appended events durable based on that earlier barrier. Read results contain an events array, not a bare array; always close the read handle in finally. Exact API anchors: E1 index.ts:1410–1438 and E4 handle.ts:22–31,46–83.
3. Use handle.header and inheritedEventCount. Discover ancestry through stored headers and catalog, with a visited set. Validate permitted lineage; reject cycles/conflicting root mapping. Preserve external children as references without fabricating local events. Import root metadata before children when available, but tolerate arrival order.
4. Empty Append reconciles next_seq. Read source at that offset in bounded batches; serialize logical records and append. Successful acknowledgments advance progress. A lost acknowledgment retries the exact batch. Network errors back off (1,2,4,...30 seconds), with one worker per session; success resets backoff. No unbounded in-memory spool: the persisted source is the queue.
5. Drain dirty sessions during normal activity and final disposal. A periodic 5-second reconciliation while the profile runs handles missed notifications. On restart, rescan permitted live sessions and explicitly configured historical IDs. Cold historical import uses read handles only, never resumes agents, takes write ownership, truncates logs or runs tools. The supported DSH API handles compression and format decoding.
6. A bridge that was offline when a session closed needs an explicit historical-ID list or a bounded persistence.list() scan restricted by the exact project/cwd/lineage binding. Implement the bounded scan as part of restart recovery; do not rely solely on currently live sessions. Never import all home sessions into one project.
7. Keep visible sync health: last acknowledged seq, last source prefix, last error. If source shrinks below acknowledged next_seq, or format/serializer identity changes, stop with conflict; do not overwrite Loom history.
8. After trajectory metadata commits, append one feed event "trajectory.available" with schema_version=1,payload_version=1,project_id=project,run_id=root_trace_id,producer_instance_id=source_instance_id,is_root=true and payload {trace_id,root_trace_id,source:"dsh",statement:"Agent trajectory available"}. Idempotency key "trajectory.available:"+trace_id; stable occurred_at from header.createdAt. Retry this independently on reconciliation even after all trace events already exist. Existing feed idempotency handles lost acknowledgments. Do not claim feed+trace atomicity. The Trajectories list works even when feed is unavailable or the backend has no FeedProvider.

Header and event import is comprehensive; this version does not transfer attachment bytes. Retain attachment metadata/references and display "attachment unavailable" until a separately authorized blob path exists. Text, arguments and tool result content remain inspectable.

Durable-only upload means streaming deltas appear when their enclosing assistant attempt settles and is flushed. The UI must say so. A separate live-token channel would be additional scope; it is not required to capture the durable trajectory.

### 3.7 Integration points and authorization

| Existing or new file | Required implementation |
|---|---|
| pkg/eventlog/trajectory.go | DTOs, validation/errors, store contract and cursor helpers |
| pkg/storage/sqlite/trajectory_store.go | Transactional append/read/list/get with owner predicates |
| pkg/storage/postgres/trajectory_store.go | Equivalent semantics and RLS-aware transactions |
| pkg/storage/backend/backend.go | Optional TrajectoryProvider |
| pkg/storage/backend/sqlite_backend.go | Initialize/store/expose SQLite trajectory provider; preserve existing providers |
| pkg/storage/postgres/backend.go | Initialize/store/expose PostgreSQL provider |
| pkg/server/trajectory_service.go | RPC validation, principal resolution, ownership and error mapping |
| cmd/looms/cmd_serve.go | Construct handler/provider and register generated service near FeedService registration (~2840); clear unavailable capability when unsupported |
| pkg/server/http.go | Register generated trajectory gateway near FeedService (~118); enforce body cap and forward existing auth identity path |
| proto/loom/v1/trajectory.proto | Contract above |
| gen/go/loom/v1/trajectory*.go, gen/openapiv2/loom/v1/trajectory.swagger.json | Generate through existing buf.gen.yaml; do not hand-edit |

Observed auth anchors: cmd_serve.go:2777–2797 installs optional JWT authentication then user identity interception; feed_service.go:49 derives principal, but feed reads are not proof of project membership checks. The IDE feed reader's token gate is not proof the gateway validates that token. [E18, E20]

For v1, traces are **owner-private within a project namespace**. Every route, including list/read and a guessed trace ID, must enforce owner from trusted auth context. An association to a Loom session must pass session ownership checks. Do not add team/project sharing or assume existing feed access grants trace access. An authenticated project write binding for the bridge is provisioned by the operator, not supplied as owner_id in requests.

If gateway auth is disabled, only an explicitly configured loopback development deployment is supported; token presence alone is not authorization. Refuse non-loopback exposure of unauthenticated trajectory endpoints. Verify HTTP Authorization forwarding with an integration test. Document this limitation in the bridge setup before real private traces are enabled.

## 4. IDE display specification (proposed)

Add **Trajectories** to the existing Tauri view/menu system alongside Feed. Feed summary cards get an "Open trajectory" button that uses a validated trace ID, not an arbitrary URL. Existing src/main.ts:4613–4670 and index.html:201–217 are the feed integration anchors. [E19, E20]

Layout: project selector and run list; selected root session with child-session tree; turn/step ledger; inspector. Wide windows show tree/ledger and inspector side by side. Narrow windows use one column and a Back control from inspector. Keyboard-visible selection, semantic buttons/disclosures, role=status for load/errors, and reduced motion. No interactive agent execution or approval controls.

| File | Change |
|---|---|
| src/trajectory.ts (new) | Wire DTOs, immutable cursor/state handling, per-session event map and grouping projection; no network/token |
| src/trajectory.test.ts (new) | Pagination, stale generations, grouping, pairing, inherited-prefix and unsafe-text tests |
| src/main.ts | Add trajectory mode, selection, loading/render events and feed navigation |
| src/api.ts | trajectoryList, trajectoryGet, trajectoryReadPage typed invokes; no browser fallback with canned data |
| index.html | View container, status, run list, ledger and inspector regions; menu item |
| src/styles.css (or the currently imported main stylesheet) | Reuse existing panel/font/color/spacing rules; responsive inspector and focus states |
| src-tauri/src/trajectory_reader.rs (new) | Read-only list/get/read commands with strict encoding, bounded responses and normalized DTOs |
| src-tauri/src/feed_reader.rs | Share narrowly reusable loopback GET/config transport; add runId→run_id mapping for feed link |
| src-tauri/src/lib.rs | Register module and commands next to feed_read_page (~2494) |
| src/feed.ts | Add typed optional run_id and internal trajectory-link handling; preserve other event rendering |

Reuse the Rust credential boundary (feed_reader.rs:24–100) and existing TRACKB_FEED_ADAPTER_URL / TRACKB_FEED_TOKEN for this initial local adapter; document that they now serve read-only trajectory requests too. Extract only shared config/GET code needed by both readers. Validate path segments and percent-encode IDs/cursor; do not reuse current raw cursor string interpolation for these new endpoints. Bound network connect/read time and response bytes; correctly handle framing or return a clear unsupported-response error. Credentials stay in Rust. No arbitrary remote file or image fetch from recorded content.

Current feed snake_event at feed_reader.rs:105–125 drops runId. Add it explicitly and retain payload.trace_id. Feed links must use the event's project context and matching trace scope.

Rust normalizes protojson camelCase to snake_case once. TypeScript consumes:

~~~typescript
type TrajectoryPage = {
  metadata: {
    project: string; trace_id: string; root_trace_id: string;
    source_session_id: string; next_seq: string;
    header_json: string; inherited_event_count: string;
    parent_source_session_id?: string;
  };
  events: Array<{
    event_id: string; source_seq: string; event_type: string;
    occurred_at_ms: string; event_json: string;
    content_hash: string; recorded_at: string;
  }>;
  next_cursor: string | null;
  has_more: boolean;
  snapshot_high_watermark: string; coverage: "contiguous";
};
~~~

Runtime validation is required; parse event_json as unknown and narrow fields. Use BigInt for sequence comparisons, preserving strings in serialized state. DSH time can be converted only after checking Number.isSafeInteger. Fetch 50 events initially, Load more for history, Refresh for the current boundary; poll every 2 seconds only while visible and stop on hidden/revoked/offline. One outstanding request per selected stream. Use generation-unique request IDs so A→B→A navigation cannot accept an old A response. Reset state on identity/project change and clear retained content on 401/403.

Projection rules:

- Order each stream by source_seq; never merge sibling sessions by timestamp as if causally ordered.
- Group turn/start/end and step/start/end; missing opening prefix is "earlier history not loaded", missing closer is "not settled in recorded history". A non-running imported session is not necessarily completed.
- Pair tools by explicit sourceEventSeqs when present, otherwise scoped turn/step/callId. Retain collisions as ambiguity. Do not join on tool name.
- Pair PTC subtools by subCallId and explicit parent IDs. Preserve errors, queued/aborted distinctions, original args strings, outputs, and raw metadata.
- Show child sessions under their durable parent; exact parent tool placement only with explicit evidence. External/missing children show a reference and "No local trace available".
- Separate inherited prefix from new child work. Display compaction/replacement events in the audit ledger; reconstruct active model context only with the complete required prefix and supported semantics. If unavailable, say "Context reconstruction unavailable" and show raw records.
- Inspector tabs: Summary, Input, Output, Timing, Raw. Assistant attempt shows recorded compact stream, usage when present, interrupted/error markers; tool input/output preserves recorded text.
- Initially collapse large bodies; expand or download only by explicit local user action. Render all source text inertly (textContent or established escaping), including tool names, error text and JSON; no HTML execution, clickable shell commands or automatic attachment fetch.
- Timeline intervals use recorded starts/ends only. Missing duration is "unknown"; no continuously increasing synthetic duration from stale records. Search covers loaded records and states "loaded history" until full coverage.

The native egui and Unity surfaces named by the current README are outside the requested Tauri display scope; they can link to this later without altering the archival contract.

## 5. Implementation sequence and acceptance checks

1. **Lock the contract and synthetic fixtures.** Add trajectory.proto and pkg/eventlog types/validation. Add fixtures for a plain turn, parallel tools finishing in reverse order, failed/retried assistant attempts, nested PTC dispatch, a forked child with inherited prefix, and an external child. All fixtures synthetic; no home-session dumps.
2. **Implement both stores and migrations.** Atomic append, immutable metadata, identical retry, mismatched retry, sequence gap, overlapping retry+new suffix, concurrent writers, owner isolation, empty page cursor, byte-limited pages and cross-project cursor tests. Verify old execution recovery/pruning tests still pass unchanged.
3. **Wire service and gateway.** Register provider and generated gRPC/HTTP routes; test real protojson, string sequences, auth forwarding, cross-owner denial, association ownership, disabled-auth loopback restriction and unsupported backend behavior. No shared-memory/message bus path is authoritative.
4. **Build the DSH plugin adapter.** Test subscriber-before-scan, pre-flush watermark, restored sessions without replayed events, cold historical backfill, lost HTTP acknowledgment, disconnected gateway, restart reconciliation, parent arriving late, external child and unsupported/oversize events. An offline bridge must recover from the local durable source without replaying tools.
5. **Build the IDE view and feed link.** Pure state/projection tests plus Rust stub-gateway tests. Cover duplicate pages, empty refresh, A→B→A, identity change, 401/403 clear, unsafe HTML strings, huge sequence values, missing prefix, incomplete tool call, child stream and normalized runId.
6. **Run one authorized end-to-end test.** With a synthetic DSH prompt that invokes safe tools and one child, capture to Loom, inspect input/output and child records in IDE, stop/restart bridge, refresh and confirm identical event IDs/counts. Restart gateway and confirm retained history. Verify source prompt/tool output markers are present without claiming exact provider-wire capture. Export event JSON and compare normalized logical source records and sequence coverage.
7. **Document enabling and limits.** Exact profile mount, source UUID persistence, project/workspace binding, gateway authentication, data volume, unavailable attachments and durable-only streaming. Keep ingestion off until configured; do not silently upload old unrelated sessions.

Suggested implementation verification commands (not executed for this spec):

- buf lint and buf generate; inspect generated diff.
- go test -tags fts5 -race -short ./pkg/eventlog ./pkg/storage/sqlite ./pkg/storage/postgres ./pkg/server ./pkg/agent (Postgres integration cases need the repo's configured test DB and a separate run without -short).
- go build -tags fts5 ./cmd/looms.
- node --test integrations/dsh-trajectory/index.test.mjs.
- In the IDE: npm test -- src/trajectory.test.ts src/feed.test.ts; npm run build; cargo test --manifest-path src-tauri/Cargo.toml trajectory_reader.
- Existing recovery test files to retain: pkg/agent/event_log_recording_test.go, event_log_retention_test.go, event_log_crash_simulation_test.go, resume_session_recorded_test.go, dispatch_parallel_event_log_test.go.

Done means actual source-session coverage is contiguous through an acknowledged watermark, duplicate import is harmless, private scope is enforced, incomplete execution remains visible, completed trajectories survive recovery pruning, and the IDE can inspect tool arguments/results and child streams after restart.

## 6. Open questions, risks and explicit limits

| Item | Current answer / implementation consequence |
|---|---|
| Active profile/root | Shipped default is known; active overrides and existing private logs were not read. The proposed §3.6 configuration requires a verified profile/persistence root and workspace binding; capture stays disabled until configured. No active root is asserted. |
| Retention | User preference remains unknown. §3.6 requires explicit keep_until_manual_deletion acknowledgment before enabling capture; v1 has no automatic expiry. Archive growth is a deployment risk. Never change recovery pruning to implement retention. |
| Privacy/redaction | Prompt, reasoning supplied by provider, tool args and output can contain private data. Capture requires explicit project binding and authenticated owner scope. Metadata-only mode would not satisfy full input/output capture; do not silently replace bodies. Any later redaction policy must be stable before hashing and explicitly marked as incomplete. |
| Auth/sharing | Current feed is not evidence of a project ACL. v1 trajectories are owner-private; shared project reads need a separately designed authorization policy. Loopback pilot auth remains a deployment limitation. |
| Source version drift | Installed version/format pinned above. Unknown formats fail clearly; don't import historical physical rows by hand. DSH-supported read decoding may migrate generations; verify API side effects before importing older versions and keep v1 bridge limited to current v4 artifacts if migration would write. |
| Exact LLM request | Recorded surface/header can reconstruct model context with supported DSH semantics; provider network payload is not proven. Do not label reconstructed context byte-exact wire input. |
| Exact parent tool | Session-level subagent ancestry known; universal initiating-tool linkage is not. Nullable attachment and explicit "unknown" are required. PTC nested tools have explicit IDs. |
| Attachments | Metadata/references retained, bytes not transferred; show unavailable content. A blob capture API is a separate extension. |
| Live tokens | Durable events settle model attempts; a token-by-token live preview is not promised. |
| Payload size | Huge events can exceed the explicit 8 MiB limit. Fail visibly without acknowledgment or truncation; source log remains available. Chunked artifact storage is the upgrade when measured workloads require it. |
| Already-pruned Loom history | Cannot reconstruct absent historical full traces from execution_events. Begin archival capture prospectively; DSH retained logs can be backfilled separately. |
| Runtime validation | This was static investigation, not a running capture. The coding agent must perform the acceptance run above. |

The remaining policy unknown is recorded as unk_44b597731238ea2d. Core unknowns for DSH record format and subagent linkage were resolved with evidence and explicit limits.

## 7. Investigation handoff

Brief, five-step plan, tested hypothesis, eight findings and unknown resolutions are saved through Craft Anything. The initial hypothesis that existing execution_events alone could hold durable trajectories was refuted by actual pruning and incomplete LLM intents. The final recommendation is an archival sibling store in pkg/eventlog, summary-only feed integration and a separate Tauri inspector.

The investigation and specification are complete and ready for implementation. The delivered scope is this report; trajectory capture and the IDE inspector remain future implementation work described above.

### Final delivery (2026-12-03)

This Craft project edits the Loom checkout in place (`app_in_root: true`), so its application files live at the repository root rather than in `app/`. The full test suite has not been revalidated; its previously reported failures do not change the specification's delivery status. The effective private profile root and retention policy remain explicit deployment decisions.

Follow-up verification: `GOCACHE=/tmp/loom-go-cache go build -tags fts5 ./...` passed. Focused tests also passed with `-tags fts5 -short` for `TestGoStdlibLicense`, `TestNewSQLiteBackend_NilConfig` and `TestNewStorageBackend_NilConfig`, preserving the existing fixture and temporary-directory fixes. The writable cache avoids the sandbox's read-only default cache. Craft Anything's `build_command_run` still reported that approval was required but unavailable under the client's `never` policy; the authorized build was run through the workspace shell. The exposed Craft Anything settings contain no test-command override, so the automatic checker itself remains unchanged.

### Conclusion and loop disposition (2026-12-03 takeover)

This project's request was scoped to **investigation + specification**, not implementation. That deliverable is complete: this document is the finished report. Do **not** run this spec-only task back through Craft Anything's build/verify loop — the loop's gates are build/repair checks and do not apply to a Markdown specification.

Why the automatic loop kept spinning is now fully diagnosed, and it is **not** a code defect:

- The `own-tests` gate runs a hardcoded `go test ./...` with no build tags. Loom requires `-tags fts5` (documented "always required" in `BUILD_TAGS.md`); without it, SQLite FTS5-dependent tests fail with `no such module: fts5`. No Craft Anything setting, `craft.json` field, skill reference, or CLI flag exposes an override for this command (verified against `config.toml`, `rebuild --help`, `setup --help`, and the MCP tool schema).
- The build sandbox blocks `listen()`, so `httptest`-based tests fail with `socket: operation not permitted`. These tests are not `-short`-gated, so even Loom's own `just test` (`go test -tags fts5 -short ./...`) fails in that sandbox.
- `craft-anything-cli setup --client codex --yes` is a no-op here: `setup --client codex --dry-run` reports `already_current`.

Two real test-hygiene fixes made during this run remain in the working tree and are worth keeping: the `cmd/gen-notices` license test now uses a temp fixture, and `pkg/storage/backend` tests set `LOOM_DATA_DIR` to a temp dir.

A clean `own-tests` pass under the harness as-is would require either a `craft-anything` product change (a per-project test-command override plus a sandbox network allowlist) or removing/skipping real coverage in Loom's suite — neither is part of this spec's scope. Trajectory capture and the IDE inspector remain future implementation work, per §5.
