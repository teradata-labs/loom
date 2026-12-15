# Workflow State Machine Reference

**Version**: v1.4.0 (the pattern is listed under "Unreleased" in `CHANGELOG.md`)

**Status**: ⚠️ Partial. The engine walks, parks and resumes a machine, with tests, in `pkg/orchestration`. A parked run can be resumed only by `looms workflow resume`; `looms serve` and its scheduler keep no checkpoint. See [Limitations](#limitations).

**Tests**: `go test -tags fts5 -race -short ./pkg/orchestration ./pkg/orchestration/workflowdef` passes with no race reported; the statement coverage is 87.2% for `pkg/orchestration` and 94.4% for `pkg/orchestration/workflowdef` (the loader and the checks of the definition), each from its own tests (`-coverprofile`, 2026-12-14). The test machines are in `pkg/orchestration/testdata/machines/`; `lookup.yaml` there has a tool state with `route_on: status`, `args` and `output_var`.

A `state-machine` workflow is a graph of named states. A run walks it: it runs a state, reads the signal the state ends with, looks the signal up in the state's `route` table, and goes to the state the route names. The same state may be visited any number of times. A move is a map lookup: it makes no LLM call. Models run only inside agent states.

The proto is `StateMachinePattern` in `proto/loom/v1/orchestration.proto` (`WorkflowPattern.state_machine`, field 11). The YAML loader is `LoadStateMachine` in the leaf package `pkg/orchestration/workflowdef` (`machine_yaml.go`); `pkg/orchestration` and `pkg/validation` both call it; the engine is `StateMachineExecutor` in `pkg/orchestration/state_machine_executor.go`, `delegate.go`, `manager.go`, `tool_state.go` and `wait_state.go`.

## Table of Contents

- [Quick Reference](#quick-reference)
- [Machine Keys](#machine-keys)
  - [What the Loader Refuses](#what-the-loader-refuses)
- [States and Signals](#states-and-signals)
- [Agent States](#agent-states)
- [Tool States](#tool-states)
  - [Typed Arguments (`args`)](#typed-arguments-args)
  - [Keeping the Output (`output_var`)](#keeping-the-output-output_var)
  - [Routing on Status (`route_on: status`)](#routing-on-status-route_on-status)
- [Wait States](#wait-states)
  - [The Three Ways Through a Wait](#the-three-ways-through-a-wait)
  - [A Wait in a Child](#a-wait-in-a-child)
- [Delegate States](#delegate-states)
- [The Manager Seat](#the-manager-seat)
- [Edges](#edges)
- [Run Variables](#run-variables)
- [Bounds and Parks](#bounds-and-parks)
- [What the Host Provides](#what-the-host-provides)
  - [What a `ToolExecutor` Must Return](#what-a-toolexecutor-must-return)
  - [Checks Before Any State Runs](#checks-before-any-state-runs)
- [Cost and Trace](#cost-and-trace)
- [Example](#example)
- [Limitations](#limitations)
- [See Also](#see-also)

## Quick Reference

| Aspect | Behavior |
|--------|----------|
| Pattern type | `spec.type: state-machine` |
| Required | `entry_state`, a non-empty `states` map, at least one `terminal: true` state |
| State kinds | agent, tool, delegate, wait (exactly one body), or terminal (a body is optional; a wait state is not terminal) |
| Signal | The last line of a state's output that is not blank and not a code fence, or the `signal` field of a JSON object that ends the output. Compared in lower case, with surrounding spaces and trailing `.` or `!` removed |
| Unrouted signal | The run parks (`SUSPEND_REASON_UNROUTABLE`), or bubbles in a nested run (`bubble_signals`) |
| Tool state `route_on` | `signal` (the default): the tool state routes on the word its output ends with, as an agent state does. `status`: it routes `ok` when the call succeeded and `error` when it failed, and its output is data ([Routing on Status](#routing-on-status-route_on-status)) |
| Done convention | A child machine that ends in the terminal state `DONE` (any case) is done (`DoneTerminal`); its parent hears the signal `done` (`DoneSignal`) |
| Manager | `logic_seat` names an agent state that hears every escalation a step does not route itself, and can send the walk back to any step by name |
| Bounds | `max_transitions` (default 100), `max_cost_usd` (0 = no cap), a gate per state |
| Parks | gate, unroutable, cost cap, transition bound, nested, bubbled, error, timer (a wait state whose time has not come) |
| Resume | On the machine as defined at resume time; the checkpoint holds no copy or fingerprint of it |

## Machine Keys

Keys under `spec:`. The loader reads each key with its type and refuses what it does not read; see [What the Loader Refuses](#what-the-loader-refuses). Numbers must be YAML numbers: a quoted number such as `"5"` is refused.

| Key | Type | Default | What the engine does |
|-----|------|---------|----------------------|
| `entry_state` | string | required | The state the walk starts in. Must be a key of `states`. |
| `states` | map of name → state | required | The graph. State names are case-sensitive. |
| `max_transitions` | int | 100 when unset or ≤ 0 | Bound on entries into one loopback state; see [Bounds and Parks](#bounds-and-parks). |
| `loopback_states` | list of state names | empty = every state | The states whose entries count toward `max_transitions`. |
| `max_cost_usd` | number | 0 = no cap | Cost ceiling for the whole run, children included. |
| `dir` | string | empty | The run's folder: `{loom_dir}`, the base of `agent_dir` and of each child's folder. Held to the host's allowed folders. A relative value is placed under the first allowed folder. The engine does not create it. |
| `agent_dir` | string | empty | Where agent states work. Interpolated with `{loom_dir}`, `{loom_run}` and run variables; see [Agent States](#agent-states). |
| `logic_seat` | string | empty | The manager state; see [The Manager Seat](#the-manager-seat). |
| `signal_fields` | map of signal → list of field names | empty | Fields an agent state's JSON signal object must carry for that signal. An entry for a signal that no agent state can end with is refused at load. |
| `bubble_signals` | list of signals | empty | Signals that, unrouted in a nested run, park and rise to the run that started it (`SUSPEND_REASON_BUBBLED`). Ignored at the top. |

Keys of a state:

| Key | Type | What the engine does |
|-----|------|----------------------|
| `agent` / `tool` / `delegate` / `wait` | object | The body. A non-terminal state needs exactly one. |
| `terminal` | bool | Ends the run in this state. `route` is ignored. A terminal state with a body runs the body first. A wait state cannot be terminal. |
| `route` | map of signal → edge | The legal routes. Keys are lower-cased at load. An edge is a state name, or an object ([Edges](#edges)). A tool state with `route_on: status` has the keys `ok` and `error` and no other ([Routing on Status](#routing-on-status-route_on-status)). A wait state has the key `done` and no other ([Wait States](#wait-states)). |
| `vocab` | list of signals | For an agent state: the signals it may end with. Empty means the route keys. Read only for agent states. Refused on a wait state. |
| `hitl_gate` | object | A person's gate after the body, before routing; see [Bounds and Parks](#bounds-and-parks). Refused on a wait state. |

### What the Loader Refuses

The YAML loader of a state machine refuses what it does not read. Each refusal names the path of the key in the file. There is one loader (`pkg/orchestration/workflowdef`), and every command that accepts a state machine runs it; see [Checks Before Any State Runs](#checks-before-any-state-runs) for which command runs what. It reads the states, the edges and the other mappings in the order of their names, so a file with more than one defect is refused for the same one each time.

| Refused | Example of the refusal |
|---------|------------------------|
| A key it does not know, at every level: the spec, a state, an agent, tool, delegate or wait body, an edge, a hook, a `next_tool`, a gate | `spec.states.CHECK.rout: unknown key; the keys here are agent, delegate, hitl_gate, route, terminal, tool, vocab, wait` |
| A value of another type than the key has | `spec.max_cost_usd: must be a number, got the string "5"`; `spec.loopback_states: must be a list, got the string "DO"` |
| A `signal_fields` entry for a signal that no agent state can end with | `spec.signal_fields.checked: no agent state can end with the signal "checked", ...` |
| A state with two bodies, a tool without `name`, a delegate that names no workflow, an edge with both `next_state` and `next_tool` | `spec.states.CHECK.route.again: names both a destination (next_state) and a tool to compute one (next_tool)` |
| A tool's `output_var` written as an empty string | `spec.states.LOOKUP.tool.output_var: must name a run variable; it is empty` |
| A wait's key written with the value that means "not set": `seconds: 0`, `until: ""`, `from_var: ""` | `spec.states.COOL_DOWN.wait.seconds: must be from 1 to 315360000 (MaxWaitSeconds, ten years of 365 days), got 0` |
| A wait's `until` that is not in quotes, which YAML reads as a date and not as text | `spec.states.COOL_DOWN.wait.until: must be a time in RFC 3339 written in quotes, for example "2027-01-31T09:00:00Z"; without quotes YAML reads it as a date and not as text` |
| In a tool's `args`: a value that is not a string, a number, a boolean, null, a list or a mapping with string keys (a date that is not in quotes is one); a number that is not finite; a number beyond ±(2^53 − 1), written as an integer or as a float | `spec.states.LOOKUP.tool.args.id: the integer 9007199254740993 is beyond what a number holds exactly (2^53 - 1 = 9007199254740991); write it as a string` |

The types are those of the tables on this page. An integer key (`max_transitions`, `max_parallel`, a gate's `timeout_seconds` and `max_revisions`, a wait's `seconds`) takes a whole number, not a fraction. A whole number written as a float (`40.0`, `1e+06`) is taken: a definition that came through JSON, such as the weaver's, holds its numbers that way. A list of words (`loopback_states`, `bubble_signals`, `vocab`, `dismiss`, `inherit`, a signal's fields) takes strings; a number or a boolean in it is taken as its text. A tool's `params` and a delegate's `vars` take a string, a number or a boolean for each value, which becomes a string; a list or a mapping is refused. A tool's `args` is data: the loader does not refuse a key inside it, and each value keeps its type ([Typed Arguments (`args`)](#typed-arguments-args)). A key of these tables that is written with no value is a key that is not there. A state, or an entry of `signal_fields`, that is written with no value is refused. An agent state can end with a signal that its `route` names or that is in its `vocab`, and with `escalate`; an agent state with no `route` and no `vocab` can end with any signal; the manager can also end with the name of each step in lower case.

A child machine written into a delegate state is read by the same loader, with its path (`spec.states.DEV.delegate.workflow.states.A.rout`). A child of another pattern type is read by that pattern's loader, which is in `pkg/orchestration`; `looms validate` and the weaver do not read such a child (see [Limitations](#limitations)). The loaders of the other patterns are not strict in this way: they ignore a key they do not know, and most of their numbers keep the default when the value is quoted.

Every other defect that the definition alone shows is refused by one function, `orchestration.ValidateStateMachine`, which the loader and the engine both call; see [Checks Before Any State Runs](#checks-before-any-state-runs).

## States and Signals

| Kind | Produces its signal from | Cost |
|------|--------------------------|------|
| agent | The model's reply | The turn's tokens and calls |
| tool | The tool's output text (the `stdout`, `output`, `content`, `text` or `result` field of a map result; else the whole result). With `route_on: status`: whether the call succeeded, and the output is not read ([Routing on Status](#routing-on-status-route_on-status)) | None |
| delegate | How its children ended ([Delegate States](#delegate-states)) | What the children spent |
| wait | The engine gives `done` when the wait is over. The state has no output of its own, and nothing is read for a signal ([Wait States](#wait-states)) | None |
| terminal | No signal: the run ends | None |

A signal is a bare word on the last line, or a JSON object that ends the output (it may span up to 200 lines):

```text
The draft covers the three cases.
{"signal": "drafted", "summary": "three cases", "vars": {"draft": "v2"}}
```

The engine reads `signal` to route and `vars` to set [run variables](#run-variables). Everything above the signal, plus the object's other fields (here `summary`, as indented JSON), is the message handed to the next state (`{loom_message}`, and the "message in flight" of the next agent turn). For a tool state, `vars` may set any name that does not begin with `__`.

**Unusable answers (agent states only).** The engine sends an answer back to the agent once, with the line it read and what is wrong, when the signal is outside the state's vocabulary and not routed, or when a signal in `signal_fields` lacks a field. Still unusable, the answer becomes the state's `escalate`. A signal inside the vocabulary that the route does not name is the step's own choice: it is not sent back.

**Unrouted signals.** A signal the route does not name parks the run with `SUSPEND_REASON_UNROUTABLE`. In a nested run, a signal listed in `bubble_signals` parks with `SUSPEND_REASON_BUBBLED` instead. In a managed machine, `escalate` is routed to the manager ([The Manager Seat](#the-manager-seat)). A tool state with `route_on: status` has no unrouted signal: the engine gives it `ok` or `error`.

**The way out.** Every agent state may end with `escalate`. The engine adds it to the state's legal signals, ends every agent turn that has legal signals with their list (and the `signal_fields` each needs), and appends an instruction on how to escalate to the instructions of every agent state that has a route or a vocabulary, except the manager.

**A step that could not run.** For example a failed model call, a failed tool (an error, or a result with `Success: false`) unless the state routes on its status and has an `error` route, a tool call that was refused, a list or budget a delegate cannot use, an `agent_dir` it cannot place, or a wait state whose `from_var` gives no time: in a machine with a manager here or above, the engine records the failure as the step's `escalate` (`escalated` for a delegate state) and routes it. Otherwise, and for the manager's own step, the run parks with `SUSPEND_REASON_ERROR` and the checkpoint's `error`.

## Agent States

| Key | Type | Default | What the engine does |
|-----|------|---------|----------------------|
| `agent_id` | string | required | The agent. It must have an event log. |
| `instructions` | string | empty | Sent on every turn of this state, after the line `Step <STATE>`. Interpolated with `{loom_dir}`, `{loom_state}`, `{loom_message}`, `{loom_run}` and run variables. |
| `session_key_suffix` | string | empty | Appended to the conversation id: `<run>-<agent_id>-<suffix>`. Interpolated with `{loom_dir}` and run variables, so `"{suite}"` gives one conversation per suite. |
| `fork_of` | string | empty | An agent id of this run. On this seat's first turn, the engine copies the conversation `<run>-<fork_of>` and continues it. A parent that does not exist is a cold start, not an error. |

`mint_prompt` and `resume_prompt` are refused at load; the key is `instructions`.

**Conversations.** A seat's conversation is `<run>-<agent_id>`, plus `-<suffix>`. It has no state in its id, so one agent used by several states keeps one conversation across them and across visits. Two states share a conversation by naming the same agent and suffix. A run variable `session:<agent_id>` puts the agent in that existing conversation instead; `fork:<agent_id>` names the conversation to copy and wins over `fork_of`. If another turn holds the conversation, the step tries again every 2 seconds until the run is stopped.

**What a turn carries.** `Step <STATE>`, the instructions, the way out, the message in flight, a person's revision feedback, the working folder (`agent_dir`), and the legal signals. An answer that is sent back replaces the whole prompt with the send-back text. The texts come from the prompt registry (`prompts/orchestration/state_machine.yaml`), with Go defaults.

**`agent_dir`.** A relative value is placed under `dir`, and stops the step when the run has no `dir`. An absolute value must be `dir`, a folder the run was started with, or below one of those. Both are held to the host's allowed folders after symlinks are resolved. A placeholder the run cannot fill stops the step. The turn's tools start in that folder.

## Tool States

| Key | Type | Default | What the engine does |
|-----|------|---------|----------------------|
| `name` | string | required | A tool, by its registered name, run through the host's `ToolExecutor`. |
| `params` | map of string → string, number or boolean | empty | Arguments, as text. Values become strings and are interpolated with the reserved names and run variables. |
| `args` | mapping | empty | Arguments, with their types ([Typed Arguments (`args`)](#typed-arguments-args)). A tool gives `params` or `args`, not both. |
| `output_var` | string | empty | For a tool state's body: the run variable that keeps the tool's output ([Keeping the Output (`output_var`)](#keeping-the-output-output_var)). |
| `route_on` | `signal` or `status` | `signal` | For a tool state's body: what the state routes on. `signal`: the word its output ends with; `ok` and `error` are plain words. `status`: whether the call succeeded ([Routing on Status](#routing-on-status-route_on-status)). |

A hook and a `next_tool` take `name`, `params` and `args`; `output_var` or `route_on` on one of them is refused by name, and a key the loader does not know is refused with those three keys in its list. `args` and `output_var` work with both values of `route_on`. A tool that writes the `params` key and the `args` key gives both, also when `args` is an empty mapping (`args: {}`). In a YAML file an empty `params: {}` beside `args` counts too; a JSON or host-built definition cannot show an empty `params`. A key written with no value is a key that is not there.

Every call also receives `loom_dir`, `loom_state`, `loom_signal` (empty for a tool state body), `loom_message` (the message the state was entered with) and `loom_run` as parameters. A top-level key of `params` or of `args` with one of these names replaces the engine's value. Interpolation reads the text once: a value put in is not read again. Values are put in as plain text, with no quoting: see [Limitations](#limitations).

A machine with a tool state, hook or `next_tool` and no `ToolExecutor` is refused before any state runs. With the hosts' executor (`AgentTools`), a tool that none of the machine's agents has is refused before any state runs too.

### Typed Arguments (`args`)

`args` is a mapping of the tool's parameters. A value is a string, a number, a boolean, null, a list or a mapping, and the tool receives it as that. The engine resolves `args` once for each call:

| In `args` | What the tool receives |
|-----------|------------------------|
| A string | The string, interpolated as a `params` value is: `{name}` is replaced with a reserved name's or a run variable's value, in one reading. A `{name}` that the run does not have stays as written, and the tool gets that text. |
| A mapping with the key `$var` (a binding) | The value of the run variable that `$var` names. A reserved name such as `loom_message` is allowed, and it wins over a run variable of the same name. The value is put in whole: it is not read for placeholders or for bindings. A `$var` that the run does not have stops the state, and the tool is not called. |
| A number, a boolean, null | The same value. Every number is a float64, as in JSON; a number beyond ±(2^53 − 1) is refused in the definition. |
| A list, any other mapping | The list or the mapping, with each value resolved by these rules. A key is never interpolated. |

The two differ for a variable that the run does not have: a `{name}` in a string stays as written and reaches the tool, and a binding stops the state. Use a binding for a value that the tool must not get as a placeholder, such as a bind parameter of a query.

`$as` gives the type of a binding's value:

| `$as` | The value |
|-------|-----------|
| `string` (the default) | The variable's text, as it is. |
| `number` | The text read as a JSON number (`42`, `-0.5`, `1e3`). |
| `bool` | `true` or `false`; the text must be one of the two words. |
| `json` | The text parsed as JSON: any JSON value. A mapping in it that has the key `$var` is data. |

In this state, `query` stands for a tool of one of the machine's agents that takes `sql`, `params` and `limit`; Loom has no built-in tool of that name:

```yaml
LOOKUP:
  tool:
    name: query
    route_on: status
    args:
      sql: "select * from orders where customer_id = ? and region = ?"
      params:
        - {$var: customer_id, $as: number}
        - {$var: region}
      limit: 50
  route:
    ok: REPORT
    error: FAILED
```

**The `$` rule.** In `args`, at any depth, a mapping with a key that begins with `$` must be a binding: it has `$var` (a string that is not empty), it may have `$as` (one of the four words), and it has no other key. So an argument cannot have a literal key that begins with `$`. The top level of `args` is the tool's parameters and cannot be a binding. These are checks of the definition ([Checks Before Any State Runs](#checks-before-any-state-runs)), with the path of the argument: `state "LOOKUP" tool args.params[0].$as: must be one of string, number, bool, json; got the string "int"`.

**When a binding cannot be resolved.** A `$var` that names a variable the run does not have, and a value that does not convert (`$as: number` on `abc`, `$as: json` on text that is not JSON, a number beyond ±(2^53 − 1)), stop the state before the tool is called. The message names the state, the path of the argument and the variable, and not the variable's value: `state "LOOKUP" tool "query": argument args.params[0]: the run has no variable "customer_id"`. The tool did not run, so it did not fail: the state is a step that could not run (it escalates, or the run parks with `SUSPEND_REASON_ERROR`), with either value of `route_on`, and a state with `route_on: status` does not take its `error` route. For a hook or a `next_tool` it is the step's failure too.

The `{{name}}` variables of an `ExecuteWorkflow` request are not replaced in `args`.

### Keeping the Output (`output_var`)

`output_var` names a run variable. After a call of the state's body that succeeded, the engine writes the output text to that variable: the text the state's result holds, whole, with its signal line when it has one. A later state names it as `{name}` in text, or as `{$var: name}` in `args`.

| Case | What the engine does |
|------|----------------------|
| The call succeeded | Writes the output to the variable when the body ends: before the gate and before the route is looked up. With `route_on: signal`, the `vars` of the state's own signal object are applied after it, so a `vars` entry of the same name replaces it. An empty output is kept as an empty variable. |
| The call failed, or was refused | Writes nothing. The variable keeps what it held. |
| A REVISE at the state's gate | Leaves the variable as it is and runs the state again. The call it makes then can read the output of the call before it; when it succeeds, its output replaces it. |
| The output is larger than 64 KiB (`MaxOutputVarBytes`, 65536 bytes) | Does not store it and does not cut it. The state stops: `state "LOOKUP" tool "query": the output is 70000 bytes, and output_var "orders" keeps at most 65536 bytes (MaxOutputVarBytes); it was not stored. The tool ran and succeeded: running this state again calls it again`. The tool ran and succeeded, so this is not a failed call: the state is a step that could not run (it escalates, or the run parks with `SUSPEND_REASON_ERROR`), with either value of `route_on`, and a state with `route_on: status` does not take its `error` route. An `error` route that ran the tool again would repeat a call that succeeded. The engine cannot go on from the first call. A resume of the park with APPROVE or REVISE runs the state again, and so does a manager that sends the walk back to the state: the tool is called a second time, although its first call succeeded. That is the decision of the person or of the manager, and the error text says it to both. REJECT ends the run. |

The definition check refuses a name that begins with `__`, a reserved name (`loom_dir`, `loom_state`, `loom_signal`, `loom_message`, `loom_run`), a name that begins with `fork:` or `session:`, and a name that is only spaces. Spaces around a name are removed. The write is the engine's, and it is held to the rule that the `vars` of a tool state with `route_on: signal` have: it can replace a variable the run was started with, which an agent state's `vars` cannot.

The variable is one of the run's variables. Run variables are checkpointed whole and have no bound of their own; each `output_var` holds at most 64 KiB ([Bounds and Parks](#bounds-and-parks)).

### Routing on Status (`route_on: status`)

A tool state routes on its signal unless its definition says `route_on: status`. With `route_on: signal`, or with no `route_on`, `ok` and `error` are plain words of the route: a call that succeeded and ends with a word the route does not name parks the run, and a call that failed is a step that could not run.

`route_on: status` is for a tool that returns data and no signal word, such as rows. The engine gives the word, and the route says where each goes:

| Key of `route` | | When the walk takes it |
|----------------|--|------------------------|
| `ok` | required | The call succeeded, whatever its output is: rows, an empty output, a last line that reads `error` or `hitl`. |
| `error` | optional | The tool ran and failed: it reported failure (`Success: false`), or the `ToolExecutor` returned an error for the call itself. |
| any other key | refused | A check of the definition ([Checks Before Any State Runs](#checks-before-any-state-runs)). The engine would never give the word. |

| The call | What the walk does |
|----------|--------------------|
| Succeeded | Takes `ok`. The output is data: the engine does not read it for a signal, a `vars` object in it sets no run variable, and it starts no list for a delegate state. The next state's message is the whole output, and `output_var` keeps it. |
| Failed, and the route has `error` | Takes `error`. The state's output, and the next state's message, is the error text that the park would have carried: `state "S" tool "T" reported failure: ...` or `state "S" tool "T" failed: ...`. The error text sets no variable and starts no list. |
| Failed, and the route has no `error` | A step that could not run, as with `route_on: signal`: it escalates, or the run parks with `SUSPEND_REASON_ERROR` ([States and Signals](#states-and-signals)). |

```yaml
LOOKUP:
  tool:
    name: query
    route_on: status
    args:
      sql: "select id, total from orders where customer_id = ?"
      params: [{$var: customer_id, $as: number}]
    output_var: orders
  route:
    ok: REPORT
    error: FAILED
```

The move counts as a transition, and the state costs nothing, as for any tool state. In a machine with a manager, a failed call takes the state's own `error` route and the manager is not asked; with no `error` route the manager hears the step, as with `route_on: signal`. A `hitl_gate` on the state is asked about the answer the engine routes: the output of a call that succeeded, or the error text of a call that failed. A walk that is resumed after the body ran takes the route the body took: the state's result keeps it (`reserved_route`). `vocab` on the state is loaded and not read, as on any tool state.

**Not a failed call.** The `error` route is for a tool that ran and failed. A refusal made before the tool runs, a run that is being stopped, and a stop that the engine makes itself do not take `error`. They are what they are with `route_on: signal`, so that an `error` route does not hide a host that is set up wrong, a run that is being stopped or a definition that is wrong, and does not run a call that succeeded a second time. The text of the park says which it was: only a tool that ran and failed `reported failure`; a result that is a refusal reads `was refused (<reason>)`, with the word that the span attribute `tool.refusal` has.

| Not a failed call | How the engine tells it | What happens |
|-------------------|-------------------------|--------------|
| The run's context is cancelled or expired | The run's context is done when the call returns | The run ends with the context's error. Nothing parks. |
| No `ToolExecutor` | The engine has none | Refused before any state runs. |
| A tool the host's policy does not allow | The error is `ErrRemoteToolNotAllowed` | Refused before any state runs; at the call, a step that could not run. |
| A tool the executor does not have | The error is `ErrNoAgentHasTool`, or the executor says through `HasTool` that it has no such tool | Refused before any state runs; at the call, a step that could not run. |
| A call that needs a person's approval | The result's error code is `approval_required` | A step that could not run. Its text says so: `state "S" tool "T" was refused (approval_required): ...`. |
| A call that the permission checker or the admission chain denied | The result's error code is `permission_denied` | A step that could not run. Its text says so: `state "S" tool "T" was refused (permission_denied): ...`. |
| `args` that the engine cannot resolve | The engine did not call the tool ([Typed Arguments (`args`)](#typed-arguments-args)) | A step that could not run. |
| An output too large for the state's `output_var` | The tool ran and succeeded; the engine did not keep the output ([Keeping the Output (`output_var`)](#keeping-the-output-output_var)) | A step that could not run. |

The engine reads the two codes from the result, because `agent.Agent.ExecuteTool` and `shuttle.Executor` return these refusals as results. A tool whose own result has one of the two codes is taken as refused too. An embedder's `ToolExecutor` is read by the same marks ([What a `ToolExecutor` Must Return](#what-a-toolexecutor-must-return)): every other error and every other failed result is a failed call. A deadline or a cancellation of the tool's own, while the run's context is live, is a failed call.

## Wait States

A wait state waits for a time and then goes on. It runs no model and no tool, and it costs nothing.

| Key | Type | What the engine does |
|-----|------|----------------------|
| `seconds` | int | A length of time in whole seconds, counted from the moment the walk enters the state. From 1 to 315360000 (`MaxWaitSeconds`). |
| `until` | string | A point in time, in RFC 3339 and in quotes: `"2027-01-31T09:00:00Z"`. A time that has passed is not refused: the wait then ends at once. |
| `from_var` | string | The name of a run variable. When the state is entered, the variable holds a whole number of seconds (the bounds of `seconds` apply) or a time in RFC 3339. Spaces around the name are removed. |

A wait gives exactly one of the three keys. The state has the route `done` and no other route, no `hitl_gate` and no `vocab`, and it is not terminal:

```yaml
COOL_DOWN:
  wait:
    seconds: 172800        # or  until: "2027-01-31T09:00:00Z"  or  from_var: delay
  route:
    done: NEXT
```

The engine gives the word `done` when the wait is over. `done` is an edge like any other ([Edges](#edges)): it can have a `hook`, a `dismiss` and a `checkpoint`.

**The bound of `seconds`.** `MaxWaitSeconds` is 315360000 seconds: ten years of 365 days. It is there so that a length of time can never overflow a time: Go holds a length of time of about 292 years. An `until` has no bound, because it names the time itself.

**What the definition check refuses** ([Checks Before Any State Runs](#checks-before-any-state-runs)): none of the three keys, or more than one; `seconds` below 1 or above `MaxWaitSeconds`; an `until` that is not a time in RFC 3339 (a date alone, a time with no zone); a `from_var` that is only spaces; a `hitl_gate`, a `vocab` or `terminal: true` on the state; a route key other than `done`; and no `done` route.

**What the variable of `from_var` may hold.** The engine reads the variable when the walk enters the state:

| The variable holds | The wait |
|--------------------|----------|
| A whole number from 1 to 315360000: `3600`. Also written as a float: `2.592e+06`, `90.0` | That many seconds, from the moment the state is entered. |
| A time in RFC 3339: `2027-01-31T09:00:00Z` | Until that time. A time that has passed ends the wait at once. |
| Anything else: the run has no such variable; words; an empty text; a date alone; a time with no zone; a number with a fraction; a number outside the bounds | The state is a step that could not run. |

A variable that a state's `vars` sets from a JSON number is the text Go prints for that number, which has an exponent from a million up: `{"vars": {"delay": 2592000}}` gives `2.592e+06`. The engine reads such a text as the whole number it is.

A wait whose time the engine cannot work out fails as a tool state does when its `args` cannot be resolved ([Typed Arguments (`args`)](#typed-arguments-args)). It escalates to a manager, or the run parks with `SUSPEND_REASON_ERROR`. The error names the state and the variable, and not the variable's value: `state "COOL_DOWN" wait: from_var: the variable "delay" holds neither a whole number of seconds nor a time in RFC 3339`. A resume of that park with APPROVE enters the state again, and the variable is read again.

### The Three Ways Through a Wait

When the walk enters the state, the engine works out the time the wait ends and rounds it up to a whole millisecond. It then takes one of three ways:

| Way (`wait_mode`) | When | What the walk does |
|-------------------|------|--------------------|
| `already_due` | The time has passed: an `until` in the past, or a variable that holds one | The state ends at once with `done`. The run does not park. |
| `in_process` | The time has not come, the host waits in the process (`Config.WaitInProcess`, which `looms workflow run --wait-timers` sets), and the wait ends before the deadline of the run's context when the context has one | The walk sleeps in the state until the time, and the state then ends with `done`. A wait that ends at or after the deadline is not slept into: it parks (the row below), so that what the run did before the wait is kept. A context that is cancelled during the sleep ends the run with the context's error, as it ends any state: nothing parks, and no checkpoint is written. |
| `parked` | The time has not come, on every other host | The run parks: `SUSPEND_REASON_TIMER`, the state path at the wait state, and the time in the checkpoint's `resume_at_ms` (Unix milliseconds). The engine's text of the park says until when: `workflow waiting at [COOL_DOWN] until 2027-01-31T09:00:00Z (a timer wait)`. |

**The data.** In all three ways the state after the wait is given the message that the wait state was entered with, unchanged. A wait adds nothing to the data: it sets no run variable and starts no list, and the engine does not read the message for a signal. A `hook` on the `done` edge gets `done` as `loom_signal` and that message as `loom_message`.

How a park keeps the message: the message is the output of the wait state's result, which the engine writes, with the word `done`, before it parks the run. A resume goes on from that result in the checkpoint (`all_results`). It does not read the message from what the host hands the resumed run (`WithInitialMessage`). A checkpoint that holds no result of the wait, which only a host that builds checkpoints itself can make, goes on from the words the park kept in `vars["__message"]`. A checkpoint written at a wait therefore holds the message three times: in `vars["__message"]`, in the result and in the result's stage snapshot.

A terminal state with no body that follows a wait state ends the run with that message as the run's output.

**What a wait counts as.** A wait is one move, as a tool state in its place is: it counts toward `max_transitions` in the same way. It costs nothing, makes no model call, and counts no revision of a gate.

**A wait that is entered again starts again.** `seconds` is counted from each entry. A loop through the state, a manager that sends the walk back to it, and a resume that enters it again (an APPROVE of an `ERROR` park at the state) each start a new wait.

**Resume of a `TIMER` park.** The engine does not read the clock when it resumes a run: the host decides whether it is time.

| Decision | What `ResumeWorkflow` does |
|----------|----------------------------|
| APPROVE | The walk goes on along `done`, before the time or after it. The wait state does not run again. |
| REJECT | The run ends with a `*GateRejected`: `workflow rejected by human at state COOL_DOWN, where it parked on a timer wait`. |
| REVISE | Refused with `ErrWaitDecision`: `resume: state "COOL_DOWN" waits for a time: a timer wait takes approve or reject; REVISE does not apply to it`. Nothing runs, and the checkpoint can be resumed again. |

A host that keeps checkpoints calls `orchestration.TimerParkOf(checkpoint)`. It reports whether the run waits for a time, and returns the state path and the time (`TimerPark.Path`, `TimerPark.ResumeAt`); `TimerPark.Due(now)` reports whether the wait is over. The host resumes with APPROVE the runs that are due.

**`looms workflow`.** `looms workflow run` parks at a wait, prints until when the run waits and the commands that take it up, and ends:

```text
================================================================================
⏸  WORKFLOW PARKED — WAITING FOR A TIME
================================================================================

State:  COOL_DOWN
Reason: A wait state (wait) waits until 2027-01-31T09:00:00Z. The run may go on then. No command of looms takes it up by itself.

💾 Checkpoint written: order.checkpoint.pb

Take the run up with one of:
  looms workflow resume order.yaml order.checkpoint.pb
      Go on when the time has passed. Before that the command refuses, says when the run may go on, and changes nothing.
  looms workflow resume order.yaml order.checkpoint.pb --approve
      Go on now, also before the time. The wait state does not run again.
  looms workflow resume order.yaml order.checkpoint.pb --reject
      End the run. Nothing more runs.
```

| `looms workflow resume` on a `TIMER` park | What the command does |
|-------------------------------------------|-----------------------|
| No decision flag, and the time has passed | The run goes on. |
| No decision flag, and the time has not come | Refused: `the run waits for a time that has not come: the run waits at COOL_DOWN until <time>, which is in <length>. It may go on then: run this command again. To go on now, add --approve; to end the run, add --reject. Nothing was changed`. The command ends with exit status 1, as every refused resume does. The checkpoint file and the stored record are not changed. |
| `--approve` | The run goes on now, also before the time: a person overrides the wait. |
| `--reject` | The run ends. |
| `--revise` | Refused before anything is started: `--revise does not apply: the run waits for a time at COOL_DOWN, and a timer wait takes approve or reject. Nothing was changed`. |

The command compares the time with the clock of the machine it runs on. On a park of any other reason, a resume with no decision flag is refused as before: `exactly one of --approve, --revise "feedback", or --reject is required`.

`--wait-timers`, on `looms workflow run` and on `looms workflow resume`, makes the command sleep through the wait states the walk enters (`in_process`), at every depth. `--timeout` bounds the run as it bounds every run (3600 seconds by default). A wait that ends at or after that bound is not slept into: the run parks at it, as it does without the flag, and the command prints the time and the resume command. On `looms workflow resume` the flag does two things. For the wait states that the resumed run enters, it is as on `run`. For the wait the run is parked at, with no decision flag and before the time: the command sleeps until that time and then takes the run up as a resume after the time does, when the time is inside `--timeout`. It holds no claim on the run while it sleeps, so another command can still approve or reject the run. It claims the run when it wakes ([the claim](#bounds-and-parks) is the check that counts): a run that was rejected, that went on, or that another command is running by then is refused, and of two commands that waited for the same run and woke together exactly one goes on. `--take-over` does not go with such a sleep: the command is refused before it sleeps (`--take-over does not go with a sleep for a wait`), because a claim that it would find after the sleep may be a live command's. A sleep that ends at or after `--timeout` is refused in the same way as a wait that ends after it; when it is not, the command refuses at once (`the wait ends after the command's --timeout`), with exit status 1, and changes nothing. The sleep counts toward `--timeout`. With a decision flag the table above holds unchanged.

**`looms serve`.** `looms serve` and its scheduler keep no checkpoint and do not wait in the process. A wait whose time has not come ends the run there as a gate does: `ExecuteWorkflow` returns `FailedPrecondition` with `workflow parked: workflow waiting at [COOL_DOWN] until 2027-01-31T09:00:00Z (a timer wait); this host does not keep the checkpoint, ...`, and the scheduler stores the run as failed with the same text. A wait whose time has passed does not park, so it goes on there too.

### A Wait in a Child

A wait state inside a child machine parks the parent as a gate inside a child does. The parent parks with `SUSPEND_REASON_NESTED` around the child's `SUSPEND_REASON_TIMER` checkpoint (`nested_checkpoint`). `resume_at_ms` is on the child's checkpoint; on the parent's it is 0. `TimerParkOf` goes down to the run that waits: its path is `DEV › C_WAIT`, and its time is the child's. A decision goes to the child: APPROVE takes the child up after its wait, REVISE is refused with `ErrWaitDecision` and leaves the checkpoint as it was, and REJECT ends the run.

**Children that wait at the same time.** With `max_parallel` above 1, more than one child of a delegate state can reach a wait in one entry of the state. The run then does what it does for children that stop together at a gate ([Delegate States](#delegate-states)): it parks once for each of them, in the order of the list.

| Step | What the run does |
|------|-------------------|
| The first park | The parent parks around the wait of the first child of the list that waits. Each other child is held as it stopped, with its checkpoint and its own `resume_at_ms`, in `vars["__unheard:<STATE>"]`. |
| The time a host reads (`TimerParkOf`) | The time of the child the park reports. It is not the earliest of the children's times: a held child can have an earlier one. |
| A resume with APPROVE | The reported child goes on. No held child runs. The run then parks again around the wait of the next held child, with the `resume_at_ms` that child had when it stopped. When that time has passed, the park is due at once. |

So no wait ends before its time, and a child that is later in the list can go on later than its time: by as much as the children before it in the list still had to wait. With `--wait-timers` (`Config.WaitInProcess`) nothing parks: the children sleep at the same time, and the delegate state takes as long as the longest wait.

## Delegate States

A delegate state runs another workflow as a child, once or once per item. Each child has its own run id, `<parent-run>-<STATE>[-<item>]`, its own conversations, folder and budget.

| Key | Type | Default | What the engine does |
|-----|------|---------|----------------------|
| `workflow` | object or string | required | An object is the child's spec, written in place (with its own `type:`). A string is a saved workflow's name, looked up through the host each time the state is entered: the child that runs is the one defined then. The name is also read once before any state runs, to check the tools of the workflow it names ([Checks Before Any State Runs](#checks-before-any-state-runs)). A name that reaches itself through its children is refused with the chain. |
| `items_key` | string | empty = one child | The field of a signal object that carries the list. |
| `step` | bool | false | Run one entry per entry into the state. |
| `max_parallel` | int | 0 = 8 (`DefaultMaxParallelChildren`) | Children running at once. The rest wait, in list order. |
| `min_budget_usd` | number | 0 | With `max_cost_usd` set: the least share a child may get. Below it the step stops. |
| `dir_template` | string | empty = the parent's folder | The child's folder below the parent's `dir`; `{item}` is the item. |
| `vars` | map of name → string, number or boolean | empty | Constants every child gets; values become strings and are interpolated with `{loom_run}` and the parent's variables. A list entry's field of the same name overrides it. |
| `inherit` | list of names | empty | The parent's variables handed to every child, as the parent holds them when the child starts. Names that begin with `__` are never handed down. |

**The list.** A list is a field of the JSON signal object of an agent or tool state, under the name some delegate state gives as `items_key`. It is stored for every delegate state with that `items_key`. It is a string of items separated by commas or new lines, or a JSON array of strings and `{"item": …, "dir": …, <field>: …}` objects. An array that cannot be read, an entry with no `item`, an `item` or `dir` that is an object, array or boolean, or a `dir` that is a number stops the step before any child runs. A new list starts a new walk over it; re-entering without one continues. An empty list ends the state with `fanned`, and no child runs. The engine logs it at Info, with the state, its `items_key` and the state the walk last left (`last_state`). When the walk entered the delegate state by the `ok` or `error` route of a tool state with `route_on: status`, whose output cannot start a list, the line is at Warn, names that tool state (`entered_from`) and gives the reason. The warning is for a walk that made that move in this process: the mark of the move is not in a checkpoint. A run that parked after the move and before the delegate state ran (a transition bound) logs the Info line when it is resumed, with an empty `last_state`. A delegate state that a manager or a gate's REVISE sent the walk to gets the Info line too.

**What each child gets.** The variables its parent's run was started with, the `inherit` names, the `vars` constants, and `item`. These are the child's starting variables: its models cannot overwrite them. The first child opens with the message the parent state was entered with; with `max_parallel: 1`, each later child opens with what the one before it said. A child's folder is created (`0750`). A child gets `min(its own max_cost_usd, (parent's ceiling − spent) / children still to run)`, settled once for the list.

**The signal it ends with.**

| Case | Signal | Output (the next state's message) |
|------|--------|-----------------------------------|
| One child (no `items_key`) | The child's terminal name, lower-cased (`done` for `DONE`). A terminal other than `DONE` that the state does not route becomes `escalated`. | The terminal, plus what the child's last step said when it was not done |
| A list | `fanned`; or the shared terminal when every child ended the same way and the state routes it | One `<item>=<terminal>` per line |
| `step: true` | `stepped` when the entry ended `DONE`; else its terminal, or `escalated`. With no entry left, as for a list | `<item>=<terminal>` |
| A child stopped on an unrouted signal | `escalated` | Where it stopped, what that step can end with, and what it said |
| A child parked for any other reason | The run parks with `SUSPEND_REASON_NESTED` | — |

**Children that stop together.** With `max_parallel` above 1, more than one child can stop in one entry of the state: at a gate, a ceiling, a transition bound, a step that could not run, a wait state, an unrouted signal, or a park of its own child. The state reports one stopped child at a time, in the order of the list. The first is reported as the table says. Each other one is held as it stopped, with its checkpoint, in the run variable `__unheard:<STATE>`.

| When the state is entered again | What it does |
|---------------------------------|--------------|
| With the decision on the child that parked the run, or after its own `escalated` was routed | It runs that child. It does not run a held child, and it does not start a child that is after a held child in the list. |
| That child has ended, or has stopped again | A child that stopped again is reported again. Otherwise the next held child is reported, from the checkpoint the state holds: the park shows what that child's step said when it stopped. |
| No child is held | The children that have not started are started, in list order. |

The note follows two rules, and they are what keeps a step from running twice. First, a child leaves the note for two reasons only: the state reports it, so that it is answered from the park, or the top run ends. A new list, an empty list, the place a list gives the child, an entry that ends early and the order in which an entry starts its children do not take it out. Second, a child that is in the note is never taken up from its run record, which would enter its step again. If a defect of the engine ever tried, the run ends with `ErrHeldChildTakenUp`, which names the state and the child, and the step does not run.

A child goes on only with the answer to its own stop. A step that ran before its child stopped does not run again because another child stopped, and each stop is put to a person or routed. A run with three children at a gate parks three times, and takes three resumes. A checkpoint written by an earlier build has no `__unheard:<STATE>`: a resume of it enters the step of each other stopped child again, as that build did.

What else the state does with the children it holds:

| Case | What the state does |
|------|---------------------|
| A child of the entry could not be run at all (the state is then a step that could not run) | It holds every child that stopped in that entry. When the run is taken up, none of them runs again, and each is reported in its turn. |
| A new list that still names a held child | The child stays held, wherever the new list puts it: at the front, or behind children that wait for a free slot. It has not run since it stopped, so its stop is reported in its turn with the answer it stopped with. A child behind a held child in the list is not started until the held child is answered. A child that stopped and stands on its record is taken up by a new list in the same way, at the step it stopped at. |
| A new list that does not name a held child, or an empty new list | The child stays held, with its checkpoint. While no list names it, the state does not run it and does not report it, so its stop is put to nobody; an empty list reports nothing and runs nothing. At each such entry the engine logs a warning for the child (`A child that stopped and was not heard is not on its state's list: the state keeps it as it stopped, and its stop is put to nobody until a list names it again`, with `workflow_id`, `state`, `item`, `child_run_id`, `stopped_at` and `suspend_reason`) and adds the event `state_machine.unheard_child_off_list` to the state's span. When a later list names the child again, its stop is reported in its turn with the answer it stopped with, and its step does not run again. |
| A new list gives a held child another `dir` | The child stays held, and its stop is reported with the answer it gave in the folder it had. Its step is not run again there or in the new folder. When it goes on, it works in the folder the list gives now: the engine builds a child's folder from the list as it is at each entry. What the child wrote before it stopped is in the folder it had then. Keep an item's `dir` the same across lists when its child can stop. |
| The top run ends while it still holds children | It drops them: their stops were put to nobody. For each such child the engine logs a warning (`The run ended while it held a child that had stopped and was not heard: the stop was put to nobody, and the checkpoint is dropped`, with the same fields) and adds the event `state_machine.unheard_child_dropped` to the run's span. The result's `vars` do not carry the checkpoints. |
| A child run ends while it holds children | It keeps them among its variables, and the engine logs a warning (`A child run ended while it held children that had stopped and were not heard ...`, with `workflow_id`, `terminal_state` and `states`). When it ended at a terminal other than `DONE`, the state that ran it keeps its variables and takes it up again with them at the step that ended it, when a route enters that state again: the held children are then reported, each with the answer it stopped with. When nothing enters that state again, their stops are put to nobody. |
| A child run ended DONE while it held children, and an edge's `enter` sends it back in | The new walk holds none of them. It starts each child of the list that had not finished, and the last child of the list, as `enter` says. |

A child that fails outright, or panics, has the outcome `FAILED`, with the reason appended to the output. A child that already ended is not run again when the state is entered again without a new list, or after a resume. A single child entered by a route is run again each time. Two delegate states whose names could give two children one id (`RUN` and `RUN-a`) are refused at load and before any state runs; a list whose items could do the same stops the step.

## The Manager Seat

`logic_seat` names an agent state. When the machine is taken up (started or resumed, at any depth), the engine adds to a copy of the spec:

- For every agent, tool and wait state: a route `escalate` → the manager, unless the state routes `escalate` itself. For every delegate state: `escalated` → the manager. A wait state's definition routes `done` only; this route is the engine's, added after the check of the definition.
- For a delegate state with one child: a route to the manager for each terminal of the child other than `DONE`.
- For the manager: one route per agent, tool, delegate and wait state, keyed by the state's name in lower case. A wait state that the manager sends the walk to waits again. The manager ends with `{"signal": "build"}` to send the walk to `BUILD`.
- In the manager's instructions: a map of the steps in walk order, with the word for each and the first line of each agent step's instructions.

What reaches the manager is a message that names the step that escalated (the path, for a step deep in children), the words that step can end with, the word that sends the walk back to it, and what it said. A child that stopped is kept where it stopped; sent back to its delegate state, it is taken up at the step that stopped.

The manager's own `escalate` is not routed: it parks the run (`SUSPEND_REASON_UNROUTABLE`). A step of the manager that could not run parks with `SUSPEND_REASON_ERROR`. With no manager in the machine, the nearest manager of a machine above hears a child's escalation; with none anywhere, a step that could not run parks the run.

A `logic_seat` that is not a state, or not an agent state, refuses the machine at load and before any state runs.

## Edges

An edge is a state name, or an object:

| Key | Type | What the engine does |
|-----|------|----------------------|
| `next_state` | string | The destination. |
| `next_tool` | `{name, params}` or `{name, args}` | A tool whose signal is the destination's exact name. A name that is not a state is an error. |
| `dismiss` | list of names | Conversations to drop from memory: `<run>-<name>`, matched whole, interpolated with `{loom_dir}` and run variables. `"*"` drops every conversation this run opened for its own seats. A name no seat holds is ignored. The history stays in storage, and the next turn of that seat continues it. |
| `hook` | `{name, params}` or `{name, args}` | A tool called on the way out. |
| `checkpoint` | bool | Hands a checkpoint to a host that is a `CheckpointObserver`. No host in this repository is one. |
| `enter` | string | The destination must be a delegate state: an edge that does not go to one is refused at load and before any state runs. When its (first) child ran to `DONE` before, and this step of the child's machine ran a list whose last child finished, the child is taken up at this step with that last child to run again; otherwise it starts at its entry. A step that is not a delegate state of the child's machine stops the state when it runs; it is not checked earlier. |

The order in which the engine settles a state that has run:

1. A terminal state ends the run.
2. `vars` from the signal object are applied. A tool state with `route_on: status` sets none: its output is data, or the error text of a failed call. A wait state sets none: it has no output of its own.
3. An unrouted signal in a nested run that is in `bubble_signals` parks the run (bubbled).
4. The route is looked up; an unrouted signal parks the run (unroutable).
5. `dismiss`, then `hook` (with `loom_signal` and `loom_message` set to the signal and the state's whole output), then `next_tool`. A failed hook or `next_tool` is the step's escalation, or parks the run with an error.
6. A list in the output is stored; the message for the next state is set. A tool state with `route_on: status` stores no list and hands on its whole output. A wait state stores no list and hands on the message it was entered with.
7. `checkpoint`, when a host keeps it.
8. The host's observers hear the move; the bounds are counted.

The gate runs before this list, after the body. The word of a tool state with `route_on: status` is settled before the gate, when the body ends, and a tool state's `output_var` is written then.

## Run Variables

| Name | Set by | Where it is read |
|------|--------|------------------|
| `{loom_dir}` | The engine: the run's `dir` | Instructions, tool params, `session_key_suffix`, `dismiss`, `agent_dir` |
| `{loom_state}` | The engine: the state running | Instructions, tool params |
| `{loom_message}` | The engine: the message in flight | Instructions, tool params |
| `{loom_signal}` | The engine: the edge's signal | Hook and `next_tool` params only (empty in a tool state body) |
| `{loom_run}` | The engine: the run id | Instructions, tool params, `agent_dir`, delegate `vars` |
| `{name}` | A state's `vars`; a tool state's `output_var`; the run's starting variables (`WithRunVars`) | Everywhere above |
| `{$var: name}` | The same values as `{name}`, a reserved name first | A tool's `args`, as a whole value with a type |
| `{{name}}` | `ExecuteWorkflow` and `StreamWorkflow` request `variables`, replaced once before the run | Agent `instructions` and `session_key_suffix`, tool-state `params` (not `args`, and not hook or `next_tool` params), gate `prompt_template`, `dismiss`, `dir_template`, inline children |

"Tool params" in this table are the values of `params` and the strings of `args`.
| `fork:<agent>` | A tool state's `vars`, or the starting variables | The conversation that agent's first turn copies |
| `session:<agent>` | A tool state's `vars`, or the starting variables | The conversation that agent takes its turns in |

A placeholder the run cannot fill stays as written, except in `agent_dir`. A binding in `args` that the run cannot fill stops the state ([Typed Arguments (`args`)](#typed-arguments-args)). An agent state's `vars` cannot write a name that begins with `__`, `session:` or `fork:`, a reserved name, or a name the run was started with; such names are skipped. A tool state's `vars` cannot write a `__` name: it is dropped and logged at Warn. A tool state with `route_on: status` writes no `vars` at all: a tool that returns data cannot set a run variable by returning an object with a `vars` field. A tool state's `output_var` cannot name a `__` name, a reserved name or a `fork:` or `session:` name: the machine is refused before any state runs. A delegate state's output sets no variables.

**The `__` rule.** Names that begin with `__` are the engine's notes (`__walk`, `__seat:<id>`, `__list:<state>`, `__outcomes:<state>`, `__budget:<state>`, `__unheard:<state>`, `__records`, `__message`, and others). A run started with one is refused (`ErrEngineVariable`). On resume they come from the checkpoint only. Observers other than a record keeper get the variables without them. The result's `vars` metadata includes them.

## Bounds and Parks

**`max_transitions`.** Each move into a loopback state adds one to that state's count; when a count reaches `max_transitions`, the run parks with `SUSPEND_REASON_MAX_TRANSITIONS` before entering it. The entry state's first visit is not a move, and neither is a gate's REVISE or an answer sent back. Every walk also parks after `10 × max_transitions` moves since it started or resumed, whatever `loopback_states` says.

**`max_cost_usd`.** After each body runs, when the run's spending (children included) is above the ceiling, the run parks with `SUSPEND_REASON_COST_CAP`.

**Wait states.** A wait state whose time has not come parks the run with `SUSPEND_REASON_TIMER` and the time in the checkpoint's `resume_at_ms`, unless the host waits in the process. It is the one park that waits for the clock and not for a person. A resume with APPROVE goes on, at any time, and a resume with REVISE is refused. See [Wait States](#wait-states).

**`hitl_gate`.** Evaluated after the body and the send-back check, before routing, and not for a failed step. A wait state has no gate: the definition check refuses one. A failed call of a tool state with `route_on: status` that takes its `error` route is not a failed step: the gate is asked, with the error text as the output.

| Key | Type | Default | What the engine does |
|-----|------|---------|----------------------|
| `prompt_template` | string | a default text | What the person is asked; `{{output}}` is the state's output. |
| `request_type` | string | `approval` | Passed to the host. |
| `timeout_seconds` | int | 0 | The engine bounds the context it gives an inline handler (`HITLHandler`) with it. No host in this repository enforces it: the terminal prompt of `looms workflow run` does not read that context, and nothing acts on a parked gate. Both say so; see below. |
| `on_timeout` | `fail`, `reject`, `approve` | `fail` | What the engine does when an inline handler returns because that context's deadline passed. `fail` ends the run with an error. It is not applied where `timeout_seconds` is not enforced. |
| `max_revisions` | int | 3 | REVISE decisions per state. One more is refused with `gate on state <STATE> exceeded max_revisions (<n>)`. From an inline handler, the refusal ends the run with that error. On a parked gate, the resume fails and the run stays parked as it was: nothing runs, the checkpoint is not changed, and the answer at the gate can still be approved or rejected. |
| `revise_target_stage_id` | state name | the gated state | Where REVISE sends the walk. |

With no inline handler (`HITLHandler`), the gate parks the run (`SUSPEND_REASON_GATE`). REJECT ends the run with `GateRejected`.

**`timeout_seconds` on the hosts of this repository.** The key is for an embedder whose `HITLHandler` returns when its context is done; the engine then applies `on_timeout`. `looms workflow run` and `looms workflow resume` do not enforce it, and say so each time the key is set: when a run parks at a gate that names `timeout_seconds`, the command logs a warning (`The gate names timeout_seconds, and looms workflow does not enforce it on a parked gate ...`, with `workflow_id`, `parked_at` and `timeout_seconds`), and the terminal prompt prints `Note: this gate names timeout_seconds: <n>. This prompt does not time out, and on_timeout is not applied: it waits for your answer.` A parked run waits until `looms workflow resume` is run, however long that is. `looms serve` keeps no checkpoint, so a gate ends the run there.

**Resume.** `Orchestrator.ResumeWorkflow(ctx, pattern, checkpoint, decision)` takes the run up on the machine `pattern` as it is now. The only change it refuses is a run that stands in a state the machine no longer has. REJECT ends the run; nothing runs. Its error is a `*GateRejected` that says what was rejected: `workflow rejected by human at gate on state WRITE` for a gate, and the state path with the reason for any other park, for example `workflow rejected by human at state DEV › BUILD, where it parked on the cost ceiling`; the feedback follows after a colon. For a run that parked around a child's park (`NESTED`), the path goes down to the child's state and the reason is the child's. `GateRejected.StatePath` and `GateRejected.Reason` hold the two. REVISE needs feedback, which reaches the next agent turn.

| `suspend_reason` | APPROVE | REVISE |
|------------------|---------|--------|
| `GATE` | Goes on from the answer the gate showed; the body does not run again | Enters `revise_target_stage_id` or the state, with the feedback |
| `COST_CAP` | Raises the ceiling to what was spent plus one `max_cost_usd`; goes on from the state's answer | Raises the ceiling in the same way, then runs the state again with the feedback. The run parks on the ceiling again only when that turn itself spends more than one `max_cost_usd` |
| `MAX_TRANSITIONS` | Enters the state; the counts start again from zero, so one more bound | Enters the state with the feedback |
| `UNROUTABLE`, `BUBBLED`, `ERROR` | Runs the state again | Runs the state again with the feedback |
| `TIMER` | Goes on along the wait state's route `done`, with the message the state was entered with, whatever the clock says; the wait does not run again ([Wait States](#wait-states)) | Refused with `ErrWaitDecision` (`a timer wait takes approve or reject`); nothing runs and the checkpoint is not changed |
| `NESTED` | Runs the delegate state again; the parked child is resumed with the decision. A child that stopped in the same entry and was not yet reported is not run ([Delegate States](#delegate-states)) | The decision goes to the parked child |
| `UNSPECIFIED` (an edge checkpoint) | Enters the state | Enters it with the feedback |

For a delegate state, a REVISE for any reason but `GATE` makes the feedback the message the state is entered with: the answer to its child. On a cost-cap park the ceiling is raised first, so the child's share of the budget is taken from the raised ceiling.

A decision on a `COST_CAP` park that is not REJECT means that the run goes on, so APPROVE and REVISE grant the same. `granted_cost_usd` in every later checkpoint is the raised ceiling, whichever of the two raised it. For a run that parked around a child's cost-cap park (`NESTED`), the decision goes to the child, and the grant is one further `max_cost_usd` of the child (its own ceiling, or its share of the parent's when that is less).

**The checkpoint.** `WorkflowCheckpoint` with `pattern_type: state_machine`, `state_path` (the state the run stands at), `suspend_reason`, `error`, `resume_at_ms` (the time a wait ends, for a `TIMER` park and for no other), `nested_checkpoint`, `pending_gate`, `all_results`, `stage_snapshots`, `models_used`, `gate_revision_counts`, `granted_cost_usd`, `granted_transitions` (a record, not a grant), `vars` and `shared_memory`. Run variables are checkpointed whole, with no bound of their own: `vars` holds every variable of the run, and nothing limits their number or their total size. Each `output_var` holds at most 64 KiB (`MaxOutputVarBytes`). `vars["__unheard:<STATE>"]` holds the checkpoint of each child of `<STATE>` that stopped and has not been reported yet (JSON: item to the checkpoint in base64); a held checkpoint has that child's results and variables, and no bound of its own ([Limitations](#limitations) has measured sizes). The variables of a child run are in that child's record, which counts toward the bound of the records below; the checkpoints that a run holds for its stopped children are not counted, and the records carry them only for a run that is taken up from its record. `config_fingerprint` is empty: no copy and no fingerprint of the machine is kept, so a changed route, prompt, tool, gate or ceiling takes effect on the resumed run. A host that must not resume on an edited machine has to compare its own fingerprint. When the host keeps no run records (true of every host in this repository), a top run's checkpoint carries the records of its children in `vars["__records"]`, as JSON, so a resume in another process takes a stopped child up where it stopped. Above 1 MiB (`MaxRecordsBytes`), without the checkpoints that a run holds for its stopped children, the checkpoint is not written and the run fails with `ErrRecordsTooLarge`. A stopped child whose record is missing refuses the run with `ErrChildRecordMissing`; it is not run again from its entry.

**A checkpoint is not used up by the engine.** `ResumeWorkflow` does not claim a checkpoint: a second call with the same checkpoint is a second run of the steps after it. A host that keeps checkpoints must refuse a checkpoint that is not the newest of its run, and must keep two resumes of one checkpoint apart. `looms workflow resume` does both for a state machine, in one step, when the checkpoint is in the storage backend: it claims the run.

**The claim of `looms workflow resume`.** Once the checkpoint is read and the decision is settled, and before anything of the run starts, the command asks the store to claim the run (`checkpoint.CheckpointClaimer.ClaimCheckpoint`). In one transaction the store reads the record kept under the checkpoint's workflow ID and tenant, compares it with the checkpoint, and writes the command's claim to it only when it is that checkpoint's own record and nothing forbids the claim. Every decision claims, `--reject` included. Of two commands that take one checkpoint up at the same moment, exactly one goes on.

| The stored record | What the command does |
|---|---|
| The checkpoint's own record: the same run (the same walk id, `vars["__walk"]`, read with `orchestration.WalkID`) and the same `created_at_ms`, with no claim or with one whose end has passed | Writes its claim and goes on |
| The same run, and the note that the run finished (`run_finished_at_ms` is set) | Refuses: `the checkpoint is not the newest of its run: the run of workflow ID <id> finished at <time> ...` |
| The same run, created after this checkpoint | Refuses: `the checkpoint is not the newest of its run: it was written at <time>, and the run went on and wrote a newer checkpoint at <time> ...`, with the command that resumes the newest one |
| The checkpoint's own record, with a claim that still holds | Refuses: `another command is resuming this run: <claimant> took the run of workflow ID <id> up at <time>, and its claim holds until <time>` (or `has no end`), unless `--take-over` is given |
| No record, a record of another run with the same workflow ID, or an older checkpoint of the run | Goes on with no claim. See the limitations below |

A refused command exits with status 1 and changes nothing: the stored record, the checkpoint file and the run are as they were. The full refusal texts are in the [CLI Reference](cli.md#looms-workflow).

- **What is claimed.** The claim is the field `resume_claim` (`ResumeClaim`) of the stored record. It records when the claim was made (`claimed_at_ms`), until when it holds (`expires_at_ms`; 0 is a claim with no end) and who made it (`claimant`: `host <name>, process <pid>, claim <8 hex digits>`; the token makes the text the command's own, and there is no user name in it). No column and no migration is added. A checkpoint file never holds a claim, and the engine neither reads nor sets the field.
- **Until when.** The claim ends at the command's own deadline: the moment of the claim plus `--timeout` (3600 s by default). The run's context ends at that same instant, so for a claimed run the timeout counts from the claim and not from the start of the first step. With `--timeout 0` the command has no deadline and its claim has no end.
- **How it ends sooner.** When the run parks again, the command stores the new checkpoint, which has no claim. When the run finishes or is rejected, it stores the note that the run finished, which has none either. On every other way out (the run failed, the timeout ended it, the orchestrator could not start) the command removes its claim from the stored record (`ReleaseClaim`), and the same checkpoint can be resumed again. A release removes the command's own claim only. If a store write at the end fails, the command logs it, as before; when the write that could not be made is the release, the line says that a resume is refused until the claim ends, or needs `--take-over`.
- **A command that is interrupted** (Ctrl-C, or `SIGTERM`) ends its run: the context of the run ends, the run stops with `context canceled`, and the command takes its claim off before it exits with status 1. The same checkpoint can then be resumed with no flag. A second interrupt ends the process at once, before that, and leaves the claim.
- **A command that was killed** releases nothing. Its claim stays on the stored record. The run can be taken up again when the claim's end has passed, with no flag; or at once with `--take-over`. A claim with no end (`--timeout 0`) never passes: it needs `--take-over`. `looms workflow run` makes no claim: a run that is killed before its first park left no checkpoint and no claim, and can only be started again.
- **`--take-over`** goes on although a claim still holds, and replaces it with the command's own. It overrides nothing else: a finished run and an older checkpoint are refused with it too. It is for a command that was killed. If the other command is still alive, the steps after the park run twice, and the record that the slower of the two stores last is the one that stays. Without the flag a claim that holds is never overridden.
- **`--reject`** claims the run as the other decisions do. While another command holds the run, a rejection is refused with the same `another command is resuming this run` text, and the record of the run is not ended: that command is running the steps. `--reject --take-over` ends the run of a command that was killed.

The note that a run finished is a record with `run_finished_at_ms` set and no position (`orchestration.FinishedRecord`); the command stores it when the run completes or is rejected, and `ResumeWorkflow` refuses it with `ErrRunFinished`.

**For a host other than `looms workflow`.** `checkpoint.CheckpointClaimer` is an optional interface of a checkpoint store, beside `checkpoint.CheckpointStore`: `ClaimCheckpoint(ctx, ClaimRequest{Expected, Claim, TakeOver})` and `ReleaseClaim(ctx, workflowID, claim)`. The SQLite store (a transaction that takes the write lock when it begins) and the PostgreSQL store (a row lock) implement it. The rule is in `checkpoint.ApplyClaim` and `checkpoint.ApplyRelease`, which a store calls between its read and its write. A refusal is a `*checkpoint.ClaimRefusedError` that wraps `ErrRunFinished`, `ErrNewerCheckpoint` or `ErrClaimHeld` and names the holder. The stores compare a claim's end with the `claimed_at_ms` of the new claim; they do not read a clock.

## What the Host Provides

| The machine needs | Why | Without it |
|-------------------|-----|------------|
| An event log on every agent an agent state names | One turn at a time per conversation. The session lease gives that, and an agent built with an event log holds the lease on the log's store (`agent.WithEventLog`). The lease without the log is opt-in (`session_lease.enabled`, `agent.WithSessionLeases`) and is not enough: the engine asks for the log | Refused before any state runs (`ErrNoEventLog`, inside `NotWalkable`) |
| A `ToolExecutor` | Tool states, hooks, `next_tool` | Refused before any state runs |
| A `WorkflowResolver` | Delegate states that name a workflow | The delegate step cannot run ("this engine was given no way to find a workflow by name"): it escalates or parks with an error |
| A `HITLHandler` (optional) | Inline gate decisions | Gates park |
| A `CheckpointObserver` (optional) | Edge checkpoints | `checkpoint: true` does nothing |
| `Config.WaitInProcess` (optional) | A wait state sleeps in the walk until its time | A wait whose time has not come parks the run (`SUSPEND_REASON_TIMER`) |

### What a `ToolExecutor` Must Return

The repository's hosts give the engine `orchestration.AgentTools`, which keeps this contract. A host that gives its own `ToolExecutor` must keep it too. The engine reads what `Execute` returns to tell a tool that ran and failed from a call that was not made, and a tool state with `route_on: status` takes its `error` route only for the first ([Routing on Status](#routing-on-status-route_on-status)).

| The call | What `Execute` must return | Read as |
|----------|----------------------------|---------|
| The tool ran and succeeded | A result with `Success: true`, or a nil result | Success |
| The tool ran and failed | An error, or a result with `Success: false` | A failed call |
| The executor does not have the tool | An error that wraps `orchestration.ErrNoAgentHasTool`. An executor can also have the method `HasTool(name string) bool` and answer `false`: the engine then refuses a machine that names the tool before any state runs, and reads any error of a call to it as a refusal | A refusal |
| The call needs a person's approval | A result with `Success: false` and `Error.Code` `approval_required` (`agent.ToolApprovalRequiredCode`) | A refusal |
| A permission or admission rule denied the call | A result with `Success: false` and `Error.Code` `permission_denied` | A refusal |
| The call stopped because the context is done | Any error or failed result, returned when the context's `Err()` is not nil | A stopped run |

An error or a failed result with none of these marks is a failed call. `shuttle.Executor.Execute` returns an error with no mark for a tool it cannot find (`tool not found: ...`), so a host that gives it to the engine as it is must wrap it: an unknown tool would otherwise take the `error` route of a status-routed state. A tool that the host's policy does not allow needs nothing from the executor: the engine's own guard refuses it (`ErrRemoteToolNotAllowed`).

### Checks Before Any State Runs

The engine refuses a machine before any state runs (`NotWalkable`), at `Execute`, `Resume` and `CanWalk`. The checks are of two kinds.

**Checks of the definition** need no host. They are `orchestration.ValidateStateMachine(sm)`, and every refusal is an `orchestration.ErrInvalidMachine` with the same text wherever it is made: in the YAML loader (so `looms validate`, the weaver's `create_workflow` and `update_workflow`, `looms workflow validate`, `looms workflow run --dry-run`, `looms workflow run`, a saved workflow that `looms serve` or its scheduler loads, and a `workflow_yaml` sent to the MCP bridge), where the error is also an `ErrInvalidWorkflow`; and in the engine (so an inline pattern sent to `ExecuteWorkflow`). A host that builds the proto message itself can call the function.

Which command checks what: `looms validate file`, `looms validate dir` and the weaver's `create_workflow` and `update_workflow` run the loader and the checks of the definition; `looms workflow validate` and `looms workflow run --dry-run` run these and also read the workflows that the machine names from the saved-workflows folder; `looms workflow run` and `looms serve` run the loader and the checks of the definition, and the engine then makes the checks that need the host.

| Check | Refusal |
|-------|---------|
| `logic_seat` names a state, and it is an agent state | `logic_seat "X" is not a state of this loop`, `logic_seat "X" is not an agent state` |
| The machine has states and an `entry_state` that is one of them | `state machine has no states`, `state machine has no entry_state`, `entry_state "X" is not a state in this machine` |
| A state that is not terminal has a body | `state "X" has no body and is not terminal` |
| An agent body has an `agent_id` | `state "X" has an agent body with no agent_id` |
| A tool (a state's body, a hook, a `next_tool`) gives `params` or `args`, not both | `state "X" tool gives both params and args; a tool takes one of them`, `state "X" signal "s" hook gives both ...` |
| Only a state's body has a `route_on`, and its value is one the engine knows | `state "X" signal "s" hook gives route_on; only the tool of a state's body routes`, `state "X" tool route_on: must be signal or status, got the value 7` (the YAML loader gives `spec.states.X.tool.route_on: must be signal or status, got the string "result"`) |
| A tool state with `route_on: status` has the route `ok`, may have `error`, and has no other | `state "X" route: a tool state with route_on: status needs the route "ok"`, `state "X" route.hitl: a tool state with route_on: status routes "ok" and "error" and no other word` |
| Only a state's body has an `output_var`, and its name is one a state may write | `state "X" signal "s" hook gives output_var; only the tool of a state's body keeps its output in a run variable`, `state "X" tool output_var "__rows": a name that begins with "__" is the engine's own`, `... output_var "loom_message": is a name the engine supplies (loom_dir, loom_state, loom_signal, loom_message, loom_run)`, `... output_var "fork:coder": a name that begins with "fork:" or "session:" seats an agent in a conversation`, `... output_var: must name a run variable; it is blank` |
| In `args`, a mapping with a key that begins with `$` is a binding, and the top level is not one | `state "X" tool args.where.id: a mapping with a key that begins with "$" binds a run variable and needs "$var"; it has "$gt"`, `... args.id.$var: must be the name of a run variable, a string that is not empty`, `... args.id.$as: must be one of string, number, bool, json; got the string "int"`, `... args.id: a variable binding takes "$var" and "$as" and nothing else; it also has "default"`, `... args: the top level of args is the tool's parameters and cannot be a variable binding; bind each argument` |
| In `args`, a number is finite and not beyond ±(2^53 − 1) | `state "X" tool args.id: this number is beyond what a number holds exactly (2^53 - 1 = 9007199254740991), and what args hold may not be the number that was written; write it as a string`, `... args.ratio: must be a finite number, got NaN` |
| A wait state gives exactly one of `seconds`, `until` and `from_var`, with a value the engine can read; it has no gate and no vocab, is not terminal, and routes `done` and no other word | `state "X" wait: needs one of seconds, until and from_var; it has none`, `state "X" wait: takes one of seconds, until and from_var; it has seconds and until`, `state "X" wait.seconds: must be from 1 to 315360000 (MaxWaitSeconds, ten years of 365 days), got -5`, `state "X" wait.until: must be a time in RFC 3339, for example 2027-01-31T09:00:00Z; got "tomorrow at nine"`, `state "X" wait.from_var: must name a run variable; it is blank`, `state "X" is a wait state and has a hitl_gate; a wait state takes no gate`, `state "X" is a wait state and has a vocab; a wait state ends with "done" and no other word`, `state "X" is a wait state and is terminal; a wait state goes on along its route "done"`, `state "X" route.late: a wait state routes "done" and no other word`, `state "X" route: a wait state needs the route "done"` |
| An edge has a destination that is a state, or a `next_tool` | `... routes to unknown state "Y"`, `... has neither a destination nor a tool to compute one` |
| An edge with `enter` goes to a delegate state | `... says where a child takes up, and "Y" runs no child` |
| A gate's `revise_target_stage_id` is a state | `state "X" gate names unknown revise target "Y"` |
| The machine has a terminal state | `state machine has no terminal state — a walk could never end` |
| No two delegate states could give two children one id | `states "RUN" and "RUN-a" both run children, ...` |
| A child machine written into a delegate state passes all of the above | `state "X" delegated workflow: ...` |

**Checks that need the host** are made by the engine only:

| Check | Needs |
|-------|-------|
| `dir` is in the allowed folders; a remote machine's tool states, and those of its children, name only allowed tools | `PatternPolicy` (`workflows.dir_roots`, `workflows.remote_tool_state_tools`) and, for named children, the `WorkflowResolver` |
| A machine with a tool state, hook or `next_tool` has a `ToolExecutor`, and (with `AgentTools`) one of its agents has each tool | The `ToolExecutor` and the agents |
| Every agent an agent state names exists and has an event log | The agents |
| The run was not started with a variable that begins with `__` | The run's starting variables |

A workflow that a delegate state names is read at two times. Before any state runs (`Execute`, `Resume`, `CanWalk`), the engine looks each name up through the `WorkflowResolver`, down through the workflows that the named one names, and checks the tool states of what it finds against `workflows.remote_tool_state_tools`. A workflow found by name is held to that list whatever the trust in the machine that names it, so a run whose named child has a tool state with a tool that is not on the list is refused before its first state. A name that the resolver cannot find at that time, and a name that would reach itself, are not refused then. When the state is entered, the name is looked up again, and the child that runs is the one found then: a name that cannot be found stops the step, and a name that reaches itself is refused with the chain. `looms workflow validate` and `looms workflow run --dry-run` read the named workflows earlier, from the saved-workflows folder (`orchestration.CheckNamedWorkflows`): a name that reaches itself, or a saved workflow that the loader refuses, fails the command. They print one line that names what they did not check: the agents and their event logs, the tools, `dir` against `workflows.dir_roots`, and each named workflow that is not in the folder.

The repository's hosts give the executor `AgentTools`: a tool of the first agent, by agent id, that the machine (or a machine above it) names and that has the tool, run through that agent's admission chain. A call that needs a person's approval is refused at once. Named workflows are found as `<name>.yaml` in the saved-workflows folder (`WorkflowsIn`).

| | `looms workflow run` | `looms serve` (`ExecuteWorkflow`, `StreamWorkflow`) | `looms serve` scheduler |
|--|--|--|--|
| Runs a machine | Yes | Yes | Yes |
| Event log | Turned on for a state machine, whatever `execution_log.enabled` and `session_lease.enabled` say | Needs `execution_log.enabled: true`; `session_lease.enabled` alone is refused | Needs `execution_log.enabled: true`; `session_lease.enabled` alone is refused |
| Gates | Asked on the terminal when stdin is a TTY and `--suspend-to` is not set; otherwise they park | Park | Park |
| Wait states | Park; with `--wait-timers` the command sleeps in the state until its time | Park | Park |
| Keeps a checkpoint | Yes: a file, and the storage backend | No: a park is `FailedPrecondition` | No: the run is stored as failed |
| Can resume | `looms workflow resume` | No | No |
| Trust | The operator's own, unless the file is in the saved-workflows folder and `--trust` is not given | Remote | Remote |

**What `looms workflow run` prints for a park.** That the run parked; the state path (`DEV › BUILD` when the run stopped at `BUILD` in the child that `DEV` runs); the reason in words, which for a wait says until when the run waits; the checkpoint's `error` when there is one; for a gate only, the question and the output under review; the checkpoint file; and the `looms workflow resume` commands, each with what it does for that reason (the [Resume](#bounds-and-parks) table). For a wait the first command has no decision flag ([Wait States](#wait-states)). For a run that parked in a child, the reason, the error and the question are the child's, because the decision goes to the child. `looms workflow resume` prints the same text when the resumed run parks again, and names the state path and the reason before it applies a decision.

The detail is in [cli.md, "Running a state machine"](cli.md) and [Trust Model: State-Machine Workflows](security-model.md#trust-model-state-machine-workflows).

## Cost and Trace

`WorkflowResult.cost` sums the run's results. `total_cost_usd` and `total_tokens` add every result; `agent_costs_usd` is keyed by agent id (by state name for tool and delegate states and for the engine's escalation records, `<STATE>:<item>` for a child, `<STATE>:` for a single child). `llm_calls` counts: for an agent state, every call of its turn (`Response.TurnLLMCalls`); for a failed turn, the calls it made before it failed; for a child, its whole run; for a tool state and a wait state, none. A result with tokens and no call count counts as one call. `WorkflowResult.metadata` has `terminal_state`, `last_state`, `transitions` and `vars` (JSON). The result of a tool state with `route_on: status` has the metadata `reserved_route` (`ok` or `error`, the word the engine gave) and `call_failed: "true"` when the call failed and took `error`. The result of any tool state has `output_var` (the variable's name) when its output was kept. The result of a wait state has `wait_mode` (`already_due`, `in_process` or `parked`), `wait_until` (the time the wait ends, UTC, RFC 3339) and `reserved_route` (`done`); its output is the message the state was entered with, and its `duration_ms` is the length of a sleep in the process.

| Span | When | Attributes |
|------|------|------------|
| `workflow.execution` | `ExecutePattern` (not on resume) | `pattern_type`; `workflow.suspended` on a park |
| `workflow.state_machine` | A run starts | `workflow.type`, `workflow.id`, `machine.entry_state`, `machine.state_count`; `workflow.suspended` on a park; the event `state_machine.unheard_child_dropped` (the fields of `state_machine.unheard_child_off_list`) for each child that a top run still held when it ended |
| `workflow.state_machine.resume` | A run is resumed | `workflow.id`, `resume.state`, `resume.reason`, `resume.decision`; `workflow.suspended` when the resumed run parks again |
| `state_machine.state.<STATE>` | Each body | `state.name`, `state.transition`; for an agent: `state.body`, `agent.id`, `agent.session_id`, `agent.prompt_kind` (`instructions` when the turn's prompt carries the state's instructions, which is every turn the walk enters the state for; `send_back` when it carries only the send-back text), `agent.session_existed` (`true` when the seat's conversation was in memory or in storage before the turn; `false` on the turn that opens it); for a tool state with `route_on: status`: `state.route_on` (`status`) and `state.reserved_route` (`ok` or `error`); for a tool state whose output was kept: `state.output_var`, `state.output_var_bytes`; `state.refusal` and the error, when the engine stopped a tool state itself: `args_unresolved`, or `output_too_large` with `state.output_var`, `state.output_var_bytes` (the size of the output that was not kept) and `state.output_var_max_bytes`; for a wait state: `state.body` (`wait`), `state.wait_until` (the time the wait ends: UTC, RFC 3339, whole milliseconds) and `state.wait_mode` (`already_due`, `in_process` or `parked`), and nothing that is measured during a sleep; `state.refusal` (`wait_unresolved`) and the error, in place of the last two, for a wait whose time the engine could not work out, and the error for a sleep that the run's context ended; for a delegate state: the event `state_machine.unheard_child_off_list` (`workflow.id`, `state.name`, `child.item`, `child.run_id`, `child.stopped_at`, `child.suspend_reason`), at each entry, for each child that the state holds and that its list does not name ([Delegate States](#delegate-states)) |
| `state_machine.tool`, `state_machine.hook`, `state_machine.next_tool` | Each tool call | `workflow.id`, `state.name`, `tool.name`, `edge.signal` on an edge; `tool.call_failed` for a tool that ran and failed; `tool.refusal` for a call that was refused or stopped (`stopped`, `no_tool_executor`, `tool_not_allowed`, `unknown_tool`, `approval_required`, `permission_denied`, `args_unresolved`). A tool whose output was too large for `output_var` succeeded: its span has no error, and the state's span says why the state stopped |

A refusal before any state runs, a refused child, `ErrChildRecordMissing`, `ErrRecordsTooLarge` and `ErrHeldChildTakenUp` mark the run's span with the error.

**When the spans are exported.** `looms workflow run` and `looms workflow resume` export the spans when the command closes its runtime: in `mode: otel`, the tracer's shutdown; in `mode: service` (a build with the tag `hawk`), the close of the Hawk tracer, which sends what its buffer still holds. That close has no deadline of its own: when the endpoint refuses the connection, it tries four times, about seven seconds in all. They close it on every way out: a run that completed, parked, was rejected, or failed with exit status 1. A run that fails exports the spans of the states that ran. The run's own span has the error its walk ended on: `workflow.state_machine` for `run` (and the `workflow.execution` span above it), `workflow.state_machine.resume` for `resume`, which has no `workflow.execution` span. A park is not a failure: those spans stay unset and have `workflow.suspended: true`. A rejection given to `resume` runs nothing and opens no span; the orchestrator logs it.

## Example

The sample agent `note-writer` is in `examples/reference/workflows/state-machine/agents/`. This machine passes `looms workflow validate`:

```yaml
apiVersion: loom/v1
kind: Workflow
metadata:
  name: note-review
  description: An agent writes a note, a person approves it, a shell command checks the run.
spec:
  type: state-machine
  entry_state: WRITE
  max_cost_usd: 1.0
  max_transitions: 3
  loopback_states: [WRITE]
  signal_fields:
    written: [summary]
  states:
    WRITE:
      agent:
        agent_id: note-writer
        instructions: |
          Write one sentence that says what a state-machine workflow is.
          End with {"signal": "written", "summary": "<five words>"}.
      vocab: [written]
      hitl_gate:
        prompt_template: "Approve this note? {{output}}"
        max_revisions: 2
      route:
        written: CHECK

    CHECK:
      tool:
        name: shell_execute
        params:
          command: echo checked
      route:
        checked:
          next_state: DONE
          dismiss: ["*"]

    DONE:
      terminal: true
```

`WRITE` ends with a JSON signal that must carry `summary`. The gate parks the run on `looms workflow run --suspend-to note.ckpt`; `looms workflow resume <file> note.ckpt --approve` goes on from the approved answer to `CHECK`, whose last output line `checked` routes to `DONE`. `--revise "<feedback>"` runs `WRITE` again with the feedback, up to two times; a third `--revise` fails with exit status 1 and leaves the run parked, and `--approve` or `--reject` still answers the gate. A REVISE goes back to `WRITE` without a move, so it does not count toward `max_transitions`.

## Limitations

- ⚠️ **No resume on `looms serve` or its scheduler.** They keep no checkpoint; a park ends the run (`FailedPrecondition` on `ExecuteWorkflow`). Use `looms workflow run`.
- ⚠️ **No host in this repository takes a run that waits up by itself.** A run that parked at a wait state stays parked until `looms workflow resume` is run, by a person or by a job the operator sets up. `orchestration.TimerParkOf` is for a host that looks through the checkpoints it keeps; this repository has no such host.
- ⚠️ **`looms serve` and its scheduler end the run at a wait state whose time has not come.** They keep no checkpoint and do not wait in the process, so the wait is a park, and a park ends the run there.
- ⚠️ **A wait in the process keeps no checkpoint.** With `looms workflow run --wait-timers` (`Config.WaitInProcess`) the walk sleeps in the wait state. A process that ends during the sleep loses the run from its last checkpoint on, as it does in any state that is running. A wait that ends at or after `--timeout` (3600 seconds by default) is not slept into: the run parks at it.
- ⚠️ **Children that wait at the same time are taken up one at a time, in list order.** The time a host reads from the park (`TimerParkOf`, the `resume_at_ms` of the nested checkpoint) is the time of the child the park reports, and not the earliest of the children's times. A child later in the list goes on only after the children before it are answered, so it can go on later than its time. No wait ends before its time. See [A Wait in a Child](#a-wait-in-a-child).
- ⚠️ **No timer on the edge of a state.** A wait is a state of its own. Nothing ends a state that runs too long (a deadline), and no route is taken because a time passed while another state ran.
- ⚠️ **A wait that is entered again starts again.** `seconds` is counted from each entry of the state. Nothing carries the time of an earlier entry over.
- ⚠️ **Only `looms workflow resume` claims a run, and only when the checkpoint's own record is in the storage backend.** The engine itself runs any checkpoint it is given, as often as it is given it. A host other than `looms workflow` must claim for itself (`checkpoint.CheckpointClaimer`, or its own means) before it calls `ResumeWorkflow`. See "The claim of `looms workflow resume`" in [Bounds and Parks](#bounds-and-parks).
- ⚠️ **Two resumes that overlap can both run in four cases.** (1) The storage backend's checkpoint store cannot claim: it implements `checkpoint.CheckpointStore` and not `checkpoint.CheckpointClaimer`. The command then only reads the stored record: it still refuses an older checkpoint and a finished run, and it does not keep two commands apart. Both stores of this repository can claim. (2) The checkpoint's own record is not stored: no record at all, or an older checkpoint of the run, because the store write at the park failed (the run logged it). (3) `--take-over` is used while the other command is still alive. (4) A step does not stop when the command's deadline passes: the claim ends at the deadline, and a second command can then take the run up while that step is still ending.
- ⚠️ **A pipeline's and an iterative workflow's run is not claimed, and their checkpoints are not checked.** Their checkpoint file can be resumed again after the run went on or finished, and by two commands at once; the stages after the gate then run again.
- ⚠️ **The claim's times are read from the clocks of the machines that wrote them**, as the order of checkpoints is. A command on a machine whose clock is ahead of the claimant's can read a claim as ended while the claimant still runs. The store keeps one record for each workflow ID and tenant.
- ⚠️ **Children of one delegate state that stop together are answered one at a time.** The run parks once for each of them, in list order, and each park needs its own `looms workflow resume`. The park does not say how many other children wait.
- ⚠️ **A held child that no list names any more stays in the run's checkpoint until a list names it again or the top run ends.** Its stop is put to nobody in that time; the engine warns at each entry of the state. The state holds one checkpoint for each such item, of the sizes below, in every checkpoint of the run. Nothing bounds how many items a run can hold in this way: a loop that writes new item names, lets their children stop, and drops them from the list adds one checkpoint for each.
- ⚠️ **The checkpoints of the children that wait are in the run's checkpoint, with no bound of their own.** Measured with eight children at `max_parallel: 8` that each keep a 64 KiB `output_var` (the most it takes) and stop at a gate: one held checkpoint is 0.26 MB, and 0.35 MB in the note; the first checkpoint of the run is 2.7 MB, of which 2.45 MB is the note of the seven children that wait, and each answer takes about 0.28 MB off. The same run without held children wrote 0.26 MB at its first park. The sizes are the same when the state is in a child run: the note is then in that child run's checkpoint, and the run records of the checkpoint do not repeat it.
- ⚠️ **A child run that stops on an unrouted signal while it holds stopped children puts their checkpoints into the run records, above the 1 MiB bound.** Such a run is taken up from its record, so the checkpoints it holds are written there. They are not counted toward the bound of the records, which holds everything else in them. The same holds one level down: a state keeps the variables of a single child run that ended other than `DONE`, the children that run held among them, and that copy is not counted either (3.1 MB in the measured case, with the innermost run two levels below the top). Measured with the eight children above, in a child run that does not route `escalated`: the run records of the park on the unrouted word are 3.1 MB when the first child stops on it and 2.7 MB when the second does, and the checkpoint is as large.
- ⚠️ **Edge checkpoints are not kept by any host in this repository.** `checkpoint: true` does nothing on `looms workflow run` or `looms serve`.
- ⚠️ **Model-written variables reach tool parameters unquoted.** A `shell_execute` `command` that names a variable an agent writes runs what the model wrote. Do not put such a variable, or `{loom_message}`, in a shell command. A `{name}` in a string of `args` is the same text replacement. A binding (`{$var: name}`) puts the value in as one argument and does not join it to other text; what the tool then does with that argument is the tool's.
- ⚠️ **No literal `$` keys in `args`.** A mapping in `args` with a key that begins with `$` is a binding or is refused, so a tool that needs such a key (for example a query operator `$gt`) cannot get it from `args` written in the definition. A value that a binding puts in with `$as: json` can hold such a key.
- ⚠️ **An `output_var` keeps at most 64 KiB, and a run's variables have no other bound.** A larger output fails the state; the engine does not cut it, and has no way to keep a part of it or a reference to it. The output is also in the state's result and in the message of the next state, so a checkpoint written then can hold it three times. In a child run, the variable is in the child's record, and sixteen such outputs in the children of one walk reach the 1 MiB bound of the records (`ErrRecordsTooLarge`).
- ⚠️ **`args` holds every number as a float64.** A number whose magnitude is above 2^53 − 1 is refused: by the YAML loader, by the definition check (so in a definition that came through JSON or that a host built) and by the engine at the call. The bound is 2^53 − 1 (9007199254740991) and not 2^53, because the check reads the number after it became a float64, and the float64 2^53 can be what 2^53 + 1 was rounded to: `9007199254740993.0` and `9007199254740993e0` both read as 2^53. YAML and JSON read an integer too large for an int64 as a float, so the refusal shows the number that `args` would hold (`100000000000000000000` for `100000000000000000001`). The refusal says "the integer" for a value that YAML read as an integer, and "the number" for a float. A binding with `$as: number` or `$as: json` refuses a number that reads as a float64 beyond ±(2^53 − 1) too, written as an integer, with a fraction or with an exponent (`100000000000000000001`, `100000000000000000001.0`, `1e20`), also deep in a JSON value. Give such a value as a string. The rule is applied to the float64, and a number with a fraction is rounded to the nearest float64 first, as any number is: `9007199254740991.4` reads as 9007199254740991 and is taken, and `9007199254740991.5` reads as 2^53 and is refused. No integer that was written reaches a tool as another integer.
- ⚠️ **`looms workflow validate` does not check what needs the host.** It checks the definition as the engine does, and the named workflows that are in the saved-workflows folder. It does not check that the agents exist and have an event log, that the tools exist and are allowed, or `dir` against `workflows.dir_roots`; `looms workflow run` checks these before any state runs. Its output names them in one line.
- ⚠️ **`looms validate` and the weaver's `create_workflow` and `update_workflow` do not read all that the workflow loader reads.** For the machine itself they run the same loader and the same checks of the definition as `looms workflow validate`, and give the same message (`pkg/validation` calls `workflowdef.CheckStateMachineSpec`). They do not read a child of another pattern type that is written into a delegate state, whatever it holds. They accept an `apiVersion` that begins with `loom` (for every workflow type), and the loader accepts only `loom/v1`. A file they accept for one of these two reasons is refused when it is loaded. They do not read the workflows that the machine names, and they do not check what needs the host.
- ⚠️ **The step an edge's `enter` names is checked only when the state runs.** An `enter` that names a step the child's machine does not have, or one that runs no children, stops the delegate state then (an escalation, or a park with an error).
- ⚠️ **Only a tool state routes on its status.** `route_on` is a key of a tool state's body. On an agent state, a delegate state and a tool state with `route_on: signal`, `ok` and `error` are plain words, and a failed model call, a failed child and a failed tool escalate or park. An edge `hook` or `next_tool` that fails is the step's failure.
- ⚠️ **A tool state with `route_on: status` starts no list.** A delegate state's list rides on the signal object of a state's reply, and the output of such a tool state is not read as a reply. A tool that must hand a list to a delegate state routes on its signal. The definition check does not refuse a delegate state after such a tool state, because an earlier state can set the list; the engine logs a warning when the delegate state is entered from one with no list to walk.
- ⚠️ **`vocab` applies to agent states only.** On a tool or delegate state it is loaded and not read; the loader does not refuse it. On a wait state it is refused. The test machines in `pkg/orchestration/testdata/machines/` write it on tool states.
- ⚠️ **Only the state-machine loader is strict.** The loaders of the other workflow patterns ignore a key they do not know.
- ⚠️ **No host in this repository sets starting variables, an opening message, `fork:` or `session:`.** These are for embedders (`WithRunVars`, `WithInitialMessage`); on the repository's hosts a run's variables come from its states' `vars` and from `ExecuteWorkflow` `variables`.
- ⚠️ **The engine does not create the top run's `dir`.** It creates children's folders only.
- ⚠️ **Gate `timeout_seconds` and `on_timeout` are not enforced by any host in this repository**: not on a parked gate, and not at the terminal prompt of `looms workflow run`. `looms workflow` warns when a run parks at such a gate, and the prompt prints a note. The engine applies them only for an embedder's `HITLHandler` that returns when its context is done. The wait state does not change this: a gate has no `resume_at_ms`, and `TimerParkOf` does not report a parked gate.
- ⚠️ **Windows.** The unit tests run on the Windows CI job without `-race`. The live shell test (`TestLiveRun_PublishDeliverValidate`) is skipped there, because `shell_execute` on Windows runs PowerShell.
- ⚠️ **The weaver's ROM (`pkg/agent/roms/WEAVER.rom`) does not describe this pattern.** It describes the other seven workflow types.

## See Also

- [CLI: Running a state machine](cli.md) - `looms workflow run`, `resume`, and `looms serve`
- [Security Model: Trust Model: State-Machine Workflows](security-model.md#trust-model-state-machine-workflows) - allowed folders and remote tool lists
- [Iterative Workflow Reference](workflow-iterative.md) - the iterative pipeline pattern
- [Multi-Agent Architecture](../architecture/multi-agent.md) - the other workflow patterns
- Sample: `examples/reference/workflows/state-machine/`
- Test machines: `pkg/orchestration/testdata/machines/`
