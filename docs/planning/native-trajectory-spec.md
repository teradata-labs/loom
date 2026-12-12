# Native Loom trajectory archive

DeepSeek Harness was studied as a **design reference** for recording agent
trajectories. Loom does not run, import, depend on, or communicate with that
harness. This design supersedes the earlier external-import proposal.

## Architecture

Loom emits append-only, session-scoped events from its existing agent
conversation loop, actual provider-attempt boundary, and tool dispatcher.
Each event is assigned a sequence in the storage transaction. The event schema
is Loom native v1: `{type, seq, time, data}`. IDs and root/parent links are
derived from Loom's persisted session rows and authenticated owner, not
supplied by a trace exporter. The runtime UUID is generated once per archive database and shared by replicas;
the store's stable-key API deduplicates identical retries and rejects conflicting reuse.
The native recorder currently generates a fresh record key per event and does
not retry writes, so store idempotency is not end-to-end producer deduplication.
Each immutable stream represents a session
incarnation; reopening a session continues its stream. Child sessions are
independent streams under the root (with empty ancestor streams if necessary).

The retained trajectory tables are independent of the crash-recovery WAL.
On SQLite they share the same database connection/file as the recovery tables;
they are separate tables with an independent retention lifetime.
Recovery-event pruning does not remove trajectory records. Reading never
executes tools, resumes a session, or calls a model.

| Event | Recorded evidence |
| --- | --- |
| turn/start | invocation ID, agent, turn index when known, user input for ordinary chat, resume mode |
| model/request | unique attempt ID, provider/model, normalized messages, advertised tool schemas |
| model/response | same attempt ID, content, tool calls, returned reasoning text when supplied, usage, stop reason, duration, error |
| model/scripted | explicit scripted response (no actual provider call) |
| tool/call | unique dispatch ID, provider call ID, name, arguments, batch position |
| tool/result | dispatch ID, output or error, duration |
| context/fold | applied in-loop context summary and estimated tokens |
| turn/end | completed, failed, cancelled or parked; final content and usage when returned |
| capture/omitted | oversized or unserializable event marker with correlation IDs |

Crash-resume creates a fresh capture invocation (`turnId`) with mode
`crash-resume` and no `turn` ordinal: the original index may be unavailable.
It does not pretend to continue the interrupted invocation ID.

Provider retries (including streaming retries) receive separate attempt IDs.
Concurrent tool pairs correlate by unique dispatch ID, not timing or name.
Model input means the normalized Loom provider arguments, not serialized HTTP
bytes. The archive does not invent hidden reasoning or claim that an attempted
tool actually executed if governance rejected it.

## Enable native capture

Enable required JWT authentication in the Loom server configuration; optional
authentication is not sufficient for capture. With SQLite or PostgreSQL
storage, set these operator environment variables before starting `looms`:

```sh
export LOOM_TRAJECTORY_PROJECT_BINDINGS='{"authenticated-user-id":["loom"]}'
export LOOM_TRAJECTORY_CAPTURE_PROJECT=loom
```

The second variable explicitly opts in to capture of raw conversation and tool
payloads in that project; the first grants the listed authenticated owner
read access and scopes recording. No external harness, SDK, trace shipper,
or separate capture credential is needed. With capture disabled, existing
archive reads still function if bindings are configured.

Invalid project/bindings configuration remains a startup error: capture and
archive access fail closed rather than silently dropping isolation requirements.
Validate these environment values before deployment; archive/capture can be
disabled by removing their opt-in variables together.

The read-only gRPC/HTTP trajectory service exposes list roots, list sessions
under a root, get stream metadata, and paginated event reads. The retired
append endpoint authenticates and rejects all writes without reading the HTTP
request body; only the in-process recorder writes. Direct server lifecycle
creation and reload inherit the configured recorder even without a registry.
The IDE's Trajectories view uses the server connection and bearer, selects a
project, displays root and child sessions, and provides event input/output,
timing, summary, and raw inspectors.

## Retention, privacy and coverage

Raw model input and tool results can contain sensitive information. Capture
is opt-in, tenant-scoped, and retained independently of transcript deletion;
operators must protect and manage access to the archive database and provide
retention policy before production use. Each event is bounded to 8 MiB.
Serialization/size omissions have an explicit event; database failures are
logged without raw payloads and do not fail the agent. Sequence contiguity
means contiguous *stored* events, not proof that all activity was captured.
Parent cycles and conflicting ancestry are rejected. A process crash can leave an unmatched request or tool call. Partial streaming
deltas, nested Lua calls, auxiliary/background model calls and externally
stored attachments are not separately recorded in this initial version.
The archived inputs and results are inspectable; the trace is not executable
replay or a promise of exact context reconstruction for every provider.
