# Native Loom trajectories

Loom records its own agent history: user requests, model attempts, tool
dispatches and results, session ancestry, and turn outcomes. The history is
retained separately from the recovery log and can be inspected in the Loom IDE
without repeating any actions.

The tracing design takes inspiration from DeepSeek Harness, but does not
include or depend on that harness.

See the [native trajectory specification](../docs/planning/native-trajectory-spec.md)
for architecture, configuration, coverage and privacy considerations.
