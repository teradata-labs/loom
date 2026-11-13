# Changelog

All notable changes to Loom will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added

#### Agent turn: tool results bounded at arrival, in-loop fold, per-call accounting
- **Every billed message carries what it cost.** `model`, `effort`, input/output, cache-create split by TTL (1h/5m), cache-read and thinking tokens, on the assistant row the LLM call produced (migration 000030).
- **In-loop fold.** When the estimate reaches G, the next call sends the settled context with one transient fold ask; the agent answers with the summary, on its own warm cache, and the harness performs the collapse. The reply is never streamed, and fold calls are left out of the estimate's calibration. A fold call writes no row: its cost rides on the next row the turn writes, the final reply's row included (also when the loop ends on its `max_turns` budget right after a fold, or the synthesis send fails). An empty reply or a hygiene retry, which also write no row, are carried the same way. When the turn ends on an error before another row is written, the cost is added to the turn's last stored row through the optional `RowUsageAdder` store operation (no row is added), and to the session's `TotalCostUSD` and `TotalTokens`, so `CostStorage.SessionCost` and the session total stay what the provider billed. A store without `RowUsageAdder` loses only that amount from its rows; the agent logs it once, and the loop span's `turn.unbilled_cost` event says `stored=false`. A billed row that the store refuses (a transient write error) has its cost moved to the turn's last stored row the same way (`turn.refused_row_cost`), so the session total counts each call once and the stored rows hold it. The final row of a resumed turn (`ResumeSession`) now carries the model, effort and token split, as the final row of `Chat` does. A first-turn fold never removes the user's request. The ask is `memory.fold` in the prompt registry.
- **A fold drops the thinking blocks of the rows it keeps.** A thinking block is signed over what preceded it when the model made it, and claude-fable-5 refuses, with a 400, a request that replays one on a changed past. A fold keeps the pending step on top of a past it has replaced with a summary, so the first call after a mid-turn fold was refused and the turn ended. A committed fold, in-loop or under pressure, now drops the blocks of what it keeps; the rows keep their words and their tool calls. The pending step then calls tools with no block, which the enabled+budget thinking form (the Claude models before adaptive thinking) refuses while thinking is on, so the remaining sends of that turn go out with thinking off on that form; the next turn thinks again. Adaptive-thinking models accept the message and keep thinking.

- **One `max_tokens` per agent, sent and reserved.** An agent's client sends the agent's `llm.max_tokens` when the agent names a provider and sets one, otherwise the server's `llm.max_tokens`; an agent that names no provider runs on the server's client and sends the server's. The registry applies the rule that `looms serve` already did, so a registry-built agent with no `max_tokens` no longer falls back to its client's built-in default (4096 on most clients, 8192 on Gemini, a per-model figure on Ollama). The same number is the reply reservation a step in flight is fitted against; the fold keeps its wider reservation (`reserved_output_tokens`, or a tenth of the window). The step check asks the client in use for the `max_tokens` it sends (`types.MaxTokensReporter`, implemented by every loom client and forwarded by the instrumented wrapper), so an agent that runs on a provider pool entry, or on another client after a runtime model switch, is fitted against that client's figure and not against the figure in its own config. A provider that does not implement the interface is fitted against the agent's configured figure.
- **Every client reports a context-too-long refusal as one.** Gemini (`exceeds the maximum number of tokens allowed`), Azure OpenAI (`context_length_exceeded`), and the OpenAI-shaped servers that set no code — vLLM and OpenAI (`maximum context length`), Mistral, TGI (status 422, `inputs tokens + max_new_tokens must be <=` and `inputs must have less than`) — now raise the refusal the agent recovers from (a `maximum context length` refusal whose requested output alone is at or over the window is not one, because no prompt fits: vLLM before v0.32.0 words it that way), on the chat and the streaming path, as Anthropic, OpenAI and the Bedrock SDK client did. The Bedrock Converse client (every non-Anthropic model on Bedrock) and its InvokeModel path mark Bedrock's `Input is too long for requested model` and the model's own wording that Bedrock passes through. HuggingFace, Bedrock Mantle and LiteLLM go through the same client. Ollama does not refuse: it cuts the prompt to its window, which `llm.max_model_context_tokens` states.
- **`query_tool_result` calls and their results are stored.** They are rows like any other tool call and result, so a reload sends them. Before this change they were not stored (write rule §4.3).
- **Each fold call uses one pass of `max_turns`**, a usable fold reply or not. A turn that folds has fewer passes for its own steps; raise `max_turns` for long one-shot jobs.
- **Config.** `llm.max_model_context_tokens`: the window a model is served with when a server caps it below the model's listing (vLLM `--max-model-len`, TGI `--max-total-tokens`); the step in flight is fitted to it before the send. `memory_compression.protected_recent_turns`: the recent turns of either role a fold keeps (default 16). `CostStorage.SessionCost` on both stores: a session's cost from its billed rows.

#### Models and providers
- **Catalog**: on Bedrock, the non-Anthropic Converse families GLM-5, GLM-4.7, GLM-4.7 Flash, DeepSeek V3.2, V3.1 and R1, at the AWS us-west-2 on-demand rates. (The Claude 5 entries shipped in an earlier change.)
- **Bedrock stamps the effort a call was made at** on the usage record: the effort sent, or nothing when none was (the model's own default then applies).
- **OpenAI cached-input discount by model**, from OpenAI's published rates: the gpt-5 family 0.10×; o3, o4-mini and gpt-4.1 0.25×; o3-mini, gpt-4o and unlisted models 0.5×. Agentic workloads read cache for most of their input, so the wrong rate misstated a run several-fold.
- **Anthropic cache marker lands on the last block that can carry one**: thinking blocks cannot, so a turn ending in thinking no longer loses its breakpoint.

#### Third-party license notices ship with every release
- **`NOTICE` and `THIRD-PARTY-NOTICES.md` are generated** by `cmd/gen-notices` (`just notices`) from the packages compiled into `loom`, `looms` and `loom-standalone`, resolved for every release platform and unioned. License and NOTICE texts are copied verbatim from each dependency, including the Go standard library's license; a distributed component without a license file is a hard error. `just notices-check` (part of `just check` and CI) fails when the files no longer match the dependency tree, so every dependency change must be followed by `just notices`.
- **Release archives carry `LICENSE`, `NOTICE` and `THIRD-PARTY-NOTICES.md`**: the per-binary tarballs and zips, and the combined Windows zip. The Homebrew formulas install them to the formula's `doc` directory, and `docker/Dockerfile.runtime` copies them to `/usr/share/doc/loom/`. See `docs/reference/third-party-notices.md`.

#### LLM provider: Amazon Bedrock Mantle (`bedrock-mantle`)
- **`pkg/llm/bedrockmantle` talks to the `bedrock-mantle` endpoint** (`https://bedrock-mantle.{region}.api.aws`), which the `bedrock` provider cannot reach: Mantle does not speak Converse or InvokeModel. Claude models (`anthropic.*` ids) go to the Anthropic Messages path (`/anthropic/v1/messages`) through the anthropic client, with no `anthropic-beta` header (Mantle rejects it with 400). Every other model goes to the OpenAI Chat Completions path through the openai client, under `/v1` or `/openai/v1` by model-id prefix; on Mantle's "isn't supported on this route" error the client moves to the other prefix once, for the life of the client. Model ids are Mantle's own (`anthropic.claude-haiku-4-5`, `openai.gpt-oss-120b`); `us.` and `global.` inference-profile ids are not supported. The default model is `anthropic.claude-haiku-4-5`. `HealthCheck` calls `GET /v1/models`. gpt-oss reasoning returned in the `reasoning` field is read as the reasoning trace.
- **Auth: a Bedrock API key, or SigV4.** With `Config.APIKey` set, requests carry the key as a bearer credential; a short-term key (`bedrock-api-key-…`) minted for a different region than the endpoint is refused at construction. With no key, every request is SigV4-signed for service `bedrock-mantle` from static keys, a named profile, or the default AWS credential chain. An ambient `AWS_BEARER_TOKEN_BEDROCK` is not used.
- **Region and endpoint.** `Config.Region` selects the regional endpoint and scopes the signature. `Config.Endpoint` overrides the base URL (PrivateLink, tests); a trailing `/` or `/v1` is stripped, and the region is taken from a public Mantle hostname when `Region` is empty.
- **Where it is selectable.** The provider factory (`BedrockMantleRegion` / `Endpoint` / `APIKey` / `Model`, falling back to `BEDROCK_MANTLE_REGION` then `AWS_REGION`, `BEDROCK_MANTLE_ENDPOINT` and `BEDROCK_MANTLE_API_KEY`) and agent YAML `llm.provider: bedrock-mantle` (same environment variables), both through the agent registry and for agents that `looms serve` loads at startup. Under `looms serve`, an agent whose Mantle client cannot be built is not started and an error is logged; it never falls back to the server's default LLM.
- **Pricing.** The catalog prices 53 Mantle models under the `bedrock-mantle` namespace, every model AWS documents on the endpoint except `openai.gpt-5.*` / `openai.gpt-6*`: 11 Claude models at Anthropic's first-party rate x 1.10 (a bare Mantle id is a regional, single-Region endpoint, which carries the 10% premium for Claude 4.5 and later) and 42 open-weight and third-party models at the AWS Price List standard-tier Mantle rate (offer 20261102165015). The two rows that were already in the catalog, `anthropic.claude-haiku-4-5` and `anthropic.claude-opus-4-7`, were at the global rate and rise 10% to the regional rate: $1.00/$5.00 to $1.10/$5.50 and $5.00/$25.00 to $5.50/$27.50 per 1M input/output tokens. GPT-5.x/6.x on Mantle have no published rate yet and are costed at the openai client's fallback rates. Service tiers other than standard are not modelled. Above a 100K-token prompt, Mantle Haiku 5.5 is reported at $0.55/$2.75 (see the next bullet). The `bedrock` client applies the same 10% premium to `us.`/`eu.` profiles and none to `global.` (`catalog.BedrockEndpointMultiplier`), so Mantle Opus 4.7 is reported at $5.50/$27.50, the same as `bedrock` with `us.anthropic.claude-opus-4-7-v1:0` or `eu.anthropic.claude-opus-4-7-v1:0` and 10% above `global.anthropic.claude-opus-4-7-v1:0` at $5.00/$25.00. See `docs/reference/llm-bedrock-mantle.md`.
- **The long-context card carries the row's premium.** Above its 100K-token threshold, `catalog.RequestPricing` now scales the published long-context card by the ratio of the row's base rate to the first-party card (`ClaudeFamilyPricing`), per token bucket. Mantle Haiku 5.5 over 100K moves from $0.50/$2.50 to $0.55/$2.75. No other built-in row changes: Haiku 5.5 is the only model with a long-context card, the Mantle row is the only cataloged Haiku 5.5 row, and every other Haiku 5.5 id (`anthropic`, `bedrock` `us.`/`global.`, OpenAI-compatible gateway aliases) prices from the first-party card, so its ratio is 1. `bedrock` still applies `BedrockEndpointMultiplier` on top: $0.55/$2.75 for `us.`, $0.50/$2.50 for `global.`. A rate a registered pricing `Source` supplies is still kept at every prompt length.
- **Client options used by the provider.** `anthropic.Config` gains `NoBetaHeaders`, `CatalogProvider` and `WrapTransport`; `openai.Config` gains `WrapTransport`.
- **`looms` wiring.** `llm.provider: bedrock-mantle` is accepted in `looms.yaml` for the main server LLM, top-level `providers:` pool entries, per-agent `llm:` blocks (model from the agent, credentials from the server) and `looms workflow`, with `llm.bedrock_mantle_region` (falls back to `llm.bedrock_region`; one of the two is required), `llm.bedrock_mantle_endpoint`, `llm.bedrock_mantle_api_key` and `llm.bedrock_mantle_model` (default `anthropic.claude-haiku-4-5`). SigV4 uses the existing Bedrock credential settings (`llm.bedrock_profile`, or the `bedrock_access_key_id` / `bedrock_secret_access_key` / `bedrock_session_token` keyring keys). The API key is stored with `looms config set-key bedrock_mantle_api_key`; when it is empty, `BEDROCK_MANTLE_API_KEY` is used, and with neither every request is SigV4-signed. `${VAR}` placeholders in `llm.bedrock_mantle_api_key` and `llm.bedrock_mantle_endpoint` are expanded on those four paths. Pool entries inherit the Mantle region, endpoint and API key from the main LLM when they omit them; a pool entry that sets its own `bedrock_region` uses that region and does not inherit the main LLM's `bedrock_mantle_region`. `looms config init` offers Bedrock Mantle as option 4. `loom-standalone --provider bedrock-mantle` reads `BEDROCK_MANTLE_REGION` (then `AWS_REGION`, then `us-west-2`) and `BEDROCK_MANTLE_API_KEY`.
- **`pkg/builder`: `WithBedrockMantleLLM(region)`.** Builds a `bedrock-mantle` client for an agent. An empty region falls back to `BEDROCK_MANTLE_REGION`, then `AWS_REGION`. The model comes from `LOOM_LLM_BEDROCK_MANTLE_MODEL`, else `builder.DefaultBedrockMantleModel` (`anthropic.claude-haiku-4-5`). Requests are SigV4-signed from the AWS credential chain unless `BEDROCK_MANTLE_API_KEY` is set. With no region at all, `Build()` returns the construction error.
- **`quickstart.sh`: Bedrock Mantle is option 4 of the provider menu.** It asks for the region, an AWS profile (SigV4, with an optional `aws sso login`) or a Bedrock API key (keyring), and the model, then writes `llm.provider`, `llm.bedrock_mantle_region`, `llm.bedrock_mantle_model` and either `llm.bedrock_profile` or the `bedrock_mantle_api_key` secret. The old options 4-11 (Anthropic API through Skip) are now 5-12; a script that feeds quickstart's prompts must use the new numbers.

#### Graph memory: ledger-mined lessons (on by default)
- **Agents with graph memory now learn lessons from their own error-then-fix tool calls, with no configuration.** At the end of each `Chat()` call, a background pass pairs each failed tool call in that turn's ledger with the later successful call of the same kind. Pairs where the ledger shows no change, such as a plain retry after a rate limit, are dropped. If any pair remains, the pass makes **one extra LLM call** (`compressor_llm` if set, otherwise the agent's LLM) and stores the result as `memory_type: lesson`. A turn with no error-then-fix pair makes no call, and a chat-only turn never re-mines an earlier turn. Only a session that recorded no ledger in this process (for example, one restored from storage) is mined from its history instead, once. A lesson that names none of the changed fragments is dropped. Mining requires `enable_extraction` (default on). The per-turn extractor and the `graph_memory` tool both refuse the `lesson` type.
- **Lessons are offered at conversation start and when an error recurs.** On a failed tool batch, the error text is used to query the lesson partition, and lessons not yet shown are appended as a **user-role `<system-reminder>` message** (persisted role `lesson_reminder`, sent to the provider as `user`) before the retry turn, at most 5 times per session. It is never a `system` message: providers move system messages ahead of the conversation, so one added mid-conversation would miss every message-level cache breakpoint. Conversation-start lessons ride the existing graph-memory context block.
- **Outcome credit** raises the salience of an injected lesson when the failing kind of call later succeeds in the same turn, and lowers it when a failure follows the injection with no recovery. A turn that simply ends after the injection scores nothing. A lesson demoted below the recall floor can take the re-trial slot, offered on one in every 8 error-time recalls. `RecallOpts.BelowSalience` (a strict salience ceiling) supports this and is implemented by the SQLite and Postgres stores.
- **`memory.graph_memory.fleet_lesson_sharing`** (default `false`) stores lessons in one partition shared by all agents on the server instead of the agent's private `<key>__lessons` partition, where the key is `Config.GraphMemoryAgentID` when set, otherwise the agent name. Lessons come from tool output and are shown to the model as trusted guidance (the graph-memory context block at conversation start, a `<system-reminder>` at error time), so do not enable sharing with untrusted tool servers (`docs/reference/security-model.md`).
- **Spans:** `graph_memory.lesson_mining`, `graph_memory.lesson_credit` and `graph_memory.lesson_injection` record counts and an outcome for each pass. On the existing `graph_memory.recall` span, `recall.injected` is now the total the context block carries, split into `recall.injected_memories` and `recall.injected_lessons`; `recall.lessons` counts the lessons recalled. Conversation-start lessons are injected even when no ordinary memory matches. The mining prompt and the injection headings are prompt-registry entries (`memory.lesson_*`, `prompts/memory/lessons.yaml`) with identical built-in fallbacks. See `docs/architecture/lesson-grounding-and-credit.md` and the "Lesson lane" section of `docs/reference/agent-configuration.md`.

