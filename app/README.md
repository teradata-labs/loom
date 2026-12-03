# What I’m doing

I’m working out how Loom could show you a clear history of an AI assistant’s work: what you asked, which actions it took, what came back, and whether it asked another assistant for help.

I studied how DeepSeek Harness keeps that history, then checked how Loom and the Loom IDE could use it. The result is a written plan for saving the history and displaying it in a timeline you can open and inspect.

For example, after asking an assistant to find a document, you could see that it searched, found a match, and used that match in its answer. This would help you understand what happened and investigate mistakes.

The investigation and plan are complete. The history-saving connection and the timeline screen still need to be built; they are not available in Loom yet. Reading a history would not repeat the assistant’s actions.

The detailed implementation plan is in [the investigation report](../docs/planning/dsh-trajectory-spec.md).

Note: this was an investigation-and-spec task, not a build task. The automatic build/verify loop kept failing for environmental reasons (its test command omits Loom's required `-tags fts5`, and its sandbox blocks local networking) — not because of any code bug. The specification itself is the finished deliverable and should not be re-run through that loop.
