# State machine fixtures

Everything in `machines/` and `walks/` is written by hand for this repository.
Nothing here is generated, and nothing here is copied from a run of a deployed
system. Edit the files directly.

## `machines/`

Small state machine specs in the `kind: Workflow` YAML format.

| File | What it is for |
|---|---|
| `review.yaml` | Agent states with a vocabulary, a required signal field, loopback states, an edge hook, a checkpoint edge, a dismiss-all edge. |
| `batch.yaml` | A cursor over a list: destinations computed by a tool, a session key suffix, a dismissal by agent name, bubble signals. |
| `release.yaml` | Two delegate states with a child machine written into each, a cost cap, one agent that takes several states. |
| `lookup.yaml` | A tool state bound to a tool that returns rows: `route_on: status` with the routes `ok` and `error`, typed `args` with bindings, `output_var`. It has no written walk; `../lookup_fixture_test.go` walks it on both routes and resumes it from a park. |
| `fanout.yaml` | Loader coverage only. A named child with `items_key`, `step`, `max_parallel`, `vars`; `logic_seat`; `hitl_gate`; an `enter` edge; tool `params`. No test walks this machine. |

The expected content of each file is in the Go tables in
`../machine_fixtures_test.go`. `TestMachineFixtures_LoadAsWritten` compares the
loaded YAML to those tables, edge for edge.

## `walks/<machine>/<case>.jsonl`

One JSON object per line. Each line is one visit to a state.

| Field | Meaning |
|---|---|
| `from` | The state the engine must enter. |
| `signal` | The signal the state's body answers with. |
| `to` | The state the engine must go to next. Not set when `parks` is true. |
| `hook` | The edge hook tool the engine must call on the way out. |
| `via` | The tool that computes the destination. The harness answers it with `to`. |
| `checkpoint` | True when the edge must write a checkpoint. |
| `parks` | True when the engine must stop here with an unroutable signal. |
| `ends` | True when `to` is a terminal state and the run must end there. |

A line after a `parks` or an `ends` line starts a new run at its `from` state.
`TestMachineWalks_EngineFollowsTheWrittenWalk` replays every file.
