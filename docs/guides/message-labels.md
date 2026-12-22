# Message Labels Guide

> **Note:** Unreleased. This lands in the first release after v1.4.0.

## Overview

Message labels are per-message key/value tags an embedder attaches to conversation
messages, built to outlive the two places a session's history is rewritten: a
compaction fold (older messages are replaced by a summary) and a session restore
(a restart reloads history from the store).

The feature is opt-in and Go-only: nothing changes for an agent that does not set
the options. Use it for provenance, classification or routing tags that must
survive compaction and a restart.

```go
a := agent.NewAgent(backend, llm,
    agent.WithMessageLabeler(labelMessages),
    agent.WithLabelJoin(nil), // nil keeps the default join
)
```

## Labelling messages

`WithMessageLabeler(fn)` sets the labeler. The agent calls `fn` once per message,
when the message enters a session's context — at arrival, or on the restore replay
that rebuilds a session after a restart — and stores the returned map on the
message. Rules:

- **Values are opaque.** Nothing in the agent interprets them; a value may be any
  string, commas and backslashes included.
- **Pre-labelled messages pass through.** `fn` runs only when the message's
  `Labels` is nil, so a caller-set label is never overwritten.
- **No re-entrancy.** `fn` runs while the session and memory locks are held; a
  labeler that calls back into the session or the memory deadlocks.
- **Row labels are not persisted.** On a restore the labeler runs again, so a
  caller-set `Labels` map does not survive unless a deterministic labeler
  recomputes it.

### What a labeler may rely on

The labeler re-runs on restore over the messages the store returns.
Restart-stable labels are guaranteed only for labelers reading Role, Content and
ToolUseID. Two groups of fields are not stable:

- **ToolCalls**, once an in-loop fold has run. The fold keeps recent assistant
  messages but removes their settled tool calls. The live message keeps the label
  it got when it arrived; after a restart the labeler sees the message without
  those calls and can return a different label, or none. To keep a label that
  depends on a tool, set it on the tool result, by its ToolUseID or Content.
- **TaskID, SessionContext and sub-second Timestamp**, which differ between live
  and restored rows and between stores.

A labeler reading any of these can label the same message differently after a
restart. Keep a labeler on the three guaranteed fields.

## Where labels are visible

Labels are applied by segmented memory and appear on the compiled context
(GetMessages/GetMessagesForLLM with segmented memory); Session.Messages,
FindMessage and a session without segmented memory carry none.

Readers must not mutate the returned rows' `Labels` maps: the compiled rows are
clones, but mutating a map you were handed is not a supported write path and the
next fold will not see it.

## Summaries: the label join

When a fold replaces labelled messages, their labels are joined onto the summary
message. `WithLabelJoin(fn)` sets the join; `fn` is applied pairwise over the
replaced messages' labels in context order. A join must not modify its inputs.

With `WithLabelJoin(nil)` (or nothing set), the **default join** keeps every
distinct value per key — no value is ever dropped, so a security label always
survives — sorted and joined into one string. The output is escaped so it decodes
unambiguously: each value's comma and backslash are escaped (`\,`, `\\`), the
values comma-joined.

Decode a stored summary value with `agent.SplitJoinedLabel`:

```go
// A summary folded {"owner": "Smith, John"} and {"owner": "Doe, Jane"} stores:
//   "Doe\, Jane,Smith\, John"
values := agent.SplitJoinedLabel(stored) // ["Doe, Jane", "Smith, John"]
```

Splitting the raw string on `,` instead mangles every value that contains a
comma — that is what the decoder is for.

A summary's stored values were written by the join in effect when it folded.
The default join reads a previous summary value as its own output; switching
joins mid-session hands the other join's values to the new one as opaque
strings.

## Storage capability

`FoldMessages` is unchanged for every store. Label persistence is the optional
`agent.LabeledFoldStorage` interface, found by type assertion:

- The built-in SQLite and Postgres stores implement it: a fold persists the
  summary's joined labels and a restore brings them back.
- A store without it still folds, and the loss is visible, not silent: the fold
  logs a warning and emits a `memory.fold_labels_dropped` span with
  `labels_persisted=false`. On such a store, a restart restores the summary
  without its labels (the labeler re-runs on the rows, so labeler-derived row
  labels come back; only the summary's joined labels are lost).

Out-of-tree `SessionStorage` implementors compile unchanged; implement
`LabeledFoldStorage` to opt into summary-label persistence.
