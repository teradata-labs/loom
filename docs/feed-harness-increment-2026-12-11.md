# FeedService harness increment — 11 December 2026

## Objective

Integrate the existing durable FeedService and verify one complete assignment,
progress and evidence-backed completion exchange between independent harness
identities. Reuse its authentication, ACLs, evidence registry and persistence.

## Prior implementation discovered

`Ejaramillo1/loom:feed-native-service` at `9a8c79cc` already contains the ledger,
SQLite store, migrations 15–17, generated gRPC/HTTP contract, evidence registry,
transactional ACL checks, authenticated replay cursors and TLS gateway support.
The branch diverged before native trajectories. The existing unfinished
`/home/ed/work/loom-feed-integration` workspace has conflicts and concurrent
unstaged work, and was not modified.

The observability increment was published first at
`60a38a34c7e6ffdee56cfbf40fed3f0fc2592de9`, including signed prerequisite
`0d7c64dae92971845f790e8295f4b04ac276e11c`.

## Changes implemented

- Integrated the FeedService branch's changes relative to its common ancestor
  `e10204d1`, preserving the newer backend work. No branch merge, rebase, reset,
  source-file deletion or change to dependencies was performed.
- Resolved overlap in daemon wiring, HTTP gateway construction and the SQLite
  provider. Retained existing trajectory, HITL, task, skills and project-session
  routes and their authorization. Added FeedService registration and verified
  TLS credentials to the existing gateway.
- Fixed migration ordering for already deployed trajectory schemas: version 18
  could exist while versions 15–17 were absent. The existing known-drift repair
  now applies these exact missing feed migrations before validation. It retains
  validation for other gaps and uses the original transactional migrations.
- Added upgrade regressions for version-18 databases with no feed schema,
  version 15, or version 16. They preserve the trajectory runtime identity and
  check repeated startup. Updated older feed upgrade fixtures to roll back to
  their intended historical version rather than assume version 17 is latest.
- Added a complete HTTPS/gRPC workflow with two verified JWT subjects:
  assignment, worker read, progress, immutable JSON evidence registration,
  evidence-backed completion, daemon/database restart, idempotent retry and
  coordinator cursor polling. It verifies three events, one artifact,
  authenticated authors, assignment links, correlation and outsider denial.
- Documented the programmatic workflow and upgrade contract in
  `docs/reference/feed-service.md`. No additional messaging system was added.

## Verification

### Backend regression checks

Final per-package results: **3,040 top-level tests passed**, **6,015 cases
including subtests passed**, **18 top-level skips**, **zero remaining
failures**. Twenty-seven packages passed; two packages have no tests.

The regression command used `go test -tags fts5 -timeout 10m -count=1 -json`
against `./pkg/agent`, `./pkg/observability/...`, `./pkg/eventlog`,
`./pkg/server`, `./pkg/llm/...`, `./pkg/storage/sqlite`,
`./pkg/storage/backend`, `./pkg/feed`, `./pkg/tls`,
`./pkg/backends/supabase`, `./internal/sqlitedriver`, and `./cmd/looms`.
Operator endpoint/model overrides were cleared only in the test process;
paid-provider live-test flags were off. Storage and caches were local fixtures.

The initial workflow fixture was rejected by existing validation: author fields
must be empty and evidence content must be JSON. Those fixtures were corrected
without changing validation. The complete final `./pkg/server` suite was then
rerun with the same test flags: **988 cases passed**, six skips, exit 0. The
aggregate above replaces the earlier server run with this final rerun; it does
not count an initial failed run as successful or double-count the rerun.

The complete TLS/JWT harness workflow passed with three persisted events and
one evidence artifact after restart and completion retry. All three native
trajectory-to-feed upgrade scenarios and existing feed ACL/evidence/cursor
regressions passed. Existing observability lifecycle tests still pass.

### Backend build check

`go build -buildvcs=false -tags fts5 -o .cache/looms ./cmd/looms`: exit 0.
`git diff --check`: exit 0. No `go.mod` or `go.sum` changes.

### Frontend test check

`npm test -- --run`: 363 passed, one todo, 31 files passed, exit 0.

### Frontend build check

`npm run build`: exit 0, built in 18.18 seconds. Existing bundle-size warnings
remain; no frontend implementation was changed.

### Tauri library check

`cargo test --offline --locked --manifest-path src-tauri/Cargo.toml --lib`:
200 passed, zero failed, five ignored; exit 0 with loopback access.

### Native-app check

`cargo test --offline --locked --manifest-path native-app/Cargo.toml`:
23 passed, zero failed; exit 0 with loopback access.

### Rust formatting check

`cargo fmt --check --manifest-path src-tauri/Cargo.toml`: exit 0.

### Spatial check

`npm run test:spatial`: exit 0; four viewports, 32 rendered-state captures,
shader failure/retry passed, zero browser exceptions.

## Repository and branch

`https://github.com/Ejaramillo1/loom`, branch `backend-stabilization`, isolated
checkout `/home/ed/loom-ide-tauri/backend-handover`. The original Desktop tree
and all other backend workspaces remain outside this increment's changes.

## Decisions taken

- Integrate the existing FeedService implementation instead of introducing a
  messaging abstraction, queue, new dependency or second durable log.
- Preserve the established gateway constructor and routing wrapper; adapt the
  incoming integration fixture to those interfaces to retain all newer routes.
- Repair only the known missing feed migrations after native trajectory
  migration 18; do not weaken the general schema consistency check.
- Keep fixture evidence as valid JSON and leave author fields empty, matching
  the existing API's validation rather than relaxing it for a test.
- Keep project ACL provisioning inside isolated tests. No running environment's
  accounts or permissions were changed.

## Remaining limitations

The reused implementation provides a SQLite FeedStore. PostgreSQL does not yet
provide this optional backend interface. The workflow test runs real local
transport and persistence with fixture identities; it does not claim that the
running ChatGPT or Muse harnesses are configured to poll a deployed daemon.
Live cutover requires deployment of the signed backend build, independently
provisioned JWT identities/project rights and harness clients configured with
the endpoint and their own saved cursors. No real credentials were requested,
created, copied or published, and no daemon was restarted or reconfigured.

The feed is a generic authenticated event log. It does not itself authorize
actions described in assignments, implement Workbench approval policy or provide
exactly-once external execution. Those boundaries are unchanged from the source
implementation.

## Next functional increment

Check Backend–Desktop API compatibility against the fetched
`desktop-stabilization` reference, then wire one authorized live harness pair
through the existing feed once deployment and identity provisioning are available.
