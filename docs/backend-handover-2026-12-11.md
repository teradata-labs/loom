# Backend handover — 11 December 2026

## Objective

Recover the existing backend work and verify deterministic execution across
graph recall, tools, session history, native trajectories, native tracing and
OTLP export, without paid providers or a running model server.

## Prior implementation discovered

- Fetched `Ejaramillo1/loom:backend-stabilization`: baseline
  `9936feaf0c9619c0cc1f209755f4886c2113322a`. All ten milestones in the
  handover are ancestors. The latest commit already tests a three-call turn
  with a mock tracer; it does not exercise durable stores or OTLP delivery.
- `/home/ed/work/loom-backend-stab` is clean at that baseline. It was read,
  not changed. The implementation checkout is isolated inside the permitted
  workspace at `/home/ed/loom-ide-tauri/backend-handover`.
- `/home/ed/work/loom` holds `feed-native-service` at `9a8c79cc`.
  `/home/ed/work/loom-feed-integration` holds an unfinished integration,
  including a conflict in `cmd/looms/cmd_serve.go` and additional unstaged
  changes. These workspaces were preserved.
- Fetched the FeedService branch and both requested reference branches.
  Desktop reference: `a03daa1952de4b70d982466557df513a3a51502a`.
  Upstream reference: `a7ee9a82293cfebd2ea0b6b3078831f1c627d17f`.
  Neither reference repository was modified.

## Changes implemented

- Embedded tracing previously discarded trace identity, parent identity,
  operation name and precise timestamps when converting spans to eval rows.
  Preserve these in the existing `configuration_json` field under the
  reserved `loom.span` key. Existing attributes remain at their existing
  keys; no migration or dependency is required. Live spans are not mutated.
- Add a regression for exact hierarchy and timestamp preservation, including
  an attribute that tries to occupy the reserved metadata key.
- Add a deterministic lifecycle test for each production tracer mode:
  embedded SQLite and OTLP/HTTP. Both use real session/trajectory persistence,
  real SQLite graph memory and existing scripted providers and probe tools.
  The sequence contains three main-loop calls, two tool executions and two
  graph-recall side-calls. Main-loop usage is 150 input / 75 output tokens;
  the scripted side-calls report zero usage. Main-loop cost is a fixture
  value, not a claim of money spent.
- Reopen session storage before comparing history and trajectory records.
  Verify owner isolation, graph-memory injection, per-call usage, turn usage,
  complete trajectory ordering and a shared turn identifier. For embedded
  spans, close the tracer and read its database independently. For OTLP,
  decode the actual receiver payload, check parent existence and timing,
  session correlation, counts and credential redaction.
- Fix an existing untagged test compilation error: the compaction span test
  depended on a helper in an `fts5`-only file. It now creates its own agent
  and retains all its original assertions.

## Verification

All commands completed successfully on the final source. Backend test data
and caches were directed to workspace-local or temporary directories.

### Backend regression checks

`go test -tags fts5 -timeout 10m -count=1 -json ./pkg/agent
./pkg/observability/... ./pkg/eventlog ./pkg/server ./pkg/llm/...
./pkg/storage/sqlite`: 2,762 top-level tests passed; 5,421 cases including
subtests passed; 14 top-level tests skipped; zero failures. Twenty-two
packages passed and one package had no tests. The process cleared the four
OpenAI endpoint/model override variables, because the inherited DeepSeek
endpoint otherwise breaks the existing OpenAI default-configuration test.
No operator configuration was changed.

`go test ./pkg/agent -run
'^(TestDeterministicFullTurnObservability|TestCompactSession_RecordsASpan)$'
-count=1`: both untagged tests passed after fixing the helper dependency.

The final focused lifecycle run passed both tracer modes: each produced ten
spans, twelve trajectory events and six persisted history messages. Three
main-loop calls account for 225 tokens and two tool calls; graph query and
rerank add two exported side-call spans. The standalone native metadata
regression also passed.

### Backend build check

`go build -buildvcs=false -tags fts5 -o .cache/looms ./cmd/looms`: exit 0.
The earlier ordinary build also succeeded; disabling VCS stamping on the
final run keeps Go from attempting a write to the read-only global module
metadata cache. Output binary: 112,280,352 bytes on the first build.

### Frontend test check

`npm test -- --run`: 31 files passed, 363 tests passed, one todo.

### Frontend build check

`npm run build`: exit 0, built in 54.84 seconds. The existing large-chunk
warning remains.

### Tauri library check

`cargo test --offline --locked --manifest-path src-tauri/Cargo.toml --lib`:
200 passed, zero failed, five ignored. The initial sandbox run had twelve
socket-related failures; the unchanged suite passed with loopback access.

### Native-app check

`cargo test --offline --locked --manifest-path native-app/Cargo.toml`:
23 passed, zero failed. The initial sandbox run had two navigation socket
failures; the unchanged suite passed with loopback access.

### Rust formatting check

`cargo fmt --check --manifest-path src-tauri/Cargo.toml`: exit 0.

### Spatial check

`npm run test:spatial`: exit 0; four viewports, 32 rendered-state captures,
shader failure/retry checks passed; zero browser exceptions.

The Desktop checks validate the existing concurrent checkout. No Desktop
implementation files or another agent's uncommitted changes were staged.

## Remaining limitations

- Existing embedded rows cannot recover metadata that was never stored;
  complete hierarchy metadata is available for newly recorded spans.
- Embedded and OTLP are separate production tracer configurations. This
  increment verifies each; it does not add simultaneous fan-out export.
- `GetTrace` remains an in-memory server trace view. The native persistence
  checks read the existing embedded SQLite rows after shutdown; they do not
  claim that `GetTrace` reloads the full hierarchy from those rows.
- The lifecycle fixture enters through `Agent.Chat`. Server root trace IDs,
  request ownership and gateway authentication are covered by the existing
  server regression suite, rather than by a paid model-backed gateway run.
- Provider usage and cost in this fixture are deterministic test values.
  Graph-recall side-calls are exported, but `TurnUsage` intentionally covers
  main-loop calls as documented by `Response.TurnUsage`.

## Decisions taken

- Use an isolated backend checkout inside the allowed workspace to preserve
  Muse's dirty Desktop checkout and DeepSeek's existing workspaces.
- Extend the existing native eval-row JSON instead of adding a trace store
  or schema, because the existing store already persists completed spans.
- Test embedded and OTLP modes separately because production selects one
  tracer; do not imply simultaneous native and OTLP tracing is configured.
- Keep raw native trajectories opt-in and owner-bound. Export redaction
  protects OTLP; it does not promise to scrub authorized session history.
- Keep side-call accounting distinct from the documented main-loop
  `TurnUsage` contract; no paid calls are made.

## Next functional increment

Integrate the existing FeedService into `backend-stabilization` and verify
an authenticated, durable harness assignment/result exchange. Preserve its
ACLs, evidence integrity, transactional persistence and cursor semantics.
Do not reuse or overwrite the conflicted integration workspace.
