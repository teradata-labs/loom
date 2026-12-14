# Lua Script Engine (`pkg/luasandbox`)

**Status**: ✅ engine implemented with tests (`pkg/luasandbox`), on a vendored, patched
golua (`third_party/golua`). ✅ the agent bridge (`Agent.NewLuaHost`) and the builtin
`run_lua` tool (`pkg/agent`), registered only when `tools.lua.enabled` is true (default
false). ✅ saved scripts: the store (`pkg/luasandbox/store`, file store in
`store/filestore`), `manage_lua_scripts`, `lua_<name>` tools and the Lua script RPCs.

## Overview

An agent often needs several dependent tool calls: run two queries, join them, filter,
retry one that failed. Each call is a full model round trip. The script engine lets the
model send one short Lua program instead. The program runs inside the server process, in
the caller's goroutine, and reaches tools only through a `Host` the embedding code
supplies. This continues the batch-first tool surface (one call doing the work of
several) with control flow added.

The engine is a thin, defensive layer over the pure-Go interpreter
[`github.com/arnodel/golua`](https://github.com/arnodel/golua) v0.3.0 (Lua 5.5,
Apache-2.0), vendored in `third_party/golua` with fifteen fixes: seven since merged upstream and released in v0.4.0, one still open upstream (#133) and seven not
yet proposed (see "Vendored interpreter" below). Its job is to make an untrusted script safe to run in a shared process:
bounded in time, CPU, memory and tool calls, unable to crash or block the host, and
unable to escape through the Lua standard library.

## Design Goals

1. **Bounded.** Every run ends within its wall budget (plus at most one in-flight tool
   call's timeout). CPU, memory and tool-call budgets are hard limits.
2. **Uncatchable limits.** A script cannot `pcall` its way past a budget kill,
   cancellation or a host failure. Run outcomes say whose fault an ending was:
   `script_error`, `budget_exceeded`, `cancelled`, `host_error` (a `Host` method failed)
   or `engine_error` (the interpreter or this package failed).
3. **No new goroutines, no shared state.** A run executes on the caller's goroutine. Runs
   share nothing mutable, so concurrent runs are race-free.
4. **Never crash the process.** No input, script or host misbehaviour panics the caller or
   exhausts the Go stack.
5. **Interpreter-agnostic API.** No golua type appears in the exported API, so the
   interpreter can be replaced without touching any host.
6. **Fail closed.** Unset limits take defaults, oversized limits take ceilings; there is no
   "unlimited".

## Architecture

### System context

```
┌──────────────────────────────────────────────────────────────────────┐
│                         Server process                               │
│                                                                      │
│  [Model] ─ tool call ─▶ ┌────────────────┐                           │
│                         │  run_lua       │  pkg/agent/lua_tool.go    │
│                         │  + bridge      │  pkg/agent/lua_host.go    │
│                         └───────┬────────┘                           │
│                                 │ luasandbox.Run(ctx, prog, lim, host)│
│                                 ▼                                    │
│                         ┌────────────────┐   Host.CallTool           │
│                         │ pkg/luasandbox │ ─────────────────▶ (Host) │
│                         │  one goroutine │ ◀───────────────── result │
│                         └────────────────┘                           │
│                                                    │                 │
│                                                    ▼                 │
│                                      [Executor: admission chain,     │
│                                       permission checker, tools]     │
└──────────────────────────────────────────────────────────────────────┘
```

The engine never sees the executor. The host decides which tools exist and runs them
through the same guarded path as a direct model call: exact-name match against the
advertised set, `Preflight`, then `Executor.ExecuteWithTool` (see "Agent bridge" below).

### Components

```
┌───────────────────────────────────────────────────────────────────────┐
│                           pkg/luasandbox                              │
│                                                                       │
│  run.go ── Run() ─┬─▶ srcguard.go   nesting scan before parsing       │
│                   ├─▶ stdlib.go     fresh runtime, pure libs only,    │
│                   │                 base loaded per runtime, globals  │
│                   ├─▶ hostfn.go     wrapper for every Go function:    │
│                   │                 cancel check, panic recovery,     │
│                   │                 terminate()                       │
│                   ├─▶ pcall.go      pcall/xpcall that re-raise kills  │
│                   ├─▶ toolslib.go   tools.call/must/list/schema,      │
│                   │                 turn.result, result tables        │
│                   ├─▶ convert.go    Lua⇄Go values, charged, bounded   │
│                   └─▶ output.go     capped print/log capture          │
│                                                                       │
│  limits.go  {Limits} defaults, ceilings, Normalize, Clamp             │
│  policy.go  {Policy} tool visibility by trust tier, hard deny list    │
│  gate.go    Gate (fail-fast concurrency), DeriveCapacity              │
│  types.go   Program, Host (interface), CallResult, RunResult          │
└───────────────────────────────────────────────────────────────────────┘
```

### Run sequence

```
Caller            Run                 golua VM              Host
  │                │                     │                    │
  ├─ Run(ctx) ────▶│ normalize limits    │                    │
  │                │ start wall budget   │                    │
  │                │ scan source shape   │                    │
  │                │ new runtime, libs   │                    │
  │                ├─ CallContext(limits)▶                    │
  │                │                     ├─ compile (polls)   │
  │                │                     ├─ tools.call ──┐    │
  │                │                     │  wrap: ctx ok?│    │
  │                │                     │  budget ok?   │    │
  │                │                     ├───────────────┴───▶│ CallTool(ctx w/ timeout)
  │                │                     │◀──────────── result┤
  │                │                     │  charge memory, build result table
  │                │                     │  ... script continues ...
  │                │◀─ return / kill ────┤                    │
  │                │ classify outcome    │                    │
  │                │ convert return value (bounded)           │
  │◀─ RunResult ───┤ close runtime       │                    │
```

### Termination flow

golua enforces hard limits by panicking with `ContextTerminationError` inside the VM; the
nearest resource context recovers it. Each `pcall` opens a child context, so a stock
`pcall` would absorb the kill and let the script continue. The engine's `pcall`/`xpcall`
re-raise in the parent after the protected call returns, level by level, up to the root:

```
root context (limits)          ← CallContext in Run: records the outcome
  └─ pcall child               ← re-raises (pcall.go: afterProtected)
       └─ xpcall child         ← re-raises
            └─ pcall child     ← kill or cancellation happens here
```

The engine's own reasons for ending a run (cancellation, wall budget seen at a host
call, tool-call budget, host failure) are recorded in the run state before raising, so
classification never depends on parsing golua's message text.

## Key Design Decisions

### Interpreter choice

| Option | Memory cap | Stop a loop | Notes |
|---|---|---|---|
| **golua v0.3.0** (chosen) | yes, per run | wall and CPU-tick limits | quota API marked alpha upstream |
| gopher-lua v1.1.2 | none | Go context | most widely used; `string.rep` allocated 200 MB in 8 ms with nothing able to stop it |
| Shopify go-lua | none | none built in | Lua 5.2 |
| WebAssembly runtime | yes | yes | not Lua; larger dependency |

A script must not be able to take the pod down by allocating memory, and of these
options only golua offers a hard per-run memory limit. Its quota API is labelled alpha, so the engine
pins the version, keeps golua imports inside this package, and turns every measured
behaviour it relies on into a regression test.

### Cancellation

golua has no `context.Context` integration, and its stop API (`SetStopLevel`,
`KillContext`) is unusable from another goroutine. The vendored golua adds an
`Interrupt` (upstream PR #133, still open): a flag any goroutine may set, checked on every CPU
charge of the context it is installed in. The engine installs one in the run's root
context and arms it with `context.AfterFunc(runCtx, ...)`, whose goroutine only sets the
flag. A script is therefore stopped at its next interpreter step when the caller cancels,
even if it only computes. A string pattern match (`find`, `match`, `gmatch`, `gsub`) is
one library call that runs in Go and charges its CPU only when it returns, and a
backtracking pattern can run for seconds; the vendored matcher (a loom-only patch, see
`third_party/golua/README.md`) therefore polls the interrupt and the time limit every
1024 matcher steps, so a match stops on time too. Host functions also check `ctx.Err()`
on entry and after any blocking work, so a cancelled run never starts another tool call.

### Source shape guard

golua's parser and compiler are recursive descent with no depth limit. Measured: 1 MiB of
`((((…` or `- - - …` needs more than 128 MiB of Go stack to compile, and Go aborts the
whole process (not just the goroutine) when a stack passes 1 GiB. Reference Lua limits
syntax nesting to 200 levels. `checkSourceShape` tokenizes with golua's own (iterative)
scanner before parsing and rejects:

- more than 200 brackets and blocks open at once;
- more than 2000 tokens in one expression run (operator chains `a..b..c`, unary chains,
  index and call chains `a.b.c`, `f()()`), which nest in the parse tree without
  brackets. An identifier directly after a complete operand starts a new statement and
  resets the run, so long scripts of short statements pass.

### Source preparation under the run limits

The wall budget starts before any work on the source, and every phase of preparing it
honors the run's limits like the script does:

- `checkSourceShape` checks the run context every 256 tokens and returns its error once
  the context ends; `Run` reports that as `cancelled` or as the `wall` budget, like a
  stop during execution.
- Compilation runs inside the limited golua context, so its CPU and memory estimate is
  charged to the run's budgets. The vendored scanner and compilers poll every 256
  tokens, nodes or instructions; the poll terminates the context when the run's
  `Interrupt` has fired (cancellation or the wall budget) or golua's own time limit has
  passed, and the termination unwinds to the run's `CallContext` like a kill during
  execution.

At the 1 MiB source ceiling, a 100 ms wall budget or a cancellation now ends the run
within milliseconds of the deadline; before, preparation ran to the end first (0.3 s,
3.4 s under the race detector).

### Race-free runtime setup

Upstream golua's `base.Load` marked package-level function values (`next`, the `ipairs`
iterator) every time a runtime was created: a data race whenever two runs start at once,
or one starts while another iterates a table (found by `TestConcurrentRunsShareNothing`
under `-race`). The vendored golua declares them once at init (upstream PR #131), so the
engine loads the base library per run. The `package` library is not loaded; `string`,
`table`, `math` and `utf8` are loaded per run.

### Vendored interpreter

Building and attacking the engine (an independent adversarial review, every finding
reproduced in a separate process) turned up six defects in golua v0.3.0 that an embedder
cannot fix safely from outside. A seventh came from CodeQL, once the vendored source was
inside the repository, and an eighth from `go vet`. Review of the engine found six more,
and a later `go vet` with no cached result a seventh (the last seven rows). All are fixed in `third_party/golua`. Of the first eight, upstream merged all but #133
and released them in v0.4.0; #133 is still open. The last seven are not yet in the `ilsiepotamus/golua` fork either. When upstream has released every fix, the directory can be replaced by the module again.

| Defect in v0.3.0 (measured) | Fix | Upstream PR |
|---|---|---|
| A metamethod the VM calls directly (`__index`/`__newindex` functions, operators, comparisons, `__len`, `__concat`, `__close`) runs in a nested interpreter loop that no depth limit counted; ten one-line self-triggering scripts each aborted the process at 1 GB of Go stack | nested loops limited to 1000, a catchable "stack overflow" (under 8 MiB of stack at the limit) | [#132](https://github.com/arnodel/golua/pull/132), merged, in v0.4.0 |
| Tables charged 8% to 29% of what they allocate; real memory reached 10.5 times the budget | tables charged what they allocate (91% to 100% of Go's own count) | [#135](https://github.com/arnodel/golua/pull/135), merged, in v0.4.0 |
| No way to stop a running script from another goroutine | `Interrupt`; `PopContext` restores the parent before charging it | [#133](https://github.com/arnodel/golua/pull/133), open |
| `base.Load` data race between concurrent runtimes | compliance declared once, at init | [#131](https://github.com/arnodel/golua/pull/131), merged, in v0.4.0 |
| Parser and compiler recursion unbounded | 400 syntax levels, matching the reference suite's limits test | [#134](https://github.com/arnodel/golua/pull/134), merged, in v0.4.0 |
| `string.format("%p")` without an argument panicked | returns an error | [#130](https://github.com/arnodel/golua/pull/130), merged, in v0.4.0 |
| 64-bit integers narrowed with a plain `int(n)`, which wraps where `int` is 32 bits (CodeQL reported 26 sites): on linux/386 integer literals were miscompiled, positions wrapped, and `select` and table growth panicked; on every platform `math.ldexp(2.0, math.maxinteger)` returned 0 | conversions saturate or compare in `int64`, `math.ldexp` bounds its exponent, and every narrowing has its bound check next to it; the Go tests and the reference suite pass on linux/386 | [#136](https://github.com/arnodel/golua/pull/136), merged, in v0.4.0 |
| The AST dump (`HWrite`) passed name structs to `%s` and used names as format strings; `go vet` refused to build the package | names rendered as text | [#138](https://github.com/arnodel/golua/pull/138), merged, in v0.4.0 |
| Named vararg tables (`function f(... xs)`) and `table.create` under a memory quota were not charged: 50,000 retained tables cost the same as 50,000 integers | the vararg table charges its header, array part and `n` slot; `table.create` charges its header | not yet proposed |
| `string.match` with a start position past the end slices out of range inside the anchored matcher (a Go panic, an engine error for the run); the #136 saturation added `math.maxinteger` as a trigger | a start past the end returns no match, as in reference Lua | not yet proposed |
| Scanning, parsing and compiling never checked a limit: at the 1 MiB source ceiling they took about 0.3 s (3.4 s under the race detector) before the first limit check, whatever the wall budget or the caller's context | the scanner, the AST compiler and the IR compiler call a poll function every 256 tokens, nodes or instructions; the runtime's poll terminates the current context when its `Interrupt` has fired, it is hard-stopped or it is past its time limit | not yet proposed |
| A string pattern match ran in Go with the whole remaining CPU budget and checked neither the `Interrupt` nor the time limit until it returned: `string.find(string.rep("a", 60), "a*a*a*a*a*a*b")` took about 3.5 s against a 200 ms wall or a cancel at 100 ms, the same for `match`, `gmatch` and `gsub` (the time grows with about the sixth power of the subject length) | the matcher calls the runtime's poll every 1024 steps, so the match ends on time; the matcher also re-raises panics other than an exhausted budget instead of swallowing them | not yet proposed |
| `string.rep(s, n, sep)` with `s` and `sep` both empty has a result of size 0, so the memory charge sees nothing, and then loops n times in Go with no CPU charge and no `Interrupt` poll: `string.rep("", 2^62, "")` did not return within 3 s against a 300 ms wall or a cancel at 100 ms | an empty result returns `""` at once, as in reference Lua | not yet proposed |
| Expanding a named vararg table whose `n` is larger than its array part allocated `n` values uncharged, and a script controls `n` up to 2^30 - 1: with a 32 MiB budget and `xs.n = 1 << 24`, passing `...` to a call grew the heap by 384 MiB before the memory limit fired, and `{...}` ran to completion | the expansion charges `n` values of memory and `n` CPU before it allocates | not yet proposed |
| `Parser.Stat` ended with a `return nil, nil` after a `switch` whose every case returns; `go vet` reports it as unreachable code and fails whenever it vets the package with no cached result | the statement is removed; behaviour is unchanged | not yet proposed |

Before the fixes were in place the engine carried workarounds: function-valued
VM metamethods were refused, capacity planning assumed 12 times the budget, and
cancellation of pure computation waited for the CPU budget. All three are gone.

### Memory accounting at the boundary

golua charges values the VM creates, but not values Go code creates. Every string and
table the engine hands to a script (`args`, tool results, decoded JSON, schemas, metatable copies) is charged its
real cost first (string length plus header, table overhead, per-entry cost). A nested
call's result above `MaxCallResultBytes` is truncated before conversion (text keeps head
and tail; structured data becomes a summary with a JSON preview). Converting Lua values to
Go stops at the first entry that cannot fit and charges CPU per entry visited, so
`json.encode` of a huge table fails fast instead of building uncharged temporaries.

The size of a host result is measured without encoding it, so the measurement must
equal what `encoding/json` would write. The bytes it writes for control characters,
`<`, `>`, `&`, U+2028, U+2029 and invalid UTF-8 changed between Go releases: Go 1.22
writes backspace and form feed as two-byte escapes, and Go 1.27 writes an invalid byte
as a raw U+FFFD (3 bytes) instead of a six-byte escape. The measurer therefore reads
those lengths from `encoding/json` when the package loads. Before, they were written
down: the measurement was 3 bytes long for each invalid byte on Go 1.27, and 4 bytes
long for each backspace or form feed on every release since Go 1.22.
### Agent bridge (`pkg/agent`)

`Agent.NewLuaHost(ctx, LuaHostOptions)` builds the `Host` for one run, and `RunLuaTool`
(`run_lua`) calls it. Every rule below fails closed.

- **Visible set.** The bridge uses the exact tools the model was shown for the provider
  call that requested the run. `dispatchOneCall` records that projection on each tool
  call's context: `advertisedTools(session)` after `recovery.activeTools`, so
  circuit-broken, permission-disabled and not-yet-activated tools are excluded. The
  bridge never re-derives the set, which could widen it, and refuses to start when the
  context carries none. A `run_lua` call parked for approval keeps its requesting
  call's projection: the park records the names, and the resume narrows the
  resume-time set to them, so nothing registered or re-enabled while the batch waited
  becomes visible; a parked row without the record gets no projection and the run is
  refused (`docs/architecture/hitl-park-and-resume.md` §3.2). A crashed batch has no
  record either: `ResumeSession` dispatches its never-attempted calls with no
  projection, and a re-park from it records none, so `run_lua` is refused there too.
- **Filtering.** `Policy.Visible(projection, trust)` then applies the engine's hard-deny
  list, the reserved names (`run_lua`, `manage_lua_scripts`, `lua_*`, added by the bridge
  whatever the host configured), `Deny`, `DenyForShared` for scripts the runner did not
  write, and `Allow`. A saved script's `requires` narrows the set further.
- **Admission.** A nested call must match the visible set by exact name; an unknown name
  never reaches `Executor.Execute`, whose dynamic registration could pull in a tool the
  model never saw. `Preflight` runs first with any approval grant hidden
  (`shuttle.ContextWithoutAskGrant`): `Ask` returns `approval_required` and `Deny`
  returns `permission_denied`, so a script neither inherits an approval nor waits for a
  human. The call then runs through `ExecuteWithTool` under a deny grant, so a hook that
  answers `Ask` only at execution time (state changed since `Preflight`) is resolved at
  once from the grant instead of reaching the blocking resolver. That deny grant is the
  only `AskGrant` the bridge installs. A script runner must never expose
  `shuttle.ContextWithAskGrant`, or any other way to build an approved grant, to script
  code: an approved grant on a nested call's context lifts every `Ask` the chain returns
  for it, with no person having seen the call.
- **Guards.** `NewLuaHost` and `RegisterRunLuaTool` refuse when the executor has neither
  an admission chain nor a permission checker (`Executor.HasAdmissionGuards`), and when
  the call has no session.
- **Not done by the bridge:** tool rows, deduplication, the circuit breaker and the
  per-turn tool budget. Those belong to model calls, and the script is one model call.
  Each nested call gets a `lua.tool_call` span, and the run a `lua.run` span.

`run_lua` takes a fail-fast gate slot (returned on every path), resolves saved scripts
through a `ScriptResolver` function supplied by the host (nil until saved scripts
exist), clamps `timeout_seconds` to the policy, and maps each outcome to an error code.
`Result.Metadata["lua.run"]` carries the run record for audit.

On `looms serve`, the `tools.lua` block (`cmd/looms/lua_tools.go`) builds one policy and
one gate for the server. The gate is sized by `DeriveCapacity` from the process memory
limit, and `max_concurrent_runs` can only lower it. `run_lua` registers on agents that
list it in `tools.builtin`, through serve's own agent loops and through
`RegistryConfig.RunLuaTool` for registry-built agents.

### Saved scripts

`store.ScriptStore` is the interface hosts implement; loom's is `filestore` (one directory,
temp-file-and-rename writes). One persistence mutex serializes each write, and the index
lock is held only for map operations, so reads never wait on file I/O and no lock is held
while a script runs. `luasandbox.Check(ctx, name, source, lim)` compiles a script without
running it, and saves must pass it. It is bounded like a run: the wall, CPU and memory
budgets of `lim` apply and it stops when `ctx` ends, so saving a 1 MiB source cannot hold
a caller past its deadline (`TestCheckHonorsContextAndWall`). A check that stopped early
returns an error wrapping `context.Canceled` or `context.DeadlineExceeded`, which
`store.ValidateScript` passes through instead of reporting an invalid script.

Publishing (a flag on the script) and attaching (an entry per agent) are separate. An agent
registers `lua_<name>` for each published script attached to it, or named by a `lua://`
custom tool, through `Agent.RegisterLuaScriptTools`. The registry calls it after its
builtin-tool filter. A `ScriptTool` re-reads the script on every call, so unpublishing or
deleting takes effect on every agent at once without rebuilding them. It runs through the
same path as `run_lua` (`runResolved`), with the script's `requires` as the visible-set
bound.

## Guarantees and their tests

| Guarantee | Test |
|---|---|
| Budget kills for loops, table growth, `string.rep`, doubling, `table.concat`, `gsub`, `string.format`, `string.pack`, `__tostring`, huge error values, deep recursion, finalizer and `<close>` loops | `TestBudgetsStopHostileScripts` |
| Kills inside `pcall` still end the run | same, `memory bomb inside pcall`, `loop inside pcall` |
| Cancellation passes three nested `pcall`/`xpcall` levels with nothing printed | `TestCancelPassesThroughEveryPcall` |
| Cancellation during a tool call and during `time.sleep` | `TestCancelDuringToolCall`, `TestCancelDuringSleep` |
| A caller deadline reports as cancellation, a wall budget as a budget | `TestCallerDeadlineIsCancellation`, `TestWallBudgetDuringToolCall` |
| Tool-call budget cannot be dodged with `pcall` | `TestToolCallBudget` |
| Host panics, errors and nil results end the run as `host_error`; panic text stays out of model-facing errors | `TestHostFailuresEndTheRun` |
| Tool results are charged to memory | `TestToolResultsAreChargedToMemory` |
| Dangerous globals absent; pure libraries work under all limits | `TestDangerousGlobalsAreAbsent`, `TestPureLibrariesWorkUnderLimits` |
| Deep nesting rejected before parsing; ordinary code accepted | `TestSourceGuardRejectsDeepNesting`, `TestSourceGuardAcceptsOrdinaryCode` |
| Wall budget, caller deadline and cancellation bind while a source at the size ceiling is checked, parsed and compiled | `TestSourcePreparationHonorsRunLimits`, `TestShapeGuardStopsWhenContextEnds`, `TestGoluaPreparationPolls`, `TestGoluaCompileStopsWhenInterrupted` |
| No goroutine outlives a run | `TestNoGoroutineOutlivesARun` |
| Concurrent runs share nothing (run with `-race`) | `TestConcurrentRunsShareNothing` |
| Forbidden golua APIs and libraries never used | `TestForbiddenAPIs` |
| golua limit messages the classifier depends on | `TestGoluaLimitMessagesArePinned` |
| Arbitrary source never panics, hangs or yields an unknown outcome | `FuzzRun` (2.7 million executions in 60 s, no failure; the corpus includes the metamethod-recursion class) |
| Metamethod recursion is a catchable error, not a process crash | `TestMetamethodRecursionIsACatchableError` (each script aborted the process on upstream v0.3.0) |
| Metamethods of every kind work | `TestMetamethodsWork` |
| Cancellation stops pure computation immediately, through nested `pcall` | `TestPureComputeCancellationIsImmediate` |
| `string.rep` with an empty string and an empty separator returns `""` at once, so even `n = 2^62` ends within the wall budget and a loop of such calls stops at a cancel | `TestBudgetsStopHostileScripts` (the `empty string.rep` subtests) |
| Expanding a named vararg table is charged before it allocates, at both expansion sites | `TestNamedVarargExpansionIsCharged` |
| Internal panics end the run as `engine_error`, not `host_error` | `TestInternalPanicsAreEngineErrors`, `TestFormatPWithoutArgumentIsAnError` |
| Error text is bounded and carries no heap addresses | `TestErrorTextIsBounded` |
| Converting a huge table fails fast | `TestConversionIsBoundedBeforeAllocating` |
| `table.concat` gives the same results and errors on both paths, and a budget-killed concat of a plain table allocates no result | `TestConcatPathsAgree`, `TestConcatChargesBeforeAllocating` |
| A failed or cancelled host yields no accepted result, even when the script hides the failure | `TestFailedOrCancelledHostYieldsNoAcceptedResult`, `TestNoToolCallStartsAfterCancellation`, `TestToolLevelFailureIsDataNotAcceptance` |
| The worst measured process memory of a budget-killed run stays within `PeakMemoryOverhead` (normal builds) | `TestMeasureMemoryHeadroom` (opt-in) |
| Measured JSON size equals `encoding/json` on the toolchain that built the binary (every byte, U+2028/U+2029, cut and invalid sequences, 2000 seeded strings) | `TestQuotedLenMatchesEncodingJSONOnThisToolchain`, `TestMeasureJSONMatchesEncodingJSON` |
| `gsub` string replacements give the same results and errors as upstream's regexp expansion | `TestGsubReplacementMatchesUpstream` |
| `gsub` with only empty substitutions returns `""` | `TestGsubEmptyResult` |
| `gsub` is charged CPU per match, and a CPU budget stops a `gsub` loop | `TestGsubChargesCPUPerMatch`, `TestGsubTicksPerSecondNearPlainLua` |
| Nesting limits cannot multiply across levels; long flat scripts pass | `TestSourceGuardBoundsTotalNesting`, `TestSourceGuardAllowsLongFlatScripts` |

## Measured Behaviour

Apple M-series, `CGO_ENABLED=0`, vendored golua (probes on Go 1.25.3, tests on Go 1.26.5):

| Measurement | Value |
|---|---|
| Runtime creation | about 45 µs |
| CPU ticks per second of plain Lua | about 2×10⁸ (call-heavy code about 6×10⁷) |
| Peak process memory of a budget-killed run, tables | 0.8× to 1.25× the budget |
| Peak process memory of a budget-killed run, small strings and closures | 2.0× to 2.7× the budget (golua does not charge string headers or the full closure size) |
| Same, measured 2026-11-06 at a 32 MiB budget, go1.26.5 (`TestMeasureMemoryHeadroom`, `LUASANDBOX_MEASURE=1`) | worst case closures, 2.5× to 2.6× on windows/amd64 and linux/amd64; `table.concat` was 2.1× to 3.13× on linux/amd64 before the exact-size path and is now below 0.1× |
| Same under the race detector | process memory up to 4.5× (`table.concat`, before the fix) while heap ratios match normal builds; the race runtime changes allocation and release timing, so the factor is checked on normal builds only |
| Go-function and nested-loop nesting | capped at 1000 levels ("stack overflow" Lua error) |

`DeriveCapacity` plans for 3× (the worst measured ratio, rounded up): concurrent runs at
their worst-case peak may use at most 40% of the process memory limit. The default
per-run budget is 128 MiB (about 384 MB worst case); a 4 GiB pod runs 4 at once.

## Known Limitations

- **Memory is total allocation.** Garbage collection does not credit the budget, and
  small strings and closures hold up to about 2.7× their charge in real memory. Capacity
  planning uses 3×.
- **No coroutines.** golua runs each coroutine on its own goroutine and suspended ones
  survive `Runtime.Close`, so the library is not loaded. (Upstream golua's coroutine
  tests also report data races under `-race`; the engine never reaches that code.)
- **Lua 5.5, golua dialect.** `_VERSION` is `Golua 5.5`, and Lua 5.5 syntax is accepted:
  `global` declarations and named varargs (`function f(... xs)`). `error` inside `pcall`
  prefixes a position where reference Lua does not; numbers are not coerced to strings for tool names.
- **JSON nulls.** Object fields that are null are dropped; null array elements become
  `json.null` so positions survive. An empty table encodes as `{}`.
- **YOLO counts as a guard.** loom defaults to `tools.permissions.yolo: true`, which
  installs a permission checker that admits every call. `run_lua` then registers, and
  its scripts are exactly as guarded as direct calls: not at all. Configure
  `tools.hooks` (or turn YOLO off) before enabling `tools.lua` on a shared server.

## Upstream Status

The first eight fixes above went upstream as PRs #130 to #136 and #138 from the
`ilsiepotamus/golua` fork. arnodel/golua merged #130, #131, #132, #134, #135, #136 and #138
on 2026-10-11 and released them in v0.4.0; #133 (`Interrupt`) is still open (checked
2026-11-05). The vendored copy is still based on v0.3.0. The last seven are not yet in the fork or proposed upstream. Not proposed: `SetStopLevel(HardStop)` on a context that is not current kills it
immediately, raising the termination from the current context, so a `pcall` swallows it
and the stopped context is left killed and current. The engine does not use
`SetStopLevel`. Upstream's coroutine data races (above) are also not addressed.

## Related Work

- Batch-first builtin tools: `execute_query`, `edit_files`, batched `file_read` /
  `file_write` (loom PR #329).
- Admission chain and `AskGrant`: `pkg/shuttle/admission_*.go`, `ask_grant.go`. The bridge
  strips any grant with `shuttle.ContextWithoutAskGrant` for `Preflight`, so an approval
  granted for one call never covers the calls a script makes.
- HITL park and resume: `docs/architecture/hitl-park-and-resume.md`. Scripts do not park;
  a tool that needs approval returns `approval_required` to the script.
