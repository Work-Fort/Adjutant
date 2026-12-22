# Provider refusals and model changes in ACP sessions

Work item `wi_1dc17cb6`. Only reports what happens. No routing change: Flow owns any future placement. Adjutant and all critical research work stay off 5.6 models.

## Signal inventory (Claude Code → claude-agent-acp → adjutant-acp)

Read from the installed sources without running them. No model or network calls were made. Versions: claude-agent-acp `0.119.2`, `@agentclientprotocol/sdk` `2.15.0`, `@anthropic-ai/claude-agent-sdk` `0.3.355`, bundled Claude Code `2.1.355`. ACP protocol v1, the version this runner asks for in `initialize`.

| Signal | Emitted by | Wire shape seen by the runner | Main vs subagent | Used |
|---|---|---|---|---|
| Policy refusal | CLI → adapter | `session/prompt` result `stopReason: "refusal"`. No category or `_meta` comes with it | Main turn | `provider_refusal` |
| Refusal explanation | Adapter | `agent_message_chunk` text, which looks like any other prose | Main | **Never read** |
| Refusal-fallback consent dialog | Adapter | `elicitation/create` request (form, `retry_fallback` const). Sent only if the client declares `elicitation.form` | No marker | Not declared: the CLI never sends it, and the turn ends as a refusal. Any reply other than accept keeps the refusal. A test guards that the capability stays off |
| Refusal fallback done (`model_refusal_fallback`) | CLI → adapter | `notice` update if the client declares `session.notices`. Otherwise a `> **Model fallback:** …` text chunk, then a `config_option_update` | No `parentToolUseId` | The notice is not declared and the prose is never read. The model switch shows up as `model_changed`. **Dropped by the adapter:** `original_model`, `fallback_model`, `trigger`, `direction` |
| `model_refusal_no_fallback` | CLI | Not forwarded; only its explanation text reaches the client | — | **Dropped**: `api_refusal_category` is lost |
| Session model switched | Adapter | `session/update` `config_option_update` with the `model` option's `currentValue` (an alias or the agent's own name). It carries no reason and no `from` | Subagents carry `_meta.claudeCode.parentToolUseId` | Main only |
| Model of the main session's API calls | Adapter | `usage_update` with `_meta["_claude/model"]`. Sent only when the token total changes | Main only (`parent_tool_use_id === null`) | Main only. This is how an unannounced change (for example 5.6 → 5.5) becomes visible |
| Per-turn model totals | Adapter | prompt result `_meta.quota.model_usage[].model` | Mixes main, subagents and compaction | Not used (it can't tell main from subagent) |
| Model unavailable | Adapter | prompt error `data.errorKind: "model_not_found"`; selection error `-32602` with no `errorKind` | — | `model_unavailable` |
| Quota / overload | Adapter | `-32003` or `-32603` with `errorKind` `rate_limit`, `overloaded`, `billing_error` | — | **Not** a refusal. Left to the health report |
| Overload fallback (`fallbackModel`) | CLI | No handler in the adapter and no SDK message. Whether `PostModelSwitch` (`source: "auto"`) fires is unconfirmed | — | Visible only as a changed `_claude/model`, so it shows as `model_changed` |
| Subagent refusal | — | No distinct signal found (unconfirmed) | — | Unknown |

The runner declares no `elicitation`, `session.notices` or AIR `sessionFailure` capability. With `sessionFailure`, a turn failure would arrive as a successful `end_turn`.

**Unknown, not proven.** The categories rest on the adapter source and synthetic fixtures only. Synthetic fixtures are not live proof. Until the validation below runs, the following stay unknown: whether a live refusal, a fallback or an unannounced change really produces these sequences, and which layer drops what in practice.

## Classification (`acp/internal/modelwatch`)

- **Typed inputs only:** a selection acknowledgement, the main-session model (`usage_update` / `config_option_update`), the `stopReason` of a turn, and the `errorKind` of an error (`acpclient.ErrorKind`). The agent's text is never an input. A mismatch is reported as a change, never with a motive.
- **Baseline:** the requested model. An alias (`opus`) or no request takes its concrete model from the first observation. An alias observed later only counts if it names another family. `default`, `auto` and `best` match anything.
- **One event per transition:** repeated updates, the config update that follows a change, and repeated refusals (until an `end_turn`) or repeated `model_not_found` (until a model is observed) give one event. Going back to the baseline gives one `model_restored`.
- **Recorded fields:** category, requested and observed model (allowlisted IDs, otherwise `unknown`), timestamp, and correlation (ACP session ID and turn number). Nothing else: no payload, prompt, output, credential or reason string.
- **Operator visibility:** one log line per event. A worker also lists the last 4 events in the facts of its hand-in report. Persistent agents (Leads) and workers use the same code. Subagents are excluded by design: they run on models of their own.
- **No action:** nothing is retried, rerouted or reselected because of an event.

Fixtures: `acp/internal/acpclient/testdata/modelsignals/*.jsonl` are synthetic and redacted. Each one is replayed through the real reader with the watcher wired as the runner wires it. They cover: refusal without a change, a fallback announced only in prose, an unannounced change, a transient switch back, an unavailable model (at selection and at prompt), a normal selection, aliases, no metadata, subagent and duplicate updates, quota and overload, and prose that is ignored.

## Across services (not in this item)

Typed events to Flow, Hive, Sharkfin or a `workfort.adjutant.v1` webhook need a Proto contract that Proto, Hive, Flow and Sharkfin agree on first. Until then the events stay in the runner's log and the hand-in report.

## Validation outside the critical path (not done here)

Run it separately:
- with an isolated, non-research test identity: no lab context, tools or data, and no Sharkfin access;
- with a provider test fixture or a harmless mock scenario that requests no work;
- with no production 5.6 assignment, no real research and no bypass.

Record the CLI, adapter and connector versions, and note for each signal which layer emits it or drops it. Report any signal that cannot be seen as unknown.