#### Typed decision layer (`pkg/decision`): shadow mode, then live bands
- **An agent can shadow-run a typed decider beside existing mechanisms and record both answers.** Off by default: an agent without a `decision:` block builds no decider and behaves as before (the only change is an empty `decision_shadow` table, SQLite migration 000012 and Postgres 000027). With `decision.provider` set to `llm` (an adapter over the agent's own role LLM), `jev` (TypeSafe's System One API, direct or through the Vercel AI Gateway) or `mock`, the agent asks the decider in the background at `recall.rerank`, `tool_search.rerank`, `tool.failure_kind`, `memory.extract`, `skill.route`, and, when the agent takes part in a workflow, `workflow.branch`, `stage.validation`, `swarm.tie_break` and `debate.consensus`, and stores one `DecisionShadowRecord` per question next to what Loom actually decided. A site acts on a decider answer only when the agent configures a band for it without `shadow: true` (below). See `docs/architecture/decision-layer.md` and the `decision` section of `docs/reference/agent-configuration.md`.
- **The decider endpoint is server-level only.** `decision.base_url` in `looms.yaml` (`LOOM_DECISION_BASE_URL`), else `TYPESAFE_BASE_URL`, else the provider default; it must be `https`, and plain `http` is accepted only to a loopback host with `decision.allow_insecure_http` (`LOOM_DECISION_ALLOW_INSECURE_HTTP`). A `base_url` in agent or judge config is a validation error. Credentials come from `TYPESAFE_API_KEY`, else `AI_GATEWAY_API_KEY`, else `JEV_API_KEY`, never from YAML. See `ENV_VARS.md`.
- **Data sent under `provider: jev`.** Memory text (up to 64 candidates, 1,000 runes each), the latest user message as the rerank query (500 runes), tool names and descriptions for tool search, and tool error text (2,000 runes) with a digest of the tool input go to the decider endpoint. The later sites send more: `memory.extract` sends the recent conversation window as role and text with tool payloads, Loom's synthetic turns and the graph-memory context block dropped (up to 6,000 runes; a longer window is not sent), `skill.route` the user message, the skill index node's title and summary and each option's title and text, and the workflow sites the condition prompt, the stage output and its validation prompt, the tied swarm votes with their reasoning, or the debate topic and positions. Tool inputs and tool results are not sent. The per-site caps are in `docs/architecture/decision-layer.md`.
- **A band without `shadow: true` is live at the sites that act, and startup says so.** At `recall.rerank`, `tool_search.rerank`, `memory.extract`, `skill.route`, `workflow.branch`, `stage.validation`, `swarm.tie_break` and `debate.consensus`, an answer that clears the band's `act_min` decides instead of the existing mechanism, which stays the fallback (one decider call per visit). `stage.validation` and `debate.consensus` are tighten-only unless the band sets `mode: replace`: the decider can fail an output or keep a debate going, never pass or end one (`Band.ModeOr`). The agent logs one `decision config` warning per non-shadow band when it builds its decider, naming the site and saying it is LIVE (and that `act_min: 0` acts on every answer); at `tool.failure_kind` and other record-only sites the warning says nothing acts there. A live decider call that fails logs a Warn naming the site and the error, at most once per site per minute (`Router.DecideLive`). A live `debate.consensus` band that withholds consensus runs the debate's remaining rounds, so it can cost several times the LLM calls of the heuristic. No shipped YAML has a `decision:` block. **Upgrade note:** a band written without `shadow: true` against the shadow-only layer becomes live with this change.
- **New decision settings.** `expose_tool` (register the `decide` builtin), `max_questions_per_request` (split large requests into concurrent chunks; 0 = the decider's default, 16 for Jev), and per band `true_min` (where a Noul counts as true; default 0.5) and `aggregate` (`min` or `per_question`; fan-out reranks need `per_question`). See the Decision Layer section of `docs/reference/agent-configuration.md`.
- **The `decide` tool and `loom decision ask`.** With `decision.expose_tool: true` an agent can put one typed question (yes/no, choice, scale) to its decider mid-turn; `loom decision ask` does the same from the command line. Both record at site `tool.decide` and act on nothing automatically. See `docs/reference/cli.md`.
- **`JUDGE_TYPE_DECISION` judges.** A judge whose `JudgeConfig.decision` names a decider answers one Noul per criterion and a five-level overall Score in one request at site `judge.<id>`; with a band and an LLM provider available, an answer under `act_min` or a decider failure escalates to the generative judge (`ScreenedJudge`). `looms eval`, the judge server and A/B-test scoring build judges through `judges.NewJudgeFromConfig`, which builds an `LLMJudge` exactly as before for every other type. A non-shadow band in a judge config logs the same `decision config` warning as an agent's, once when the judge server registers the config or `looms eval` builds the judge.
- **Migrations.** SQLite 000013/000014 and Postgres 000028/000029 add `decision_shadow.error` and `decision_shadow.subject`. The SQLite down migrations are no-ops (the bundled SQLite has no `DROP COLUMN`), so `up` after `down` fails with `duplicate column name`.
- **`loom decision replay` and `loom decision report`.** `replay` runs recorded `tool_executions` rows from the local `loom.db` through the failure-kind classifier and writes shadow rows; `report` prints agreement, expected calibration error, confusion, error rate, latency, cost and the most frequent decider errors for a site. See `docs/reference/cli.md`.

#### Admission grants: a tool body learns what a person approved
- **`Decision.Grant`** lets a hook that answers `Ask` attach what the person is being asked to approve (for example, the programs a shell command names that are off its allowlist). When the call's Ask is resolved to Allow — by the `AskResolver` or by an approved `AskGrant` on park resume — the executor hands the `Grant` of **every** matched Ask decision, in hook order, to the tool body: `shuttle.AdmissionGrantsFromContext(ctx)`. The fold keeps one decision, but the grants of a second asking hook are not dropped. A call allowed outright carries none, and `Preflight` never resolves, so it never reports an approval.
- **`AdmissionResult.Approved` and `AdmissionResult.Grants`** report the same on the chain's result.
- **`shuttle.Decision` is no longer safely comparable once it carries a `Grant`.** `Grant` is `any`, so when it holds a slice, map, func, or a struct containing one, `==` between two such decisions or using one as a map key compiles but panics at run time. Compare `Kind` and `Reason` instead. No hook in this repo sets `Grant` yet, and nothing in the repo compares decisions or keys maps on them.
- **The approval card names every asking hook's reason.** When more than one matched hook answers `Ask`, the combined decision's `Reason` (the text on the approval request) is every asking hook's non-empty reason in chain order, deduplicated and joined with `"; "`, so the person sees everything the grants they approve cover. Before, only the first asking hook's reason was kept. A `Deny` still carries its own reason. The joined text is on both card paths: a parked approval item's descriptor carries it under `reason`, and the in-turn card from `NewProgressNotifier` now forwards the stored request's `reason` (and only that key) in `HITLRequestInfo.Context`. The multi-agent progress stream now fills `hitl_request.context_json` the same way Weave's does; before, it left it empty. Over gRPC, a parked card's descriptors (each approval item's `reason` included) are in the new `HITLRequestInfo.params_json` (11), alongside the new `kind` (9), `summary` (10) and `params_truncated` (12); before, a parked card on the gRPC stream carried only `context_json = {"kind":"parked"}`. The bundled TUI does not display `params_json` yet, and `looms hitl show` does not print a parked item's reason (it prints `Context`, not `Params`).
- **`shuttle.ContextWithAdmissionGrants`** installs grants for a tool body called directly (hosts and tests); **`shuttle.ApprovalParamsMaxBytes`** exports the 8,192-byte bound on the parameters an approval request carries, so a hook can refuse to ask about text the approval card would cut.
- Grants never reach a nested call: a tool that re-enters the executor gets a context with that call's own grants or none.

#### Shell command policy: the `command-policy` hook kind and `pkg/shellpolicy`
- **`kind: command-policy`** (`policy:` required, `enforcement: static|runtime`, static when empty) judges a shell tool's `command` param before it runs, using a named policy: Allow, Ask (the approval card shows each off-list program, builtin or path with its position; approving grants exactly those for the call, as a `*shellpolicy.Grant` in `Decision.Grant`) or Deny. The host supplies the decision body through `ChainDeps.CommandPolicy` (`shellpolicy.Factory`), so `pkg/shuttle` carries no shell parser; a binding with none wired fails the build. An Ask whose params would be cut on the approval card (over `ApprovalParamsMaxBytes`) is a Deny instead. Setting a variable that changes what runs (`shellpolicy.ExecEnvName`: `PATH`, `LD_*`, `GIT_*`, `BASH_ENV`, `PAGER`, …), as a prefix, bare, through `export`/`declare` or `env`, is an Ask in both modes.
- **`pkg/shellpolicy`**: the policy model, the built-in `readonly` policy (read-only programs with per-program argument rules, and a hardened git profile verified against repository-config exec vectors), the static analyzer over the bash AST (`mvdan.cc/sh/v3`, BSD-3-Clause; walks substitutions, functions, here-documents and literal `eval`/`trap` arguments), and the per-launch checks the jailed runner calls (see the jailed `shell_execute` entry). Reference: `docs/reference/shell-command-policy.md`.
- **What the analyzer follows** (PR #430 review N1-N10): relative paths are judged from every directory a literal `cd`/`pushd` can reach, and paths resolve as the kernel opens them (`link/..` leaves the symlink's target). A name is a function only after a top-level declaration that runs, until an `unset` may remove it; `command`, `exec` and `builtin` skip functions. Under `static`: each glob argument is expanded and every name it matches is path-checked, a `..` after a glob is refused, a glob is an Ask for a program with a positional limit (`uniq`), and `cd`/`pushd` with no directory, `cd -`, `popd`, `CDPATH`, a non-literal subscript in a variable name, `declare -i`, `${!x}` and arithmetic that reads a variable not proven to hold an integer are refused. In both modes: a file attached to a short option is path-checked (`grep -f/x`), `date -f/-r/--file/--reference` and `git -O<cmd>` (and abbreviations of refused git options) are refused, `/dev/tcp`/`/dev/udp` paths, `mapfile -C` and `set -k` are refused, `eval --`/`trap --` judge their code, a call whose `shell` parameter is not bash is refused, and the call's `env` parameter is judged like an assignment (`BASH_ENV` is an Ask).
- **Second review round** (PR #430 review R1-R6). Under `static`: `${name@P}` (prompt expansion runs the command substitutions in the value) is refused, and a subscript in the name `wait -p` assigns is judged like one in `printf -v`. In both modes: a call is judged only when bash runs it, so `shell: sh` (dash on Debian and Ubuntu, which has no `$'…'` quoting), and an absent, empty or `default` shell on a host without `bash` on `PATH`, are refused. `sort`, `wc` and `du` refuse `--files0-from` (it reads the names of the files to read from a file), and `grep`/`egrep`/`fgrep` refuse `-R` and `--dereference-recursive` (they follow symlinks out of the read roots; `-r` stays allowed). A command with more than 64 literal `cd`/`pushd` targets is refused, and following `cd` targets now checks each directory through each target once. A 40,000-character chain of `cd ..;` took seconds to judge before this change.
- **Programs that follow symlinks out of the roots** (follow-ups to review R5): `du -L`/`--dereference` is refused, and so are `ls -L` together with `-R`, and `find -L` (also in a BSD group such as `-LE`) and `find -follow`. `find -H` stays allowed: it follows only the starting points, which are path-checked. A `diff` operand that is a directory is an Ask, with or without `-r` (`Profile.NoDirOperands`), since diff follows the symlinks in it. BSD `grep -S` (follow every symlink) is refused like `grep -R`. GNU `find -files0-from` is refused like `sort --files0-from` (follow-up to review R4), and so are `file -f` and `--files-from` (review F2). jq's `import`, `include` and `modulemeta`, and `jq -f`/`--from-file`, need approval (review F3). `md5sum`, `sha1sum`, `sha256sum` and `shasum` refuse `-c`/`--check` (review F4).
- **Writes into a git directory** (PR #430 review F1). A redirect that writes into `.git/`, or into a directory git takes for a repository (such as a bare repository), is an Ask in both modes, granting that exact path (`Grant.WritePaths`), and `CheckOpen` refuses it unless granted: git ran a filter defined in `.git/config` and named in `.git/info/attributes`, which `--attr-source` does not replace. The git hardening also sets `core.attributesFile=/dev/null`, `log.showSignature=false` and the default `gpg.program`, `gpg.ssh.program` and `gpg.x509.program`. A bare repository that a clone tracks is refused (review F5): the hardening sets `safe.bareRepository=explicit` (git 2.38+), and for older git the git profile's `RepoCheck` makes the analyzer ask and `CheckLaunch` refuse when git would discover a bare repository from its directory. A partial clone's lazy fetch no longer runs a transport its config picks (review F7): the profile sets `GIT_NO_LAZY_FETCH=1` (git 2.44+), and the hardening sets every built-in transport's `protocol.<name>.allow` to `never`.
- **Writes through a dangling symlink** (review F6) are judged at the symlink's target, which `>` and `>>` create, in both the analyzer and `CheckOpen`: a symlink to a new file outside the session is a Deny, and one into a git directory is an Ask.
- **Refused on Windows.** The analyzer judges POSIX paths, and on Windows `path/filepath` does not treat `/etc/x` as absolute, so `echo x > /etc/x` under `shell: bash` was allowed there while Linux and macOS ask. On Windows the `command-policy` hook now refuses every call it governs, whatever the `shell` parameter and the enforcement (`static` or `runtime`). The binding still builds, so a Windows server starts.

#### Jailed `shell_execute` (`tools.shell_execute.mode: jailed`)
- **Opt-in mode in which every program a command starts is checked on its real arguments.** The command runs in `mvdan.cc/sh`'s interpreter inside a child process (the host binary re-executed; hosts call `shelljail.Main()` first in `main()` — `looms` does). Every program launch, file the shell opens and directory a glob lists passes the configured shell policy (`pkg/shellpolicy`); an off-list program runs only if a person approved this call (the command-policy hook's grant). Programs run from paths pinned at startup (one startup warning names the programs not found; a checksum program whose GNU or BSD counterpart was found, such as `md5` on Linux, is left out of it), reads are confined to the session's own directory plus `read_roots` (not the rest of `LOOM_DATA_DIR`, which holds the database, the server config and other sessions, and not `/tmp`), the environment is built from scratch (no server variable reaches a command; credential names and the names `shellpolicy.ExecEnvName` reports are dropped and reported, and `PATH` is forced to `search_path`), memory is capped (RLIMIT_DATA on Linux, a heap watchdog everywhere; a command stopped by either reports `limit: memory`, and a Go runtime crash dump is kept out of the result), and the child's whole process group is killed when the call ends. Results gain a `jail` block (`blocked`, `env_dropped`, `limit`). New `tools.shell_execute` keys: `mode`, `policy`, `policies`, `search_path`, `memory_bytes`, `file_bytes`, `strict`, `read_roots`, `write_roots`. `serve` refuses a `command-policy` binding on `shell_execute` in bash mode or naming another policy, and aborts if the jail self-test fails. Linux and macOS; refused on Windows. Reference: `docs/reference/shell-command-policy.md`.

#### Lua scripts may call a governed `shell_execute`
- **Scripts get loom's `shell_execute` only when it runs jailed and a `command-policy` binding with no `matcher` governs it.** A binding whose `matcher` narrows the calls it judges does not count: the calls it does not select would reach the jail unjudged. With both in place, removing `shell_execute` from `tools.lua.tools.deny` gives it to the runner's own scripts: each call is judged by the hook (an off-list command returns `approval_required` to the script) and enforced by the jail (a program computed at run time is blocked). Without them, serve puts `shell_execute` back on the script deny list and logs a warning. `tools.lua.tools.deny_for_shared` lists `shell_execute` by default, and serve adds it back when an operator's `deny_for_shared` leaves it out, so a shared script (one another agent saved, or any script saved over the RPC) never runs commands as its runner.

#### Lua scripts: the engine (`pkg/luasandbox`), the `run_lua` tool and saved scripts, off by default
- **Saved scripts.** `run_lua name=...` runs a script saved in `tools.lua.scripts_dir` (default `<LOOM_DATA_DIR>/lua_scripts`; `<name>.lua`, `<name>.json`, `attachments.json`, atomic writes). `manage_lua_scripts` saves (the source must compile; it is never run), gets, lists, deletes, publishes, unpublishes and detaches scripts (`tools.lua.scripts.save_enabled`, default true). Publishing (`publish_as_tool_enabled`, default false) needs manifest `parameters`, refuses a `requires` entry the agent's scripts cannot call, and attaches `lua_<name>` to the agent; agents also get `lua_<name>` from `attachments.json` and from `tools.custom` entries with `implementation: lua://<name>`. A `lua_<name>` call re-reads the script, so unpublishing or deleting stops it everywhere at once. New RPCs `ListLuaScripts`, `GetLuaScript`, `SaveLuaScript`, `DeleteLuaScript` (`/v1/lua-scripts`). New packages `pkg/luasandbox/store` and `store/filestore`; `luasandbox.Check`; `Agent.RegisterLuaScriptTools`, `RegistryConfig.LuaScripts`.
- **`run_lua` runs a short Lua script whose tool calls go through the agent's own admission path.** Registered only when the server sets `tools.lua.enabled` (default false), the agent lists `run_lua` in `tools.builtin`, and the agent has an admission chain or a permission checker. When the agent has neither, serve logs a warning naming the reason; when `tools.lua.enabled` is false or the agent suppresses `run_lua`, it logs that at info level. Serve also warns once at startup when `tools.lua.enabled` is on under `tools.permissions.yolo: true` with no `tools.hooks` bindings. A script sees exactly the tools the model was shown for the provider call that requested it (`dispatchOneCall` records that projection, after circuit-breaker filtering, on the tool call's context), minus the engine's hard-deny list, `run_lua`/`manage_lua_scripts`/`lua_*`, and the `tools.lua.tools` lists (whose default `deny` includes loom's unsandboxed `shell_execute`). Each nested call matches by exact name, then runs `Preflight` with any approval grant hidden and `ExecuteWithTool` under a deny grant, so a script never inherits an approval and never waits on a human: a call that needs one returns `approval_required`. The run is one tool row; `Result.Metadata["lua.run"]` carries the call ledger. One fail-fast gate per server, sized from the process memory limit. `Agent.NewLuaHost`, `RunLuaTool`, `Agent.RegisterRunLuaTool`, `RegistryConfig.RunLuaTool`, `Executor.HasAdmissionGuards` (new).
- **`luasandbox.Run` executes a short Lua 5.5 script on the caller's goroutine under hard limits** — wall time, CPU ticks, memory, tool calls, per-call timeout, result and source sizes — and returns a classified outcome (`ok`, `script_error`, `budget_exceeded` with the limit named, `cancelled`, `host_error`). Scripts reach tools only through a `Host`; the package registers no tool itself (`run_lua`, above, is its caller). Interpreter: `github.com/arnodel/golua` v0.3.0 (pure Go), chosen over gopher-lua and Shopify go-lua because it is the only one of the three with a hard per-run memory cap (see "Interpreter choice" in `docs/architecture/lua-script-engine.md`). Zero limits take defaults and values above the ceilings are lowered, so no run is unbounded.
- **golua is vendored with fourteen fixes** (`third_party/golua`; its README lists each one with the files it touches). Eight upstream fixes, arnodel/golua #130–#136 and #138 (all but #133 merged and released in v0.4.0; #133 is open): VM-level metamethod recursion aborted the process at 1 GB of Go stack (now a catchable "stack overflow"); tables were charged 8% to 29% of what they allocate (now charged what they allocate); a running script could not be stopped from another goroutine (new `Interrupt`); `base.Load` raced between concurrent runtimes; deep source exhausted the Go stack in the parser; `string.format("%p")` panicked; 64-bit integers were narrowed to `int` with a plain conversion (miscompiled literals, wrong positions and two panics on 32-bit platforms, and `math.ldexp` overflow on all); the AST dump misused format strings, so `go vet` refused to build the package. Six loom-only fixes, not yet proposed: named vararg tables and `table.create` were not charged to the memory quota; `string.match` with a start past the end panicked; scanning, parsing and compiling checked no limit; a string pattern match checked neither the `Interrupt` nor the time limit until it returned; `string.rep` with an empty string and an empty separator looped n times uncharged and never polled the `Interrupt`; expanding a named vararg table built its `n` values (up to 2^30 - 1) before charging them.
- **A script cannot catch the end of its own run.** golua runs `pcall` in a child resource context, so a stock `pcall` absorbs budget kills and cancellation; the engine's `pcall`/`xpcall` raise them again at every level. Cancellation and the wall limit stop the script at its next interpreter step, even when it only computes, and a running string pattern match within 1024 matcher steps.
- **Concurrent runs are race-free.** Only `string`, `table`, `math` and `utf8` are loaded per run; `package`/`require`, `load`, `coroutine`, `io`, `os` and `debug` are absent.
- **Deeply nested source is rejected before parsing**, by a token scan (200 nesting levels, 2000 unfinished tokens) and by the vendored parser's own limit (400 syntax levels).
- **`Gate`, `DeriveCapacity`, `Policy`.** A fail-fast concurrency gate; capacity derived from the cgroup memory limit, counting each run at 3× its budget (measured peaks up to 2.7× for small strings and closures); tool visibility by trust tier with a hard deny list and host-reserved names. Default per-run memory budget 128 MiB.
- **Outcomes say whose fault an ending was**: `host_error` only for a failing `Host`; `engine_error` for a Go panic inside the interpreter or the engine. `RunResult.Error` is capped at 2 KiB with heap addresses removed.
- **`shuttle.ContextWithoutAskGrant`** hides an approval grant from the calls a granted call makes on its own.
- Docs: `docs/architecture/lua-script-engine.md`, `docs/reference/lua-script-api.md`. `FuzzRun` runs in the CI fuzz job.

#### Opt-in parallel dispatch of read-only tool calls
- **Off by default.** An agent turns it on with `behavior.parallel_read_tools: true` in its YAML. When on, consecutive tool calls of one model response whose tools declare `shuttle.ConcurrencySafe` run at the same time, at most 4 at once. Every other call is a barrier: it runs alone, after the calls before it have committed. Rows, execution records and the in-turn dedup cache still land in call order, whatever order the tools finish in. A repeat of an earlier identical call waits and replays the cached result, `contact_human` and unresolved tools never join a group, and a group never crosses `max_tool_executions` or the per-turn cap. A tool that panics inside a group becomes that call's error result; the other calls still commit. An order-dependent admission chain (any `tools.hooks` binding, or `require_approval` without `yolo`) makes every call a barrier, so dispatch stays sequential; the default name-level permission check does not. `looms serve` honours the key on startup and hot reload, as registry-built agents do. Each tool span records `dispatch.parallel` and either `dispatch.group_size` or `dispatch.barrier_reason`. An MCP tool joins a group only when its server sets `trust_annotations: true` (default `false`; the MCP spec treats annotations as untrusted) and annotates it `readOnlyHint` without `destructiveHint`; built-in tools use their own allowlist. Resuming a parked batch stays sequential. See `docs/reference/self-correction.md`.

#### Opt-in tool-set change note
- **Off by default.** An agent turns it on with `behavior.tool_change_note: true` in its YAML. When on, a provider call whose advertised tools differ from the previous successful call of the same turn (progressive disclosure activates a tool, a skill fold deactivates one, a circuit breaker excludes one, a server drops its tools) carries a transient `<system-reminder>` such as `Tools added: a, b. Tools removed: c.`. Each side lists at most 10 names, then `and N more`. The note describes the tools that call sends and the baseline moves only on a successful call, so a send the provider refused is reported again by its resend. Changes between turns are not announced, the first provider call of a turn emits none, and a removal by context relief before the turn's first successful send is not announced. The note is never stored in session history or replayed. A `tools.changed` span event carries it. See `docs/reference/self-correction.md`.

#### HITL park: tools other than `contact_human` can park as questions
- **`shuttle.ParkableQuestion`** lets a tool whose result is a human's answer park the turn as a `question` item, like `contact_human`. `ParkQuestion(ctx, input)` reports whether the call parks and the question text; `ParkAnswerResult(ctx, input, answer)` builds the tool result on an approved resume. With park enabled (`WithHITLPark`) `Execute` does not run for a parked call. The call's input is under `params` in the descriptor, subject to the usual `params_truncated` bound. `Execute` still runs when `ParkQuestion` returns `ok=false`, when the call ID is empty or duplicated in the batch, or when park is disabled. Resume uses the kind recorded on the park row rather than calling `ParkQuestion` again; a policy `Deny` is never lifted and a policy `Ask` yields only the question card. A rejected resume synthesizes `permission_denied`, an empty answer `MISSING_ANSWER`, and a nil `ParkAnswerResult` `internal_error`. See `docs/architecture/hitl-park-and-resume.md`.

#### Tool-call progress while arguments stream
- **Providers can report which tool call is being written, and how much.** `types.ToolInputProgress` (index, id, name, argument bytes so far) is reported through `types.WithToolInputProgress` / `NotifyToolInputProgress`, alongside the existing content-free stream-activity pulse. Every streaming provider reports it: the OpenAI-compatible client (so LiteLLM, Mistral and HuggingFace too) per tool-call delta, Anthropic and Bedrock's Claude path per `input_json_delta`, Azure OpenAI per tool-call delta, and Ollama and Gemini once per complete tool call they deliver in a single chunk. `chatWithStreaming` emits it as `ProgressEvent.IsToolInputStream` with `ToolCallID`, `ToolName` and the new `ToolInputBytes`: the first delta of each call, and the delta that first supplies its name or id, immediately, later ones at most once a second per call.
- **`WeaveProgress` carries it to gRPC clients.** New fields `is_tool_input_stream` (22), `tool_input_bytes` (23) and `tool_call_index` (24); `tool_call_id` is now also set on these events, so a non-empty `tool_call_id` no longer implies the tool started. `tool_call_index` is the provider's stream index for the call: on providers that deliver calls in order (Anthropic, Bedrock, Gemini, Ollama) it matches the call's position in the response's tool-call list, so clients can tell two parallel calls to the same tool apart when the provider has no call IDs (Gemini repeats the function name in `tool_call_id`); on OpenAI-compatible providers the final tool-call list is built from a map, so match progress events to tool-started events by `tool_call_id` there. See `docs/reference/streaming.md`.

#### Tool repeat-call hint
- **Opt-in hint after repeated identical tool calls.** Off by default. An agent turns it on with `behavior.repeat_call_hint: true` in its YAML. When on, the hint fires after 3, then 5, then 8 identical consecutive executed tool calls (same name and canonical input; a call rejected before execution neither counts nor resets the run) and names the count and tool in the next provider request as a transient `<system-reminder>`. The note is never written into a tool result, so offloaded, tabular and JSON rows stay exactly as the tool returned them, and it is not stored or replayed in later turns. A failed call gets no note. Thresholds are fixed at 3/5/8 (`RecoveryConfig.RepeatHintThresholds` is still settable in Go). See `docs/reference/self-correction.md`.
- **Guidance messages load from `prompts/guidance/self_correction.yaml`.** The lookup tries `guidance.self_correction.<id>`, the namespace the file registers under; before, every YAML entry was unreachable and the hard-coded text always ran. A rendered message that still holds a placeholder falls back to the hard-coded text.

#### Graph memory keyed by a stable agent ID
- **`agent.Config.GraphMemoryAgentID` keys graph memory instead of the agent name.** Graph memory reads and writes were keyed by `Config.Name`, so renaming an agent orphaned its memories. Set `GraphMemoryAgentID` to an ID that survives renames; empty keeps the name (unchanged behaviour). The agent's own ID is not a fallback: it is a fresh UUID per instance. Rows written under an earlier name are not re-keyed; re-key them in the embedder's own data migration. Go-only (no YAML or proto field): set it with `agent.WithGraphMemoryAgentID(id)` or via `WithConfig`; two agents given the same ID share one graph. The `graph_memory.recall` span carries the key as `graph_memory.agent_key`.

#### A bound on one MCP streamable-HTTP response

- **A single JSON-RPC message read from a streamable-http MCP server is bounded, default 16 MiB.** It applies on both the plain-JSON and the SSE path, per message rather than per stream, so a long-lived `subscriptions/listen` stream may deliver many bounded messages. Over the bound the read stops and the response is **refused, never truncated**: a truncated JSON-RPC message cannot be decoded, and losing the tail quietly is worse than a clear error. A caller detects a refusal with one predicate on either path — `errors.Is(err, transport.ErrResponseTooLarge)` — though the two paths necessarily carry it differently: an oversized plain-JSON body fails `Send` directly, while an SSE message is read long after `Send` returned and so arrives as a synthesized JSON-RPC error `-33001` routed to the pending request, which the MCP client adapts to that same sentinel (an ordinary JSON-RPC error is passed through untouched, and `errors.As` still reaches it). `-33001` is a code loom allocates outside the reserved range (`-32768`..`-32000`) because the MCP 2026-07-28 error-code policy closes both the legacy sub-range (`-32000`..`-32019`, new codes must not be allocated there) and the spec-reserved sub-range (`-32020`..`-32099`, nothing undefined by the spec may be emitted); `-32002`, in particular, means "Resource not found" in MCP 2025-06-18 and 2025-11-25. A refusal is not synthesized when no request is waiting for an answer — a notification POST, a GET listen stream, or an id whose final response already arrived — because such an error matches no pending request and is only noise; it is logged at Warn instead.
- **Per server, with `max_response_bytes`.** Set it in `looms.yaml` under `mcp.servers.<name>`. That is the only way to set it today: the limit affects only the `streamable-http` transport, and the management RPCs cannot add or update a server on that transport (they accept `stdio`, `http` and `sse`, and require a `command` a remote server has none of), so `AddMCPServer` / `UpdateMCPServer` either refuse the request or accept it for a legacy transport that ignores the limit. Widening them is teradata-labs/loom#560. The RPCs do persist and report the field, and `MCPServerInfo` reports the configured value, so it reads back correctly once #560 lands; `0` means none was set and the default is in force. Raise it for a server whose `resources/read`, resource blob or wide query result legitimately exceeds the default. To ask for effectively no limit use `4611686018427387903` (`transport.MaxResponseLimit`, `math.MaxInt64/2`); larger values are clamped to it, because the read paths add to the bound before using it and at `math.MaxInt64` that arithmetic overflows and hangs the call instead of refusing it. It has **no effect on the stdio transport**, which is deliberately unbounded: a stdio server is a child process this host already launched and trusts, and the pipe applies its own backpressure.

#### State-machine workflows: loops with a manager seat
- **A workflow can be a graph.** The `state-machine` pattern (`entry_state`, `states`, per-state `route` tables) walks states of four kinds — agent, tool, delegate, terminal — and routes on the signal a state produced. A healthy transition is a map lookup: no LLM call, no cost. Models appear only inside agent-bodied states and at the exceptions the route table cannot resolve. Suspension happens only between states, so a checkpoint is a position, not a copy of the machine, and a run resumes on the pattern as it stands now. A state-machine checkpoint has no config fingerprint: the host must check that the pattern it resumes on is the one it means.
- **A machine names its manager.** `logic_seat` names the agent that handles the machine's trouble: every agent step's escalation and every child machine's non-done end route to it, and it may send the walk back to any step by naming it. The manager's own escalation is the park — the only way anything leaves the machine.
- **Delegation.** A `delegate` state hands work to a child workflow once or once per item (fanned, or stepping one entry at a time), each child on its own run record, with `min_budget_usd` refusing children the budget cannot carry. A child receives what the parent's run was started with, and of the parent's other variables only the names its delegate state lists in `inherit:` (`DelegateState.inherit`, field 10); the engine's own `__` notes are never handed down. A delegate state's output does not write its parent's variables. A child's panic fails that child.
- **Budgets and parks.** `max_cost_usd` budgets a run; the checkpoint carries `granted_cost_usd`. Approving a cost-cap park goes on from the capped state's answer: the state's body does not run again. Approving a `MAX_TRANSITIONS` park grants one further `max_transitions`, and a bubbled park can be approved. A resumed walk leaves a state through the same code as an unbroken one, so an approved gate or cost-cap park reports its transition to `RunObserver` and counts it against the bounds. A park that is not a gate states its state path and its reason. `Resume` works on a copy of the checkpoint it is given.
- **Edge checkpoints.** An edge marked `checkpoint` is written at the end of the edge, after the route, the hook, the dismissals, the list and the message are settled, so it stands at the state the edge enters. It is a copy: later writes of the walk do not reach it. An edge's hook and its computed destination are traced.
- **Run record and run variables.** Every run, top or child, has one record of where it stands and what it has worked out. `{loom_dir}`, `{loom_state}`, `{loom_signal}` and `{loom_message}` interpolate everywhere a state speaks; variables are substituted in one pass over sorted names, the same way on every call. `fork:<agent>` seats an agent in a copy of an earlier conversation, `session:<agent>` in the conversation itself. `agent_dir` must stay inside the run's folder or a folder the host gave. A fresh run drops the engine's records of an earlier run with the same id. `Transition.dismiss` ends a conversation named in full (`<run>-<name>`), never by prefix.
- **The rest of the engine knows the pattern**: `validation`, the config loader's agent collection, HITL gates (a state has a path, not a number; `HITLGateRequest.state_path`, field 9), interpolation, and the task board (one task per state; a machine is a graph, not an order). The pattern is `WorkflowPattern.state_machine` (field 11); the checkpoint fields are `WorkflowCheckpoint` 16–22 (`state_path`, `suspend_reason`, `nested_checkpoint`, `granted_cost_usd`, `granted_transitions`, `vars`, `error`).
- **Model-written run variables reach tool-state parameters as plain text.** A variable that an agent state's model writes is put into the parameters of a tool state, an edge hook and a `next_tool` as it is, with no quoting. A `shell_execute` `command` that names such a variable runs what the model wrote. The call still goes through the host's `ToolExecutor` and its admission chain. A follow-up PR quotes the values in shell parameters (E9). Until then, do not put a variable that a model can write into a shell command of a tool state.
- **`llm_calls` counts every LLM call of a state machine.** An agent state's result has the calls of its whole turn (`Response.TurnLLMCalls`). A failed turn's result has the calls it made before it failed (`agent.TurnFailed.Calls`). A delegated child's calls reach its parent's result and the run's total. A tool state's result counts none.
- **A delegate state with no `max_parallel` runs at most 8 children at a time** (`orchestration.DefaultMaxParallelChildren`). The list of items is often a model's words, so its length has no bound. The children past the limit wait, in list order.
- **Two runs with one workflow id on one orchestrator keep their own child records.** The scheduler's RESUME mode gives every run of a schedule the schedule's id, and with `skip_if_running` off two of them can walk at once. The engine's own records (`memRecords`, used when the host keeps none) were keyed by run id only: the second run's child took up the first run's child where it stood and skipped the steps before it, and the second run's fresh start dropped the first run's records. Records are now keyed by the walk and the run id. A top run keeps its walk in the variable `__walk`, so a resume from its checkpoint is the same walk. A fresh start drops the records that an earlier walk of the same id left only when that walk is not in progress. Two such runs still share their seats' conversations (`<run>-<agent>`): RESUME mode exists to reuse them. A host that keeps the records itself (a `RunObserver` that is also a `PlaceReader` and a `RecordObserver`) still gets the run id only.
- **A `RunObserver` gets its own copy of the run's variables.** `Transitioned` and `ChildEnded` receive a copy of the vars map (`maps.Clone`), so an observer may keep it. Before, they received the walk's live map, and an observer that kept it raced with the walk's later writes (and, in `ChildEnded`, with the other children).
- **A list state reads a JSON array of strings, and stops on a list it cannot use.** `"items": ["a", "b"]` gives the children `a` and `b`; an array may hold strings and `{"item": …, "dir": …}` objects, mixed. A value that starts with `[` but is not a JSON array, an entry that is neither a string nor an object, and an entry with no `item` stop the list state with an error, before any child runs. The error escalates to the loop's manager, or parks the run, as any step that could not run does. Before, `["a","b"]` ran children named `["a"` and `"b"]`, and an entry with no `item` was dropped while the state still reported the set as finished.
- **A child is not placed relative to the server's working directory.** A delegate state that gives its child a folder of its own (`dir_template`, or a `dir` in the list) in a run that has no `dir` stops the step with an error.
- **`dismiss: ["*"]` ends only the conversations of this run's own seats**: the conversations the run opened for its seats (`<run>-<agent>`, and `<run>-<agent>-<suffix>` for a seat keyed by `session_key_suffix`). The run records each one among its own variables, so the record goes with the checkpoint, and `*` matches that record exactly. It does not end a conversation of another run whose id starts with `<run>-` (also `<run>-<agent>`, when `<agent>` has a keyed seat), of this run's children, or one given with `session:<agent>`.
- **A conversation given to a run with `session:<agent>` is not stamped with the run's id.** `StampRunID` writes once, so a second run in that conversation would have its turns listed under the first run by `SessionsInRun`. What a run spends in such a conversation is in its `AgentResult.cost`.
- **A stopped child's variables that cannot be read stop the step** with an error. They are not read as no variables.
- **A state machine's gate names its state path in `WorkflowSuspended.Error`**, not the transition count as a stage number.
- **`looms workflow run` runs a state machine.** It gives every agent an execution log from the storage backend of `looms.yaml`, with no setting, and keeps the run's sessions in the same backend (on Postgres, `--user` names the tenant). It runs tool states, edge hooks and computed destinations with the tools of the workflow's own agents (`orchestration.AgentTools`: of the agents the machine itself names, the first by id that has the tool, through that agent's admission chain), and it finds a delegate state's named workflow in `$LOOM_DATA_DIR/workflows` (`orchestration.WorkflowsIn`). A machine that names a tool that none of its agents has is refused before any state runs (`ErrNoAgentHasTool`). `execution_log.enabled: true` now also turns the log on for the other patterns of this command: their sessions then move from `database.path` to the storage backend, and on Postgres the run needs `--user` (the run stops with an error without it). `looms workflow run` now builds the prompt registry of `prompts.source` for every pattern, so a `prompts.source` that cannot be read now stops a run of any pattern before it starts, as in `looms serve`. Sample: `examples/reference/workflows/state-machine/` (`note-writer` agent, `note-and-check` workflow); `docs/reference/cli.md` says how to run it.
- **`looms serve` runs a state machine's tool states and named delegates.** `ExecuteWorkflow`, `StreamWorkflow` and the scheduler give the orchestrator `orchestration.AgentTools` and `orchestration.WorkflowsIn` over the registry's workflows directory, the directory that `workflow_ref` reads (`orchestration.LoadSavedWorkflow`, now shared by both). `looms serve` does not turn the execution log on by itself: its agents are shared by every chat and every workflow. A state machine refused before any state ran (`NotWalkable`) answers `FailedPrecondition`, not `Internal`. The scheduler loads the agents of every scheduled workflow into one orchestrator, but a machine's tool states, edge hooks and computed destinations can use only the tools of the agents that this machine names (`ExtractAgentIDs`). A delegated child also gets the tools of the agents that its parent runs name, so a saved child of tool states only still runs. A machine that names a tool that only an agent of another workflow has is refused with `ErrNoAgentHasTool` before any state runs.
- **The `ErrNoEventLog` refusal names the fix for its host.** The error text no longer names a setting. It ends with `orchestration.Config.EventLogRemedy` (`SetEventLogRemedy`): `looms serve` names `execution_log.enabled: true`, the config file it loaded, `LOOM_EXECUTION_LOG_ENABLED=true` and the restart; an embedder that sets none gets `DefaultEventLogRemedy` (`agent.WithEventLog`).
- **An agent with in-memory sessions and an event log stores its sessions.** The session lease row references the session row, so an agent built by the registry with `memory.type: memory` (the default) failed every turn with a foreign-key error once the registry had an event log. Such an agent now keeps its sessions in the registry's session store.
- **The state-machine engine's model text is in the prompt registry.** The signal contract, its payload-fields line, the way out (escalate instruction), the send-back turn and the reasons it gives, the message in flight, the working folder, the manager's step map, and the escalation texts (where an escalation came from, what the step can end with, the manager's word, what the step said, the unusable-answer escalation and the could-not-run escalation) load from `prompts/orchestration/state_machine.yaml` (keys `orchestration.state_machine.*`, listed by `orchestration.EngineTextKeys`). The Go text stays as the fallback, and the shipped file holds the same text, so the prompts are unchanged. A host gives the registry with `orchestration.Config.Prompts` or `SetPrompts`; `looms serve` and `looms workflow run` pass the registry of `prompts.source`. The engine puts values in as plain text, in one pass; a registry text with a placeholder the engine does not fill is not used. The engine does not read its rendered text back: a state that reports a child's escalation keeps where it came from on the result's metadata (`raised_path`, `raised_ends`, `raised_ends_known`, `raised_said`), and the state above reads it there, so a changed registry text keeps the whole path. Still in Go: the HITL revision-feedback header (`injectRevisionFeedback`, which the other patterns share), and the separators of the list of a step's words (` · ` and ` → `), which are also stored on the result's `ends` metadata. A step whose escalation goes to a manager above its own machine no longer gets the line "Your word `` sends the loop back to this step" with an empty word.
- **`orchestration.GetPatternType` names a state machine `state_machine`**, the name its result carries in `WorkflowResult.pattern_type`. Before, it returned `unknown`, so the progress events of `ExecutePattern` and `StreamWorkflow` ("Starting unknown workflow execution"), the `pattern_type` span attribute and the task-board name of a state machine said `unknown`.
- **`prompts/tools/task_list.yaml`** gives the `tools.task_list` key that the `task_list` tool asks for; before, the key had no file.

#### Sessions: routing, run attribution, turn count
- **One turn at a time per session uses `main`'s session lease.** With an event log configured (`execution_log.enabled`, or `agent.WithEventLog`), `Chat`, `ResumeChat` and `RewindSession` hold the session lease, and a second turn is refused with `ErrSessionBusy`. Without an event log there is no lease, and two turns in one session are not kept apart. A state machine therefore refuses to run when an agent it names has no event log: `Execute`, `Resume` and `CanWalk` return `ErrNoEventLog` (a `NotWalkable`) before any state runs, and the error ends with the host's remedy (see the state-machine section). The lease's acquire, a failed renewal and its release each leave a span (`agent.session_lease.acquire`, `.renew`, `.release`); the acquire is bounded like a renewal. A message injected into a busy session (a worker's reply, a broadcast, a message to a spawned agent) waits for the session without holding an LLM slot, and a queued message that was not delivered goes back to the queue without spending a retry (`MessageQueue.ReturnUndelivered`).
- **An agent object's copy of a session stays current.** `sessions.turns` counts the turns a session has had (`agent.TurnCounter`, both stores; Postgres migration 000032): every entry into the conversation loop that held the session (`Chat`, `ResumeChat`, and the crash resume `ResumeSession`), and every rewind, counts one. An agent object whose copy is from a lower count drops it and loads the session again before its turn, its resume, or `ResolveExecutionGap`. A session an embedder created and filled in memory before its first turn is kept.
- **Holding.** `sessions.holding` names the run that currently has a conversation; read on every arriving message, set only on the root session, only by the router (Postgres migration 000031). A failed read is an error, not "nobody"; a write to a session that is not there is an error.
- **Cost of a run is a sum over its sessions.** `StampRunID` binds a session to the loop run that created it, once; `SessionsInRun` lists them (Postgres migration 000031).
- **A turn can carry a kind.** `ChatWithProgressAs` starts a turn with a `session_context`; the agent stamps it on every row that turn writes. A session store keeps what a row names and stores `direct` for a row that names nothing, as before.
- **A conversation spread across agents reads back in order.** `LoadThreadMessages` gathers a root session and the sessions of every agent that was handed it, ordered as it happened; the caller names its own `session_context` tags that belong in the thread (`ThreadKinds`), and the framework holds none of them. `ToolExecutions` reads back what a session's tools did — the write side had no reader.
- **Optional store interfaces.** Run attribution, routing, tool history, rewind and the turn count are optional interfaces (`RunAttribution`, `ConversationRouting`, `ToolHistory`, `Rewinder`, `TurnCounter`), checked by type assertion; `SessionStorage` itself is unchanged by this work. loom's SQLite and Postgres stores implement all of them.
- **Fork and rewind.** `ForkSession` starts a conversation that remembers another's, from its folded context; a fork whose copy fails is removed, and a tool call the parent has not answered yet is not copied. `RewindSession` removes the last turns from both storage and the loaded copy. It returns `ErrRewindUnsupported` on a store that is not a `Rewinder`, `ErrSessionBusy` while a turn holds the lease, and `ErrRewindCrossesFold` for a rewind into folded history; a session with no turns is not rewound. In one transaction it keeps what the removed turns billed (one `session_context = 'rewound'` row for each model and effort, folded, in no turn), deletes the tool executions of the removed turns (`tool_executions.turn`, Postgres migration 000033; rows written before the migration have turn 0 and are not removed), and deletes the messages.
- **A queued message to a busy session is retried until it expires, up to 24 h** (`communication.DefaultMessageTTL`). Before, it was dropped after 3 tries (`DefaultMaxRetries`). A delivery that did not reach the conversation because the session was busy does not count as a try.
- **Every turn reads and writes the turn count.** With a store that is a `TurnCounter` (both loom stores are), a turn reads `sessions.turns` before it starts and adds one when it ends: one more read and one more write for each turn, on every install.
- **Taking the session lease times out after a third of the lease TTL: 40 s with the default TTL of 2 minutes** (`eventlog.DefaultSessionLeaseTTL`). A store that does not answer in that time fails the turn with an error.
- **`task_list`**: the session's checklist. Opt-in: `agent.WithTaskList()`, or `task_list` in the agent configuration's `tools.builtin`; an agent that does not ask for it has the tool surface it had before. It lives on the session object, outside Messages, so relief cannot touch it, and it is stored with the session row (in the stored context), so a second agent object or a restarted process loads the same list. The list is sent before each provider call as a pinned `<system-reminder>` note, again only when it changed. A finished item does not fold its transcript span: #506 removed the declared-boundary fold. The stored list has a bound: at most 200 items, terminal items included (`types.MaxTaskItems`), and at most 8 KiB in each title, criteria, contract, summary and reason (`types.MaxTaskFieldBytes`). A create that would go past a bound is refused whole, and an update with a longer summary or reason is refused; the tool returns the refusal to the model.

#### Tools
- **`shell_execute` batch mode.** `commands` runs up to 5 commands in one call, each in its own shell and its own process group, all in parallel. The result is one text with a section for each command, in submission order. Each command has its own time limit (`timeout_seconds`, default 270 s) and its own output budget (`max_output_bytes`, default 64 KiB); output over the budget keeps its start and its end around a notice that states how many bytes were left out. A command that is stopped keeps what it printed, and the other commands are not affected. Commands after the fifth are not run, and each has a `NOT RUN` section. An entry with no command text is refused with `INVALID_PARAMS`. In jailed mode (`tools.shell_execute.mode: jailed`) `commands` is refused with `INVALID_PARAMS`: the command policy and an approval cover one command. Tested on macOS; the Windows path compiles and is not tested.
- **A batch command's output budget is at most 1 MiB** (`DefaultMaxOutputBytes`, the default limit of one single command). A larger `max_output_bytes` from the model is clamped. A command keeps up to its budget of start and of end in memory.
- **A turn says where it works.** `shuttle.ContextWithWorkDir` installs the turn's working directory on the context; `file_read`, `file_write` and `shell_execute` stand there instead of the directory they were built with. In a session, `shell_execute` may run in that directory and beneath it, also when it is outside `LOOM_DATA_DIR`, for a tool built with a directory and for one built with none. Containment is judged on symlink-resolved paths, as for every other allowed directory. The host sets the directory in code; a `working_dir` the model passes is still held to the allowed places.
- **`table_profile`**: a table's shape in one call — row count, per-column profile, sample rows. The embedder constructs it with its backend (it is not in `builtin.ByName`). It supports backends that accept double-quoted identifiers and `LIMIT`: DuckDB (tested), PostgreSQL and SQLite (not tested here). It does not support Teradata, SQL Server, Oracle or MySQL without `ANSI_QUOTES`. Each table has a 60-second deadline. The column profile reads at most 100,000 rows and says so when the table has more. Columns of document, binary and nested types get no distinct count. `SetTracer` gives it a tracer: one `tool.table_profile` span for each call and one `table_profile.table` span for each table.
- **A tool can end the turn it ran in** by setting `agent.EndsTurnKey` on its result metadata. The turn's reply is what the model said with that call, and it is stored once, on that call's row, with its cost. `Chat`, `ResumeChat` and `ResumeSession` write no second final reply for such a turn.

### Changed

#### Workflows: prompts and reported cost (with or without a decision layer)
- **Debate and swarm prompts were rewritten.** The debate no longer assigns a perspective guessed from the agent id's suffix (`generatePerspectiveGuidance` is removed); each position prompt asks the agent to hold the standpoint set out in its own instructions and to answer the strongest objection rather than soften. Swarm voting prompts drop the "You are participating" framing, carry the same standpoint instruction, and ask for a VOTE spelled as the question spells it. Debate and swarm answers can therefore differ from earlier releases for the same agents.
- **Reported workflow cost now includes auxiliary calls.** A conditional workflow's cost includes the condition agent's classifier turn, a pipeline's includes its stage-validation calls, a swarm's includes the judge's tie-break calls, and a debate reports the cost of every position, response, moderator summary and synthesis call (it reported zero before). Totals are higher than earlier releases for the same work; nothing was free before, it was uncounted.
- **`looms workflow run` applies storage migrations** before running, as `looms serve` does.

#### Graph memory: memories record their source session
- **`SourceID` is set on graph memories** written by the background extractor (`Source: auto_extracted`) and by the `graph_memory` tool (`Source: agent`): it is the agent session the memory came from, when one is known. Earlier rows have an empty `SourceID`.

#### `shell_execute`: what is different for a caller that sends one `command`
- **Schema.** `command` is no longer in `required`, because a call gives `command` or `commands`. A call with neither, or with both, is refused with `INVALID_PARAMS`. `max_output_bytes` has no schema default (the schema said 1048576); with `command` its meaning and its default are unchanged. `timeout_seconds`, its default (300) and its maximum (600) are unchanged.
- **Output.** Unchanged: each stream is at most 12 KiB, with the first 4 KiB and the last 8 KiB kept around a `bytes elided` notice, and terminal escape codes removed.
- **`OUTPUT_OVERFLOW` and `TIMEOUT` results carry the output so far.** `Data` has `stdout`, `stderr` and `result` (the output, then a notice that says what happened and what to do). Before, `OUTPUT_OVERFLOW` had no `Data`, and `TIMEOUT` had `stdout` and `stderr` only.
- **A cancelled call is reported as cancelled**, in bash and in jailed mode. The error code is `CANCELLED`, `Data` has `cancelled: true` and `timed_out: false`, and the text states how long the command ran. Before, the result was `TIMEOUT` with the configured timeout as the duration. A call whose context is already cancelled starts no process.
- **A tool built with a directory works in that directory.** `NewShellExecuteTool(dir)` starts its commands in `dir` (before: in `LOOM_SANDBOX_DIR`). In a session it may run in `LOOM_DATA_DIR`, in `dir`, in the folders given with `Allow`, and in the turn's directory. It may no longer run in `LOOM_SANDBOX_DIR` or in `/tmp`. `looms serve` builds the weaver's shell tool this way. A tool built with no directory is unchanged, except for the turn's directory (see Added).
- **The weaver's shell starts in its folder and does not use `/tmp`.** `looms serve` creates `$LOOM_DATA_DIR/examples/reference` (mode 0750) before it builds the weaver's shell tool, and logs the folder. The runtime image and the Homebrew formulas ship no `examples/`, so without this every weaver shell call with no `working_dir` was refused with `INVALID_WORKDIR`. The weaver's shell does not run in `/tmp` or in `LOOM_SANDBOX_DIR`. If the folder cannot be created, serve logs an error and builds the tool with no folder, which starts in `LOOM_SANDBOX_DIR`.
- **A refused working directory names the places the tool allows.** The suggestion of `PATH_RESTRICTED` and `INVALID_WORKDIR` lists them. For a tool built with a directory it does not name `LOOM_SANDBOX_DIR` or `/tmp`.
- **`file_write` still defaults to `mode: create`**: a call with no `mode` refuses to write over a file that exists (`FILE_EXISTS`). `overwrite` and `append` are given by name.

### Fixed

#### LLM transport
- **The Bedrock Anthropic-SDK client sends a tool schema with no `type` as `object`**, as the raw-HTTP path already did; the top level of a tool's input is an object.

#### Orchestration: workflow cost counts whole agent turns and the executor's own calls
- **`WorkflowResult.cost` now counts every call of each agent turn, not only the final call.** Each `AgentResult.cost` takes its tokens and USD from `agent.Response.TurnUsage` (the sum of the turn's calls: tool-loop iterations, empty-response and hygiene retries, final synthesis) instead of `Response.Usage` (the final call). `agent.Response` gains `TurnLLMCalls`, the number of calls `TurnUsage` sums; a scripted replay turn (`WithScriptedResponse`) counts 0. `AgentExecutionCost` gains `llm_calls = 7` (additive). `WorkflowCost.llm_calls` is now a count of calls, not of results; a result from a producer that predates `llm_calls` counts as one call.
- **The calls an executor makes itself are added to the totals:** the fork-join and parallel LLM merge, pipeline stage validation, the swarm judge and the judge and vote retries, the conditional classifier and its retries, and pipeline and iterative stage attempts that a retry replaced or dropped.
- **Not counted (the totals are a floor):** LLM calls an agent makes outside its conversation loop (graph-memory recall and extraction, lesson mining, the memory compressor, segmented-memory reranking, the skills router, the pattern classifier and reranker); the losing calls and tokens of a leveled stage (its USD already covers the whole ladder, but `llm_calls` and tokens describe the winning attempt); debate, pair-programming and teacher-student runs, which return an empty cost; and, after a HITL resume, the executor's own calls made before the suspension, which are not checkpointed. `agent_costs_usd` sums the returned results only. Billing through a metering provider is unaffected; this changes what the run reports. See `docs/architecture/multi-agent.md`.

#### LLM: a provider throttle pauses the conversation instead of ending it
- **A throttle now pauses the conversation for every agent, instead of ending it.** A throttle is what `llm.IsThrottle` reports: an `llm.ThrottleError`, or an error whose text contains `429`, `ThrottlingException`, `TooManyRequests`, `rate limit` or `throttle`. Each wait is the longer of the provider's retry-after hint and a step that starts at 2 s and doubles up to 60 s; then the agent calls again. The 10-minute throttle budget is wall-clock time, measured from the start of the first provider call that returned a throttle. It covers the waits and the time inside each re-invoked call, including the retries and backoff of the provider's own `RateLimiter` (Azure OpenAI, for example). Before each wait the agent checks the time throttled so far plus the next wait: if that is more than 10 minutes, the throttle error surfaces. The last re-invoked call can still run after a wait that ends inside the budget, so the longest a throttled call can take is 10 minutes plus one provider call. The same rule applies on all three paths (retry enabled, streaming, retry disabled): an error that is a throttle through any wrapping, such as the `llm.RetriesExhaustedError` a `RateLimiter` returns after it used all of its own retries on a 429, is waited out under the budget, and each re-invoked call runs the limiter's retries again; any other error is not waited out. An `llm.RetriesExhaustedError` that wraps a 5xx (`llm.TransientError`) is final on all three paths. A context-too-long refusal (`llm.ErrContextTooLong`) is never waited out, even when its text matches the throttle text above (for example a token count that contains `429`); it is returned after one provider call. If the caller's context ends during a wait, the returned error wraps both the throttle error and the context error, so `errors.Is(err, context.Canceled)` (or `context.DeadlineExceeded`), `llm.IsThrottle` and `llm.RetryAfter` all still work on it. A throttle does not use up a retry attempt, and the slot scheduler still halves the scope's ceiling for a throttle that is waited out. The streaming path, which used to end the conversation on the first throttle, waits the same way and discards the tokens of the throttled attempt. Each wait adds an `llm.throttle_wait` event to the span in the call's context when the wait ends: `wait_ms` (the planned wait), `waited_ms` (the time actually waited), `throttled_total_ms` (wall-clock time throttled when the wait ended), `budget_ms`, and `interrupted` (true when the context ended during the wait). An interrupted wait therefore counts only the time actually waited.
- **Design choice: the slot-scheduler grant stays held during a throttle wait.** The grant is released when the whole call returns, so other waiters on the same scope stay blocked while the agent waits. This is intended: the scope is throttled, so a slot given to another waiter would most likely get a 429 too, and the scheduler has already halved the scope's ceiling. The grant covers one LLM call including all of its throttle waits.
- **This includes agents with retry disabled** (`agent.Config.Retry.Enabled` false or `Retry.MaxRetries` 0). There is no YAML key for agent retry; `looms serve` and registry agents now have retry enabled (see "Registry-created agents keep their configuration" below), so this applies to embedders that disable it. Such an agent used to fail on the first throttle; it can now wait up to the 10-minute wall-clock budget before failing (see above).
- **gRPC/HTTP clients: `Weave` and `StreamWeave` return `ResourceExhausted` for a throttle only after the throttle budget.** The status mapping is unchanged (see "gRPC/HTTP: an LLM provider capacity failure returns a retryable status" below): a throttle that outlasts the agent still surfaces as `ResourceExhausted`. But the agent now waits out a throttle before it gives up, so that status comes after up to about 10 minutes (the budget plus one provider call), not on the first 429. During the wait the RPC stays open and a `StreamWeave` stream sends no progress events. A client deadline shorter than the budget ends the call with `DeadlineExceeded` instead, because a canceled or expired request keeps its own code.
- **Test option `agent.WithInstantThrottleWaitsForTesting()`.** A test outside `pkg/agent` that drives an always-throttling provider (through a server or a harness) would otherwise wait the full 10 minutes. The option puts the agent's throttle patience on a virtual clock: each wait returns at once and moves that clock forward, so the same budget error surfaces in milliseconds. The budget, the backoff steps and the error do not change. Do not use it in production.

#### Registry-created agents keep their configuration
- Registry agents retain their configured system prompt, description, ROM and metadata when behavior settings are present. `behavior.max_iterations` now reaches the runtime from registry, startup and YAML-watch configurations alongside the other behavior limits (previously ignored, so agents that set `behavior.max_iterations` such as shipped 15–20 iteration configs now honor that limit instead of the 10-iteration default in `DefaultConfig().MaxIterations`). Agents the server creates directly also keep ROM and metadata, and YAML saves preserve `rom`.
- Registry and `looms serve` agents built with or without a behavior block now share `agent.RegistryAgentConfig` and keep `DefaultConfig()` runtime settings, including LLM retries (previously off for these agents). Across all agents with retries enabled, deterministic 4xx client refusals (every typed 4xx status except 408 and 429, and deterministic AWS Smithy client faults) are returned immediately by `dispatchChat` without outer retry amplification via shared typed classification in `pkg/llm`, as is an exhausted internal rate-limiter error that does not wrap a throttle. A 429 or other throttle, including an exhausted rate limiter that wraps one, is waited out under the throttle budget (see above), while 408, 5xx, transient Bedrock model faults (`ModelTimeoutException`, `ModelStreamErrorException`, `ModelNotReadyException`), and transient network errors continue to retry. Because HTTP provider clients attach `llm.HTTPStatusError`, an unrecovered HTTP 408 or un-rate-limited 5xx also surfaces from `Weave` / `StreamWeave` as `codes.Unavailable` rather than `codes.Internal`. The `enable_self_healing` switch and the skills configuration (`agent.ResolveSkillsConfig`: YAML metadata or the proto `skills` field) reach the runtime configuration consistently across registry, startup and hot-reload paths.

#### Agent file reload is atomic and replaces the running agent
- `Registry.ReloadAgent` no longer deadlocks on a running agent: the config is read from its recorded source path and the agent rebuilt outside the registry lock (including stopped agents that still hold a runtime instance), the rebuilt agent keeps its GUID, and a config whose `name` changed or a registry entry that changed during the reload (`agent.ErrAgentChanged`) is rejected. The server's `ReloadAgent` with `reload_from_file` replaces its own runtime agent through the registry replacement or the configured reload callback, reconciles any callback GUID mismatch onto the server's agent ID via `UpdateAgent` (preserving the outgoing agent's `ApprovedSet` and re-binding communication tools to the server's agent ID), restores the previous registry config if the callback fails to replace the agent, returns `codes.FailedPrecondition` when neither a registry runtime nor a reload callback applies, and returns `codes.Aborted` when the agent changes concurrently during reload.
- `ForceReload`, the agents-directory watcher, and the workflows-directory watcher fallback record a reloaded config only after the reload succeeds, so a failed reload callback or rebuild leaves the config that matches the running agent. The agents-directory watcher resolves agents by `config.Name` (supporting YAML filenames that differ from `metadata.name` and rebinding when a bound YAML file is moved/renamed on disk) while rejecting in-place `metadata.name` renames of an already-bound file and rejecting a second YAML file that claims an agent name already bound to another existing source file.

#### Server: `GetAgent` and `ListAgents` return the config of agents `looms serve` loads itself
- **Agents loaded at startup or on hot-reload were reported with no config.** `MultiAgentServer.SetAgentConfig` records the proto config after `AddAgent`; `CreateAgentFromConfig` and `ReloadAgent` already did.

#### Graph memory recall and settled thinking stay inside the prompt cache
- **The recall note is sent after the cached prefix.** `[Graph Memory Context]` changes with every user message. It was added to the session as a system message, which the Anthropic client moves into the request's `system` field ahead of the conversation, so the conversation missed the prompt cache on each message's first call, and every earlier turn's note stayed in the request. `graphMemoryNote` now returns the note, and the turn's first LLM call sends it as a `<system-reminder>` user message after the user message. Every later call of the turn, the synthesis call included, sends it at that same position. It is never stored; a resumed turn recalls again. It is still counted: before a call, `SegmentedMemory.SetTransientTail` feeds the notes it will send into the relief estimate, as the tool schemas are, so a large note on a context near the start mark makes relief shed before the send. Once sent, the note is a compiled message and counts like one.
- **Settled turns keep their thinking blocks while the context before them is unchanged.** Compile left them out of every settled turn. Claude Haiku 5.5, Opus 4.5 and later and Sonnet 4.6 and later keep earlier turns' thinking, so that changed the request from the first tool call of each earlier message that used tools. `AddMessage` now records a fingerprint of the compiled context each block was written after, and compile keeps the blocks only while the context before them fingerprints the same; offload stub re-renders, turn-end payload drops, evictions and folds change it, and the blocks are left out as before. The fingerprint also covers the model ID and the advertised tool schemas (`SegmentedMemory.SetRequestIdentity`), so a tool-set change or a model switch leaves them out too; compile hashes the context only while some row has a recorded fingerprint. The OpenAI-compatible client still sends no earlier turns' reasoning.
- **Per-call reminders stay in place for the rest of the turn.** The recall note, the soft reminders and the `behavior.tool_change_note` note were appended to the end of each call and dropped on the next, which edits a user turn that the model's thinking was written after. Under preserved thinking that invalidates the replayed block: a 400 `invalid_request_error` for accounts created on or after 2026-08-31 on Claude Opus 5.5, Sonnet 5.5, Haiku 5.5 and Fable 5.1. `SegmentedMemory.PinTurnNotes` now records each call's notes, and compile emits them at the position they were first sent from for the rest of the turn, so the request only grows within a turn. A status reminder whose text changes from call to call (the tool and turn budget reminders) is sent once per turn, on the first call that needs it, and keeps that call's figures; an event note (a repeat-call hint, a tool-set delta) is sent on every call that carries one, even when its text matches an earlier note of the turn (a tool added, removed, then added again), except on the resend of a refused call, which adds no row and does not send its notes a second time. The recall note is sent once per turn. The thinking fingerprint includes the pinned reminders, so a settled turn's thinking written after one is left out once the turn ends. This also fixes the same fault, which was there before this change, for the soft reminder and the tool-change note (#597). Cost: the next message's first call reads the cache only up to the previous message, not through its tool calls. `TestGraphMemoryRecall_PromptCache` applies the provider's prefix rule to every captured request.
- **Conversation history leaves out the turn's reminders.** The compiled view holds the current turn's pinned `<system-reminder>` rows until the next turn, so `Server.GetConversationHistory` (the loom-standalone server) now skips them (`agent.IsSystemReminder`).
- **A concurrency test for the Anthropic client's tool name map.** The map is per request on `main` since #555. `TestChat_ConcurrentCallsKeepTheirToolNames` runs 16 concurrent `Chat` calls on one client under `-race` and checks that each gets its own tool's original name back.
- On `claude-haiku-5-5`, without requesting thinking, the live test `TestGraphMemoryRecall_PromptCacheLive` read 97% of input tokens from the cache after the first call, against 82% before, with 1,652 uncached input tokens against 19,520. That run used the earlier trailing-reminder layout; the pinned layout has not been measured live yet. In the offline prefix-cache model of `TestGraphMemoryRecall_PromptCache`, the pinned layout reads 94% against 97% for the trailing layout. The live test now requests thinking (`auto`). See `docs/architecture/graph-memory.md`.

#### LLM cost estimates: Claude 5, per-model cache reads, Bedrock regional premium
Reported `cost_usd` figures change for the models below; compare costs across this release with that in mind. The anthropic, Bedrock and OpenAI-compatible clients now share one Claude fallback matcher, `catalog.ClaudeFamilyPricing`, in place of three hand-maintained copies that had drifted.
- **Claude 5 rates.** Catalog rows for Fable 5 / 5.1 ($10/$50), Opus 5.5 ($4/$20), Opus 5 ($5/$25) and Sonnet 5 ($2/$10), plus Bedrock `us.` / `global.` profile rows for Fable 5, Opus 5 and Sonnet 5. Bedrock previously priced Sonnet 5 at $3/$15, and the OpenAI-compatible client priced a gateway-proxied Fable (e.g. a LiteLLM alias) at gpt-4o rates.
- **Cache reads are priced per model** (`catalog.ClaudeCacheReadMultiplier`): 0.025x input on Fable 5.1 and Mythos 5.1, 0.05x on Opus 5.5 and Sonnet 5.5, 0.10x on every other Claude model. It was a flat 0.10x. Cache writes stay at 1.25x.
- **Haiku 5.5** bills $0.10/$0.50 up to a 100K-token prompt and $0.50/$2.50 above it (`catalog.ClaudeLongContextPricing`); the prompt length counts cache reads and writes. The long-context card replaces only Anthropic's published rates (the built-in catalog or the family fallback); a rate returned by a pricing `Source` an embedder registers is kept at every prompt length (`catalog.RequestPricing`, shared by the anthropic, Bedrock and OpenAI-compatible clients).
- **Bedrock regional premium.** For Claude 4.5 and later, regional endpoints (`us.`, `eu.`, `apac.`, … and in-region `anthropic.` ids) are estimated 10% above `global.` endpoints, on every token bucket (`catalog.BedrockEndpointMultiplier`). A model configured by inference-profile or foundation-model ARN is classified by the profile or model id inside it, so `arn:…:inference-profile/global.anthropic.…` is priced as global. Existing `us.anthropic.claude-sonnet-4-5-…` and later regional ids therefore report 10% more than before. Base rates, including any returned by a pricing `Source` an embedder registers, are read as global rates; register the global rate. See `docs/reference/llm-bedrock.md`.
- **Claude 3 Haiku, 3.5 Haiku and 3 Opus ids are priced at their own cards**: `claude-3-haiku-*` $0.25/$1.25, `claude-3-5-haiku-*` $0.80/$4, `claude-3-opus-*` $15/$75. Before, the anthropic client priced the Haiku ids at $1/$5 and `claude-3-opus` at $5/$25, Bedrock reported 0, and the OpenAI-compatible client used gpt-4o rates.

#### Builder: LLM construction errors come back from `Build()`
- **`WithBedrockLLM`, `WithAzureOpenAILLM` and `WithAzureOpenAIEntraAuth` no longer drop their client's construction error.** Before, `Build()` then failed with "LLM provider is required". Now it returns the error, prefixed `bedrock: ` or `azure-openai: ` (for example `azure-openai: endpoint is required`). `WithBedrockMantleLLM` reports its errors the same way. The first recorded error is kept: a later `With*LLM` call that succeeds does not clear it.

#### Ollama: tool support detection and tool calls in history
- **Tool support is read from `capabilities`.** The `/api/show` probe only looked for `.Tools` in the template, which is a bare `{{ .Prompt }}` for models on Ollama's MLX runner, so those models were sent no tools. It now reads `capabilities` and uses the template only on Ollama versions without that list.
- **A missed probe no longer disables tools.** The probe's timeout goes from 5 s to 30 s, and a failed probe is no longer cached for the client's lifetime: it falls back to the known-models list for 30 s, then the next request probes again. The probe runs under the request's context, so a cancelled request stops a hung `/api/show`.
- **One tool mode per request.** The mode is decided once per request, so the history and the `tools` block can't disagree when a probe fails and a later one succeeds. The decision and its source (`config`, `capabilities`, `template`, `fallback_list`, `probe_failed`, `no_tools`) are in the response metadata (`tool_mode_source`), a debug log line and the span attributes `llm.ollama.tool_mode` / `llm.ollama.tool_mode_source`.
- **One probe at a time, and only when tools are involved.** Concurrent first requests share one `/api/show` probe; each waiter can still give up on its own context. A request with no tools and no tool calls in its history isn't probed (source `no_tools`), so it never waits for a slow probe.
- **The model's tool calls stay in the history.** `convertMessages` dropped `tool_calls` from assistant messages, so Ollama saw tool results with no matching call and models repeated the call. Assistant messages now carry them, and tool results carry `tool_name` and `tool_call_id`. Results whose call has no ID (Ollama before v0.12.10) are paired with the calls by position.

#### Token counting: the encoding ships in the binary
- **The token counter no longer downloads its encoding.** `pkg/agent`'s counter fetched `cl100k_base` from `openaipublic.blob.core.windows.net` on first use; without network access (an air-gapped or locked-down server, a sandboxed CI runner) it fell back to a characters/4 estimate for the life of the process, which skews relief and budget decisions. It now loads the encoding bundled by `github.com/pkoukk/tiktoken-go-loader` (MIT; its `cl100k_base.tiktoken` has the SHA-256 that OpenAI's tiktoken verifies). The binary grows by about 7 MB.

#### Agent: synthetic user-turn rows are protected from the fold and stamped again
- **The current-turn fold and the arrival stamp only matched `Role == "user"`.** After #387 the skill-body sidecar, hygiene nudge, empty-response retry nudge and synthesis prompt persist under their own roles, so `ReleasePressure` could fold a skill body into a summary and `renderLocked` skipped their arrival stamp. Both now use `IsSyntheticWireUserRole`, restoring the pre-#387 behavior. A test pins the `pkg/agent` role constants to `internal/message`. Sessions written between #387 and this fix compile to different bytes once, which costs one prompt-cache miss; after that the bytes are stable.

#### Tool argument schemas
- Preserve supported nested tool-schema fields and constraints across LLM provider conversions. Compatible object-root `allOf` schemas are normalized without dropping branch restrictions. Anthropic, Bedrock, OpenAI, Azure OpenAI, Gemini, and OpenAI-compatible wrappers omit incompatible tools per request instead of failing the whole turn; a zap warning per tool/reason pair per client and per-request `llm.tool.schema.skipped` span event identify the tool and reason. OpenAI/Azure additionally omit tools with normalized root `enum` or `not`. Set the library-only `StrictToolSchemas: true` in the provider's Go client configuration to fail the request instead; protobuf, the factory, YAML, `loom`, and `looms` do not expose this switch.
- Root `anyOf`/`oneOf` and incompatible constraints are not approximated. Restructure an affected tool as an object with a named property containing the alternatives (for example, `properties.input.anyOf`) and update argument handling for that wrapper. This does not enable provider strict mode or guarantee every provider accepts every nested keyword.
- Shared schema serialization preserves absent nested types; Gemini fills in ordinary property/item types even below `anyOf` branches, skipping inference only at each branch node, and filters unsupported format annotations. Gemini skips tools with unsupported nested `oneOf`/`allOf`/`not` rather than losing their constraints. Warnings are deduplicated by tool and reason per client, allowing new failures after schema reloads to be logged. Gemini and Ollama share the legacy type fallback decision without changing their provider-specific traversal. Null nested schema nodes are skipped, conflicting default annotations use deterministic root/branch precedence, and Azure sanitization descends into composites. MCP composite branches use the same snake_case parameter names as their root, and native keys deterministically take precedence if both a native key and its alias are supplied. Bedrock request tests are isolated from ambient bearer-token authentication.

#### Server: `ListAgents` reports `total_count`
- **`ListAgentsResponse.total_count` was always 0.** The proto documents it as the number of agents, but `ListAgents` never set it, so a client that read it (for example to show how many agents a server serves) reported none. It is now the number of agents returned.

#### `shell_execute`: server secrets, stray processes, output overflow, symlinked working directories
- **Commands no longer see the server's credentials.** The tool passed `os.Environ()` whole to every command; the sensitive-name filter applied only to the call's `env` param, so `env` printed any API key or token the server was started with. The inherited environment now goes through the same filter, which is wider: names containing `SECRET`, `PASSWORD`, `PASSWD`, `PASSPHRASE`, `PASSCODE`, `CREDENTIAL`, `APIKEY`, `PRIVATE_KEY`, `PRIVATEKEY`, `AUTHTOKEN`, `ACCESSKEY`, `SIGNINGKEY`, `BEARER`, `COOKIE`, `JWT` or `WEBHOOK`; names with a whole `KEY`, `PASS`, `DSN`, `AUTH`, `AUTHORIZATION` or `HEADERS` part (so `LOOM_OTLP_HEADERS` and `OTEL_EXPORTER_OTLP_HEADERS` are withheld); names with a part ending in `TOKEN` (`GH_TOKEN`, `GITHUBTOKEN`); names ending in `DATABASE_URL` or `_PWD`; and values that are URLs with a password. `SSH_AUTH_SOCK` is passed on purpose, so a command can still use the SSH keys loaded in the operator's agent. **Behavior change:** a command that relied on an inherited token (the `gh` CLI reading `GH_TOKEN`, the `aws` CLI reading `AWS_ACCESS_KEY_ID`/`AWS_SECRET_ACCESS_KEY`/`AWS_SESSION_TOKEN`) no longer gets it and reports that it is not logged in, unless the operator sets `LOOM_SHELL_PASS_ENV` (for example `LOOM_SHELL_PASS_ENV=GH_TOKEN,AWS_ACCESS_KEY_ID`; comma-separated names, exact match, read at server start; see `ENV_VARS.md`) or calls `ShellExecuteTool.SetPassEnv`.
- **A timeout or a cancelled turn kills the shell's process group.** Only the shell's own PID was signalled, so `sleep 30 &` or a pipeline member outlived the call. The shell now runs in its own process group and the whole group is killed. On Windows the shell is started suspended, put in a Job Object (`JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE`) and then resumed, and the job is terminated; a descendant whose parent has already exited is still in the job, so it is killed too, which `taskkill /T` (a walk of live parent links) missed. If the job cannot be created or assigned (logged as a warning), the tree is killed with `taskkill /T /F` as before, with that gap. Each platform repeats the kill every 25 ms until the shell's exit is collected (the process group on Unix, `TerminateJobObject` on Windows), so a process the shell starts while the first kill is being delivered is caught too. A process that leaves the group (`setsid` on Unix; on Windows, a process started outside the shell's tree, e.g. through a service or the Task Scheduler) is not killed, and a normally completed command still leaves its background jobs running (on Windows the kill-on-close limit is cleared before the job handle is closed). The Windows path is covered by Windows-only tests (`shell_execute_hardening_windows_test.go`), which run in the `Unit Tests (Windows)` CI job.
- **Output past `max_output_bytes` stops the command at once.** The reader stopped but the writer blocked on a full pipe, so `OUTPUT_OVERFLOW` arrived only when the timeout fired (300 s by default). Output is counted as raw bytes with no per-line limit, so a single newline-free write over 1 MiB, which used to stop the line reader and leave the pipe undrained, also trips the overflow.
- **`working_dir` confinement follows symlinks and compares path components.** A symlink inside `LOOM_DATA_DIR` pointing elsewhere was accepted (the check was a string prefix on the unresolved path), and `/tmpfoo` passed as `/tmp`. The blocked-system-directory check also runs on the resolved path.
- Reads of the captured output after a timeout now happen under the scanners' lock.

#### `looms hitl show` shows what an approval would run
- **The approval CLI never showed the held call.** `hitl show` printed the generic question ("Approve tool call "shell_execute"?") and the context, but not the call's parameters, which the request stores; a person approving a `shell_execute` could not see the command. `show` now prints the call digest and the parameters as JSON (no HTML escaping, so `&&` reads as written), with a note when some were too large to keep; `hitl list` labels an approval with its call digest instead of the generic question, cut at 70 characters (was 50) on a rune boundary. Both commands escape characters that can change how text displays: controls (a newline, a terminal escape, 8-bit controls), format characters (bidi overrides, zero-width and tag characters) and the line and paragraph separators. `show` escapes them in every field it prints (request, agent and session IDs, type, priority, status, the question, the digest, the context, the response and who responded) and inside the parameters block, which stays valid JSON that decodes to the command that runs; `list` escapes every column. Priority and type come from `contact_human` tool input and the session ID from the Weave client, so they are escaped like the rest: text in a request cannot add lines to either screen or display reordered.

#### HITL: an approval no longer reaches tool calls nested inside the approved call
- **The park resume's `AskGrant` was a blanket context value** (the known gap in `docs/architecture/hitl-park-and-resume.md` §8): it was still on the context the approved tool's body received, so a tool that re-enters the executor — a code-mode or delegation tool — had every nested `Ask` lifted by one approval of something else. The executor now withholds the `AskGrant` from every tool body after the call's own admission has used it; a nested call's `Ask` goes to the resolver, or fails closed, like any fresh call.

#### `shell_execute`: server secrets, stray processes, output overflow, symlinked working directories
- **Commands no longer see the server's credentials.** The tool passed `os.Environ()` whole to every command; the sensitive-name filter applied only to the call's `env` param, so `env` printed any API key or token the server was started with. The inherited environment now goes through the same filter, which is wider: names containing `SECRET`, `PASSWORD`, `PASSWD`, `PASSPHRASE`, `PASSCODE`, `CREDENTIAL`, `APIKEY`, `PRIVATE_KEY`, `PRIVATEKEY`, `AUTHTOKEN`, `ACCESSKEY`, `SIGNINGKEY`, `BEARER`, `COOKIE`, `JWT` or `WEBHOOK`; names with a whole `KEY`, `PASS`, `DSN`, `AUTH`, `AUTHORIZATION` or `HEADERS` part (so `LOOM_OTLP_HEADERS` and `OTEL_EXPORTER_OTLP_HEADERS` are withheld); names with a part ending in `TOKEN` (`GH_TOKEN`, `GITHUBTOKEN`); names ending in `DATABASE_URL` or `_PWD`; and values that are URLs with a password. `SSH_AUTH_SOCK` is passed on purpose, so a command can still use the SSH keys loaded in the operator's agent. **Behavior change:** a command that relied on an inherited token (the `gh` CLI reading `GH_TOKEN`, the `aws` CLI reading `AWS_ACCESS_KEY_ID`/`AWS_SECRET_ACCESS_KEY`/`AWS_SESSION_TOKEN`) no longer gets it and reports that it is not logged in, unless the operator sets `LOOM_SHELL_PASS_ENV` (for example `LOOM_SHELL_PASS_ENV=GH_TOKEN,AWS_ACCESS_KEY_ID`; comma-separated names, exact match, read at server start; see `ENV_VARS.md`) or calls `ShellExecuteTool.SetPassEnv`.
- **A timeout or a cancelled turn kills the shell's process group.** Only the shell's own PID was signalled, so `sleep 30 &` or a pipeline member outlived the call. The shell now runs in its own process group and the whole group is killed (`taskkill /T /F`, the shell's process tree, on Windows). On Unix the group is killed again every 25 ms until the shell's exit is collected, so a command the shell forks while the first kill is being delivered is caught too. A process that leaves the group (`setsid`) is not killed, and a normally completed command still leaves its background jobs running.
- **Output past `max_output_bytes` stops the command at once.** The reader stopped but the writer blocked on a full pipe, so `OUTPUT_OVERFLOW` arrived only when the timeout fired (300 s by default). Output is counted as raw bytes with no per-line limit, so a single newline-free write over 1 MiB, which used to stop the line reader and leave the pipe undrained, also trips the overflow.
- **`working_dir` confinement follows symlinks and compares path components.** A symlink inside `LOOM_DATA_DIR` pointing elsewhere was accepted (the check was a string prefix on the unresolved path), and `/tmpfoo` passed as `/tmp`. The blocked-system-directory check also runs on the resolved path.
- Reads of the captured output after a timeout now happen under the scanners' lock.

#### Relief: the synthesis call gets the refusal backstop, and the estimate is calibrated
- **`releasePressure: start` logs each pass's starting estimate.** The per-operation lines log only post-op estimates, so two consecutive passes read as one operation inflating the estimate.
- **The final synthesis call gets the refusal backstop.** `synthesizeFinalResponse` runs exactly when the loop exhausted its budget — the turn at its largest — but sent without the refusal backstop. It now advertises no tool bytes (the call carries none), and on a context-too-long refusal sheds with the recovery penalty and resends once before falling back to the guidance message.
- **The estimate is calibrated to the provider's own count.** The tiktoken estimate counted Claude prompts ~25% low (1.17M estimated vs 1.46M billed), so relief fired late and under-shed. After each successful call the provider-reported prompt (input + cache read + cache write) is compared with loom's count of the same compiled context, and an EWMA of the ratio scales both estimate tiers. The factor never drops below 1.0 (relief never fires later than before), is capped at 2.0 (a skewed sample, e.g. uncounted image blocks, cannot run away), and ignores prompts under 2,000 tokens. `SegmentedMemory.ObservePromptTokens` / `EstimateCalibration` expose it. The factor is per memory instance: an embedder that rebuilds memory per request starts each request at 1.0 and calibrates from its first call.

#### Skills: a fold no longer deactivates a skill reloaded after it, and a turn's skills survive deactivation
- **A fold deactivated a skill by name even when it had been loaded again since.** Folding a region deactivates every skill whose `manage_skills` load pair lies in it, and deactivation keys on the name — so folding an OLD load pair also killed a reload from the very turn that asked for it, leaving the skill's body in context but the skill off the active set (and its required tools out of the next compile). A skill whose load pair also appears after the folded region is now neither deactivated nor added to the folded-skill note, and a reload drops the note an earlier fold left for it, matching the note's documented "deactivated and not yet reloaded" meaning.
- **`Orchestrator.SkillsActiveSince(sessionID, since)`** reports every skill that was active at any moment from `since` to now — including skills deactivated, evicted or replaced in that window, which `GetActiveSkills` forgets. One entry per skill name (its latest activation), ordered by activation time. An embedder attributing a turn to the skills that shaped it passes the turn's start time. Backed by a per-session activation log bounded at 256 records (oldest ended records dropped first, open ones never) and cleared by `CleanupSession`.

#### Skills: trigger modes are enforced, and a slash command loads a skill
- **`trigger.mode: MANUAL` now means the user activates the skill and the model does not.** The mode was stored, shown and read by nothing on a turn — every bound skill was named with its description on the system-prompt menu and loadable through `manage_skills`, so a model routed to MANUAL skills on its own. A MANUAL skill is now left off the menu and out of `manage_skills list`, and a model-issued `load` is refused with a message naming the skill's slash command. A MANUAL skill the user has already activated loads again freely: the rule withholds a skill, not a session.
- **A leading slash command loads the named skill**, before the model reads the turn — the user's route in, and the only one that reaches a MANUAL skill. It runs the same load path `manage_skills` uses (activation, required-tool wiring, task emission) and writes the same three conversation rows, so restore replay, folding and any embedder's tool timeline see a load indistinguishable from the model's own. A command matching no bound skill is left alone as ordinary text. `Orchestrator.MatchSkills` and `Discovery.Discover` are unchanged and remain off the conversation loop: nothing else activates a skill.
- **`manage_skills list` reports the session's real library.** It read the index of the search paths and embedded FS, so skills an embedder injected with `Register` — database-backed, marketplace, or an admin's draft under test — were missing from it, which for an embedder that registers everything meant an empty answer. It now merges both stores and returns a stable, sorted list.

#### Graph memory
- Task-completion memories now honor the owning agent's `memory.graph_memory.enabled: false`. The task manager is server-wide and wrote an `experience` memory (salience 0.75, plus an async entity-salience boost) into the owner agent's partition on every closed task — including the implicit per-turn task, so an agent that opted out of graph memory still accrued one memory per turn. `task.Manager.SetGraphMemoryPolicy` routes the write through the registry's per-agent view (`Registry.GraphMemoryEnabledFor`: on unless explicitly disabled, matching the subsystem wiring rule); `looms serve` installs it whenever a graph store is present.

#### MCP tool adapter
- The schema-lookup result cache no longer stores an empty answer (`{"columns":[]}`, `[]`, or an object whose array fields are all empty). A `describe_table` that found nothing — because the server was handed a name it could not resolve — was cached and then served to every later caller with the same arguments, so one bad lookup became "a table with no columns" for a whole fleet. The empty answer is still returned to the caller that got it; the next caller reaches the server again.

#### LLM provider retry
- A provider-side 5xx (HTTP 500, 502, 503, 504, or 529 "overloaded") on a response whose status is known before any content streams is now retried by the rate limiter under exactly the rules a 429 gets: the same `max_retries` budget, the same exponential backoff with jitter, the same `Retry-After` floor (capped for a 5xx, see below), the same context/stop escapes. Previously only 429s were retried, so a single upstream hiccup ended an agent's turn (observed on the az512 rig: one Azure OpenAI 500 → conversation aborted). The classification is typed (`llm.TransientError`, built by the Azure OpenAI, OpenAI, Anthropic, Gemini and Ollama clients inside their rate-limited send path) and the typed class wins over message sniffing — a 5xx body that happens to contain "429" is still a 5xx. No 4xx is retried, and without a rate limiter configured the error surfaces on the first attempt exactly as a 429 does. Retried 5xx are counted in `RateLimiterMetrics.TransientRequests`, apart from throttling, and do not feed the scheduler's throttle signal. Error bodies read for these messages are bounded (`llm.MaxErrorBodyBytes`, 16 KiB) since gateway 502/503 pages can be large and the message is logged on every retry.
- When the limiter's budget is spent the error is a typed `llm.RetriesExhaustedError` (same message text as before) and the agent's own non-streaming retry loop returns it immediately instead of re-running the whole limiter budget up to `Retry.MaxRetries` more times — one retry budget, in one place. This applies when the wrapped error is a 5xx. When it wraps a throttle, the agent's throttle patience waits it out and calls again, under a 10-minute wall-clock budget (see "a provider throttle pauses the conversation instead of ending it" above).
- **Status change for clients:** with the typed 5xx above, a sustained 5xx outage on the Anthropic API, OpenAI (and Mistral, HuggingFace, LiteLLM), Azure OpenAI, Gemini or Ollama now reaches `looms` clients as `Unavailable` (HTTP 503 through the gateway), which the idempotency dedupe releases instead of caching, rather than `Internal`. A 400 stays `Internal` and a 429 stays `ResourceExhausted`.
- The exponential backoff base is capped at 5 minutes before ±50% jitter, so a wait without `Retry-After` can reach 7.5 minutes for a 429 or a 5xx. A 5xx `Retry-After` is capped at 5 minutes; a 503 during a maintenance window carrying `Retry-After: 3600` no longer pins the caller and its scheduler grant for an hour. A 429's `Retry-After` is not capped and behaves as before: a quota-limited provider that asks for 20 minutes would only throttle a caller that came back after 5.
- **Operator note — outage behavior changes in both directions.** The slot-scheduler grant covers the whole call including limiter retries, so under a provider outage each scheduled call now holds its slot through the limiter's retry budget instead of failing fast: at defaults (`max_retries: 5`, `retry_backoff: 1s`) that is 6 attempts and ~31 s of nominal backoff (1+2+4+8+16 s; ±50% jitter puts it between ~15.5 s and ~46.5 s, plus admission pacing), and with a long 5xx `Retry-After` up to 5 waits of 5 minutes each (~25 min); a 429 `Retry-After` is not capped, so a long throttle window holds the slot for as long as the provider asks. Previously the limiter passed a 5xx straight through: the agent's non-streaming loop re-sent it 3 more times over ~0.7 s (100+200+400 ms) and a streaming call failed on the first one. Sustained 429s no longer go through the agent's failure-retry loop: before, the non-streaming path made 24 provider attempts (agent `Retry.MaxRetries: 3` → 4 agent attempts × 6 limiter attempts) and the streaming path made 6. Now, on all three paths, the agent's throttle patience (see "a provider throttle pauses the conversation instead of ending it" above) calls again after each exhausted limiter budget until its 10-minute wall-clock budget is spent, and each of those calls makes up to 6 limiter attempts at defaults. The number of provider attempts therefore depends on how long each call takes, not on `Retry.MaxRetries`. HTTP 500 is in the retried set, so a 500 that is in fact permanent (a provider bug that fails every attempt) also spends the full budget, ~31 s at defaults, holding its slot before it surfaces.

#### gRPC/HTTP: an LLM provider capacity failure returns a retryable status, not `Internal`
- **`Weave` and `StreamWeave` now return `ResourceExhausted` (HTTP 429 through the gateway) when the LLM provider throttled the turn, and `Unavailable` (HTTP 503) when it had a temporary server fault, instead of `Internal` (HTTP 500).** Both apply only after looms' own retries (the provider rate limiter and the agent's retry loop) have given up. Every gRPC and HTTP client sees the new codes; a client that treated every failed turn as `Internal`, or matched the `agent execution failed:` message prefix, must also handle the new codes and their prefixes (`LLM provider throttled the request:`, `LLM provider temporarily unavailable:`). Before this change a provider outage was indistinguishable by status from a deterministic agent failure, so a caller could not tell "retry later" from "this request will keep failing" — the LongMemEval AKS rig charged Bedrock outages to its deterministic per-chunk retry budget for exactly this reason.
- Classification (`llm.ClassifyProviderFailure`) trusts typed evidence first: an `llm.ThrottleError`; the Anthropic SDK's `*anthropic.Error` (the Bedrock client's path for Claude), by its error type — including mid-stream `overloaded_error`/`rate_limit_error` and Bedrock stream exceptions — or by its HTTP status; an AWS SDK service exception (`ThrottlingException`, `ModelNotReadyException`, `ModelTimeoutException`, any server-fault exception such as `ServiceUnavailableException`/`InternalServerException`); or any error exposing `HTTPStatusCode() int` (the AWS SDK's `ResponseError`). 429 is throttling; 408 (request timeout), 500, 502, 503, 504 and 529 are temporary server faults. A typed status outside those sets stays `Internal` even when its message mentions "429" or "throttle". Only an error with no typed status falls back to the existing throttling message match (`llm.IsThrottle`). There is no message match for 5xx: the direct HTTP provider clients (Anthropic API, OpenAI, Azure OpenAI, Gemini, Ollama) type a 5xx that arrives before any content (`llm.TransientError`, which exposes `HTTPStatusCode()`), so once looms' retries give up their 5xx outages return `Unavailable` too; a 5xx after content has started streaming is not typed and still returns `Internal`.
- The idempotency dedupe already released `ResourceExhausted` and `Unavailable` outcomes instead of caching them, so a same-key retry of a throttled or unavailable turn re-executes rather than joining the cached failure.
- The single-agent server's `StreamWeave` (`loom-standalone`) used its own `Internal` "agent error:" mapping; it now uses the same mapping as `Weave`, so cancellation and deadline also keep their codes there.

#### looms: LLM and web-search credentials and endpoints can be set with `LOOM_*` environment variables
- **19 config keys now bind to environment variables; before, 18 of them silently ignored their variable.** Viper binds `LOOM_<KEY>` only for keys it already knows, and these had no default and usually no YAML entry, so the variable was dropped. Each is now registered with an empty default (`setDefaults` in `cmd/looms/config.go`), which behaves exactly like an absent key when the variable is unset. Every `looms serve` is affected, not only the LongMemEval rig.
  - Credentials (12): `LOOM_LLM_ANTHROPIC_API_KEY` (already reachable through the `--anthropic-key` flag binding), `LOOM_LLM_BEDROCK_ACCESS_KEY_ID`, `LOOM_LLM_BEDROCK_SECRET_ACCESS_KEY`, `LOOM_LLM_BEDROCK_SESSION_TOKEN`, `LOOM_LLM_BEDROCK_BEARER_TOKEN`, `LOOM_LLM_OPENAI_API_KEY`, `LOOM_LLM_AZURE_OPENAI_API_KEY`, `LOOM_LLM_AZURE_OPENAI_ENTRA_TOKEN`, `LOOM_LLM_MISTRAL_API_KEY`, `LOOM_LLM_GEMINI_API_KEY`, `LOOM_LLM_HUGGINGFACE_TOKEN`, `LOOM_LLM_LITELLM_API_KEY`.
  - Non-secret LLM keys (4): `LOOM_LLM_BEDROCK_PROFILE`, `LOOM_LLM_LITELLM_ENDPOINT`, `LOOM_LLM_LITELLM_MODEL`, `LOOM_LLM_LITELLM_EXTRA_HEADERS`.
  - Web search (3): `LOOM_TOOLS_WEB_SEARCH_BRAVE_API_KEY`, `LOOM_TOOLS_WEB_SEARCH_TAVILY_API_KEY`, `LOOM_TOOLS_WEB_SEARCH_SERPAPI_KEY`. `looms serve` exports these to the web-search tool as `BRAVE_API_KEY`, `TAVILY_API_KEY` and `SERPAPI_KEY`, replacing any value already in those variables.
- **An environment variable now takes precedence over the system keyring.** The keyring is read only for a credential that is still empty after flags, environment and config file are loaded, so the order is: explicit flag > environment variable > config file > keyring. A host that has a keyring entry and also exports the matching `LOOM_*` variable now uses the variable's value; before this change the variable was ignored and the keyring value was used. `LOOM_LLM_LITELLM_API_KEY` has no keyring entry.
- **A malformed `LOOM_LLM_LITELLM_EXTRA_HEADERS` stops startup.** It accepts a JSON object of strings (`{"X-Team":"a","X-Trace":"b"}`, needed when a value contains a comma) or comma-separated `key=value` pairs (`X-Team=a,X-Trace=b`, split on the first `=`); an empty value means no headers. Anything else fails `looms serve` with `failed to unmarshal config (check LOOM_LLM_LITELLM_EXTRA_HEADERS)`. Failing was chosen over logging and ignoring the value, because ignoring it would send every gateway request without the headers the operator asked for. The error names the variable, the config key and the entry's position (`entry 2 of 2 is not key=value`) but never any part of the value, since a likely typo such as `Authorization: Bearer <token>` (a colon instead of `=`) would otherwise print the token. See `ENV_VARS.md`.

### Breaking Changes

- **Tool results are bounded once, at arrival, and nothing is stubbed or evicted later.** Above the threshold a result enters the conversation as its first bytes plus a tail that says how much was cut and names the result's `tool_use_id`, with which `query_tool_result` pages the whole of it this turn (registered by default; when it is suppressed, the tail says to narrow the call and re-run). What enters memory, what is stored and what the model is sent are the same bytes; relief is fold-only. The offload/evict APIs stay. `SetOffloadExemptTools` (Agent, Memory) exempts a tool from the bound at arrival, and an exempt result now stays whole in the conversation for every later turn too (before this change it was cut when its turn settled), so each exempt tool can make later turns as large as its biggest result until a fold summarises it; and `Agent.InTurnPayload` (by message id) and `Agent.InTurnPayloadByToolUseID` read a current-turn result whole; `query_tool_result` pages one by `tool_use_id` or `message_id`, and its `sql=` mode reports unsupported. `SessionStorage.MarkEvicted`, `SegmentedMemory.DropTurnPayloads`, `SegmentedMemory.SetOffloadExemptTools`, `SegmentedMemory.CurrentTurnOverflow` and the `CurrentTurnOverflow` type are removed: nothing calls them, so a caller fails to compile and must delete the call. A `SessionStorage` implementation may keep its `MarkEvicted` method; loom never calls it. `current_turn_overflow` is no longer raised. A row an earlier loom evicted renders the bytes the store still holds, which persist bounded at the threshold; the next fold excises it.
- **The in-loop fold sheds the settled past before a send.** When the estimate reaches G (the profile's `critical_threshold_percent` of the usable window), the next call asks the agent to summarise its settled past; the fold keeps the pending step whole and the last k turns of either role (`memory_compression.protected_recent_turns`, default 16, unchanged), and the summary stands in for the rest, older user messages included. The summary is sent as a user-role `<system-reminder>` message; before this change it was a system message, so code that finds the summary by role must change. The step in flight is fitted to the window separately (below). The pressure ladder answers a provider refusal only.
- **`behavior.context_relief_warning` and `Config.ContextReliefWarning` are removed**, with the context-window warning they enabled. The model is not told about its context budget: a budget signal pushes a model to cut corners. An agent file that still sets the key loads, with a warning that it has no effect.
- **A step whose results together do not fit the context no longer ends the turn.** Each result is bounded at arrival, but one step can return more results than the window holds. Before a send that carries them, the send is counted against the model's own window: a cheap byte count first, and the tokenizer when the cheap count is over, both scaled by the provider calibration, or for a Claude model at its measured 25% undercount until the provider's first count is observed, so a step that fits is sent whole; past the window the model is served with less the `max_tokens` the client sends (the new `llm.max_model_context_tokens` when set, for a vLLM `--max-model-len` or TGI `--max-total-tokens` below the model's listed window; else the model's listed window, catalog then prefix table, with `max_context_tokens` only when nothing lists the model, on every provider; an Ollama `num_ctx` is stated in the same field), the step's results are replaced with a note — on every provider, whether or not it labels its refusal, and on the synthesis send that ends a turn at its tool budget, where the note asks for an answer from what the model had (`guidance.self_correction.step_results_too_large_at_synthesis`). A provider refusal after the relief pass does the same (`guidance.self_correction.step_results_too_large`): each call ran; call fewer tools at once, or narrow them. The model re-plans on one more send. The stored rows are rewritten to the note (`ResultRewriter`, both stores, owner-scoped) — the one place a stored row changes after arrival. A step too wide even for its notes ends with `context_exhausted` as before.
- **With `llm.max_tokens` set, the catalog's maximum output is no longer reserved.** The reply reservation is the larger of `reserved_output_tokens` (or a tenth of the window) and `max_tokens`; before this change it also took the catalog's `MaxOutputTokens` when that was larger. The fold therefore starts later. For example, Claude Sonnet 4.5 (200K window) with `max_tokens: 8192` reserved 64K before this change (usable window 136K) and reserves 20K now (usable window 180K). Set `reserved_output_tokens` to the old figure to keep the old reserve. With no `max_tokens`, the catalog's figure is still reserved, because that is what the client sends.
- **The model no longer sees a `message_id`.** The truncation tail names the result's `tool_use_id`, and `query_tool_result` pages by it; no text the model reads states a message id (the tool still takes `message_id`, for a host that shows one). The Weaver ROM now names `tool_use_id`. `Agent.InTurnPayload(sessionID, messageID)` still works, but a model can no longer give the id it takes. A host that resolves an id the model gave through `InTurnPayload` must switch to `Agent.InTurnPayloadByToolUseID`.
- **Lua `turn.result` takes the `tool_use_id` that a cut result's tail names**, because the model no longer sees a message id. A host reads by it through the new optional `luasandbox.ToolUseResultHost` (`TurnResultByToolUseID`); loom's agent host implements it. `luasandbox.Host` is unchanged. An integer, or an all-digit string, still reads a message id (an all-digit string is tried as a `tool_use_id` first). A host without `ToolUseResultHost` refuses any other string with a script error.
- **`types.Session.AddRowUsage(messageID, usage)` is new.** It adds a usage to the session's `TotalCostUSD` and `TotalTokens`, and to the in-memory message with that id. The agent calls it when it puts unbilled cost on a stored row, so the session total matches the stored rows.
- **Hosts with their own `SessionStorage` should implement the optional `agent.RowUsageAdder`** (`AddRowUsage(ctx, sessionID, seq, usage)`, owner-scoped: add `cost_usd`, `token_count`, `output_tokens` and `thinking_tokens` to that row). Without it, a turn that ends on an error after a fold call (or after an empty reply or a hygiene retry), and a billed row that the store refuses, leave that cost off the stored rows. loom's SQLite and Postgres stores implement it. No new message role is written.
- **Postgres migration 000030 is new.** It follows `000029_decision_shadow_subject`.
- **Three more Postgres migrations are new: 000031–000033** (`session_holding`, `session_turns`, `tool_execution_turn`), for the state-machine work. They follow `000030_message_billing`. SQLite has no new migration file: the SQLite session store adds `sessions.holding`, `run_id`, `turns` and `tool_executions.turn` in its own schema pass.
- **A registry-built agent that sets no `llm.max_tokens` sends the server's `llm.max_tokens`**, as `looms serve` already did, in place of its client's built-in default (4096 on most clients, 8192 on Gemini, a per-model figure on Ollama). An agent that names a provider whose model takes less output than the server's `llm.max_tokens` must set its own `llm.max_tokens`, or the provider refuses each request for its output size.

- **An undeclared `trigger.mode` now loads as `HYBRID`, not `MANUAL`.** With the mode enforced, the old default would have withheld from the model every skill that omits the field — in practice nearly all of them, since nothing read the mode before and no author chose `MANUAL` by writing nothing. `HYBRID` preserves how those skills behave today (the model may pull them; a slash command also invokes them). An embedder that wants a skill withheld must now declare `mode: MANUAL` on it.

#### Usage and cost accounting
- `catalog.LookupPricing` now consults the registered default `Source` (via `catalog.Register`) before the static built-in table, so an embedder's DB- or gateway-backed catalog prices models at the rates it actually pays. Previously only the static table was read, and every provider client's `calculateCost` fell to its hardcoded default for any id the static table did not list — on the OpenAI client that is the gpt-4o rate, applied to every OpenAI-compatible gateway alias regardless of model.
- `openai.Config.CatalogProvider` selects the catalog namespace the OpenAI client prices under (default `"openai"`), so a client fronting a gateway (LiteLLM, vLLM, …) can be pointed at the provider key the embedder registered the gateway's ids under.
- `agent.Response.TurnUsage` and `agent.TurnParkedError.TurnUsage` report the sum of every LLM call the turn made (tool-loop iterations, empty-response and hygiene retries, final synthesis). `Response.Usage` keeps its final-call meaning — it is what the persisted assistant row carries as its own token count and cost — so embedders metering a turn should read `TurnUsage`. The conversation span attributes (`conversation.tokens.*`, `conversation.cost.usd`) and the `agent.cost.usd` / `agent.tokens.total` metrics now report the turn total instead of the final call's share.

#### MCP client negotiation
- The streamable-HTTP transport routes a 4xx JSON-RPC error body as a protocol message **only when its `id` matches the request it answers**. A server that refuses a request at the HTTP layer can reply with a synthetic id — teradata-mcp-server answers the `server/discover` probe's `MCP-Protocol-Version: 2026-07-28` with HTTP 400 and `"id":"server-error"` — and routing that left the pending request waiting for a response that never came, so `client.Connect` ran out its deadline instead of falling back to the `initialize` handshake. The body now surfaces as `HTTPStatusError`, which `isLegacyServerSignal` already classifies (a 400 without a modern error code is a legacy server), and negotiation proceeds in one round trip.

### Breaking Changes

- **2 new database migrations** (SQLite `000009_task_created_via`, Postgres `000024_task_attribution`) apply automatically on first start of the upgraded server. They add `tasks.created_via`, `messages.task_id` and `human_requests.task_id`. The SQLite session store's own schema pass additionally adds `sessions.incarnation` (surfaced as the new exported field `Session.Incarnation`); Postgres does not persist it yet, and sessions without it fall back to a CreatedAt-derived epoch. Back up databases before upgrading.
- **Implicit task recording is ON by default** for every agent with a task subsystem: one task row per turn that calls a tool or asks a human, excluded from the agent's own task queries. Disable with `memory.task_board.implicit_tasks.mode: disabled`.
- **`manage_ephemeral_agents` is no longer suppressed by `tools.none`** — the tool now requires explicit opt-in via `tools.builtin` configuration or must be individually disabled (`tools.permissions.disabled_tools: [manage_ephemeral_agents]`). Deployments that relied on `tools.none` to prevent agents from spawning sub-agents must add `manage_ephemeral_agents` to `tools.permissions.disabled_tools` explicitly.

### Added

- **Task attribution and timeline read model (#378)** — `taskctx.Attribution` on the context stamps `task_id` onto messages and human requests on both backends; `TimelineReader` merges `messages`, `task_history` and `human_requests` projections for a task (no RPC yet). `ImplicitTaskConfig` (`TaskBoardConfig` field 7) tunes runtime recording: `mode`, `triggers`, `excluded_triggers`, `max_per_session`, `agent_visible`; unparseable values fail closed.
- **`Task.created_via` on the wire** (`task.proto` field 29) so API and UI consumers of `ListTasks`/`GetBoard` can tell runtime-minted tasks from an agent's own. Tasks created over the `CreateTask` RPC without an explicit value are stamped `user`.
- **`task.TaskCanceller`** optional store capability: a status-guarded cancel, implemented by the SQLite and Postgres stores, so a cancel racing a close is decided at the row and never flips a DONE task to CANCELLED. Stores without it take a guarded read-modify-write fallback.
- `task.StatusCounter` optional store capability and `Manager.CountByStatus`, so `GetBoard` stats are exact past 1,000 rows.

#### MCP Streamable-HTTP Session & 202 Handling
- Capture the `Mcp-Session-Id` header from MCP streamable-HTTP server responses and thread it into subsequent requests for the same session, fixing tools that require session continuity.
- Handle HTTP 202 Accepted (async MCP responses) correctly for non-request messages; for JSON-RPC requests, 202 is now treated as an error since the spec requires a response body.
- Forward the `DELETE` verb (session teardown) with the correct headers.

#### OpenAI Client Transport Hardening
- Automatic single-retry on EOF/connection-reset transport errors so transient proxy disconnects don't fail a completion mid-stream.
- Sanitise empty tool-call entries from the provider response before unmarshalling to avoid downstream nil-pointer panics.

#### SSE Server Improvements (StreamWeave HTTP path)
- Periodic 15-second heartbeat SSE comments to prevent upstream proxy idle-timeout kills during long LLM thinking stages.
- Preserve the existing `encoding/json` SSE wire format (snake_case fields and numeric enum values) for compatibility with current clients.

#### LiteLLM Health Checks
- Probe LiteLLM's `/health/liveliness` endpoint without issuing a model completion.
- Expand `${VAR}` placeholders in `litellm_model`, including Tera runtime artifacts that inject the selected model as `LITELLM_MODEL`.

#### OTLP Runtime Integration
- `looms serve` and `looms workflow` resolve standard OTLP endpoint and header variables after `mode: otel` or `observability.otlp_endpoint` explicitly selects OTLP; generic cluster OTEL variables never replace Hawk or embedded tracing.
- In-process parent-linkage test added to the OTLP test suite.

#### Runtime Image and Configuration
- Multi-architecture `teradata/loom-runtime` image build recipes for Linux amd64 and arm64, with only the `looms` server, runtime patterns, and built-in skills included.
- Trusted startup configuration supports single-pass `${VAR}` expansion; bare dollar signs are preserved, `$$` emits a literal dollar sign, and unresolved placeholders remain visible for diagnostics.

### Changed

- The default implicit trigger set is now exactly the set the runtime fires (`tool_call`, `human_request`); `subagent_spawn` was in the default while nothing fired it. An enabled policy whose triggers cannot fire is logged at agent wiring.
- The agent config loader warns when a `task_board` block is written anywhere other than `memory.task_board`, where it is silently ignored.
- Both task stores order list pages on a unique tiebreak, so offset paging no longer double-counts or drops rows.
- `GetBoard` returns `Internal` on a count failure instead of silently reporting zeros.
- LLM slot scheduler: starvation aging no longer moves a waiter's priority class. `loom scheduler waiters` shows the class a request actually has, and its `PROMOTIONS` column (and `GetSlotState.promotions_total` / `SlotWaiter.promotions`) now counts starvation tiers crossed. Each tier raises the rank the waiter is dispatched at by one class step, capped at `RESOURCE_HOLDER`, so a `NEW` waiter one tier old is still served behind a real `RESOURCE_HOLDER`. `PROMOTIONS` and `promotions_total` now count the tiers crossed by every waiter, including `RESOURCE_HOLDER` waiters and waiters already at the top rank, so the counter keeps growing by about one per `starvation_age_s` while a waiter waits; previously it stopped at two per waiter. See `docs/architecture/llm-slot-scheduler.md`.

### Fixed

- Postgres `CloseTask` on an already-terminal task returned no row with its sentinel, which the `task_board close` tool dereferenced.
- Postgres never read `messages.task_id` back, so `Message.TaskID` was always empty there.
- Every read of the agent id in `pkg/agent` now goes through the locked accessor; several stamped identity onto rows without the lock while `SetID` could run.
- An int32-overflowing `implicit_tasks.max_per_session` failed open to the default cap instead of disabling emission.
- Fork-join and swarm stage titles showed raw agent UUIDs; stage output copied into task notes could split a multi-byte rune and fail proto marshalling.

### Security

#### Spreadsheet parsing
- **`github.com/xuri/excelize/v2` moves from v2.11.0 to v2.11.1 for 15 Dependabot advisories.** `govulncheck` reports 6 of them (four called from `parse_document`'s Excel path, `parseExcel`), so a crafted spreadsheet could exhaust memory or crash the server. `parse_document` is reachable by any agent that lists it in `tools.builtin`, that activates a skill listing it in `required_tools`, or, under `looms serve`, that has `tool_search` enabled (the default there unless `tools.minimal` or `tools.none` is set). The bump also moves `richardlehane/mscfb` to v1.0.9, `xuri/efp` to the pseudo-version excelize v2.11.1 requires, and `golang.org/x/net` to v0.62.0, which also fixes two `x/net` advisories.
- **`golang.org/x/image` moves from v0.41.0 to v0.45.0.** The TUI's image rendering uses it. `govulncheck` lists 5 advisories against v0.41.0 (GO-2026-4961, -5061, -5062, -5066, -6222) and finds no call to any of them; v0.45.0 has none.

## [1.4.0] - 2026-08-12

### Breaking Changes

- **Skills and patterns move from push to pull (#278)** — the per-turn skill discovery-and-activation push and the pattern injection channel are removed. Skills load on demand via the new `manage_skills` builtin (`list`/`load`); patterns load via `load_pattern`. The findings channel and the `record_finding` tool are removed. `maxL1Tokens` no longer triggers compaction (compaction is budget-based; the field remains validated config).
- **Context machinery rewritten around compile-per-call (#288)** — rendering decisions (full/stub/offload/eviction/summary fold) are made at every LLM call. Large tool results offload at one 16 KiB threshold (16384 bytes) as a pure render condition of compilation; results render as a verbatim string or JSON, never Go map syntax. Advertised tools, error/SQL-result/shared-memory stores are per-session.
- **User-turn timestamps left the message body (#306)** — stored user `Content` no longer carries a `[Mon 2006-01-02 15:04 MST] ` prefix; clients see the user's words verbatim. Arrival stamps render into the compiled LLM view only (from the durable `Timestamp`), and graph-memory extraction anchors on `Timestamp` instead of scanning content.
- **`DeleteSession` semantics (#146)** — returns success for a session that exists only in the persistent store (previously `NotFound`), so clients can clean up sessions already evicted from memory.
- **Go 1.26 toolchain (#271)** — required for source builds.
- **10 new database migrations** (`000014`–`000023`: analytics views, RLS infrastructure and JWT-sub honoring, tool-outcome policy/admission columns, context compilation, human-request store) apply automatically on first start of the upgraded server. Back up databases before upgrading.

### Added

#### Context Compilation (#288, #297)
- Compile-per-call context: arrival appends messages in full; a single compilation algorithm decides at every LLM call what renders full, what renders as an offload/eviction stub, and when conversation folds into the summary. One 16 KiB threshold, proactive relief.
- Configurable offload-exempt tool set (`SetOffloadExemptTools`) so chosen tools' results never render as stubs. No tools are exempt by default.

#### Human-in-the-Loop: Approval Gates & Tool Admission (#269, #300)
- Declarative approval gates for pipeline/iterative workflows: `PipelineStage.hitl_gate` fires deterministically after stage output validates, with durable checkpoint/resume — no LLM decides whether to ask.
- Tool-admission hook library: config-built bindings (`gated-allowlist` / `denylist` / `audit` / `ask`) with dot-path matchers over call params are evaluated against every tool call before execution (unmatched calls pass through); most-restrictive verdict wins; a config that fails to compile aborts serve startup rather than running ungoverned (fail-closed).
- `ask` verdicts hold the turn on a human-request store (SQLite + PostgreSQL) with expiry; admission decisions are audited on tool outcomes.

#### Context & Skill Management (#278)
- `manage_skills` builtin (`list`/`load`): a load activates the skill for the session, registers its required tools for same-turn use, and delivers the skill body into the conversation. Bound skills render name+description once into the system prompt at session creation.
- Budget-based compaction using the LLM compressor when a prompt registry is configured (preserves decisions/approvals with scope, open commitments, reload pointers); heuristic summarizer remains the fallback.

#### OTLP Tracing (#255)
- `OTelTracer` exports spans to any OTLP/HTTP backend (Opik, Jaeger, Tempo); Loom span attributes translate to OTel `gen_ai.*` semantic conventions; `mode: otel` in observability config plus auto-select from `OTEL_EXPORTER_OTLP_TRACES_*` env vars; credential and PII redaction default-on for exported spans. OTLP/gRPC is not implemented.

#### Multimodal User Turns (#249)
- `ChatWithContentBlocks`: user turns carry text + image content blocks end-to-end (agent → provider), with the canonical text preserved on the stored turn.

#### Replay/Import Arrival Time (#308)
- `WeaveRequest.occurred_at`: replayed or imported conversations anchor every persisted row (user turn, assistant reply, tool rows) at their historical time. Gated by `server.allow_time_override` (default off); future-dated values rejected.

#### Session Artifact Metadata & ListSessions API (#146)
- Opt-in session `metadata.json` (config `artifacts.session_metadata_enabled`, env `LOOM_ARTIFACTS_SESSION_METADATA_ENABLED`; default **off**) colocating `agent_name`, `ended_at`, `metadata_status`, `artifact_count`, and allowlisted attribution context next to a session's artifacts. Disk I/O stays off the hot path and is zero-cost when disabled.
- `ListSessions` pagination (`limit`/`offset`; server default page size 50, max 500) plus `metadata_status` and `project_id` filters (filters require the flag and read `metadata.json` per session).
- New `Session` fields returned by `ListSessions`: `agent_name`, `ended_at`, `metadata_status`, `artifact_count`.

#### Other
- OpenAI client: `ExtraHeaders` config forwarded on requests (#265)
- Release pipeline publishes the homepage (`web/` → gh-pages) with a version-stamp check (#275)

### Fixed
- **Temporal grounding leak (#306)** — timestamps no longer leak into user-visible message bodies; per-turn grounding moves to the compiled view (see Breaking Changes)
- **Bedrock** — SDK tool mappings isolated per request (concurrent-session corruption) (#301); canonical provider identity (#302)
- **Workflow loading** — parallel workflow tasks load from the canonical schema (#298); canonical fork-join pattern type accepted (#307); all canonical pattern types load in the registry (#310)
- **Security** — SQL result table names sanitized at every use (#267); Snyk triage: Go 1.26 toolchain, artifact path containment, postMessage origin guard (#271); session metadata path containment provable to CodeQL (#277); tainted path values guarded directly with `filepath.IsLocal` (#309)
- **TUI** — no hardcoded default model shown at startup (#240); readline keys (ctrl+a/e/k/u/w) freed in chat input (#241)
- **Quickstart** — Bedrock API-key auth + non-exhaustive model picker (#239)
- **CI** — unit-test de-flake: SSE happy path, live web-search calls removed (#242)
- **Packaging** — Homebrew tap publishing repaired (broken since v1.0.1; publishers now dispatched explicitly) (#272); repo templates are the single source of truth for Homebrew formulas (#274)

### Changed
- `ListSessions` pagination is **opt-in**: a request that sets neither `limit` nor `offset` still returns every session (no silent truncation). Setting either parameter applies the server-side default page size and 500-row cap.
- buf remote plugin versions pinned to the committed codegen (#296)
- Dependency updates: Go toolchain 1.26, golang.org/x/crypto, excelize, and CI action bumps (Dependabot)

## [1.3.0] - 2026-06-01

### Added

#### Salience-Driven Graph Memory (#133, #137, #159)
- **GraphMemoryService** — 15 RPCs: entity/edge CRUD, `Remember`/`Recall`/`Forget`/`Supersede`/`Consolidate`, `ContextFor` composite queries, `GetGraphStats`
- Salience scoring with exponential time decay (`S = S_base * decay_rate^days`), boost operations, and per-memory-type token budget allocation
- Auto-extraction subprocess — LLM extracts entities/relationships/memories asynchronously; fires on user input and on a tool-execution cadence (default every 5 tool calls)
- `graph_memory` tool auto-injected when a graph memory store is configured; enabled by default (opt-out via `enable_extraction: false`)
- Event-date anchoring — extractor emits absolute ISO dates (`YYYY-MM-DD`) with confidence levels (`exact`/`approximate`/`ambiguous`); retrieval prepends `[YYYY-MM-DD]` to the context block ⚠️ internal Go layer only — see Limitations
- SQLite (migration `000002_graph_memory`) and PostgreSQL (migration `000010_graph_memory`) storage with FTS5 full-text search, soft deletes, and user-scoped RLS

#### LLM-Assisted Task Decomposition & Agent Kanban (#141)
- **TaskService** proto — Task/TaskBoard/TaskLane messages, `TaskStatus`/`TaskPriority`/`TaskCategory`/`TaskDependencyType`/`DecomposeStrategy` enums, 19 RPCs defined (⚠️ 11 of 19 served — see Limitations)
- `task_board` tool auto-injected into the agent loop (10 actions: decompose, ready, claim, update, close, create, list, show, add_dep, board)
- Task Manager business logic: DFS cycle detection, auto status propagation, auto block/unblock, WIP limits, compaction
- LLM-assisted Decomposer with backward/forward/parallel strategies, retry-on-invalid-JSON, and rollback on materialize failure
- Dependency-aware storage: SQLite (`000003_tasks`, `000008_task_idempotency`) with FTS5; PostgreSQL (`000011_tasks`, `000013_task_idempotency`) with RLS
- `OutputRetryPolicy` proto in `collaboration.proto` — `CONTINUE`/`FRESH`/`ESCALATE` retry-session modes with feedback templates and cooldown
- Live task context injected into the agent system prompt each turn; message-bus events for task lifecycle (created/claimed/released/completed/blocked/updated)

#### Skills System Expansion (#174, #182, #183, #184, #195)
- Declarative skill **bindings** (`SkillBinding`/`SkillBindingMode`) with exact-name, glob, and label-selector matching; replaces `enabled_skills`/`disabled_skills` (backward-compat shim retained)
- Hierarchical **PageIndex-style router** (`SkillIndexNode`/`SkillIndex`) for LLM-driven skill discovery with session caching (migration `000007`/`000012` skill_index)
- **Skill task emission** — author-defined decompositions (`SkillTaskTemplate`) with decomposer fallback; idempotent materialization via skill idempotency keys
- End-of-turn **task-board hygiene** auditor (`HygieneConfig`/`HygienePolicy`: `REQUIRE_FIX`/`AUTO_FIX`/`WARN_ONLY`)
- **SkillsImportService** gRPC (`BulkImportSkills`/`AddSkill`/`ClassifySkill`) with post-write router reload
- Import of Anthropic-style Agent Skill directories with cross-skill references and keyword synthesis
- `SkillRiskLevel` (`LOW`/`MEDIUM`/`HIGH`/`RESTRICTED`) recorded per skill; HIGH/RESTRICTED skills are blocked when `tools.permissions.require_approval=true` ⚠️ interactive approval flow not yet implemented

#### Self-Healing Error Recovery (#177)
- **3-tier recovery** in the conversation loop, enabled by default (opt-out via `behavior.enable_self_healing: false`):
  - Output-token circuit breaker → trims broken turns, injects a recovery nudge, continues
  - Tool circuit breaker → disables the failing tool locally, returns a synthetic disabled result, continues with remaining tools
  - Token-budget pressure → aggressive trim (keep last 4 messages, clear summaries) when budget exceeds threshold after normal compression
- One-shot recovery per error type per conversation prevents infinite retry loops
- `RecoverableError` (type + recovery action + payload) surfaced to upper layers when self-healing is exhausted
- Trim operations respect `tool_use`/`tool_result` pair boundaries; recovery paths emit observability span events

#### Load Testing Infrastructure & Throughput Optimization (#139)
- Load-testing framework (2,484 lines): zero-token mock LLM provider + gRPC harness with configurable latency, error injection, and streaming
- Per-layer token-count caching reduces `AddMessage` from O(n) to O(1)
- Channel-based encoder pool replaces the mutex on `TokenCounter` (tunable via `LOOM_TOKEN_ENCODER_POOL_SIZE`)
- Read-lock fast path for session cache hits; `SegmentedMemory` built outside the lock
- Measured on Apple M4 Pro (14 cores): **2,200 req/s peak at 160 workers** (concurrency scaling), **11,023 req/s on fresh sessions vs 187 req/s on a shared session** (59x contention gap, by design); throughput flat ~2,400 req/s across 100–10,000 sessions
- 15 load/scalability scenarios (concurrency, multi-turn, memory pressure, session contention, fresh vs reused)
- `just load-test`, `just load-test-bench`, `just load-test-perf` targets

#### LongMemEval Benchmark & Judge Criteria Fix (#159)
- `loom-longmemeval` CLI harness — evaluates graph memory across LongMemEval question categories with ingest, multi-session, and context-stuffing modes (`download`/`run`/`score`/`info` subcommands, `--types`/`--isolate` flags)
- **LLM judge now honors `JudgeConfig.Criteria`** — routes to a generic criteria-driven prompt instead of a hardcoded SQL-evaluation template when `Evidence.Criteria` is set
- Vector embedding infrastructure: `Embedder` interface + OpenAI implementation; SQLite brute-force `VectorRecall` with cosine similarity (migration `000005_embedding_column`) ⚠️ PostgreSQL pgvector path stubbed — see Limitations
- Configurable `extraction_timeout_seconds` (default 30s) and tool-result filtering for graph memory extraction

#### Span Exporter & Workflow Session Continuity (#132)
- **SpanExporter** interface (`ExportSpans`/`ForceFlush`/`Shutdown`) for exporting traces to external backends; `WithSpanExporter` and `WithDefaultResourceAttributes` options on `EmbeddedTracer`
- Workflow session continuity — `ScheduledSessionMode` (`NEW`/`RESUME`); RESUME mode uses a stable `workflow_id` for deterministic agent sessions across scheduled runs
- `ContextWithTraceID` for explicit trace-ID propagation; workflow-id resolution across all orchestration executors

#### Agent Presets & Workflow Templates
- `AgentPreset` enum (8 presets) and `WorkflowTemplate` enum (7 templates) with defaults registries
- RPCs: `ListAgentPresets`, `ListWorkflowTemplates`, `CreateWorkflowFromTemplate` (idempotent by agent name) wired into `MultiAgentServer`

#### Local-Ollama Profile & Tool-Surface Controls (#193)
- Per-role LLMs (`compressor_llm`, `classifier_llm`) now wired in the static-YAML server loader, not only the gRPC path; finding extraction routed through the compressor LLM when set
- `llm.concurrency_limit` config knob (default 2) replaces the hardcoded limit — set to 1 for single-slot local Ollama
- `tools.none` config knob — agent sees only the tools its YAML declares (suppresses the auto-registered minimal/communication/orchestration tool surface)
- `examples/config/local-ollama.yaml` and an Ollama researcher reference agent

#### Teradata Patterns (#142)
- Expanded Teradata patterns from 34 to **84** YAML files across new ML/analytics categories (AI functions, association, BYOM, data prep, geospatial, hypothesis testing, ML, model evaluation, text, timeseries, vector search)
- 4 new Teradata skills: data prep, ML pipeline, SQL analytics, vector RAG

#### Bedrock Bearer-Token Authentication
- Optional bearer-token auth for Amazon Bedrock (IAM Identity Center / SSO) that bypasses SigV4, supplied via CLI/env/keyring as `bedrock_bearer_token` (runtime only, not persisted to config files)
- Note: an earlier iteration of this feature was reverted (a34a5cb) and has since been re-introduced and wired end-to-end (`pkg/llm/bedrock` → factory → config)

### Fixed

- **Compression boundary** (#162) — `adjustCompressionBoundary` maps tool-call groups and iterates until stable so compression never splits an `assistant(tool_calls)` message from its `tool_result` pair
- **Pipeline partial results** (#162) — pipeline executor emits stage output and metadata (thinking, cost, duration, tokens) incrementally after each stage instead of only at the end
- **LLM catalog wiring** (#156) — catalog (73 models) is now authoritative for output cap and context window across all providers via a `Source` chain
- **Ollama healthcheck & timeout** (#188) — fixed healthcheck handling; default timeout is now provider-driven instead of a hardcoded 60s (see Changed)
- **MCP `loom_weave` routing** (#145) — agent routing surfaced to MCP clients; agent id/name preamble prepended to tool responses
- **Graph memory hot-reload** (#137) — corrected hot-reload wiring and default config; entities track roles/user markers to reduce entity confusion
- **Visualization styleguide** (#144, #157) — fails fast on an unavailable styleguide endpoint (returns an error instead of a silent fallback) and uses the zap logger for the fallback path
- **Skills slash commands** (#195) — unicode base-splitting so multi-byte delimiters parse correctly
- **Quickstart shell detection** (#179) — reads the `SHELL` environment variable instead of guessing from the script runtime
- **Chocolatey package icon** — restored the `iconUrl` (removed in v1.0.x when it pointed at a non-existent file) using a committed `packaging/icon.png` served via a tag-pinned jsDelivr CDN URL; the version manager keeps the pinned tag in sync on every bump
- **Chocolatey package install** — the pattern library is now bundled inside the package instead of downloaded at install time, removing an unvalidated remote download flagged by Chocolatey moderation (the patterns archive was fetched via `Url64bit` with no `Checksum64`). Also corrected the bundled binary SHA256 checksums, which did not match the published v1.3.0 Windows artifacts and would have failed verification at install
- **Test hermeticity** — `pkg/shuttle/builtin` web-search tests now clear ambient search-provider API keys (`TAVILY_API_KEY`, etc.) via `TestMain`, so results no longer depend on the developer's environment
- **`.gitattributes`** (#194) — enforces LF line endings to eliminate false diffs on Windows clones with `autocrlf=true`

### Changed

#### Breaking Changes
- **IntentCategory enum removed** (#137) — patterns use freeform `intents` strings; the enum constants are gone (YAML fallback preserved). Pattern YAML must declare `intents`.
- **Ollama default timeout** (#188) — zero/unset now means provider-driven instead of the previous 60s fallback. Configs relying on the implicit 60s behave differently; set an explicit timeout to preserve old behavior.
- **LLM catalog model IDs** (#156) — the legacy short-prefix map for `claude-opus-4`/`claude-sonnet-4`/`claude-haiku-4` was removed; catalog-exact model IDs are now required.
- **Graph memory extraction default-on** (#137) — when graph memory is enabled, the extraction subprocess runs by default, which increases LLM-call volume in existing deployments. Opt out with `enable_extraction: false`.
- **Skills config** — `enabled_skills`/`disabled_skills` deprecated in favor of `bindings[]` (compat shim retained); skills emit tasks by default — opt out with `emit_tasks: false` (per skill) or `tasks_enabled: false` (agent).
- **Auto-applied DB migrations** — SQLite `000005` (embedding) and `000006` (event_date) apply automatically on first start of the upgraded server. Back up databases before upgrading.

#### Dependency Updates
- google.golang.org/grpc: 1.79.3 → 1.81.1
- github.com/grpc-ecosystem/grpc-gateway/v2: 2.28.0 → 2.29.0
- github.com/anthropics/anthropic-sdk-go: 1.26.0 → 1.45.0
- github.com/aws/aws-sdk-go-v2/service/bedrockruntime: 1.50.2 → 1.52.0 (+ aws-sdk-go-v2 core/config/credentials)
- github.com/jackc/pgx/v5: 5.8.0 → 5.9.2
- charm.land/bubbletea/v2: 2.0.2 → 2.0.6; bubbles/v2 2.0.0 → 2.1.0; lipgloss/v2 2.0.2 → 2.0.3
- github.com/go-jose/go-jose/v4 (#138), go.opentelemetry.io/otel otlptracehttp (#147), and grouped go-minor-patch updates (#140, #155, #165, #176, #192)
- CI action bumps: codeql-action, codecov-action, golangci-lint-action, gosec, release-downloader, action-gh-release

### Testing

- **3739 test functions** across 393 test files (up from 3112/319 in v1.2.0)
- **Zero race conditions** — tests run with the `-race` detector (`-tags fts5`)
- Self-healing recovery: 12 tests including concurrent-access race coverage
- Span exporter: 16 tests (export errors, shutdown, resource attributes, concurrent export)
- Task system: 31 tests (store, decomposer, emitter, tool, manager integration, idempotency)
- Skills: binding/router/emitter/hygiene/import suites + unicode slash-command parsing
- Load testing: mock provider (21 tests) + harness/scalability/profiling suites; all consume zero LLM tokens

### Known Limitations

- **Graph memory event dates over gRPC** — `event_date`/`event_date_confidence` are not yet fields on the proto `GraphMemory` message and are not round-tripped by `convert.go`; event-date anchoring works via the internal Go layer only, not for gRPC clients.
- **Graph memory conversation-turn cadence** — `conversation_extraction_cadence` parses from config but is currently inert; only user-input and tool-execution triggers are active.
- **TaskService gRPC surface** — 11 of 19 RPCs are served. `UpdateTask`, `DeleteTask`, `ReleaseTask`, `TransitionTask`, `AddDependency`, `RemoveDependency`, `GetBlockedTasks`, `DecomposeTask`, and `GetTaskContext` are defined in proto but not yet implemented; decomposition is available via the `task_board` tool action.
- **Vector recall** — SQLite `VectorRecall` is brute-force O(n) (scales to ~100K memories/agent); the PostgreSQL pgvector path is stubbed and returns not-implemented.
- **Skill risk levels** — recorded and used for block-when-`require_approval`; an interactive HITL approval flow is not yet implemented (`tools.permissions` returns a not-implemented error unless `yolo=true` or the tool is allow-listed).

## [1.2.0] - 2026-03-19

### Added

#### Skills System (#117)
- **LLM-agnostic skills** — Activatable behaviors combining prompt injection, tool preferences, and trigger conditions (slash commands, keyword auto-detection, always-on)
- Proto-first: `skill.proto` defines Skill, SkillsConfig, SkillActivationMode
- `pkg/skills`: Library (discovery+caching), Orchestrator (activation+budget), Loader (YAML parsing), HotReloader (fsnotify), Format (token budgeting)
- Agent integration: skill matching/activation in conversation loop with token budget control
- MCP bridge: 5 skill management tools (list, get, create, activate, deactivate)
- 73+ tests with race detector, concurrent stress tests (33 goroutines)

#### Per-Role LLM Providers (#100)
- **Different LLM providers per operational role** (judge, orchestrator, classifier, compressor) with fallback to main agent LLM
- New proto fields: `judge_llm`, `orchestrator_llm`, `classifier_llm`, `compressor_llm` on AgentConfig
- Role-aware `SwitchModel` RPC (backward compatible when role=UNSPECIFIED)
- Real `GetHealth` with per-role LLM ping checks (replaces hardcoded stub)
- `ValidateProviders` startup preflight wired into server startup

#### Provider Pool & A/B Testing (#100)
- **Provider pool** with round-robin, weighted, and A/B test routing strategies
- **Prompt caching** support across providers
- **Rate limiting** with token bucket algorithm, burst capacity, and queue timeout

#### PostgreSQL Storage Backend (#85)
- **Native PostgreSQL as storage backend** with pgx/v5 driver, connection pooling, RLS, tsvector FTS, JSONB, and embedded SQL migrations
- `StorageBackend` abstraction enabling both SQLite (default) and PostgreSQL with zero breaking changes
- New RPCs: `GetStorageStatus` and `RunMigration`
- All concrete `*SessionStore`/`*SQLResultStore` references refactored to interfaces

#### Multi-Tenancy (#85)
- **User-scoped isolation** with Row Level Security and gRPC interceptors
- Auth via `X-User-ID` gRPC metadata header with configurable strict/lenient modes
- `AdminService` for tenant management and security hardening

#### Supabase Backend (#91)
- **Supabase execution backend** with session/transaction pooler modes and automatic prepared statement handling
- RLS context injection via JWT/role claims
- Loom internal storage can now run on Supabase PostgreSQL (verified with PostgreSQL 17.6)
- Viper env var fix: `SetEnvKeyReplacer(".", "_")` for nested config like `LOOM_STORAGE_POSTGRES_DSN`

#### MCP Server & Apps (#73)
- **MCP server** with stdio transport, app management, and `loom-mcp` bridge binary
- 12 gRPC RPCs implemented on MultiAgentServer: pattern management (LoadPatterns, ListPatterns, GetPattern), agent lifecycle (CreateAgentFromConfig, etc.), and observability
- 71 unit tests, all passing with `-race`

#### Context State & Model Catalog (#118)
- **ContextState** proto message — per-session context window reporting (active_pattern, tokens used/max, ROM, tools loaded)
- `WeaveRequest.reset_context` for atomic context window clearing
- **Model catalog overhaul** — 44 models across 7 providers, replacing outdated GPT-4-era entries
- Removed huggingface provider; added Bedrock Llama/Nova, Azure o3/o4-mini, Mistral Codestral/Pixtral
- New ModelInfo fields: `max_output_tokens`, `is_reasoning`, `show_in_dropdown`

#### Weaver Improvements (#121)
- **/agent-plan mode** — Structured requirement gathering with skills-based recommendations
- Skills catalog (`skills_catalog.yaml`) with decision tree for domain-specific recommendations
- Guided planning vs quick start on first interaction
- `/agent-plan` discoverable in sidebar, help dialog, and splash screen

#### TUI Enhancements (#109, #121)
- **Slash commands** — `/clear`, `/quit`, `/sessions`, `/model`, `/agents`, `/workflows`, `/sidebar`, `/apps`, `/mcp`, `/patterns`, `/help`
- **Pattern browser modal** with keyboard navigation, edit, and view support
- Weaver agent as first selectable item in Ctrl+W workflows dialog
- Agent info block and keyboard hints in sidebar
- `/help` dialog listing all slash commands

#### Dynamic Ollama Discovery (#70)
- **Runtime model discovery** via `/api/tags` replacing hardcoded model list
- Dynamic tool support detection via `/api/show` template inspection
- Updated recommendations: qwen3, mistral-small3.1, command-r families

#### Tool Schema Pruning (#100)
- Pruned tool Description() strings and InputSchema property descriptions
- Schema regression test with baseline+50 token ceilings

#### Tool Lifecycle Streaming (#117)
- **Tool-started/completed events** in WeaveProgress for real-time tool timeline UI
- Correlated start/end via ToolCallID with duration counters and success/failure states

### Fixed

#### LLM Provider Fixes
- **MCP tool schema handling** (#114) — All 6 providers now handle empty/missing `type` fields; infer "object"/"array" from properties/items; added anyOf/oneOf/allOf/not composite keyword support
- **StreamWeave error visibility** (#114) — Sends EXECUTION_STAGE_FAILED event before gRPC error so TUI displays errors instead of silent empty responses
- **Rate limiter starvation** (#89) — `NewRateLimiter()` now backfills zero-value config with defaults; previously caused spurious 429 errors
- **Anthropic model IDs** (#77) — Updated from deprecated claude-3-5-sonnet/claude-3-opus to current model IDs across all providers
- **Anthropic tool_use serialization** (#77) — Custom MarshalJSON ensures `"input": {}` is always present (API requires it)
- **Anthropic streaming tool inputs** (#77) — Fix `input_json_delta` SSE handling; previously caused nil-input tool calls and retry loops
- **Gemini thought_signature** (#78) — Capture from response and echo back verbatim at Part level (was incorrectly placed inside FunctionCall)
- **shell_execute pipe race** (#117) — `wg.Wait()` before `cmd.Wait()` per Go docs

#### Windows Fixes
- **PowerShell 5.1 compatibility** (#74) — UTF-8 BOM added to quickstart.ps1 (byte 0x93 misinterpreted as smart quote)
- **YAML path escapes** (#74) — Convert backslashes in observability `sqlite_path` to forward slashes
- **Auto-install prerequisites** (#74) — Go, Just, and Buf installed via winget when missing
- **Chocolatey package compliance** — Fixed packageSourceUrl 404, removed broken iconUrl, added pattern download checksum

#### Security
- **314 gosec issues resolved** (#84) — G115 integer overflow (SafeInt32/SafeUint helpers), G304 filepath.Clean, G104 error handling, G201 SQL sanitization, G110 decompression bomb protection, G302/G306 tightened permissions
- **30 gosec G118 alerts** (#113) — Moved `#nosec` annotations to correct `go func()` lines for gosec 2.24.7
- **Ollama SSRF prevention** (#109) — Validate endpoint URL before HTTP GET
- **Rate limiter overflow guard** (#109) — `BurstCapacity*2` checked for integer overflow

#### CI/CD
- **Nightly build fixed** (#81) — Missing generate-weaver step caused 40 consecutive failures
- **SARIF upload** — Added to nightly scan; removed duplicate config causing "1 configuration not found" warnings
- **CodeQL** — Workflow permission fixes

### Changed

#### Dependency Updates
- google.golang.org/grpc: 1.79.1 → 1.79.3
- charm.land/bubbletea/v2: upgrade to v2
- charm.land/bubbles/v2: 2.0.0-rc.1 → 2.0.0
- charm.land/lipgloss/v2: upgrade to v2
- github.com/xuri/excelize/v2: updated
- filippo.io/edwards25519: 1.1.0 → 1.1.1
- securego/gosec: 2.23.0 → 2.24.7
- softprops/action-gh-release: 2.5.0 → 2.6.1
- actions/download-artifact: 7.0.0 → 8.0.1
- actions/upload-artifact: 6 → 7
- actions/attest-build-provenance: updated
- github/codeql-action: 4.32.2 → 4.33.0
- 30+ Go module updates across 3 batch PRs (#80, #90, #124)

### Testing

- **3112+ test functions** across 319 test files (up from 2252/244 in v1.1.0)
- **Zero race conditions** — all tests run with `-race` detector
- **Skills system**: 73+ tests with concurrent stress tests (33 goroutines)
- **PostgreSQL storage**: 31+ tests covering config, RPCs, backend factory, migrations
- **Supabase backend**: 560-line unit test suite + 10-function E2E integration suite
- **MCP server**: 71 unit tests for 12 gRPC RPCs
- **Security scan**: gosec passes with 0 issues

---

## [1.1.0] - 2026-02-02

### Internal API Improvements

#### agent_management Tool API Restructure (PR #63)
The `agent_management` tool now uses structured JSON for better type safety and validation.

**Key Point**: Weaver prompt was updated in the same PR - the primary use case (weaver creating agents) works seamlessly with the new API.

**What Changed**:
- Old string-based actions (`"create"`, `"update"`) → new structured JSON actions
- New actions: `create_agent`, `create_workflow`, `update_agent`, `update_workflow`
- JSONSchema validation prevents runtime errors from invalid field names

**Who's Affected**:
- ✅ Weaver users: No impact (weaver prompt updated simultaneously)
- ✅ Standard workflows: No impact (built-in tools updated)
- ⚠️ Custom integrations: Need migration (if directly calling agent_management)

**Migration for Custom Tools**:
- Old actions return `INVALID_ACTION` error with clear migration instructions
- See `prompts/tools/agent_management.yaml` for new structured format
- JSONSchema available at `pkg/shuttle/builtin/agent_management_schema.go`

### Added

#### Memory & Communication
- **Unified conversation_memory tool** - Progressive disclosure with recall/search/clear actions
- **Workflow agent communication** (PR #61) - Auto-healing agent IDs, message delivery auto-injection
- **Session-memory tool** - List/summary/compact actions with FTS5 search
- **Broadcast bus auto-injection** - Workflow coordinators get automatic message buses

#### Observability & Instrumentation
- **Self-contained observability** (PR #47) - Removed Hawk dependency
  - MemoryStorage: Ring buffer with FIFO eviction (10k traces)
  - SQLiteStorage: Persistent storage with FTS5
  - HTTP export mode still available with `-tags hawk`
- **LLM instrumentation** (PR #57) - Comprehensive token/cost tracking for all LLM calls
- **GetWorkflowExecution & ListWorkflowExecutions RPCs** - Full workflow observability

#### Multi-Agent & Orchestration
- **spawn_agent tool** - Dynamic sub-agent creation with lifecycle management
- **Auto-workflow initialization** - Peer-to-peer pub-sub workflows
- **StreamWeave integration** - CLI and workflow examples
- **Agent ID migration** (PR #59) - Backward-compatible message tracking

#### CLI, TUI & UX
- **Phase 1 CLI commands** - Sessions and MCP management
- **Built-in Operator agent** - Agent discovery with keyword matching
- **Session search** (PR #60) - Improved session select UX with metadata
- **Pattern viewer dialog** - Full pattern editor in TUI sidebar
- **Rich session metadata** - Title, time ago, token count, cost display

#### Tool System
- **Structured JSON API** (PR #63) - agent_management with JSONSchema validation
- **Tool documentation system** (PR #53) - YAML descriptions work for all tools
- **Universal executor-level solution** - Oversized tool parameter handling
- **Progressive disclosure** - Character-based limits for tool output

#### Token-Based Memory (PR #58)
- **Dynamic L1 memory allocation** - Adapts to LLM context sizes (8K-200K)
- **Token-based limits** - `MaxL1Tokens` replaces `MaxL1Messages`
- **Profile multipliers** - data_intensive (0.6x), balanced (1.0x), conversational (1.5x)
- **Backward compatible** - Proto accepts `max_l1_messages` (converts: messages × 800 → tokens)

#### Release Infrastructure
- **GPG signing** - All checksums cryptographically signed starting with v1.1.0
- **SLSA provenance attestations** - Supply chain security with build provenance
- **Enhanced version-manager** - Now tracks 13 files (added docs/README.md, chocolateyinstall.ps1)

### Fixed

#### Critical Fixes
- **Database migration failure** (PR #51) - Fixed index creation order for v1.0.0/v1.0.1 upgrade
- **MCP server startup hang** (PR #50) - Persist enabled field fix
- **Workflow agent communication** (PR #61) - Auto-inject queue messages, persist dequeue_count
- **shell_execute contradictory sandbox checks** (PR #55) - Resolved permission conflicts
- **Message duplication in TUI** (PR #52) - Fixed for all agents
- **Session modal crash** (PR #60) - Handle zero-token sessions gracefully

#### Security & Quality
- **gosec security warnings** - Fixed G302, G104, G115 across codebase
- **File permissions** - Hardened to 0600/0644/0755
- **Integer overflow protection** - Proto int32 conversions safeguarded
- **CodeQL permissions** - Security workflow improvements

#### Tool & Agent Fixes
- **Agent name lookup** (PR #44) - Support both names and GUIDs
- **Tool documentation system** (PR #53) - YAML descriptions now enabled
- **Multi-agent broadcast** (PR #48) - Test failures fixed
- **Pattern selection in sidebar** (PR #52) - Selection state preserved

#### Package Management
- **Chocolatey antivirus false positives** - Package format fixes
- **winget file format** - Preservation improvements
- **Scoop formatjson** - Pre-commit formatting
- **Homebrew GPG signing** - Added for tap commits

#### Proto & Build
- **buf generate** - Downgraded openapiv2 plugin to v2.22.0 for stability
- **Proto generation** - Up-to-date checks
- **Linter issues** - artifacts CLI, version-manager fixed

### Changed

#### Dependency Updates
- anthropic-sdk-go: 1.19.0 → 1.20.0
- lib/pq: 1.10.9 → 1.11.1
- grpc-gateway/v2: 2.27.4 → 2.27.7
- AWS SDK v2/bedrockruntime: 1.47.2 → 1.48.0
- actions/setup-go: 5 → 6
- Total: 30+ dependency updates across 3 batch PRs (#64, #46, and others)

### Documentation

#### Major Restructuring (PR #54, #56)
- Reorganized examples/ directory:
  - `examples/config/` - Server configurations
  - `examples/backends/` - Backend integrations
  - `examples/patterns/` - Pattern libraries
  - `examples/reference/` - Reference examples
- Complete rewrite of examples/README.md
- Organization rename: "Teradata-TIO" → "teradata-labs" (110 files)

#### Pattern Libraries
- agent-standard.yaml - Standard agent creation
- workflow-multi-agent.yaml - Multi-agent coordination
- workflow-debate.yaml - Debate orchestration
- workflow-pipeline.yaml - Pipeline orchestration
- workflow-parallel.yaml - Parallel orchestration

#### Reference Documentation
- TD.rom v2 improvements (PR #56) - Focus on 5 critical error patterns
- Agent templates: code-reviewer.yaml (NEW)
- Workflow namespacing documentation
- Comprehensive tool descriptions (prompts/tools/*.yaml)

### Testing

- **2252+ test functions** across 244 test files
- **Zero race conditions** (all tests run with `-race` detector)
- **50+ new test functions** for new features
- **Security scan**: gosec passes with no critical issues
- **Linting**: golangci-lint passes on all modified code

---

## [1.0.2] - 2026-01-15

### Fixed
- Various bug fixes and improvements
- Package distribution fixes

## [1.0.1] - 2026-01-14

### Fixed
- Database migration issues
- Initial release stability improvements

## [1.0.0] - 2026-01-09

### Added
- Initial release of Loom
- Complete LLM agent runtime with tool system
- Multi-agent orchestration patterns
- Pattern-guided learning system
- Agent templates and workflow management
- TUI client and gRPC server
- Support for Anthropic, AWS Bedrock, Ollama, OpenAI backends

[1.2.0]: https://github.com/teradata-labs/loom/compare/v1.1.0...v1.2.0
[1.1.0]: https://github.com/teradata-labs/loom/compare/v1.0.2...v1.1.0
[1.0.2]: https://github.com/teradata-labs/loom/compare/v1.0.1...v1.0.2
[1.0.1]: https://github.com/teradata-labs/loom/compare/v1.0.0...v1.0.1
[1.0.0]: https://github.com/teradata-labs/loom/releases/tag/v1.0.0
