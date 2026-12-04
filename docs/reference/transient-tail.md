# Transient tail (`WithTransientTail`)

Opt-in, Go API only (`agent.WithTransientTail`): the shipped server, CLI and
YAML configuration cannot set it. It lets the embedding application add live
state — a status card, queue depth — to every provider call of a session
without storing it in the session history.

## What fn does

`WithTransientTail(fn func(ctx context.Context) string)`: fn returns the
current state as text. Empty output adds nothing; a nil fn is the same as not
setting the option.

- **When fn runs.** Once per provider call: each conversation-loop send and
  the budget-exhausted synthesis call. A recovery resend of the same call (a
  context-too-long refusal) reuses the sampled value — fn is not called again
  for it. The sampled value feeds both the relief estimate and the request
  build, so the two never disagree.
- **Where the value goes.** Trimmed, it rides a `<system-reminder>` user
  message after the turn's built-in notes. With segmented memory it is pinned
  in place with those notes and stays there for the rest of the turn.
  Without segmented memory it joins the trailing reminder message on a copy.
- **Cost of fn.** One call per provider call, on the turn's goroutine: keep
  it cheap. fn must be safe for concurrent use — one agent may run it for
  several sessions at once; `session.SessionIDFromContext(ctx)` names the
  session a call serves.

## Dedupe: once per distinct value per turn

The request only grows within a turn (a replayed thinking block must follow
an unchanged prefix), so the tail is not re-sent per call. A call whose tail
equals the turn's latest pinned tail adds no note; a changed value pins a new
one; earlier values stay visible until the turn settles.

## Size: keep it small

The tail is not bounded. It counts against the provider window like any other
input, and the relief pass cannot shed it (current-turn notes are protected),
so a tail near the window size can cost the turn its history without ever
fitting the request. Keep a tail to a small fraction of the model's context
window. A value that changes every call is the worst case: each change pins a
new note that stays for the rest of the turn.

## Prompt-cache cost across turns

Within a turn the tail sits outside the cached prefix: it is pinned once and
the breakpoint moves past it. The cost is at the turn boundary — each turn's
first provider call re-bills the previous turn's post-user traffic (tool
output and replies after the user message) as fresh input, because the new
turn's notes change the message that follows the cached prefix. This cost
does not depend on the tail's size: a small tail does not avoid it, and it
exists for any agent that pins turn notes.

## Trace preview

The tail rides a `<system-reminder>` message, which the prompt preview
(`message.preview` on `llm.completion` spans) skips: the preview keeps
showing the user's question.

## The tail can reach the stored summary

"Never stored" holds for the tail message itself. Through the in-loop fold,
the fold call carries the turn's pinned notes, and the model's reply —
written with the tail in view — becomes the stored summary. A summary may
therefore restate tail content; the "rest of the turn" scope in the
[security model](security-model.md) covers this.

## Security

The tail is harness-authority text: the model reads it as harness state,
not as data. Never forward untrusted data through it. See the
[security model](security-model.md).
