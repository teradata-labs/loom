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
  build, so the two never disagree on a call that carries the tail.
- **In-loop fold calls.** fn runs for a fold call too: the value counts toward
  the decision to fold and toward the size cap. The fold call does not send it,
  and the next call runs fn again, so it carries the state as it is then. Do not
  treat a run of fn as proof that the value was sent; the
  `transient_tail.added` span event marks each newly sent value.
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

## Size: the 10% window cap

The tail is capped at 10% of the model's context window, converted at the
relief estimate's own bytes-per-token factor. The check runs at the sample
point, before anything is sent: the sampled value plus every distinct tail
already pinned this turn must fit under the cap. A value over it fails the
turn with `ErrTransientTailTooLarge` — no provider call, no relief, the
session history untouched. The window is the served window
(`max_model_context_tokens`) while the agent runs the model it was built with,
else the current model's catalog listing, the legacy prefix table, or the
configured fold line. After a runtime model switch the cap follows the new
model. When no window is known for the provider and config,
the cap cannot be computed and the check is skipped with one debug line —
intended: the budget then rests on the embedding application.

The cap is fixed on purpose, not a tuning knob. The relief pass still cannot
shed current-turn notes, and a value that changes every call is still the
worst case: each change pins a new note that stays for the rest of the turn,
until the turn's pinned tails together cross the cap and fail the turn.

The cap can be reached after tools have already run in the turn. Then the
turn returns `ErrTransientTailTooLarge` instead of a final reply, and the
earlier provider calls and any tool side effects have already happened;
nothing is rolled back. This is intended: a tail that grows without bound is
a defect in the embedding application, and dropping the tail to continue would
hide it. Treat the error as "the turn did work and did not finish", not as
"nothing happened". `TestTransientTail_PerTurnAccumulationHitsTheCap` pins
it: nine calls carry nine values, and the tenth sample fails before any send.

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
showing the user's question. The skip covers every `<system-reminder>` user
message — the built-in notes too — for every agent, tail or not.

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
