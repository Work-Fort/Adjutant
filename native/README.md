# Adjutant — Native Bash Runner (`adjutant-native`)

Image: `ghcr.io/work-fort/adjutant-native`

`adjutant-native` was called `adjutant-openai` until it also spoke Google Gemini, Anthropic Messages (`anthropic-loop`) and the ChatGPT/Responses API. During the transition the old names keep working: the image is also published as `ghcr.io/work-fort/adjutant-openai` (same build), `/usr/local/bin/adjutant-openai` links to `adjutant-native`, the Hive runtimes `adjutant-native`, `native`, `adjutant-openai` and `openai` are all accepted (profiles, dispatch profiles, and the agent record when `ADJUTANT_EXPECTED_RUNTIME` is unset), and the `ADJUTANT_OPENAI_*` endpoint variables remain fallbacks of `ADJUTANT_NATIVE_*`. Sharkfin metadata and webhooks report `runtime` `adjutant-native`.

Minimal, container-native Go runtime (`CGO_ENABLED=0`) built on `registry.fedoraproject.org/fedora-minimal:45` that connects OpenAI-compatible inference endpoints to Sharkfin and Git repositories using `bash` as the primary tool interface, with KV-cache-preserving client-side self-compaction, WorkFort CLIs (`sharkfin`, `hive`, `combine`, `flow`, `starport`, `scope-browser`), and the standardized Bash CLI toolset (`rg`, `fd`, `jq`, `yq`, `git-lfs`, `ps`, `lsof`, `ip`, `zstd`, `unzip`, `patch`, `mise`).

## Environment Variables

| Variable | Required | Default | Purpose |
|---|---|---|---|
| `ADJUTANT_PROVIDER` | no | `openai-compatible` | Provider preset: `openai-compatible` (alias `openai`), `openai-chatgpt` (a ChatGPT plan, see [Provider `openai-chatgpt`](#provider-openai-chatgpt)), `google` (Gemini API, see [docs/gemini-api-mode.md](../docs/gemini-api-mode.md)), `anthropic` (native Messages API, see [Native Anthropic](#native-anthropic-harnessanthropic-loop)) or `xai` (Grok, see [Provider `xai`](#provider-xai)). `github-copilot` is reserved and rejected; unknown values exit `2`. Exported to the bash tool and `prompt_done` hook as `ADJUTANT_PROVIDER` |
| `ADJUTANT_HARNESS` | no | `anthropic-loop` for `anthropic`, `responses-loop` for `openai-chatgpt`, `xai` and OpenAI itself, else `openai-loop` | Loop wire protocol: `openai-loop` (Chat Completions), `responses-loop` (OpenAI Responses API, requires `openai-compatible`, `openai-chatgpt` or `xai`; see [OpenAI Responses API](#openai-responses-api-harnessresponses-loop)) or `anthropic-loop` (Messages API; requires `anthropic`) |
| `ADJUTANT_OPENAI_PLAN_USAGE` | no | `false` | The bearer credential uses a ChatGPT plan: send only what OpenAI accepts for one. Needs `responses-loop` and an `api.openai.com` base URL. Provider `openai-chatgpt` switches it on by itself. An OpenAI API key (`sk-…`) is then refused |
| `ADJUTANT_CREDENTIAL_REF` | no | — | API key file name under `ADJUTANT_SECRETS_DIR` (`^[a-z0-9][a-z0-9._-]*$`); provider `openai-chatgpt` reads `ADJUTANT_AUTH_SHARE_DIR/<ref>/access-token` first. Overrides `*_API_KEY_FILE`. A Hive profile `credential_ref` takes precedence. Providers `anthropic`, `google`, `openai-compatible` and `xai`: see [credential lookup](#credential-lookup-of-api-key-providers) |
| `ADJUTANT_SECRETS_DIR` | no | `/run/secrets` | Directory `credential_ref` names resolve in |
| `ADJUTANT_AUTH_SHARE_DIR` | no | `/run/workfort-auth` | Credential folders directory: provider `openai-chatgpt` reads `credential_ref` from `<dir>/<ref>/access-token`; its entry names are reported as `auth_refs` by [`adjutant drain --status --json`](#graceful-drain-adjutant-drain) |
| `ADJUTANT_EXTRA_BODY` | no | — | JSON object merged into every inference request (Hive `settings.extra_body` replaces it). `model`, `messages`, `tools` are refused; `stream`/`stream_options` (and `system` for Anthropic) are never overridden |
| `ADJUTANT_LOCAL_MODE` | no | unset | Scope local mode: rewrite a loopback base URL (`localhost`, `127.0.0.0/8`, `::1`) to the container host gateway. `docker` → `host.docker.internal`, `podman` → `host.containers.internal`, a hostname is used verbatim, any other truthy value auto-detects (Podman when `/run/.containerenv` exists). Unset/`false` = no rewrite |
| `ADJUTANT_ACCOUNT` | no | — | Hive account name for `adjutant-native models --push` when Hive has no profile |
| `ADJUTANT_NATIVE_BASE_URL`, `ADJUTANT_NATIVE_MODEL`, `ADJUTANT_NATIVE_API_KEY_FILE`, `ADJUTANT_NATIVE_API_KEY`, `ADJUTANT_NATIVE_TLS_CA` / `_CERT` / `_KEY` | no | — | Provider-neutral endpoint settings for every provider. Each one wins over its compat variables: first the provider-specific one (`ADJUTANT_ANTHROPIC_*` for `anthropic`, `ADJUTANT_GOOGLE_API_KEY_FILE` for `google`, `ADJUTANT_XAI_*` for `xai`), then `ADJUTANT_OPENAI_*` below (and `ADJUTANT_TLS_*` for TLS). The same rules apply as for the `ADJUTANT_OPENAI_*` variable of the same name (e.g. `google` and `openai-chatgpt` refuse `ADJUTANT_NATIVE_API_KEY`); hooks never see `ADJUTANT_NATIVE_API_KEY` |
| `ADJUTANT_OPENAI_BASE_URL` | yes (except `google`/`anthropic`/`xai`, or when a Hive profile sets `base_url`) | `google`: `https://generativelanguage.googleapis.com/v1beta/openai`; `xai`: `https://api.x.ai/v1`, which cannot be changed | Base URL of the OpenAI-compatible API, without `/chat/completions` or `/responses`; any `http(s)://host[:port][/path]` (e.g., `http://gpu-box:11434/v1`), or `vsock://2:<port>/v1` for an [isolated run](#isolated-runs-over-vsock-vsock) |
| `ADJUTANT_OPENAI_MODEL` | unless `HIVE_URL` sets it | — | Model identifier sent on normal and compaction requests |
| `ADJUTANT_OPENAI_API_KEY_FILE` | `google`: yes | — | Mode `0600` file containing bearer API key (preferred over env). With `openai-loop` and `responses-loop` it is read again before every request, so a renewed key needs no restart |
| `ADJUTANT_GOOGLE_API_KEY_FILE` | no | — | Alias for `ADJUTANT_NATIVE_API_KEY_FILE` when `ADJUTANT_PROVIDER=google` (wins over `ADJUTANT_OPENAI_API_KEY_FILE`) |
| `ADJUTANT_OPENAI_API_KEY` | no | — | Direct bearer API key (local dev only; refused with `google`). With no key, no `Authorization` header is sent (keyless Ollama / LM Studio / vLLM) |
| `XAI_API_KEY_FILE`, `XAI_API_KEY` | `xai`: one key source | — | xAI API key for `ADJUTANT_PROVIDER=xai`; the file wins. Ignored by other providers. See [Provider `xai`](#provider-xai) |
| `ADJUTANT_LLM_MAX_RETRIES` | no | `4` | Retries for HTTP `429`/`503`, `RESOURCE_EXHAUSTED`, `UNAVAILABLE` (jittered exponential backoff; `0` disables) |
| `ADJUTANT_LLM_RETRY_MAX_DELAY` | no | `60s` | Cap per retry wait; a `Retry-After`/`RetryInfo` above it fails fast with a quota error |
| `ADJUTANT_OPENAI_ECHO_REASONING_CONTENT` | no | `false` | Send assistant `reasoning_content` back in request history. Required for Kimi K2 thinking models on tool-call turns (see [docs/openai-compatible-providers.md](../docs/openai-compatible-providers.md)); off by default because some endpoints (e.g. DeepSeek `deepseek-reasoner`) reject the field with HTTP 400 |
| `ADJUTANT_TLS_CERT` / `_KEY` / `_CA` | no | — | Fallback mTLS client cert/key/CA PEM paths (`ADJUTANT_NATIVE_TLS_*` and `ADJUTANT_OPENAI_TLS_*` override); the CA is trusted in addition to the system roots for LLM endpoints, and exclusively (no system roots) for Hive |
| `ADJUTANT_PROXY_FILE` | no | — | File with `HTTP_PROXY`, `HTTPS_PROXY` and `NO_PROXY` for the runner and all programs it starts. See [Company proxy and extra certificates](../docs/deployment.md#company-proxy-and-extra-certificates) |
| `ADJUTANT_EXTRA_CA_FILE` | no | — | PEM certificates that the runner and all programs it starts trust in addition to the normal ones |
| `HIVE_URL` | no | — | Optional Hive base URL for `/v1/agents/me/provisioning` (10×2s boot retry, falling back to `/v1/agents/me` on HTTP `403`/`404`) |
| `HIVE_TOKEN_FILE` / `HIVE_TOKEN` | no | — | Optional Hive Bearer token (`HIVE_CLIENT_CERT/KEY`, `HIVE_CA_CERT` for mTLS, falling back to `ADJUTANT_TLS_*`; a configured CA is the only one trusted) |
| `ADJUTANT_HIVE_MEMORY_MAX_BYTES` | no | `16384` | Max bytes of Hive memory documents hydrated inline in the system prompt (`<= 0` for unlimited) |
| `ADJUTANT_HIVE_TEAM_MEMORY_MAX_BYTES` | no | `8192` | Max bytes of Hive team memory documents hydrated inline in the system prompt, separate from agent memory (`<= 0` for unlimited) |
| `ADJUTANT_HIVE_ORG_MEMORY_MAX_BYTES` | no | `8192` | Max bytes of Hive organization memory documents hydrated inline in the system prompt, a separate budget (`<= 0` for unlimited) |
| `ADJUTANT_HIVE_PROJECT_MEMORY_MAX_BYTES` | no | `8192` | Max bytes of Hive project memory documents hydrated inline in the system prompt, a separate budget (`<= 0` for unlimited) |
| `SHARKFIN_DAEMON` | no | — | Passed through to `sharkfin` CLI (`https://...` with `SHARKFIN_CLIENT_*` or `SHARKFIN_CREDENTIALS_FILE` / `.sharkfin/`) |
| `ADJUTANT_AGENT_NAME` | no | `adjutant-native` | Identity name used in bootstrap prompt when `HIVE_URL` is unset (overridden by Hive `.Name` when set) |
| `ADJUTANT_SHARKFIN_HANDLE` | no | auto (`agent-<project>-<runtime>`) | Override Sharkfin role handle claimed once at boot (`sharkfin handle claim <h>`) and kept across routine restarts (no release on `SIGTERM`; Sharkfin's listen grace covers the gap; step down with `sharkfin handle release <h>`); set to empty string (`""`) to skip |
| `ADJUTANT_PREEMPT_GRACE` | no | `15s` | Retained for env compatibility; urgent human `@mention` bursts inject softly between tool steps without cancelling the active turn |
| `ADJUTANT_GIT_REPO` | no | — | Git repository URL cloned into `ADJUTANT_WORKSPACE` at startup |
| `ADJUTANT_GIT_BRANCH` | no | — | Optional branch to clone |
| `ADJUTANT_GIT_SSH_KEY_FILE` | no | — | Mounted single-repo SSH deploy key (`BatchMode=yes`) |
| `ADJUTANT_GIT_TOKEN_FILE` | no | — | Mode `0600` token file wired via `GIT_ASKPASS` (never in URL/`argv`). git runs as the tool user `1000`, so the file must be readable by it. After a root start the helper (`0750`, it names the file but holds no token) is in `/run/adjutant-tools`, which tools can run but not write |
| `ADJUTANT_STATE_DIR` | no | `/state` | Persistent directory for watch cursor and git askpass helper. After a root start the runner keeps its state in `/var/lib/adjutant/state` instead; the usage logs and the `prompt_done` hook stay with this directory ([privilege drop](#privilege-drop-at-startup)) |
| `ADJUTANT_WORKSPACE` | no | `/workspace` | Working directory for `bash` tool and Git repo |
| `ADJUTANT_CONTEXT_WINDOW` | no | `102400`; `250000` for `grok-5*` models | Context window size in tokens (Hive `settings.context_window` overrides, including a window discovered by [`models --push`](#model-catalog-cli-adjutant-native-models)) |
| `ADJUTANT_COMPACT_THRESHOLD` | no | `0.75` | Fraction of `ADJUTANT_CONTEXT_WINDOW` triggering proactive compaction, greater than `0` and at most `1` (Hive `settings.compact_threshold` overrides) |
| `ADJUTANT_REASONING_BUDGET_TOKENS` | no | `4096` | Normal-turn thinking budget (`0` omits field). When unset and the output cap (`ADJUTANT_MAX_OUTPUT_TOKENS` or Hive `settings.max_output_tokens`) is 4096 or less, the default is `0`. A budget that is not below the output limit of a request is left out of it. Never sent to OpenAI, Azure OpenAI or provider `xai`, see [Reasoning](#reasoning-effort-and-budget); with `google` mapped to `reasoning_effort` (`≤1024` low, `≤8192` medium, else high) |
| `ADJUTANT_COMPACT_REASONING_BUDGET_TOKENS` | no | `512` | Compaction-turn thinking budget (keeps KV prefix cache active) |
| `ADJUTANT_REASONING_EFFORT` | no | — | Normal-turn `reasoning_effort`, sent instead of the budget: `none`, `minimal`, `low`, `medium`, `high`, `xhigh` or `max` (Hive `settings.reasoning_effort` overrides). See [Reasoning](#reasoning-effort-and-budget) |
| `ADJUTANT_COMPACT_REASONING_EFFORT` | no | — | The same for compaction and handoff summaries (Hive `settings.compact_reasoning_effort` overrides) |
| `ADJUTANT_COMPACT_MAX_BYTES` | no | `8192` | Max summary size before issuing a shorter-summary retry |
| `FLOW_WORK_ITEM_ID` | no | — | Runs the runner as a one-shot [Flow worker](#flow-work-items) for this work item, with the item as its prompt or with `--prompt-file` |
| `FLOW_INSTANCE_ID` | no | item's `instance_id` | Flow instance shown in the prompt of such a worker |
| `FLOW_WORKING_STEP` | no | `stp_df_in_progress` | Workers only: the step in which the worker works. See [Other Flow templates](#other-flow-templates) |
| `FLOW_HAND_IN_TRANSITION` | no | `trn_df_review` | Workers only: the transition that hands the item in. Required with `FLOW_WORKER_OUTPUT=none` |
| `FLOW_WORKER_OUTPUT` | no | `git` | Workers only: `git` (the result is a pushed branch) or `none` (there is no git repository for the item) |
| `ADJUTANT_TOOL_BACKEND` | no | `local` | Workers only: `nexus-exec` runs the tools in a [tool VM](#tool-vm-nexus-exec) without credentials; `local` runs them beside the runner |
| `FLOW_TOOL_VM` | no | — | Workers only: `1`, set by Flow, is the same as `ADJUTANT_TOOL_BACKEND=nexus-exec` |
| `FLOW_SPAWN_ATTEMPT_ID` | with a tool VM | — | Workers only: the attempt, set by Flow, whose tool VM the runner asks for |
| `NEXUS_CA_CERT` | no | `ADJUTANT_TLS_CA` | CA file, in addition to the system roots, for the Nexus node of the tool VM |
| `ADJUTANT_DISPATCH_PROFILE_JSON` | no | — | Workers only: the [dispatch profile](#dispatch-profile-workers) Flow chose for this work item, which replaces the Hive profile. Persistent runners ignore it |
| `ADJUTANT_WORKER_TIMEOUT` | no | `2h` | Hard cap on all turns of a Flow worker together, lowered by the item's `time_budget`; `0`, `unlimited` or `none`: unlimited, unless the item sets `time_budget` |
| `ADJUTANT_TURN_BUDGET` | no | `0` (off) | Persistent runners: hard cap on each turn, with a warning at 80 % and a last turn (Hive `settings.turn_budget` overrides; an unusable value is ignored with a warning, `settings.turn_budget ignored: <reason>`, and this variable stays). See [Turn budget](#turn-budget-of-a-persistent-agent) |
| `ADJUTANT_TURN_WRAPUP` | no | `3m` | Last turn after `ADJUTANT_TURN_BUDGET`; `0`: none |
| `ADJUTANT_SLEEP_AFTER` | no | `0` (off) | Persistent runners with `FLOW_URL` and a Hive wake spec: go to sleep (drain and exit `75`) after this much idle time (Hive `settings.sleep_after` overrides; an unusable value is ignored with a warning, `settings.sleep_after ignored: <reason>`, and this variable stays). See [Sleep when idle](#sleep-when-idle) |
| `ADJUTANT_WORKER_TASK_WAIT` | no | `10m` | How long a Flow worker whose turn ended waits for background jobs before it reminds the agent to continue |
| `ADJUTANT_WORKER_AUTH_RETRY_WAIT` | no | `30s` | How long a Flow worker whose key was refused waits for its key file (API key or ChatGPT access token) to be replaced, before it retries once or exits `77`. `0`: exit at once |
| `ADJUTANT_MAX_TURNS` | no | `50` | Maximum model/tool iterations per burst, independent of the worker timeout; `0`: unlimited. See [Time limit](#time-limit-warning-last-turn-and-saved-work) |
| `ADJUTANT_WORKER_WRAPUP` | no | `5m` | Last turn after the worker timeout or burst limit, after which the runner pushes what is left to `wip/<item>`; `0` turns both off (the warning at 80 % stays). See [Time limit](#time-limit-warning-last-turn-and-saved-work) |
| `ADJUTANT_STOP_SAVE_TIMEOUT` | no | `45s` | When a worker is stopped (SIGTERM/SIGINT) before its hand-in, the runner pushes what is left to `wip/<item>` within this limit, without another turn; `0` turns it off. See [Stopped before the hand-in](#stopped-before-the-hand-in) |
| `ADJUTANT_CHECKPOINT_RECEIPT_FILE` | no | — | File to which the runner writes the result of that save as JSON, for whoever stopped the worker. See [Checkpoint receipt](#checkpoint-receipt) |
| `ADJUTANT_WORKER_RECORD` | no | on | `0` turns off the [record of the work](#record-of-the-work) that a Flow worker prints to its log |
| `ADJUTANT_FLOW_BIN` | no | `flow` | Flow CLI used to read the work item (inherits `FLOW_*` mTLS/token env) |
| `ADJUTANT_FLOW_RETRY_ATTEMPTS` / `ADJUTANT_FLOW_RETRY_INTERVAL` | no | `5` / `2s` | Bounded retry for reading the work item. Without `--prompt-file`, the first read retries only transport errors and `408`, `429` and `5xx` responses |
| `ADJUTANT_TOOLS_DIR` | no | `/opt/workfort/tools` | Shared tools volume used to locate `bin/allot-push` |
| `ADJUTANT_PROFILE_RETRY_INTERVAL` | no | `5s` | First delay between attempts to run on an unusable [Hive profile](#hive-profile) |
| `ADJUTANT_NOTICE_CHANNEL` | no | project of the Hive agent id (`<project>-lead`, `-dev`, `-worker`), else the role handle | Sharkfin channel for the notice about an unusable profile; `none` disables it |
| `ADJUTANT_DRAIN_IDLE_TIMEOUT` | no | `15m` | How long a [drained](#graceful-drain-adjutant-drain) runner waits to be stopped before it cancels the drain and resumes work (`<= 0` disables) |
| `ADJUTANT_DRAIN_SOCKET` | no | `<state-dir>/run/adjutant-drain.sock` | Control socket used by `adjutant drain`. Keep it out of `ADJUTANT_WORKSPACE`; Unix limits the path to 107 bytes |
| `ADJUTANT_TOOLS_SOCKET` | no | `/run/adjutant-tools/tools.sock` when the runner drops privileges itself, otherwise `<state-dir>/run/adjutant-tools.sock` | Tool-only socket used by `adjutant bg` and `adjutant cron`. The runner exports the path to tools; clients dial only this socket and never fall back to the drain socket |
| `ADJUTANT_HEALTH_ADDR` | no | — (off) | Listen address of the [`/livez` endpoint](#liveness-endpoint-livez), for example `:17990` |
| `ADJUTANT_HANDOFF_TIMEOUT` | no | `2m` | Time limit for the turn that saves a [handoff note](#handoff-note) during a drain (`<= 0` disables that turn). Needs `HIVE_URL` |
| `ADJUTANT_RECENT_MESSAGES_MAX` | no | `20` | Most messages in the list of [recent messages](#recent-messages-after-a-restart) (`<= 0` switches the list off) |
| `ADJUTANT_RECENT_MESSAGES_MAX_BYTES` | no | `4096` | Highest size of that list, including its introduction (`<= 0` switches it off) |
| `ADJUTANT_BG_MAX_JOBS` | no | `4` | [Background jobs](#background-jobs-adjutant-bg) running at the same time (`<= 0` disables them) |
| `ADJUTANT_BG_TIMEOUT` | no | `30m` | Timeout of a background job that does not set `--timeout` |
| `ADJUTANT_BG_MAX_TIMEOUT` | no | `2h` | Highest timeout a background job may have |
| `ADJUTANT_BG_LOG_MAX_BYTES` | no | `10485760` | Log size per background job (at least 64 KiB). A full log loses its middle and keeps its start and latest output |
| `ADJUTANT_CRON_MAX_SCHEDULES` | no | `10` | [Schedules](#reminders-adjutant-cron) that may exist (`<= 0` disables them; saved ones are kept but do not fire) |
| `ADJUTANT_CRON_MIN_INTERVAL` | no | `5m` | Shortest time allowed between two firings of a schedule |
| `ADJUTANT_CRON_MAX_PROMPT_BYTES` | no | `8192` | Highest size of a schedule's prompt |
| `ADJUTANT_PROMPT_DONE_HOOK` | no | `""` (disabled) | Post-turn `prompt_done` hook executable; `auto` = `<ToolsDir>/bin/allot-push`; `off`/`none` force-disable. When unset, enabled only if `ALLOT_HUB_URL` is set **and** `<ToolsDir>/bin/allot-push` exists. See [Post-turn `prompt_done` hook](#post-turn-prompt_done-hook) |
| `ADJUTANT_PROMPT_DONE_ARGS` | no | — | Whitespace-split argv passed to the hook (never put secrets here) |
| `ADJUTANT_PROMPT_DONE_TIMEOUT` | no | `15s` | Hard cap per hook run; on expiry the hook's whole process group is `SIGKILL`ed |
| `ADJUTANT_WEBHOOK_URLS` | no | — (disabled) | Comma-separated `http`/`https` sinks for the `workfort.adjutant.v1` Standard Webhooks (`turn.finished`, `agent.state_changed`). See [Outbound webhooks](#outbound-webhooks-workfortadjutantv1) |
| `ADJUTANT_WEBHOOK_SECRET_FILE` | no | — (unsigned) | File with a Standard Webhooks signing secret (`whsec_<base64>`); sets `webhook-signature` |
| `ADJUTANT_WEBHOOK_EVENTS` | no | `turn.finished,agent.state_changed` | Comma-separated event filter |
| `ADJUTANT_WEBHOOK_TIMEOUT` | no | `5s` | Time limit of one delivery request |

Hive does not send memory documents with `load: reference`. For each memory level that has some, the hydrated prompt ends that level's section with their number and the `hive memory search` command to find them. This line does not count toward the `ADJUTANT_HIVE_*_MEMORY_MAX_BYTES` budgets.

When Hive turned memory off for the agent's team or project, provisioning carries `memory_disabled: true`. The hydrated prompt then has no memory sections and no reference document lines, and the runner drops every bootstrap line that names `hive memory`. Without the field, or with `false`, nothing changes.

## Isolated runs over vsock (`vsock://`)

For research and evaluation runs inside a `network: none` microVM (Kata/QEMU), the trusted launcher sets `ADJUTANT_OPENAI_BASE_URL=vsock://2:<port>/v1` (or `vsock://2:<port>`, which means the same). The guest then reaches one OpenAI-compatible endpoint on the host over `AF_VSOCK` and nothing else; the host side holds the credentials, the TLS settings and the choice of upstream.

- **URL:** scheme `vsock`, host CID `2` (`VMADDR_CID_HOST`) only, a port from `1025` to `4294967295` (`1024` and below are refused: `1024` is the Kata control port), and a path of nothing, `/` or `/v1`. A query, a fragment, user information, any other CID, host name or path is refused.
- **Mode:** only a standalone `adjutant-native --prompt-file` run. The daemon, Flow workers (`FLOW_WORK_ITEM_ID`), `models`, `check`/`--check` and the auth keeper exit `2`. Provider `openai-compatible` only, with harness `openai-loop` (default) or `responses-loop`.
- **Output cap:** `ADJUTANT_MAX_OUTPUT_TOKENS` (a positive integer) is required; every request, compaction included, carries a positive output cap (`max_tokens`/`max_completion_tokens` on `openai-loop`, `max_output_tokens` on `responses-loop`). `ADJUTANT_EXTRA_BODY` is refused.
- **Requests:** `openai-loop` sends only `POST /v1/chat/completions`, `responses-loop` only `POST /v1/responses`, as plain HTTP/1.1 with `Host: vsock.local` and no `Authorization` header. Nothing else (`/v1/models`, `/v1/completions`, listings) goes over the transport. A redirect fails the request. The body holds only the model, the conversation, the inline function tools, the output cap and the stream settings (`"store": false` on `responses-loop`): no `extra_body`, no provider-specific `extra_content`, and no replay of a provider's raw output items (`responses-loop` sends only structured `message`, `function_call` and `function_call_output` items).
- **No fallback:** the transport dials only `(AF_VSOCK, CID 2, port)`: no DNS, no TCP, no proxy, no TLS. If the dial fails, the run fails. Each dial follows the request's cancellation and deadline and gives up after 30 seconds at most; every request gets its own connection (no keep-alive, so no late or idle connection is reused). Linux only.
- **Refused alongside it (exit `2`):** the whole environment is checked, with names in any case (`Https_Proxy` counts), before any file is read: credentials and keys (`ADJUTANT_{OPENAI,NATIVE,ANTHROPIC,GOOGLE}_API_KEY[_FILE]`, `ADJUTANT_CREDENTIAL_REF`, `ADJUTANT_AUTH_SHARE_DIR`, `ADJUTANT_TOOL_CREDENTIALS_DIR`, `ADJUTANT_SECRETS_DIR`, `OPENAI_API_KEY`, `ANTHROPIC_API_KEY`, `GOOGLE_API_KEY`, `GEMINI_API_KEY`, `GH_TOKEN`, `GITHUB_TOKEN` and any other `*_API_KEY[_FILE]`, `*_TOKEN[_FILE]` or `*_CREDENTIALS_FILE`), TLS settings (`ADJUTANT_TLS_*`, `ADJUTANT_*_TLS_*`), Git (`ADJUTANT_GIT_*`, `GIT_ASKPASS`, `GIT_SSH_COMMAND`, `GIT_SSL_*`, `GIT_CONFIG_*`), proxies (`ADJUTANT_PROXY_FILE` and any `*_PROXY`, `NO_PROXY` included), the WorkFort services (any `HIVE_*`, `FLOW_*`, `SHARKFIN_*`, `COMBINE_*`, `NEXUS_*`, `STARPORT_*`, `ALLOT_*`), hooks and outputs (`ADJUTANT_WEBHOOK_*`, `ADJUTANT_PROMPT_DONE_HOOK`), `ADJUTANT_LOCAL_MODE`, `ADJUTANT_OPENAI_PLAN_USAGE`, `ADJUTANT_AUTH_KEEPER*` and `ADJUTANT_REMOTE_DEVICES_FILE`. Blank values do not count. Only one `ADJUTANT_*_BASE_URL` may be set.
- **No other side effects:** the run skips the network settings, Flow holds, devices, the livez endpoint, the drain socket, the workspace Git sync and Git setup, Hive, Sharkfin, the usage log, the `prompt_done` hook and webhooks. It reads the prompt and the bootstrap file, sends the turn over vsock and prints the reply.
- Model downloads and tool execution do not use this transport.

```sh
ADJUTANT_OPENAI_BASE_URL=vsock://2:8080/v1 ADJUTANT_OPENAI_MODEL=<model> \
  ADJUTANT_MAX_OUTPUT_TOKENS=<cap> adjutant-native --prompt-file /run/eval/prompt.txt
```

### Kata inference fixture

`ghcr.io/work-fort/adjutant-kata-fixture` ([`Dockerfile.kata-fixture`](Dockerfile.kata-fixture), [`cmd/adjutant-kata-fixture`](cmd/adjutant-kata-fixture)) is the test-only workload of Nexus's trusted Kata inference fixture. It holds the `adjutant-native` binary of the same release, copied from its published image, a launcher and one benign prompt; the `adjutant-native` image holds no fixture code. Nexus hands a workload only `NEXUS_VSOCK_HOST_CID` and `NEXUS_VSOCK_INFERENCE_PORT`, which `adjutant-native` refuses. The launcher checks them (CID `2`; a plain decimal port from `1025` to `4294967294`) and starts `adjutant-native --prompt-file` with an environment built from scratch: nothing it was given itself is passed on.

Pin the image by the digest in the release notes, and one argument list per mode:

```sh
/usr/local/bin/adjutant-kata-fixture --mode allow --model <model> --max-output-tokens <cap> \
  --harness openai-loop --out /out/marker.json
```

| Flag | Value |
| --- | --- |
| `--mode` | `allow` (default), `off-route` or `cancel-stream` |
| `--model` | a model the grant allows |
| `--max-output-tokens` | positive integer; the host refuses one above the grant's cap |
| `--harness` | `openai-loop` for a `/v1/chat/completions` grant, `responses-loop` for `/v1/responses` |
| `--out` | the marker, a plain file name directly under `/out` that does not exist yet; optional (and never written) with `cancel-stream` |

- **`allow`:** one inference request (one turn, no retries) through `adjutant-native`. Passes when it exits `0` and the reply is exactly the expected word.
- **`off-route`:** one `POST /v1/embeddings`, which no grant can allow. Passes only on Nexus's explicit `403` `route not allowed`; a transport failure or any other refusal fails. That the upstream saw nothing is for the host's records to show.
- **`cancel-stream`:** opens one streaming request and reads it until the host cuts it. It never writes a marker and never exits `0`, because the guest cannot tell a revoked grant from any other lost connection: the host proves the cancellation. Pin a cap large enough for the stream to be open when the job is cancelled.

The marker is one line of JSON (mode, harness, model, cap, port, result), the same bytes for the same arguments and port. It is written in one step, only after validation; on a failure `/out` stays empty. `/out` must be a mounted directory that UID `1000` can write and search (it need not be readable, so mode `0733` works): this is checked before anything is sent. The marker always has mode `0644`.

Nexus discards stderr, so each kind of failure has its own exit code: `2` flags, environment, prompt or `/out` refused (nothing was sent), `3` `adjutant-native` failed, `4` unexpected reply, `5` no explicit route denial, `6` the stream was not established or ended by itself, `7` the established stream was cut (the expected end of `cancel-stream`), `8` the marker could not be written.

Build and check it locally with `mise run native:build`, `mise run native:build-kata-fixture` and `mise run check:kata-fixture adjutant-kata-fixture:local adjutant-native:local`.

## Background jobs (`adjutant bg`)

Lets the agent start a long command and be woken by its result, instead of blocking a turn or polling. There is no extra model tool: the agent calls the CLI from `bash`, and the CLI talks to the runner over its tool-only socket (`ADJUTANT_TOOLS_SOCKET`, `/run/adjutant-tools/tools.sock` when the runner dropped privileges; never the drain socket).

```sh
adjutant bg --name tests --timeout 45m -- go test -race ./...   # prints the job ID at once
adjutant bg -- 'make build && make smoke'                       # one argument = a bash command line
adjutant bg list
adjutant bg logs <id>       # end of the output, also while the job runs
adjutant bg cancel <id>     # kills the job; no message follows
```

Exit codes: `0` on success, `1` with a message on stderr when the runner is unreachable or refuses, `2` for usage errors. The `--` is required.

- **Process:** the runner owns it, so it outlives the bash call and the turn. It has the workspace and environment of the bash tool, and no stdin. On timeout, cancel and shutdown the whole process group is killed, and so is anything still running once the command itself ends.
- **Result:** when a job succeeds, fails or times out, the agent gets a notice with the job ID, name, exit status, duration, the start and end of the output (about 4 KiB) and the log path. An idle agent starts a turn; a busy one gets it after the current turn. Jobs that end in the meantime are reported together.
- **Not a user message:** the notice says so, output lines are prefixed with `| `, and it never counts as an urgent mention. Notices wait in `pending-jobs.json`, with the same guarantees as [messages](#graceful-drain-adjutant-drain).
- **Guard:** the bash guard also checks the command, but allows long `sleep`s and `until`/`while` loops that have an exit condition, because a job does not block the agent and always has a timeout. Endless loops (`while true`), `watch` and `sharkfin watch` stay blocked.
- **Files:** logs and the job list are in `ADJUTANT_STATE_DIR/jobs` (directory `0700`, files `0600`), private to the runner. `adjutant bg logs` asks the runner for the end of the log (at most 64 KiB, marked when cut); no `bg` answer or output shows a runner path. The last 20 ended jobs are kept.
- **Restart:** a drain does not wait for jobs and refuses new ones. Running jobs are listed in the [handoff](#handoff-note) turn and killed at shutdown. After the next boot the agent is told which jobs were interrupted; they are never started again automatically.
- **Workers:** works with `FLOW_WORK_ITEM_ID` set, also in [one-shot runs](#flow-work-items). Other `--prompt-file` runs have no tool socket.

## Reminders (`adjutant cron`)

Lets the agent set up its own wake-ups, repeating or one-time. Like `adjutant bg`, it is a CLI called from `bash`, not a model tool. `adjutant-acp` has the same command, see [`acp/README.md`](../acp/README.md#reminders-adjutant-cron).

```sh
adjutant cron add --name triage --every 1h -- 'Check the Flow board for stuck items.'   # prints the schedule ID at once
adjutant cron add --schedule '0 9 * * MON-FRI' -- 'Post the daily summary.'             # cron expression, always UTC
adjutant cron add --in 20m -- 'Check whether CI on #42 is green.'                       # once, then removed
adjutant cron add --at 2026-12-17T09:00:00Z -- 'Ask the lead about the release.'             # once, at an RFC 3339 time
adjutant cron list
adjutant cron rm <id>
```

Exit codes are those of `adjutant bg`. Exactly one of `--every`, `--schedule`, `--in` and `--at` is given. Expressions have five fields with `*`, lists, ranges, steps (`*/15`, `8-18/2`) and English month and day names. As in other crons, a day needs to match only one of day-of-month and day-of-week if both are restricted. `--every` counts from the moment the schedule was added.

- **Firing:** the runner owns the timer, so the agent handles messages as usual in between. An idle agent starts a turn with the saved prompt; a busy one gets it after the current turn.
- **Not a user message:** the notice says that it is the agent's own reminder, with the schedule ID, name and time. It never counts as an urgent mention. It waits in `pending-jobs.json` together with [background job](#background-jobs-adjutant-bg) notices.
- **No backlog:** a schedule has at most one undelivered reminder; firings in the meantime are skipped. Firings missed while the runner was down or drained become one reminder per schedule on the next boot (or after `--cancel`).
- **Persistence:** schedules are in `ADJUTANT_STATE_DIR/cron.json` (`0600`) and repeat until removed, across restarts and replacements that keep the state directory. Removing a schedule also withdraws its undelivered reminder.
- **One-time reminders:** `--in` and `--at` must be at least `1m` ahead (a usage error otherwise, exit code `2`). They fire once and then remove themselves, also when they fire as a missed firing on the next boot. `list` shows them as `once` with their time under `NEXT`; `rm` withdraws one before it fires. They count towards `ADJUTANT_CRON_MAX_SCHEDULES`; `ADJUTANT_CRON_MIN_INTERVAL` applies only to repeating schedules.
- **Limits:** see `ADJUTANT_CRON_*` above. They apply when a schedule is added; lowering them leaves existing schedules alone.

### Schedules in Flow (`FLOW_URL`)

With `FLOW_URL` set (and the runner not a one-shot worker), Flow keeps the schedules ([Work-Fort/Proto](https://github.com/Work-Fort/Proto) `workfort.flow.v1`, centralized heartbeat) instead of `cron.json`, and the runner runs no timer of its own:

- **CLI:** `adjutant cron` calls Flow directly, with the same flags, output and exit codes (`1` when Flow is unreachable or refuses): `add` is `POST /v1/schedules` (scheduled for the caller; `--in` is sent as `run_at`), `list` is `GET /v1/schedules?enabled=true` (one-time schedules that fired are hidden), and `rm` is `DELETE /v1/schedules/{id}`. Flow enforces the limits.
- **Wakes:** the runner keeps one outbound stream open, `GET /v1/agents/me/wakes/stream` (Server-Sent Events, no inbound port), and reconnects with backoff and `Last-Event-ID`. A wake with reason `schedule` (or `manual` with a prompt) is saved as a reminder in `pending-jobs.json` before it is acknowledged (`POST /v1/wakes/{wake_id}/ack`), is delivered between turns like the reminders above, and is never queued twice for the same wake. A `mention` wake is only acknowledged: Sharkfin's watch delivers the message itself.
- **Drain:** while the runner drains or is drained it reads and acknowledges no wakes, so Flow keeps them for the replacement; after `--cancel` it follows them again.
- **Authentication:** the client certificate `FLOW_CLIENT_CERT`, `FLOW_CLIENT_KEY` and CA `FLOW_CA_CERT` (falling back to `ADJUTANT_TLS_CERT`, `ADJUTANT_TLS_KEY`, `ADJUTANT_TLS_CA`; the CA is added to the system roots, TLS 1.3), and optionally a bearer token from `FLOW_TOKEN`, or from the file named by `FLOW_TOKEN_FILE` or `FLOW_CREDENTIALS_FILE` (the raw token or JSON `{"token": ...}`).
- **Old local schedules:** a non-empty `cron.json` is logged once at boot and does not fire; add those schedules again with `adjutant cron add`.

`adjutant version` (or `adjutant-native --version`) prints the runner's release, the same string as `adjutant_version` in [Sharkfin](#agent-metadata-in-sharkfin).

## Built-in guides (`adjutant skills`)

Short guides for the agent itself, as in `sharkfin`, `hive`, `combine` and `flow`:

```sh
adjutant skills list          # one line per guide: name, tab, description
adjutant skills show <name>   # the guide as Markdown
```

| Guide | About |
|---|---|
| `adjutant-background-jobs` | [`adjutant bg`](#background-jobs-adjutant-bg) |
| `adjutant-flow-worker` | Working as a [one-shot Flow worker](#flow-work-items) |
| `adjutant-runtime` | Messages, restarts, `adjutant drain`, profile changes, `adjutant check` and the environment |
| `adjutant-schedules` | [`adjutant cron`](#reminders-adjutant-cron) |
| `adjutant-web-search` | [`websearch`](#web-search-websearch) |

They are part of the binary and need no configuration, network or running runner, so they also work in one-shot workers. Exit codes: `0` done, `1` unknown guide, `2` usage error. The guides are the same as in [`adjutant-acp`](../acp/README.md#built-in-guides-adjutant-skills) except where the runners differ, plus `adjutant-background-jobs`. The files are in `internal/skills`; tests check that the commands and flags in them exist and that both copies stay the same.

## Web search (`websearch`)

The standard web search tool for agents (wi_821aa583). `websearch` (a link to the runner; `adjutant websearch` is the same) prints one JSON object whatever provider answers, and the same in [`adjutant-acp`](../acp/README.md#web-search-websearch):

```sh
websearch --count 5 --freshness pw --site go.dev 'net/http timeouts'
# {"query":"net/http timeouts","provider":"brave","results":[{"rank":1,"title":"…","url":"https://…","snippet":"…","provider":"brave"}]}
websearch --providers   # {"providers":[{"name":"brave","default":true,"ready":true}]}
```

When nothing is found `results` is left out (`{"query":"…","provider":"brave"}`), so read it with `jq '.results[]?'`. On failure it prints `{"query","provider","error":{"code","message"}}` and exits `1` provider error, `2` usage error, `77` key missing or rejected, `79` unreachable, `80` rate limit or quota, `81` provider tool missing, `82` timeout (the codes of [`--check`](#provider-test---check)). The output is the Proto type `workfort.adjutant.v1.WebSearchResponse` (`--providers`: `WebSearchProviders`), written with Proto's `wire` helpers.

**Brave** (default, the only provider so far) runs Brave's own CLI [`bx`](https://github.com/brave/brave-search-cli) (MPL-2.0), pinned to v1.8.0 with checksums in the image (`BX_*` build args). Tested on that release: it reads `api_key` from the file given with `--config`, sends exactly one request per call (no retries, also not on `429`), never prints the key, and exits `2` before any request when the key is missing. It runs with stdin closed and without `BRAVE_SEARCH_*` variables, so the key comes only from a file and requests go only to Brave. `websearch` checks the key file before it starts `bx`, so `bx` never asks for a key. `bx`'s own messages are never passed on: they suggest `bx config show-key`, which prints the key. Results come from `bx web` (title, URL and description, with tags removed).

The key file is mounted read-only and readable by the agent user (UID 1000), because `websearch` runs as the agent. Where it is, and its format, depend on whether the runner has Hive (`HIVE_URL`):

- **With Hive** the key comes only from the agent's Hive tool binding (Proto `workfort.hive.v1.ToolBinding`, Hive v0.100.0+) for the tool `web-search.brave`. The runner reads the bindings from the provisioning response (`tool_bindings`) at session start and from `GET /v1/agents/me/tool-bindings` when it reloads the profile (a failed refresh keeps the bindings it had), and hands them to the agent's tools as `ADJUTANT_TOOL_BINDINGS_JSON` (the ProtoJSON of a `ListToolBindingsResponse`) with `ADJUTANT_TOOL_CREDENTIALS_DIR` (the runner's `ADJUTANT_AUTH_SHARE_DIR`, default `/run/workfort-auth`). A change from a reload reaches the next bash command; background jobs keep the environment they started with. A binding's `credential_source` must be of kind `file`. Its `ref` is a bare folder name (Hive's `credential_ref` pattern, `^[a-z0-9][a-z0-9._-]*$`) on the read-only auth share, and the key is the plain text in `<share>/<ref>/api-key`, the same as a model `credential_ref` (decision 0062). For example, `ref: "brave-search"` is `/run/workfort-auth/brave-search/api-key`. `websearch` writes the key into a private temporary `bx` config (folder `0700`, file `0600`), passes it with `--config`, and removes it after the search. It fails closed: no binding, an unknown kind, a `ref` that isn't a bare name (or contains `..`), or a missing, empty or multi-line key file all exit `77` (`key_missing`) before any request. The fixed paths below are not used.
- **Without Hive** (single host) the key file is a JSON object `{"api_key": "…"}`, and the first of these files that exists is used:
  1. `$XDG_CONFIG_HOME/brave-search/config.json`, else `~/.config/brave-search/config.json` (`bx`'s own place; `/home/agent/.config/…` in the images)
  2. `/run/workfort-auth/brave-search/config.json`: a Brave Search tool account mounted like the other logins

Each search that reaches the provider writes one usage line on stderr, for usage accounting (Allot keys tool usage on the Hive tool account, wi_da5cff1e). It counts invocations, not API requests, and holds no query, result or key; `tool_account_id` is `none` without Hive:

```
websearch: usage provider=brave tool=web-search.brave tool_account_id=tac_0123456789abcdef scope=invocation outcome=ok results=5
```

Never put the key in an environment variable, a compose file or a flag.

## Graceful drain (`adjutant drain`)

Lets a rolling update replace the runner without interrupting a turn. The command is the same in every image (`adjutant` links to `adjutant-native`), talks to the running runner over a `0600` unix socket, and returns immediately. The drain itself lives in the runner.

```sh
adjutant drain            # finish the current turn, start no new ones
adjutant drain --status   # prints exactly one word: running, draining or drained
adjutant drain --cancel   # return to normal work
```

Exit codes: `0` with the state on stdout; `1` with a message on stderr when the runner is unreachable or refuses; `2` for usage errors. The runner answers from early in its boot, so `running` does not mean that the agent has started: use `ready` below for that.

`--json` prints an object instead, for example `{"state":"running","since":"...","profile_revision":7,"ready":true,"healthy":true,"auth_refs":["claude"]}` (the Proto type `workfort.adjutant.v1.DrainStatus`, written with Proto's `wire` helpers, which leave out empty lists and strings):

- `profile_revision`: the [Hive profile](#hive-profile) revision this process runs on (applied at boot or between turns); `0` when there is no profile and the environment is used.
- `ready`: `true` once the runner can take turns with that configuration. A model that the provider refuses only shows in the first turn.
- `error`: only while the runner cannot start on its configuration: a short reason without secrets. `ready` is then `false`. The runner also answers, and can be drained, in this state. While it is still starting, `ready` is `false` and there is no `error`.
- `healthy`: always present. Whether the agent gets work done. It is only reported and changes nothing in the runner, and `ready` and `error` do not depend on it. It becomes `false` while `ready` is `false`, after a sign-in failure, and after 3 failed prompts in a row. After a failed start it is `true` again as soon as the runner is ready. After failed prompts only a completed turn makes it `true`.

When `healthy` is `false`:

- `unhealthy_reason`:

  | Value | Meaning |
  | --- | --- |
  | `starting` | No start of the agent has succeeded or failed yet |
  | `start_failed` | The runner cannot start on its configuration |
  | `sign_in` | The provider refused the credentials |
  | `provider_limit` | Rate limit, used-up quota or credit, or overload |
  | `prompt_failed` | Prompts fail for any other reason, including timeouts |
  | `watch_stalled` | The runner's `sharkfin watch` loop has failed for 1 minute in a row (cannot connect, refused, exits at once), so no Sharkfin messages reach the agent. Cleared once a watch runs for 1 minute without failing or returns messages. Also reported at once when `sharkfin-watch.state` cannot be saved (such as on a full disk or quota); messages still arrive once each, and it clears when the file is saved again |
  | `cron_failed` | [Schedules](#reminders-adjutant-cron) do not reach the agent: the saved schedules could not be loaded or saved (a firing may repeat after a restart), or the schedule timer has not run for 3 minutes. With `FLOW_URL`: the Flow wake stream has been down for 2 minutes, or a wake could not be saved. Cleared once that is over |

- `unhealthy_since`: when it became unhealthy. Further failures do not move it.

  `watch_stalled` and `cron_failed` are runner conditions outside the agent session: they are reported only while the agent is otherwise healthy (the agent's own reasons come first, then `watch_stalled`, then `cron_failed`), a completed turn does not clear them, and they change nothing in the runner. Ephemeral Flow workers have neither the watch loop nor schedules, so they never report them.
- `unhealthy_detail`: the latest failure in short, without secrets. Missing for `starting`.
- `auth_refs` and `secret_refs`: sorted; a missing key means none are mounted. The names (never the contents) of the credential refs mounted right now, rescanned on every request, readable by the runner (`999`) or by the tool user (`1000`): `auth_refs` are folders under `ADJUTANT_AUTH_SHARE_DIR` with at least one readable non-empty file (dotfiles such as `.credentials.json` count), `secret_refs` are readable non-empty files under `ADJUTANT_SECRETS_DIR`. Symlinks are followed; names outside `^[a-z0-9][a-z0-9._-]*$` are left out. Hive uses them to check a `credential_ref` before it assigns a profile (Hive v0.106.1 or later; an older Hive takes a missing list as not reported and skips the check).
- `background_tasks` and `background_task_count`: the background tasks running right now, a list of `{"type","name"}` (`type` is always `job`, `name` is the job's name or, without one, its ID (never its command); names on one line, cut to 200 characters; no output paths and no command lines). The list has at most 20 entries and `background_task_count` the full number. Read `background_task_count` first: `0` means none run (`background_tasks` is then left out), and a missing count means the runner cannot tell, never read it as none. The running background jobs of `adjutant bg`; the count is missing before the runner can start jobs, and from an older runner. **`drained` does not cover background tasks:** a drain waits for the agent's own turn, not for them, and the replacement ends them. There is no option to wait for them, since the agent would be unreachable meanwhile and a task's end often starts a new turn with new tasks. Check `adjutant drain --status --json` **before** draining, and come back later if any run.

The reason and detail are those of the latest failure. Retries of one request (`ADJUTANT_LLM_MAX_RETRIES`) count once. Turns cut off by a shutdown do not count, and neither does a failed handoff turn. A plain HTTP 403 is `prompt_failed`, because some gateways use it for moderated prompts.

- **Current turn:** always finishes, including its `prompt_done` hook. An urgent human `@mention` is not injected into it.
- **Drained:** the runner stays up but idle and keeps its Sharkfin role handle. It does not exit, because a restart policy of `always` would boot the old image.
- **During boot,** while it waits for Hive or for `git clone`, there is no turn to finish, so a drain completes at once. The boot pauses before its next step and goes on after `--cancel`. If a step fails meanwhile, the runner exits only after the drain has ended.
- **Not stopped in time:** after `ADJUTANT_DRAIN_IDLE_TIMEOUT` the runner cancels the drain and resumes work.
- **`SIGTERM`/`SIGINT`:** still stop the runner immediately, cutting off an active turn. While drained it exits `0` within seconds.
- **Workers:** With `FLOW_WORK_ITEM_ID` set, every form of the command is refused. Other one-shot `--prompt-file` runs have no control socket.

**No lost messages.** `sharkfin watch` moves its cursor past a message before printing it, so Sharkfin never delivers it twice. The runner therefore writes every received message to `pending-messages.json` (and `pending-steers.json` for urgent messages waiting to be injected) in `ADJUTANT_STATE_DIR` as it arrives (atomically, mode `0600`), draining or not. It is removed once the model has answered a request containing it. Anything left is delivered on the next boot or after `--cancel`, and `drained` is only reported once it is on disk.

**Interrupted by the sign-in or a provider limit.** When a turn fails with the [reason](#graceful-drain-adjutant-drain) `sign_in` or `provider_limit`, the runner keeps its messages and tries again by itself until it works. No other failure is retried like this.

- **Waits:** 30 seconds, doubling up to 5 minutes, until a turn completes. There is no limit on tries. If the provider asks for a longer wait (`Retry-After` or `RetryInfo`), the runner follows it up to those 5 minutes.
- **Newer messages** wait for the next try and come after the kept ones in the same prompt. They neither start it early nor reset the wait, also when they are urgent.
- **The agent is told** that this is a retry and what interrupted the earlier turn, and to check what was done before it repeats anything, above all approvals, merges and posts.
- **Restart:** the messages are in `retry-messages.json` in `ADJUTANT_STATE_DIR` from the first failure until a retry ends, so a restart during a wait or a retry loses nothing. The next boot tries at once. The restart may change the account, model or harness, and also switch between the `acp` and `native` runners if they share the state directory.
- **Drain:** waiting is not a turn. A drain completes at once, without a [handoff](#handoff-note) turn, which would fail too. `--cancel` goes back to waiting.
- **Status:** each try counts as a prompt for `healthy`, and one that completes makes it `true`. Sharkfin shows `idle` during the wait.
- **[Handoff note](#handoff-note):** a resume turn interrupted this way is retried too, and does not count as one of the note's 3 attempts.
- **Conversation:** what the model has seen stays there and is not repeated; the retry only refers to it. What it has not seen is sent again, and failed tries leave nothing behind. After a restart everything is sent again.
- **Quota notice:** posted once per outage to the channel of the latest message, not for every try, and at most once per channel every 15 minutes.
- **Ephemeral Flow workers** keep nothing.

## Liveness endpoint (`/livez`)

With `ADJUTANT_HEALTH_ADDR` set, for example to `:17990`, the runner answers `GET` and `HEAD /livez` over plain HTTP. It fails **only when a restart could help**, so a supervisor such as Nexus can restart the VM on it. For why an agent gets no work done, use `healthy` in [`adjutant drain --status --json`](#graceful-drain-adjutant-drain).

| Status | Body | When |
| --- | --- | --- |
| `503` | `start_failed` | The runner could not start on its [Hive profile](#hive-profile) for 5 minutes. It retries by itself after growing delays of at most 30 seconds |
| `503` | `stuck` | The main loop has made no progress for 85 minutes by default, see below |
| `200` | `ok` | Everything else, including `starting`, `sign_in`, `provider_limit`, `prompt_failed`, a long turn, draining and drained |

- **During boot:** it listens from process start and answers `200` while the runner waits for Hive or for sign-in files. With a Hive profile that means a missing or empty `credential_ref` file; `adjutant drain --status --json` shows this as `start_failed` too.
- **Drain:** attempts to start the agent pause during a drain, so the 5 minutes begin again when it is cancelled. A last turn that is stuck is still reported, because that drain would never finish.
- **Access:** there is no authentication, so the body is only ever one of these words. `:17990` listens on all interfaces, which a check from the VM host needs. Do not expose the port any further.
- **Address not usable:** logged once; the runner works without the endpoint.
- **Not served:** by Flow workers and other one-shot `--prompt-file` runs.

**When the loop counts as stuck.** A turn has no time limit of its own, but each of its steps has. Progress is recorded before and after each step. A step is a model request with its retries (`ADJUTANT_LLM_MAX_RETRIES` + 1 attempts of at most 10 minutes, each with a wait of at most `ADJUTANT_LLM_RETRY_MAX_DELAY`, so 55 minutes by default), a tool call (`ADJUTANT_BASH_TIMEOUT`) or the `prompt_done` hook (`ADJUTANT_PROMPT_DONE_TIMEOUT`). The limit is the longest of these plus 30 minutes. The time limits run on the clock, so they end a step on time however slow the VM is. What is left between them (saving files, starting processes, reading answers) normally takes seconds, and 30 minutes leaves room for builds that take most of the CPU and memory for a long time. Raising one of the settings raises the limit with it. Waiting for messages, or drained for a stop, is never stuck. The check starts with the main loop, so a long `git clone` at boot does not count.

An answer comes from memory: it runs no command, calls no service and takes no lock, so it does not depend on what the agent is doing.

## Handoff note

With `HIVE_URL` set and a Hive that supports it, a drain also carries the agent's work over the restart. The note lives in Hive (`/v1/agents/me/handoff`). Its content is never logged.

**On drain**, between the last turn and `drained`:

1. The runner removes any used note from Hive and fetches the current `shutdown_handoff_prompt`, or uses a short built-in prompt.
2. The agent gets one turn (`ADJUTANT_HANDOFF_TIMEOUT`, with `prompt_done` as usual) to save its note with `hive handoff set --content-file -`.
3. The runner checks that the note arrived. If not, it saves a summary of the conversation, made like a compaction summary (at most 1 minute).

A failure is logged and never keeps the runner from reaching `drained`. The turn is skipped when the model has not answered anything since boot, while an [interrupted turn](#graceful-drain-adjutant-drain) waits for its retry, or when the last note has not been resumed yet. If the drain is cancelled or times out, the note is removed again, and cancelling also stops a handoff turn in progress.

**On boot**, a note is put in the system prompt under "Handoff Note", marked as the agent's own notes, and a resume turn starts without waiting for a message. Saved messages follow in the next turn.

- **Success:** the note is deleted from Hive and left out of later prompts.
- **Failure:** the note is kept, and the next turn or boot tries again. `handoff-resume.json` in `ADJUTANT_STATE_DIR` counts the attempts; after 3 the note is ignored, but it stays in Hive until the next handoff.

An older Hive without these endpoints is logged once and the runner restarts without a note. Ephemeral Flow workers and one-shot `--prompt-file` runs never use handoff notes.

## Pause and emergency stop from Hive

With `HIVE_URL` set, the runner follows the pause state of its agent in Hive (the Fort's, the team's and its own, combined by Hive): `agent_pause` of the provisioning at boot, then the long poll `GET /v1/agents/me/pause/watch?after_revision=<n>` (`workfort.hive.v1.AgentPauseState`). It needs no Flow: persistent agents and Flow workers do this with or without `FLOW_URL` and `FLOW_HOLD_TARGET`. There is nothing to configure.

| State in Hive | What the runner does |
|---|---|
| Paused, `AGENT_PAUSE_MODE_AFTER_TURN` | The running turn finishes, with its tools. No other turn starts. Background jobs keep running. |
| Paused, `AGENT_PAUSE_MODE_IMMEDIATE` (emergency stop) | At once cancels the running turn with its model request, and kills every tool process and background job with all their children. No other turn starts. |
| Running | Turns start again. |

- **While paused:** messages, reminders and wakes are kept, `/livez` stays up, and a worker's hand-in is refused. A runner that boots while its agent is paused opens no session and starts no turn.
- **After an emergency stop:** the cancelled turn is not resumed or retried. The conversation goes on with the next message. A worker starts again on its work item and is told that it was stopped. Its time limit goes on during a pause.
- **A stop that the runner missed:** each turn notes the revision at which it started. When `last_stop_revision` is newer, the turn is cancelled even if the agent was resumed before the runner saw the stop.
- **Flow holds** are separate: turns start only when neither a Flow hold nor a pause is in force, and ending one does not end the other.
- **Hive is away:** the runner keeps the last state and tries again after 1 to 45 seconds. A paused agent stays paused, also over a restart (`hive-pause.json` in the state directory). With a Hive that has no pauses (`404`) the runner works as before.
- **Safety:** the requests use the runner's Hive token and TLS settings, and redirects are refused.

**Shared host.** `pkg/sharedhost` takes the gate of each session from `Options.Gate`. While it is closed no session wakes, starts a turn or falls asleep, and events are stored. An after-turn pause lets the running turn finish and commit its events. An emergency stop cancels it and drops its events: as in the standalone runner, the turn is not resumed or retried. Events that arrived during the pause go into a new turn after the resume. Hive counts revisions per Fort, so agents of different Forts need gates of their own unless one source pauses them all.

**No local disk in Cloud mode.** A stateless shared host must write nothing to the host's disk. `FilePendingStore`, `FileHandoffStore`, `FileCursorStore` and `hold.NewStore` (`NewFileGateStore` in `pkg/sharedhost`) are for local, self-hosted use only. In Cloud mode inject other `PendingStore`, `HandoffStore` and `CursorStore` implementations, and create each `hold.Gate` without a `Store`. `MemPendingStore`, `MemHandoffStore` and `MemCursorStore` keep everything in memory, so a restart loses it: durable Cloud state needs stores backed by a database or by Hive. `TestCloudModeZeroHostDisk`, `TestSharedHostCodeQuestion` and `TestSharedHostPackagesWriteNoDisk` guard this.

## Shared host (`adjutant-sharedhost`)

`adjutant-sharedhost` runs many agents, also of different Forts, in one process without a shell. An agent is in memory only while it has work: a Sharkfin message wakes it, and after `sleep_after` without one it writes a handoff note and is evicted. It has no `bash`, `view_image` or other local file tool, and no setting adds one. Its tools are the ones that its configuration grants: `combine` gives `repo_resolve_revision`, `repo_list_tree`, `repo_read_file` and `repo_search` (which needs a Combine with the revision search endpoint), and `compute` gives `run_compute`. There is no tool that posts to Sharkfin yet, and the text of a reply is not posted either.

```sh
adjutant-sharedhost -config /etc/adjutant/sharedhost.json          # state in memory, nothing is written to disk
adjutant-sharedhost -config … -state-dir /var/lib/adjutant-shared  # state survives a restart
adjutant-sharedhost -config … -check                               # check the configuration and exit
```

`ADJUTANT_SHAREDHOST_CONFIG` and `ADJUTANT_SHAREDHOST_STATE_DIR` are the defaults of the two flags.

```json
{
  "settings": {"ADJUTANT_PROVIDER": "anthropic", "ADJUTANT_NATIVE_API_KEY_FILE": "/run/secrets/model-key"},
  "paused": {"fort-b": "after_turn"},
  "agents": [
    {
      "fort_id": "fort-a",
      "agent_id": "agent-1",
      "system_prompt_file": "/etc/adjutant/agent-1.md",
      "settings": {"ADJUTANT_NATIVE_MODEL": "claude-opus-5-6"},
      "sleep_after": "10m",
      "sharkfin": {"url": "https://sharkfin.example", "token_file": "/run/secrets/agent-1"},
      "combine": {"url": "https://combine.example", "token_file": "/run/secrets/agent-1"},
      "compute": {"url": "https://nexus.example", "token_file": "/run/secrets/agent-1"}
    }
  ]
}
```

- **Settings** are the model and limit variables of `adjutant-native` above. Those of the agent come first, then those for all agents, then the environment.
- **Services** take `url`, `token_file` (read again for every request or connection) and `cert_file`, `key_file` and `ca_file`. With `"hosted": true`, `compute.url` is a submission endpoint rather than the base URL of a Nexus.
- **`SIGHUP`** reads the file again; a file with an error is refused, and the old one stays in force. Agents that did not change are not disturbed. Prompts and tools change before the next tool call or turn, `settings` and `sleep_after` at the next wake. An agent whose `combine` was taken away or changed loses its conversation and handoff note, which may hold what it read. An agent that was removed stops: nothing more is sent for it.
- **`paused`** pauses all agents of a Fort: `after_turn` lets a running turn finish, `immediate` cancels it and drops its messages. Hive's pauses are not followed.
- **When it stops**, messages without a completed turn stay pending, but only in a state directory. An agent that is awake loses its conversation: it writes no handoff note then.

`mise run native:build-sharedhost` builds an image that has only this binary and the CA certificates. It runs with `--read-only` and no capabilities. Releases do not publish it.

**As a Go package.** [`pkg/sharedhost`](pkg/sharedhost) is the same runtime for other programs, with their own stores, authorization and tools. In `Authorization.Tools` a refresher can give a running session other tools; call `Host.InvalidateAuthorization` to have that happen at the next tool call.

## Sleep when idle

`ADJUTANT_SLEEP_AFTER`, or `settings.sleep_after` of the Hive profile (a duration such as `"30m"`, or a number of minutes; `0` turns it off; it wins over the variable, and a value that cannot be read is logged and ignored, never a profile error), lets a persistent runner go to sleep by itself when it has nothing to do. Off by default. One-shot workers never sleep.

**When it may sleep.** Only with `FLOW_URL` set (Flow keeps the [schedules](#schedules-in-flow-flow_url) and wakes the agent) and when Hive's provisioning says that it keeps a wake spec for the agent (`"wakeable": true`, at the top level or in `agent`). A Hive that does not say so means no. Otherwise the runner never sleeps and logs that once: `sleep: sleep_after is 30m, but the runner never sleeps: <reason>`.

**Idle** means: no turn runs, nothing is queued (messages, reminders and Flow wakes, a self-started turn, a retry), no background task runs (`adjutant bg`), the runner does not wait for a sign-in and its agent has started, no urgent mention waits to be steered into a turn, no drain is in progress, and no Flow hold or [pause](#pause-and-emergency-stop-from-hive) closed admission. Anything else resets the idle time. The runner logs one line when the idle time starts counting (`sleep: idle; the runner goes to sleep at <time> if nothing happens until then`).

**Going to sleep.** After `sleep_after` of idle time it drains exactly as [`adjutant drain`](#graceful-drain-adjutant-drain) does, with the [handoff note](#handoff-note), and once drained:

1. logs `sleep: going to sleep after N minutes idle; exiting with code 75`,
2. sends `agent.state_changed` with `state` `stopped` and `reason` `sleep`,
3. reports its turn state as idle in Sharkfin, as at any stop,
4. exits with code `75`, so that its VM stops with its drives attached (`restart_policy: none`). Flow and Hive start it again on the next mention, schedule or wake, and the note carries its work over.

`adjutant drain --status` reports the sleep drain as any other (`draining`, then `drained`). During the sleep drain Flow wakes are still read: a message or a wake that arrives then cancels the sleep, and the runner carries on (log: `sleep: a message or wake arrived during the sleep drain; not going to sleep`), as after `adjutant drain --cancel`. Once it is drained, wakes stay in Flow again for the next start. `adjutant drain --cancel` cancels a sleep drain too.

### Exit codes of a persistent runner

| Exit code | Meaning |
|---|---|
| `0` | Stopped by `SIGTERM`/`SIGINT` (a VM stop, a rolling update) |
| `1`, `2` | It could not boot: a configuration error, or the Hive agent record is for another runtime (the log says which) |
| `75` | It [went to sleep](#sleep-when-idle) after its idle time; not a failure. A wake starts it again |

## Recent messages after a restart

The first turn after boot starts with a short list of earlier Sharkfin messages, so that the agent knows which conversations it was in. With a [handoff note](#handoff-note) it is added to the resume turn. Without one, for example after a crash, it waits for the first message, job result or reminder: the list never starts a turn.

Each line has the message's `#channel#seq`, sender, timestamp and first 120 characters, never the full text. The list says that these are not new requests, and ends with the `sharkfin history` command for reading more. It goes in the user message, not in the system prompt.

- **Which messages:** the agent's own, and those that mention it or a role handle it holds, from the channels in `sharkfin watch list` except those at level `none`. All direct messages count, too. The last 200 messages of each channel are searched. There is no maximum age. Messages from service accounts, such as CI and release notices, are left out.
- **Limits:** the newest `ADJUTANT_RECENT_MESSAGES_MAX` messages that fit in `ADJUTANT_RECENT_MESSAGES_MAX_BYTES`, oldest first.
- **New messages are not listed:** neither those saved for a turn nor those Sharkfin has yet to deliver. The runner recognises the latter by the cursor in `sharkfin-watch.state`. Reading the history moves no cursor.
- **Direct messages and channels that are not watched:** Sharkfin also delivers direct messages, and mentions from public channels the agent does not watch. `sharkfin watch list` shows neither, so the runner finds them by replaying what Sharkfin delivered in the last 1000 message IDs (of all channels together) up to the cursor, with `sharkfin watch --once --no-state --since <id>`. This takes at most 2.5 seconds, changes no cursor and takes no messages away from the agent. Conversations that had no delivery in that range are left out, as are all of these without a saved cursor. This relies on the behaviour of `sharkfin` v0.67.1.
- **Failures:** all calls together may take 5 seconds. Channels that fail are left out and logged, without message contents. If the replay fails, that is logged too, and the watched channels are still listed. In every case the runner starts as usual.

Ephemeral Flow workers and one-shot `--prompt-file` runs get no list. The runner does not save the list or the conversation.

## Turn state in Sharkfin

The runner reports `working` when a turn starts and `idle` when it ends, with `sharkfin set-state`, so that `sharkfin who` shows which agents are busy.

- **Turns:** messages, background job results, reminders, resume and handoff turns. However a turn ends (error, timeout, cancel, quota stop), `idle` follows. It is reported 1 second later and skipped if another turn starts by then.
- **Boot and shutdown:** `idle` is reported at boot, which also corrects a `working` left by a crash, and once more at shutdown if needed (at most 2 seconds). A runner that cannot start on its [Hive profile](#hive-profile) is `idle`.
- **Best effort:** turns never wait for a report. One background sender makes the calls (at most 10 seconds each), one at a time and always for the latest state, so a late `working` cannot follow an `idle`. A failure is logged once and retried after 30 seconds, then up to every 5 minutes. A CLI or server without this feature is logged once and not tried again until the next start.
- **Repeated `working`:** Sharkfin (checked with v0.67.1) forgets the state when the last connection of an identity closes, and `sharkfin watch --once` closes its connection after every burst. The runner therefore repeats `working` 1 second after each watch restart during a turn. If the connection drops inside a running `sharkfin watch`, the state can be missing until the next message or turn.
- **Ephemeral Flow workers:** report `working --work-item <id>`, never `idle`. Other `--prompt-file` runs report nothing. All workers of a project use the same Sharkfin identity (`<project>-dev`), so the `idle` of one would hide that another is working. With several workers, the work item shown is that of the last one to report. Sharkfin (checked with v0.68.1) shows no state for an identity without a connection, and one-shot workers have none, so `sharkfin who` does not show their reports. Use `flow workers list` for them.

## Agent metadata in Sharkfin

The runner publishes what it really runs on with `sharkfin metadata set`, so that Sharkfin can show it for the agent and on each message.

| Key | Value |
|---|---|
| `runtime` | `adjutant-native` |
| `harness` | `openai-loop`, `responses-loop` or `anthropic-loop` |
| `harness_version` | Never set: the loop is part of the runner |
| `model` | Model sent to the provider, from the Hive profile, `ADJUTANT_OPENAI_MODEL` or the Hive agent record |
| `requested_model` | Model selected for the native request |
| `resolved_model` | Unset: the native request target is not confirmation from the provider |
| `provider` | `openai-compatible`, `openai-chatgpt`, `google`, `anthropic` or `xai` |
| `adjutant_version` | Release of the image, or the commit of a local build |
| `account` | Hive account name in use (such as `claude-work`): the account of the [Hive profile](#hive-profile), or of a worker's dispatch profile, which replaces the Hive one; without one the profile's `allot_account`, then an inherited `ALLOT_ACCOUNT`. A profile reload updates it before the next turn. Only a plain name is published, never a credential, token or email; removed while unknown |
| `profile_revision` | Revision of the applied Hive profile, as a decimal string (`"13"`); left out for a dispatch profile, which has none, and while unknown (never `""` or `"0"`) |
| `hold_target` | Flow hold target of this run, copied from `FLOW_HOLD_TARGET` (read once at startup; Flow sets `worker:wkr_<item>` for workers, the launcher `agent:<Hive agent ID>` for persistent agents). Only `^(agent\|worker):[A-Za-z0-9._-]{1,128}$` is published, unchanged and never shortened; the runner never builds one and never sends an attempt, VM or spawn ID. Removed (null in presence, left out of the snapshot) when missing or invalid. Sharkfin must accept the key |
| `label` | `<harness> · <model>` |

- **When:** at boot and after an applied profile change.
- **Unknown values are removed,** so an old model is never shown as current. While the [Hive profile](#hive-profile) cannot be used, only `runtime` and `adjutant_version` are set. A stopped runner leaves its last values.
- **Best effort:** a call can hold up the start or a turn for about 2 seconds at most, because Sharkfin copies the values onto each message as it is sent. A failure is logged once and tried again before the next turn. A CLI or server without this feature (older than v0.63.0) is logged once and not called again until the next start.
- **Limits:** Sharkfin allows 128 bytes per value and 1 KB in total. Longer values are shortened and end in `…`.
- **Private:** endpoints, host names, credentials and `credential_ref` are never published; only the Hive account name is. Sharkfin must accept the `account` key (older servers refuse unknown keys). A value that contains a URL is left out.
- **Sender snapshot:** every agent gets `SHARKFIN_SENDER_METADATA_FILE` (in `ADJUTANT_STATE_DIR`), which the Sharkfin CLI reads on each send, ask and card answer: workers share their Sharkfin identity, and Sharkfin does not copy presence into a message's `account`. The runner writes the snapshot of the current session before each turn and rewrites it on a profile reload or session restart, so each message keeps the account it was generated with. Workers do not publish shared presence. Unknown keys are omitted from the snapshot; a missing file means no account, never one from presence.

## Post-turn `prompt_done` hook

After every turn (success, redirect/cancel, idle or prompt timeout, error — and on `SIGTERM` shutdown mid-turn, so ephemeral workers still flush final usage) the runner synchronously runs the resolved `ADJUTANT_PROMPT_DONE_HOOK`, intended for `allot-push` (`KazW/allot` Slice 5, staged by `tools-updater` with `TOOLS_ENABLED=...,allot-push`).

- **Strictly fail-open:** a missing binary, non-zero exit, or timeout only logs a one-line warning; the turn and runner are never failed.
- **Bounded:** runs in its own process group with `cwd=ADJUTANT_WORKSPACE`, detached from shutdown cancellation but capped by `ADJUTANT_PROMPT_DONE_TIMEOUT`.
- **Environment:** inherits the runner environment (so `ALLOT_*`, `ADJUTANT_TLS_*`, `FLOW_*` pass through) minus direct secret variables (`ANTHROPIC_API_KEY`, `ANTHROPIC_AUTH_TOKEN`, `ADJUTANT_NATIVE_API_KEY`, `ADJUTANT_OPENAI_API_KEY`, `ADJUTANT_ANTHROPIC_API_KEY`, `OPENAI_API_KEY`, `ADJUTANT_XAI_API_KEY`, `XAI_API_KEY`, `HIVE_TOKEN`, `CLAUDE_CODE_OAUTH_TOKEN`, `GH_TOKEN`, `GITHUB_TOKEN`); use file-based credentials such as `ALLOT_TOKEN_FILE` or mTLS cert/key paths. Account attribution must come from an explicit non-secret `ALLOT_ACCOUNT`. The runner sets:
  - `ADJUTANT_HOOK_EVENT=prompt_done`, `ADJUTANT_RUNTIME=openai`, `ADJUTANT_AGENT_NAME`, `ADJUTANT_STATE_DIR`, `ADJUTANT_WORKSPACE`
  - `ADJUTANT_STATE_DIR` is the state directory of the tool user, which the hook runs as: after a root start the directory the runner was started with (`/state`), never the runner's private `/var/lib/adjutant/state` ([privilege drop](#privilege-drop-at-startup)). The [token usage](#token-usage-log) and plan limit logs are in it
  - `ADJUTANT_AGENT_NAME` is the agent slug/identity, never the Hive display name: an explicit `ADJUTANT_AGENT_NAME`, else the Hive agent ID, else `adjutant-native`. `ADJUTANT_AGENT_DISPLAY_NAME` carries the Hive display name (such as `ShowRunner Lead`) when Hive provides one and is left out otherwise. `ADJUTANT_AGENT_ID` is Hive's stable agent ID, whatever `ADJUTANT_AGENT_NAME` is set to; it is left out when Hive has not provided one (standalone), never replaced by a name. All three follow provisioning refreshes, and inherited values of these names are never passed through
  - `FLOW_WORKER_RUN_ID`, `FLOW_TEAM_ID` and `FLOW_PROJECT_ID`, which Flow sets for each worker attempt, pass through unchanged and are absent when unset
  - `ADJUTANT_TURN_STATUS=ok|cancelled|timeout|error`, `ADJUTANT_TURN_DURATION_MS`
  - `ADJUTANT_PROVIDER` (`openai-compatible` | `openai-chatgpt` | `google` | `anthropic` | `xai`), `ADJUTANT_ACCOUNT` and `ADJUTANT_MODEL`: provider, account and model of the effective profile (a worker's [dispatch profile](#dispatch-profile-workers), else the Hive profile or the env config). Unset values are left out, and inherited values of these names are never passed through. `ALLOT_ACCOUNT` and `ALLOT_PROVIDER` come from the effective profile's `allot_account` and `allot_provider` (Hive v0.48.0+, trimmed; also in a dispatch profile) and replace inherited values of the same name, so each appears once; a profile reload that changes only these takes effect at the next hook. When the profile does not set one (older Hive, env-only runners), the inherited value (for example `ALLOT_ACCOUNT` set by Flow from Hive's `allot.account`) passes through unchanged. `ADJUTANT_ACCOUNT` stays the Hive account name, which can differ from `ALLOT_ACCOUNT`
  - `ADJUTANT_OPENAI_MODEL` (the same as `ADJUTANT_MODEL`, kept for older hooks), `ADJUTANT_TURN_PROMPT_TOKENS`, `ADJUTANT_TURN_COMPLETION_TOKENS`, `ADJUTANT_TURN_TOTAL_TOKENS` (summed across every tool step and compaction call of the burst; also in `--prompt-file` mode)

## Outbound webhooks (`workfort.adjutant.v1`)

With `ADJUTANT_WEBHOOK_URLS` set, the runner sends its events from [Work-Fort/Proto](https://github.com/Work-Fort/Proto) `v0.8.0` `workfort.adjutant.v1` as [Standard Webhooks](https://www.standardwebhooks.com/) (`POST`, `Content-Type: application/json`, body `{"type", "timestamp", "data"}` encoded with `wire.MarshalStandardWebhook`) to every sink:

- **`turn.finished`** (`TurnFinished`): after every turn, next to the [`prompt_done` hook](#post-turn-prompt_done-hook) and the [token usage log](#token-usage-log), which both stay unchanged. It carries `runtime=adjutant-native`, harness, provider, account, model, `session_id`, `turn_id`, `status` (`ok|cancelled|timeout|error`), `started_at`, `finished_at`, `duration` and a redacted `error` when the status is not `ok`. `tokens` has the counts of the [token usage log](#token-usage-log) summed over the turn: cached input tokens are part of `input_tokens`, reasoning tokens part of `output_tokens`, and counts the provider did not report are absent (not `0`). `session_id` and `turn_id` are those of the turn's lines in `usage/*.jsonl` and `limits/*.jsonl`.
- **`agent.state_changed`** (`AgentStateChanged`): at start (`state=starting`, `reason=boot`), on every change of the drain state (`drain_requested`, `drained`, `drain_cancelled`, `idle_timeout`), of readiness or the boot result (`boot`), of health (`health_changed`, only when `healthy` or `unhealthy_reason` changes, not per failure), and at exit (`state=stopped`, `reason=shutdown`). States are `starting` (not ready yet), `running`, `draining`, `drained` and `stopped`; it also carries `ready`, `healthy`, `unhealthy_*`, `profile_revision`, `awaiting_sign_in`, a redacted `boot_error` and, in the event's `metadata`, `background_task_count` (the number of running background tasks at the change; left out when the runner cannot tell; never their names; a task starting or ending sends no event). One-shot runs (`--prompt-file`, Flow workers) have no drain state and send only `turn.finished`.

**Agent.** Both events carry `agent_id`, Hive's stable agent ID, next to `agent_name`. It follows provisioning refreshes and is empty when Hive has not provided one (standalone, and the first `starting` event, which is sent before Hive answers); it never falls back to `ADJUTANT_AGENT_NAME` or the display name.

**Headers.** `webhook-id` (`msg_…`, one per event, the same for every sink; repeated in `data.meta.metadata.event_id`; it is not the `turn_id`), `webhook-timestamp` (Unix seconds) and, with `ADJUTANT_WEBHOOK_SECRET_FILE`, `webhook-signature: v1,<base64 HMAC-SHA256 of "<id>.<timestamp>.<body>">`. Without a secret file the header is left out: sinks behind mTLS need no shared `whsec_`.

**Labels.** Every event has `labels`: `agent` (`ADJUTANT_AGENT_NAME`), `project` (the name of the `ADJUTANT_WORKSPACE` directory, reduced to `[A-Za-z0-9._-]`, never a path), `work_item` (`FLOW_WORK_ITEM_ID`), `flow_instance` (`FLOW_INSTANCE_ID`), `flow_worker_run` (`FLOW_WORKER_RUN_ID`), `flow_team_id` (`FLOW_TEAM_ID`) and `flow_project_id` (`FLOW_PROJECT_ID`). Values are trimmed and unset ones are left out. The last three are what Flow recorded for this worker attempt; sessions Flow did not spawn, or an older Flow, have none, and they are never filled in from the workspace or current ownership. They are for attribution only, not for deduplication or permissions.

**TLS.** With `ADJUTANT_TLS_CA`, `ADJUTANT_TLS_CERT` and `ADJUTANT_TLS_KEY` the client verifies sinks with that CA and presents the client certificate (Step B mTLS, for example to `allot-hub`). Without them the system roots apply, which include `ADJUTANT_EXTRA_CA_FILE`.

**Fail-open and bounded.** Events are queued without waiting (256 at most; a full queue drops events with one warning). Each request is limited by `ADJUTANT_WEBHOOK_TIMEOUT` and is not retried; redirects are not followed. A failed delivery (error or non-2xx answer) only logs one line naming the sink by its position, never its URL. At exit the runner waits at most twice the timeout (10 s at most) for queued events. An invalid `ADJUTANT_WEBHOOK_*` setting is logged and disables the webhooks; the runner starts anyway. Payloads and logs never carry API keys, tokens, the signing secret or host paths.

## Token usage log

Every model response adds one JSON line to `usage/<YYYY-MM>.jsonl` (UTC month, mode `0600`) in `ADJUTANT_STATE_DIR`. After a root start that is still the tool user's directory (`/state`), not the runner's private one: a helper running as UID 1000 appends the lines, so that the `prompt_done` hook can read them. This includes compaction and handoff summaries, and failed responses for which the provider reports usage.

| Field | Value |
|---|---|
| `time` | When the response ended, in UTC |
| `response_id` | The provider's ID of the response |
| `session_id` | Random ID of this run of the runner |
| `provider`, `account`, `model` | `account` is the Hive account name or `ADJUTANT_ACCOUNT` |
| `input_tokens` | All input tokens, including the cached ones |
| `cached_input_tokens` | Part of `input_tokens` read from the provider's prompt cache |
| `output_tokens` | All output tokens, including reasoning |
| `reasoning_tokens` | Part of `output_tokens` spent on reasoning |
| `agent_id` | Hive's stable agent ID, never a name; follows provisioning refreshes. Left out without Hive |
| `runtime` | `adjutant-native` |
| `flow_team_id`, `flow_project_id`, `flow_instance_id`, `flow_work_item_id`, `flow_worker_run_id` | `FLOW_TEAM_ID`, `FLOW_PROJECT_ID`, `FLOW_INSTANCE_ID`, `FLOW_WORK_ITEM_ID` and `FLOW_WORKER_RUN_ID`, trimmed |
| `turn_id` | The `turn_id` of the turn's [`turn.finished`](#outbound-webhooks-workfortadjutantv1) webhook, the same for every response of the turn. Left out outside a turn |

**Attribution.** The last four rows are named as in `workfort.allot.v1.UsageAttribution`. They are set when the line is written, also without webhooks: unknown values are left out, never guessed, and earlier lines (also those of older versions) are never changed. A provisioning refresh during a turn can give its later lines another `agent_id`. A handoff summary is a turn of its own, with its own `turn.finished`. To match lines with the webhook, use `session_id` and `turn_id`. The fields are for attribution only, never for authorization.

- A value that the provider does not report is left out. `0` always means a reported zero.
- If a line cannot be written, the error is logged and the turn goes on.
- The runner never deletes these files.

### Saved Flow worker log

Flow workers also emit `worker_context` lines before tool execution, so hand-in
need not finish for the counts to survive. Each usage line covers one model
call (`summary=1` for summaries, `summary=0` otherwise). Take the maximum
`input_tokens` for peak input. Sum `input_tokens` and `output_tokens` across
both kinds for total tokens; never add `cached_input_tokens` again. `-1` means
unknown: exclude it and treat the corresponding total as incomplete.

Event lines each count once: `compaction=1` after history replacement,
`overflow_retry=1` for a turn or summary retried after context overflow,
`provider_retry=1` for an additional send within a provider call, and
`image_retry=1` or `shorter_retry=1` for retries without images or with a
shorter summary requested. A failed provider attempt that reports usage
before a retry also gets its own usage line.

### ChatGPT plan limits

With `ADJUTANT_OPENAI_PLAN_USAGE=true`, a Responses API `subscription_sharing_usage_limit_exceeded` error (HTTP 429 or streamed failure) adds one line to `limits/<YYYY-MM>.jsonl` alongside `usage/`, with the same UTC rotation and permissions. Each line has `time`, `session_id`, `provider`, `account` (if configured), `model`, `error_code`, the [attribution fields](#token-usage-log) of `usage/` (`agent_id`, `runtime`, `flow_*`, `turn_id`) and optionally `retry_after` (a string containing HTTP delay-seconds or an HTTP-date). Missing or invalid `Retry-After` values and provider messages are not recorded.

Two more optional fields carry the provider's reset hints, read from the error object (HTTP body or streamed failure) when it has them. They are hints, used when present, and separate from `retry_after`. OpenAI documents them for the ChatGPT backend (`usage_limit_reached`, as read by Codex), not for `subscription_sharing_usage_limit_exceeded`, so expect them to be missing:

- `resets_in_seconds`: integer, the error object's `resets_in_seconds` as received.
- `resets_at`: RFC 3339 UTC time. It comes from the error object's `resets_at` (unix seconds) if valid, otherwise it is the response time plus `resets_in_seconds`.

A value that is not a JSON integer, is negative, or lies more than 31 days ahead is left out. Only failures that also report token counts add a token record.

The limit can be specific to this app. It does not establish a used percentage, an exhausted account or a reset time. `retry_after` is a request retry hint, not a plan reset.

## Hive profile

When `HIVE_URL` is set and provisioning returns a `profile` object (Hive `wi_f750ab27`), it is authoritative over env: `provider`, `harness`, `model`, `base_url`, `credential_ref` (read from `ADJUTANT_SECRETS_DIR/<ref>`; for `openai-chatgpt` from `ADJUTANT_AUTH_SHARE_DIR/<ref>/access-token` first) and `settings` (`context_window`, `compact_threshold`, `max_output_tokens`, `temperature`, `top_p`, `echo_reasoning_content`, `reasoning_effort`, `compact_reasoning_effort`, `extra_body`) replace their env counterparts. `settings.turn_budget` and `settings.sleep_after` win over `ADJUTANT_TURN_BUDGET` and `ADJUTANT_SLEEP_AFTER`; a value of them that cannot be read is logged and ignored. For `openai-compatible`, a profile without `credential_ref` is keyless (no `Authorization` header). A profile whose `runtime` is not `adjutant-native`, or with an invalid provider/harness/`base_url`/`credential_ref`/`extra_body`/`compact_threshold`/`max_output_tokens`/`reasoning_effort`/`compact_reasoning_effort`, cannot be used, and neither can one whose secret file is missing. The runner then stays up without working: it logs the reason, posts one Sharkfin notice per `profile_revision`, reports the reason in `adjutant drain --status --json`, and retries every 5 to 30 seconds until the profile or the mount is corrected. With `--prompt-file`, and for `models`, it exits instead: `2` for an invalid profile, `1` for a missing secret. A [Flow worker](#flow-work-items) without `--prompt-file` exits `2` for both. Without `ADJUTANT_EXPECTED_RUNTIME`, the profile's `runtime` decides, not the runtime of the Hive agent record. `base_url` and `credential_ref` are never logged, put in the system prompt, or published to Sharkfin. A new `profile_revision` that needs a new VM is applied by a Hive replacement (`apply_immediately: true` or `POST /v1/agents/:id/replace`).

**Profile changes between turns.** A profile saved in Hive with `apply_immediately: false` gets a new `profile_revision` without a VM replacement. A persistent runner that runs on a Hive profile asks Hive for provisioning before each turn (one request, at most 5 seconds; a failure is logged once and the turn goes ahead on the current profile). On a new revision it applies the profile over the environment again and, if that works and the client can be built, switches the model, provider, account, Allot slugs (`allot_account`, `allot_provider`, for the next `prompt_done` hook), settings and credential in place; the conversation is kept. `adjutant drain --status --json`, `agent.state_changed` and Sharkfin's agent metadata then show the new revision and model, and the bash tool's `ADJUTANT_PROVIDER` follows (background jobs keep the environment they started with). A revision that cannot be applied in place is skipped: another `runtime`, an invalid profile, or a `credential_ref` whose secret is not mounted. The runner logs that once per revision and keeps running on its profile, which stays the applied one, so Hive keeps showing the drift until the agent is replaced. One-shot runs and Flow workers never check.

**Applied profile report.** A persistent runner with `HIVE_URL` and a Hive profile tells Hive what it runs on with `PUT /v1/agents/me/applied-profile` (`applied_profile_revision`, `runtime`, `harness`, `model`) when it is ready at boot and after each change between turns. It is sent in the background with a 5-second limit and never delays a boot or a turn; failures are logged, and a Hive without the endpoint (`404`, `405`, `501`) is logged once and not asked again. One-shot runs and Flow workers do not report.

### Output limit (`settings.max_output_tokens`)

A positive integer; there is no env counterpart for `openai-loop` and `responses-loop`. When unset, these two send no limit and `anthropic-loop` uses `ADJUTANT_ANTHROPIC_MAX_TOKENS`.

- **Request field:** `responses-loop` sends `max_output_tokens`. `openai-loop` sends `max_tokens`, except on OpenAI and Azure OpenAI, which get `max_completion_tokens` (OpenAI deprecated `max_tokens` and its reasoning models reject it). If another endpoint rejects `max_tokens` in favour of `max_completion_tokens`, the request is resent with that field and the choice is remembered. A `max_tokens` or `max_completion_tokens` key in `extra_body` wins.
- **Fitting the window:** many providers count input plus output against the context window, and some advertise an output limit as large as the window. Each request's limit is therefore lowered to the room left in `context_window` after the estimated prompt, but not below 4096 tokens (less on windows under 64k). If even that does not fit, the endpoint's overflow error triggers compaction.
- **Compaction requests** are limited to 16384 tokens plus `ADJUTANT_COMPACT_REASONING_BUDGET_TOKENS`, or plus at least 9216 when no numeric budget governs the reasoning (an effort is set, the harness is `responses-loop`, or the endpoint is OpenAI or Azure OpenAI). The compaction trigger itself does not change.

### Reasoning effort and budget

`openai-loop` sends at most one reasoning control per request, chosen by endpoint and never by model name:

| Endpoint | No effort set | Effort set |
|---|---|---|
| OpenAI (`api.openai.com` and regional hosts), Azure OpenAI (`*.openai.azure.com`) | Nothing; the model's default applies. The numeric budget is never sent, even if set explicitly or in `extra_body` | `reasoning_effort` |
| Other `openai-compatible` endpoints | `reasoning_budget_tokens` | `reasoning_effort` instead of the budget |
| `google` | `reasoning_effort` mapped from the budget | `reasoning_effort` as set |

- A numeric budget, for a normal turn or compaction, that is not below the output limit of the same request is not used. With `google`, no effort is mapped from it either, so the model's default applies; set `ADJUTANT_REASONING_EFFORT` to control it.
- Normal turns use `ADJUTANT_REASONING_EFFORT`, compaction and handoff summaries `ADJUTANT_COMPACT_REASONING_EFFORT`. Neither falls back to the other.
- The value is sent as given. Each model accepts only some of the names and the provider rejects the others, so check the model's documentation. A name outside the list is a configuration error.
- A `reasoning_effort` key in `extra_body` wins for every request, normal and compaction. On other `openai-compatible` endpoints, so does a `reasoning_budget_tokens` key.
- `responses-loop` sends the effort as `reasoning.effort` and never a numeric budget. See [OpenAI Responses API](#openai-responses-api-harnessresponses-loop).
- `anthropic-loop` sends the effort as `output_config.effort` and the budget only with `ADJUTANT_ANTHROPIC_THINKING=enabled`. `ADJUTANT_REASONING_EFFORT` / `ADJUTANT_COMPACT_REASONING_EFFORT` (or Hive `settings.reasoning_effort` / `compact_reasoning_effort`) win over `ADJUTANT_ANTHROPIC_EFFORT`, which applies when they are unset. `none` turns thinking off for the request and `minimal` is sent as `low`. See [Native Anthropic](#native-anthropic-harnessanthropic-loop).

## Images (`view_image`)

Besides `bash`, the agent has a `view_image` tool that shows it a local PNG, JPEG, WebP or GIF file, for example a screenshot attached to a Sharkfin message (`sharkfin attachment get <att_id> -o <path>`). It works with all three harnesses.

- **Limit:** 3,932,160 bytes per image (5 MiB as base64). A larger file, or one of another type, gives the agent an error message.
- **Models without image input:** if the provider refuses a request with images, the runner sends it once more without them. If that works, a note with the provider's error replaces all images in the conversation, so the agent can say that it cannot see them. An endpoint that silently ignores images cannot be detected.
- **Compaction:** images are not kept after it, only what the summary says about them. The agent can open the file again.
- **Request format:** `responses-loop` and `anthropic-loop` send the image in the tool result. Chat Completions allows only text there, so `openai-loop` sends it in a user message after the results.

Video and audio are not supported.

## OpenAI Responses API (`harness=responses-loop`)

Runs the same Bash loop over `POST <base_url>/responses`, streamed. OpenAI's newer models need it: since GPT-5.4, Chat Completions has no tool calls with reasoning.

**When it is used:** without a configured harness, for `api.openai.com` and its regional hosts, and for provider `xai`. Everything else keeps `openai-loop`, including Azure OpenAI, which serves the Responses API only in some regions and through its v1 endpoint. A harness set in `ADJUTANT_HARNESS` or the Hive profile always wins (the profile first), so set `openai-loop` to stay on Chat Completions, or `responses-loop` for Azure or a gateway that supports it.

- **Stateless:** requests set `store: false` and carry the whole history. Output items, including encrypted reasoning, go back unchanged and in order. The system prompt is the first `developer` message.
- **Success** means `response.completed`. A stream that ends without it, or with `response.incomplete`, is an error.
- **Compaction:** the summary request repeats what the model has already seen without changes, because OpenAI drops reasoning items after an edited item and its prompt cache ends there. If the history does not fit the window, older tool results are replaced by a placeholder, as with the other harnesses. A response cut off without an output limit of its own counts as a full window and starts compaction.
- **Reasoning effort:** `ADJUTANT_REASONING_EFFORT` and `ADJUTANT_COMPACT_REASONING_EFFORT`. A different effort for compaction can cost the prompt cache of that request, so use the same value if cached input matters more than shorter reasoning.
- **`extra_body`:** `reasoning` is merged with the configured effort. `reasoning_effort`, `max_tokens` and `max_completion_tokens` are translated, and `reasoning_budget_tokens` is dropped. Other keys are sent as they are, so use Responses names. `model`, `input`, `stream`, `store`, `previous_response_id`, `conversation` and `background` are never overridden. An endpoint that returns encrypted reasoning only on request needs `{"include":["reasoning.encrypted_content"]}`; for xAI the runner sends that by itself.

**ChatGPT plan (`ADJUTANT_OPENAI_PLAN_USAGE=true`):** for a bearer credential that [uses a ChatGPT plan](https://developers.openai.com/siwc/token-sharing-open-source/models-and-inference). The runner then sends its tools as an `additional_tools` input item and leaves out the [fields OpenAI rejects](https://developers.openai.com/siwc/token-sharing-open-source/preview-limitations), such as `temperature`, `top_p` and `max_output_tokens`, even if they are configured. A used-up plan (`subscription_sharing_usage_limit_exceeded`) is reported as a quota error without quick retries. The runner does not obtain or refresh such a credential itself: the [ChatGPT plan keeper](#chatgpt-plan-keeper---auth-keeper) does, and the runner reads the access token it publishes. OpenAI does not document `reasoning.effort` and encrypted reasoning for plan usage; check them with the smoke test below.

```sh
# optional live check: multi-step Bash task, compaction, next turn; skipped when unset
ADJUTANT_OPENAI_API_KEY_FILE=/path/to/key ADJUTANT_OPENAI_MODEL=<model> mise run native:smoke-responses
```

### Provider `xai`

Provider `xai` runs Grok models with a pay-as-you-go API key from https://console.x.ai:

```sh
ADJUTANT_PROVIDER=xai
XAI_API_KEY_FILE=/run/secrets/xai          # or XAI_API_KEY
ADJUTANT_NATIVE_MODEL=grok-5-beta
ADJUTANT_REASONING_EFFORT=high             # grok-5-beta: low, medium, high or max
```

- **Endpoint:** always `https://api.x.ai/v1`, so that the key never goes to another host. A Hive profile with a `base_url` is refused, and so is any other URL in `ADJUTANT_NATIVE_BASE_URL`, `ADJUTANT_XAI_BASE_URL` or `ADJUTANT_OPENAI_BASE_URL` (exit `2`). For a gateway or a regional xAI host use provider `openai-compatible`.
- **Harness:** `responses-loop` (the default) or `openai-loop`.
- **Key:** a `credential_ref` first. Then the first of `ADJUTANT_NATIVE_API_KEY_FILE`, `ADJUTANT_XAI_API_KEY_FILE` and `XAI_API_KEY_FILE`, then `ADJUTANT_NATIVE_API_KEY`, `ADJUTANT_XAI_API_KEY` and `XAI_API_KEY`. `ADJUTANT_OPENAI_API_KEY_FILE` and `ADJUTANT_OPENAI_API_KEY` are used only if none of these is set. A missing key is an error; the sign-in of the Grok CLI (`~/.grok/auth.json`) is never used. Tools and hooks do not see the key variables. A Hive profile that switches an agent from another provider to `xai` needs a `credential_ref`: keys from the environment are then dropped.
- **Encrypted reasoning:** `responses-loop` requests carry `"include": ["reasoning.encrypted_content"]`, so that the model keeps its reasoning across turns without anything stored at xAI. An `include` in `extra_body` replaces it. This also applies to provider `openai-compatible` with an xAI base URL.
- **Context window:** `grok-5-beta` takes 576,000 tokens, but a request whose prompt reaches 256k tokens costs [twice as much for all of its tokens](https://docs.x.ai/developers/pricing). Without a configured window, `grok-5*` models therefore run with 250,000. Set `ADJUTANT_CONTEXT_WINDOW` or Hive `settings.context_window` to use more; for `grok-5-beta`, values above 576,000 are lowered to it. [`models --push`](#model-catalog-cli-adjutant-native-models) reports at most 250,000 as the default window of these models, and the provider's value as the maximum.

### Provider `openai-chatgpt`

Provider `openai-chatgpt` runs an agent on one authorized ChatGPT plan through OpenAI's [token sharing interface](https://developers.openai.com/siwc/token-sharing-open-source), with no API key and no separately billed API usage. Hive (`v0.25.0` or newer) returns this profile for an account of kind `openai-chatgpt`:

```json
{"account": "chatgpt-plan", "account_kind": "openai-chatgpt", "runtime": "adjutant-native",
 "provider": "openai-chatgpt", "harness": "responses-loop", "model": "<model>",
 "credential_ref": "chatgpt-plan",
 "settings": {"context_window": 272000, "compact_threshold": 0.8, "reasoning_effort": "high", "compact_reasoning_effort": "low"}}
```

- **Official endpoint only:** requests go to `https://api.openai.com/v1` and nowhere else. A profile `base_url` (any value) is refused (`ErrProfile`, exit `2`), and so is an `ADJUTANT_OPENAI_BASE_URL` other than that one, so the plan's token can never be sent to another host.
- **Harness:** `responses-loop` (the default); `openai-loop` and `anthropic-loop` are refused. [Plan usage](#openai-responses-api-harnessresponses-loop) is on by itself.
- **Settings:** `context_window`, `compact_threshold`, `reasoning_effort` and `compact_reasoning_effort`. A profile that sets `temperature`, `top_p`, `max_output_tokens`, `echo_reasoning_content` or `extra_body` is refused, and so are `ADJUTANT_EXTRA_BODY` and `ADJUTANT_OPENAI_ECHO_REASONING_CONTENT=true`. When a profile switches an agent to this provider, such settings of the env config are dropped.
- **Credential:** the access token that the [ChatGPT plan keeper](#chatgpt-plan-keeper---auth-keeper) publishes, named by `credential_ref` (or `ADJUTANT_OPENAI_API_KEY_FILE`). A `credential_ref` (Hive profile or `ADJUTANT_CREDENTIAL_REF`) resolves to `ADJUTANT_AUTH_SHARE_DIR/<ref>/access-token` (default `/run/workfort-auth/<ref>/access-token`); only when that file does not exist does it fall back to `ADJUTANT_SECRETS_DIR/<ref>`. An access-token file that exists but is empty or unreadable never falls back: the agent waits for sign-in (Flow workers exit 77), as when neither file exists. A token in `ADJUTANT_OPENAI_API_KEY` is refused. The file is read again before every request.
- **No API billing:** an OpenAI API key (`sk-…`) is refused at boot and whenever the file is read again, before anything is sent; so is a JWT whose `scope`/`scp` claim lacks `chatgpt.tokens.use.direct`. There is no fallback to an API key.
- **Sign-in versus used-up plan:** a missing, empty or refused token is a sign-in problem (`sign_in` health reason): persistent agents keep their messages and continue when a right token is back, Flow workers exit `77`. A used-up plan (`subscription_sharing_usage_limit_exceeded`) is a limit (`provider_limit`): it is reported in the channel, and Flow workers exit `80`.
- **Models:** `adjutant-native models --push` reads the plan's `GET /v1/models` list (`models[]` with `slug`, `display_name`, `visibility`), leaves out models whose `visibility` is not `list` (such as `hide`), and pushes IDs, names and context windows to Hive's catalog, without default settings (the provider refuses them).
- **Live check:** `ADJUTANT_PROVIDER=openai-chatgpt ADJUTANT_OPENAI_API_KEY_FILE=/path/to/access-token ADJUTANT_OPENAI_MODEL=<model> mise run native:smoke-responses` runs the smoke test above on the plan.
- **Version:** Adjutant releases before this provider refuse it (`unknown provider`, exit `2`): update the agent's image before Hive assigns it such a profile.

### Credential lookup of API key providers

For a `credential_ref` of provider `anthropic`, `google`, `openai-compatible` or `xai`: if the folder `ADJUTANT_AUTH_SHARE_DIR/<ref>` exists (the keeper serves the account), only its `api-key` file counts. A missing, empty or unreadable file there is a missing sign-in (Flow workers exit 77; persistent agents wait) and never falls back, so a deleted key is not replaced by an old secret of the same name. Without the folder the key is read from `ADJUTANT_SECRETS_DIR/<ref>` as before. The file is read again before every request (also by the Anthropic client), so a replaced key needs no restart. `adjutant-acp` is unchanged.

## ChatGPT plan keeper (`--auth-keeper`)

`adjutant-native --auth-keeper` (or `ADJUTANT_AUTH_KEEPER=true`) keeps ChatGPT sign-ins instead of running an agent: no Sharkfin watch, no `/livez`, no model loop. It follows OpenAI's [self-hosted VM model](https://developers.openai.com/siwc/token-sharing-open-source/self-hosted-vms) and runs in its own VM or container. Agents never see the refresh token: the keeper publishes only the access token (one hour) to a file that agents mount read-only.

There are two modes:

| Mode | Turned on by | Serves |
|---|---|---|
| [All accounts](#all-accounts-adjutant_auth_keeper_share_dir) | `ADJUTANT_AUTH_KEEPER_SHARE_DIR` | Every ChatGPT and [API key](#api-keys-entered-in-the-ui-kinds-anthropic-api-google-api-openai-compatible-xai-api) account whose `keeper` in Hive is this identity; one keeper per installation |
| [One account](#one-account-adjutant_auth_keeper_account) | `ADJUTANT_AUTH_KEEPER_ACCOUNT` with `ADJUTANT_AUTH_KEEPER_CHATGPT_OUT` | The named account |

Variables of both modes together, or of neither, are a configuration error (exit code `2`).

### All accounts (`ADJUTANT_AUTH_KEEPER_SHARE_DIR`)

The keeper asks Hive for its accounts (`GET /v1/catalog/sign-ins`) every `ADJUTANT_AUTH_KEEPER_INTERVAL`. An account added in the UI gets its sign-in request within seconds; nobody configures or restarts anything.

- **Output:** `<share dir>/<credential_ref>/access-token`, one folder per account. New folders get the search permission that fits `ADJUTANT_AUTH_KEEPER_OUTPUT_MODE` (`0600` → `0700`, `0640` → `0750`, `0644` → `0755`); the mode of an existing folder is not changed. A folder exists from the moment its account is served, and an empty one stays after the account is gone, because a VM may have it mounted.
- **Which accounts:** kind `openai-chatgpt`, and the API key kinds below. `account` and `credential_ref` must match `^[a-z0-9][a-z0-9._-]*$` (at most 128 characters). If two accounts have the same `credential_ref`, the one already served stays and no other is served. What is skipped is logged once.
- **Folders of others:** the share directory can also hold the sign-ins of other programs, such as `claude/`. The keeper remembers which folders are its own and changes nothing in any other. A new account gets an existing folder only if that is empty or holds nothing but an `access-token` file; otherwise the account is not served until the folder is free. Symbolic links in place of a folder are refused. The refusal is logged once and reported to Hive as `failed`, with a reason that tells the user to add the account again under another name (once per refusal and keeper start; retried with backoff, 30s to 15m). When the folder is free, the keeper replaces that report with `sign_in_required`, or with `connected` if it still has the sign-in. An account that keeps its former folder is still served and not reported.
- **Independence:** each account has its own sign-in, request, client ID, renewals and backoff; a slow or failing one does not delay the others. All share one host ID, under which OpenAI [keeps registrations apart by client ID](https://developers.openai.com/siwc/token-sharing-open-source/profiles-and-sessions).
- **Hive unreachable, an error, or a Hive without this endpoint (404):** the known accounts are served from the state directory, also after a restart. Only a successful, well-formed answer changes the set of accounts.
- **Account gone from the list:** its access token file is removed at once and it is no longer renewed. Its private sign-in is deleted when it has been missing from every successful answer for one hour (restarts included); if it returns before, it continues with the kept sign-in.
- **Changed `credential_ref`:** the token is written to the new folder first, then removed from the old one. While the new folder cannot be used (see above), the account stays in the old one.
- **Models:** after each sign-in (and keeper restart), and then once a day, the keeper reads the account's models like [`adjutant-native models`](#model-catalog-cli-adjutant-native-models) and pushes them to Hive. Hive must allow this for the account's keeper; a refusal is logged once and retried with backoff (1m to 1h), and never affects the sign-in.

### API keys entered in the UI (kinds `anthropic-api`, `google-api`, `openai-compatible`, `xai-api`)

The all-accounts keeper also serves accounts of these kinds whose `keeper` in Hive is this identity. Hive sets the keeper only when the user enters a key in the UI; other accounts of these kinds keep reading `ADJUTANT_SECRETS_DIR`. One keeper serves ChatGPT and API accounts at the same time; the one-account mode stays ChatGPT only.

- **Request and delivery:** the same endpoints, request and `age` encryption as for ChatGPT, but the request has no `client_id` and `subject`, and the content is `{"version":1,"kind":"api-key","request_id","account_id","host_id","api_key"}`. The keeper refuses (reports `failed` with a reason, never with the key) a wrong version, kind, request, account or host, and a key that is empty or has spaces, line breaks or control characters inside. A ChatGPT delivery to an API account is refused, and the reverse too.
- **File:** `<share dir>/<credential_ref>/api-key`, written atomically with the same folder and mode rules as `access-token`. A folder never holds both files: switching an account between kinds removes the other file first. A folder that holds other files belongs to something else, as before. A key has no expiry and no renewal.
- **Replacing:** a request stays open while the account is connected. The old key stays in use until the new one is checked and stored; a refused new key keeps the old one.
- **Check before storing:** the keeper reads the provider's model list with the new key (`GET /v1/models` with `x-api-key` for `anthropic-api`, `GET <base>/models` with a bearer key for the others; `base_url` comes from `GET /v1/catalog/sign-ins`, missing = the provider's default address). HTTP 401 or 403, Google's HTTP 400 `INVALID_ARGUMENT` and xAI's HTTP 400 `Incorrect API key provided` for a wrong key, are reported as `failed` and the old key is kept. A network or server error, a timeout or a server without a model list stores the key anyway. Redirects to another host or scheme are not followed. `openai-compatible` without a `base_url` is stored without a check and gets no model list (logged once). An `xai-api` key is only ever sent to `https://api.x.ai/v1`: with another `base_url` it is stored without a check and gets no model list, and [provider `xai`](#provider-xai) refuses that profile too.
- **Deleting:** as for ChatGPT: when a successful list no longer has the account, the file goes at once and the private copy after one hour.
- **Kind or `base_url` changes:** a credential of another kind is never published under the new one (the saved key stays on the drive, unused, until a new one replaces it). A new `base_url` applies to later checks and model reads without a restart.
- **Models:** after each new key and then once a day, like ChatGPT. **An account with a keeper must not also be in a `models --push` job**: the keeper is its one reporter, so leave it out of the refresh job.

**Moving from the one-account mode:** keep the state directory, remove `ADJUTANT_AUTH_KEEPER_ACCOUNT` and `ADJUTANT_AUTH_KEEPER_CHATGPT_OUT`, and set `ADJUTANT_AUTH_KEEPER_SHARE_DIR`. At its first start the keeper moves the sign-in and the open request to `accounts/<account>/` and keeps the host ID, so nobody has to sign in again. An interrupted move is continued at the next start, and a sign-in is never overwritten. Publishing starts with Hive's first answer, because only Hive knows the `credential_ref`. If the old output file was not `<share dir>/<credential_ref>/access-token`, delete it yourself. The one-account mode does not find a moved sign-in: to go back, stop the keeper and move `sign-in.json` and `request.json` back to the state directory first.

### One account (`ADJUTANT_AUTH_KEEPER_ACCOUNT`)

One keeper per Hive account and host, which publishes to the file `ADJUTANT_AUTH_KEEPER_CHATGPT_OUT`, such as `/run/workfort-auth/<ref>/access-token`. It does not push models.

### How a sign-in works (both modes)

1. **Sign-in through Hive:** the keeper keeps one request open under `/v1/catalog/accounts/<account>/sign-in`, with its host ID (`urn:uuid:…`, created once and kept) and a new X25519 key pair per request. The WorkFort app signs the user in ("Continue with ChatGPT" in Hive) and posts the result encrypted with `age`. The keeper collects it, checks the request, account, host, `chatgpt.tokens.use.direct` permission and version 1, saves it and only then reports `connected`. A refused delivery is reported as `failed` with a reason, and the keeper opens a new request with a new key. A sign-in with another ChatGPT account (another `sub`) is refused and the old one stays: use another Hive account for it.
2. **Renewal:** the keeper renews the sign-in at `auth.openai.com` within `ADJUTANT_AUTH_KEEPER_REFRESH_LEAD` of its expiry (not before `earliest_refresh_at`), saves the rotated refresh token and then replaces the access token file atomically. Network and server errors are retried with backoff (30s to 15m). If OpenAI refuses the refresh token for good (`invalid_grant`, `refresh_token_expired`, `refresh_token_invalidated`, `refresh_token_reused`), the keeper removes the access token file, reports `sign_in_required`, and waits for a new sign-in; so does an expired access token.
3. **Agents:** give the agent a Hive profile with [provider `openai-chatgpt`](#provider-openai-chatgpt) whose `credential_ref` names the keeper's folder on the share, read as `ADJUTANT_AUTH_SHARE_DIR/<ref>/access-token` (falling back to `ADJUTANT_SECRETS_DIR/<ref>` when that file does not exist) (or set `ADJUTANT_PROVIDER=openai-chatgpt` and `ADJUTANT_OPENAI_API_KEY_FILE`); a `responses-loop` agent of provider `openai-compatible` with `ADJUTANT_OPENAI_PLAN_USAGE=true` works as well. Key files are read again before every request, so a renewed token is used without a restart; a request refused with HTTP 401 while the file got a new token is sent once more. While the file is missing or empty, persistent agents keep their messages and continue when a token is back; Flow workers exit 77.

The keeper's private state (`0700` directories, `0600` files) holds the host ID, the open request with its private key (kept until it is completed or replaced, also across restarts) and the sign-in; with all accounts, the last two are in `accounts/<account>/`, and `accounts.json` lists the known accounts. A lock on the directory allows one keeper per state directory. The keeper uses its own Hive identity (`HIVE_TOKEN`/`HIVE_TOKEN_FILE`, mTLS with `HIVE_CLIENT_*`), which Hive limits to the accounts that name it in their `keeper` field, and the network settings of the runner (`ADJUTANT_TLS_*`, proxy and CA files) for OpenAI. Tokens and keys never appear in logs or reports.

| Variable | Default | Purpose |
|---|---|---|
| `ADJUTANT_AUTH_KEEPER` | `false` | Run the keeper (same as `--auth-keeper`) |
| `ADJUTANT_AUTH_KEEPER_SHARE_DIR` | — | All accounts: directory of the `<credential_ref>/access-token` files; must be outside the state directory and not contain it |
| `ADJUTANT_AUTH_KEEPER_ACCOUNT` | — | One account: Hive account name, also the `account_id` of requests |
| `ADJUTANT_AUTH_KEEPER_CHATGPT_OUT` | — | One account: file for the access token alone; must be outside the state directory |
| `ADJUTANT_AUTH_KEEPER_STATE_DIR` | `<ADJUTANT_STATE_DIR>/chatgpt-keeper` | Private state directory |
| `ADJUTANT_AUTH_KEEPER_INTERVAL` | `5s` | How often Hive is asked for accounts and deliveries and the renewal is checked |
| `ADJUTANT_AUTH_KEEPER_PROBE_INTERVAL` | `5m` | Check each ChatGPT access token with a models request when renewal is not due (`0` disables). Only HTTP 401 triggers early renewal, even before `earliest_refresh_at`. |
| `ADJUTANT_AUTH_KEEPER_REFRESH_LEAD` | `5m` | Renew this long before the access token expires |
| `ADJUTANT_AUTH_KEEPER_REFRESH_TIMEOUT` | `30s` | Time limit of each OpenAI or Hive request |
| `ADJUTANT_AUTH_KEEPER_REQUEST_TTL` | `24h` | Life of a sign-in request (at most `48h`); it is replaced shortly before it expires |
| `ADJUTANT_AUTH_KEEPER_OUTPUT_MODE` | `0600` | Mode of the access token file, such as `0640` for agents in a group |

`HIVE_URL` is required. `--check` ignores `ADJUTANT_AUTH_KEEPER`. Exit codes: `0` after SIGTERM/SIGINT, `1` when the keeper cannot start (such as a missing account or another keeper on the state directory), `2` for invalid settings.

## Native Anthropic (`harness=anthropic-loop`)

`ADJUTANT_PROVIDER=anthropic` (or a Hive `anthropic-api` profile) runs the same Bash loop over the Anthropic Messages API through the official Go SDK (`github.com/anthropics/anthropic-sdk-go`), streamed. SDK environment defaults (`ANTHROPIC_API_KEY`, `ANTHROPIC_BASE_URL`, profiles) are ignored; only the variables below apply.

| Variable | Default | Purpose |
|---|---|---|
| `ADJUTANT_ANTHROPIC_BASE_URL` | `https://api.anthropic.com` | Gateway/proxy base URL (Hive `base_url` overrides). `ADJUTANT_NATIVE_BASE_URL` wins over it; falls back to `ADJUTANT_OPENAI_BASE_URL` |
| `ADJUTANT_ANTHROPIC_API_KEY_FILE` (`ADJUTANT_ANTHROPIC_API_KEY` for local dev) | — | Console API key. Required with the default base URL; a custom gateway may be keyless. `sk-ant-oat…` subscription tokens are refused. Prefer `credential_ref` |
| `ADJUTANT_ANTHROPIC_MODEL` | — | Model ID (falls back to `ADJUTANT_OPENAI_MODEL`, then Hive) |
| `ADJUTANT_ANTHROPIC_AUTH_SCHEME` | `x-api-key` | `bearer` sends `Authorization: Bearer` for gateways that expect it |
| `ADJUTANT_ANTHROPIC_MAX_TOKENS` | `64000` | `max_tokens` per request (Hive `settings.max_output_tokens` overrides, see [Output limit](#output-limit-settingsmax_output_tokens)) |
| `ADJUTANT_ANTHROPIC_THINKING` | `adaptive` | `adaptive` (`thinking: {type: adaptive}`), `enabled` (legacy `budget_tokens` = `ADJUTANT_REASONING_BUDGET_TOKENS`, only when ≥1024 and < max tokens), or `off` |
| `ADJUTANT_ANTHROPIC_EFFORT` | unset | `low`/`medium`/`high`/`xhigh`/`max` → `output_config.effort`. `ADJUTANT_REASONING_EFFORT` / Hive `settings.reasoning_effort` (and the compaction variants) win when set, see [Reasoning](#reasoning-effort-and-budget) |
| `ADJUTANT_ANTHROPIC_PROMPT_CACHE` | `true` | Cache breakpoints on the system prompt and the last message each request |
| `ADJUTANT_ANTHROPIC_SERVER_COMPACTION` | `false` | Opt in: let the API compact the history (beta `compact_20260112`) instead of the runner's own summary request, see below |
| `ADJUTANT_ANTHROPIC_TLS_CA` / `_CERT` / `_KEY` | — | Custom CA (added to the system roots; TLS 1.2 or later) / mTLS (falls back to `ADJUTANT_OPENAI_TLS_*`, then `ADJUTANT_TLS_*`) |

Behaviour: thinking blocks (with signatures) are replayed unchanged in history; tool results are folded into the next user turn; a prompt-too-long `400` maps to the existing reactive compaction; `429`/`529` use the SDK's retries (`ADJUTANT_LLM_MAX_RETRIES`) and then surface the quota notice; `stop_reason: refusal` fails the turn. `ADJUTANT_TURN_PROMPT_TOKENS` includes cache read/write tokens so it matches OpenAI's `prompt_tokens`. With thinking on, Anthropic requires `temperature` unset (or `1`) and `top_p` of at least `0.95`, so the runner omits `temperature` and any lower `top_p` and logs once. Values in `extra_body` are sent as given. Claude Opus 4.7 and later reject non-default sampling values even with thinking off.

Server-side compaction (opt-in, off by default): normal turns go to the beta Messages endpoint (`anthropic-beta: compact-2026-01-12`) with a `compact_20260112` edit whose trigger is `context_window` × `compact_threshold` input tokens, the same size at which the runner compacts by itself. The API summarizes the earlier conversation into a `compaction` block; the runner keeps that block verbatim and drops the messages before it (the API ignores them anyway), logging `server_compaction=1`. A compaction block without a summary (a failed compaction) changes nothing. Authorization and the system prompt are refreshed before every request that may compact (also below the trigger and on tool continuations); a failed refresh sends nothing and a revocation discards the history, compaction blocks included. The compaction step is billed separately: its tokens are added once to the prompt, cached and completion counts (`ADJUTANT_TURN_*`, the usage log), while the context size used for the runner's thresholds is that of the reply. Compaction blocks are not saved, so after a restart the history is the saved text, as before. The runner compacts by itself instead when the setting is off or the trigger would be below the API's 50000-token minimum. When a model or gateway rejects compaction with a `400` naming the feature, that is remembered per model until the process ends, and the turn is sent once more without it, after refreshing authorization again and, if the history is over the threshold, compacting it by itself; an overflow still uses the runner's own reactive compaction.

Model differences: Claude 4.5 models and older reject adaptive thinking and `output_config.effort`, and newer models reject `thinking: {type: enabled}`. When a model answers such a request with a `400` naming the control, the runner sends it again without it (adaptive becomes `enabled` with `ADJUTANT_REASONING_BUDGET_TOKENS`, `enabled` becomes adaptive, and the effort is dropped), logs it once and remembers it for that model until the process ends, so one runner config works for every model.

```sh
# optional live check: thinking + multi-step Bash task (signed thinking replay), prompt-cache
# accounting, view_image, compaction and a follow-up turn, on claude-haiku-5-5 (or
# ADJUTANT_ANTHROPIC_SMOKE_MODEL) and on claude-haiku-4-5-20251001 for the fallback above
# (ADJUTANT_ANTHROPIC_SMOKE_LEGACY_MODEL, "none" skips it); skipped when no key file is set
ADJUTANT_ANTHROPIC_API_KEY_FILE=/path/to/key mise run native:smoke-anthropic
```

## Model catalog CLI (`adjutant-native models`)

Lists the models the resolved account offers (same env / Hive profile resolution as the runner; no model needed) and optionally pushes them to Hive:

```sh
adjutant-native models                    # one ID per line
adjutant-native models --json             # [{"id":..,"display_name":..,"context_window":..,"default_settings":{..},"features":[..]}]
adjutant-native models --push             # PUT $HIVE_URL/v1/catalog/accounts/<profile account>/models
adjutant-native models --push --account novita --interval 6h   # periodic refresh until SIGTERM
```

- Discovery: `GET <base_url>/models` for `openai-loop` and `responses-loop` (no `Authorization` header when keyless; Gemini `models/` prefixes stripped), the Models API for `anthropic-loop`.
- Bounded push: IDs are validated (`^[A-Za-z0-9][A-Za-z0-9._:/@+-]{0,199}$`), de-duplicated, sorted and capped (`--max`, default 200, hard cap 1000). The body is only `{"models":[{"id","display_name","context_window","default_settings","features"}]}` (empty fields omitted). Models with `lifecycle: "retired"` in the Anthropic Models API are left out (the list stays whole); `active`, `deprecated` and a missing value are kept. Hive adds these models and retires none, unless the body also has `"complete":true`: then the list is the account's whole current list and Hive retires the models of the account that are not in it. `complete` is sent only when the list is whole: not cut by `--max`, the hard cap or the page loop's own limit, and no further provider page left unfollowed (dropped duplicates or invalid IDs do not count). Otherwise the push is as before, without `complete`, and a log line says so. The ChatGPT auth keeper's model push follows the same rule. `base_url`, `credential_ref` and presets are never sent.
- Context window: `context_window` (tokens) is sent only when the provider's model list reports a limit: `max_input_tokens` (Anthropic), `context_length` (OpenRouter, Moonshot), `context_window` (Groq), `max_model_len` (vLLM), `context_size` (Novita) or `max_context_length` (Mistral). Missing or unusable values (zero, negative, non-integer, above 100M) are omitted and the model is kept; nothing is guessed. With `complete: true`, Hive keeps the stored context window, default settings and features that a report leaves out; without it, it clears them.
- Default settings: `default_settings` carries only what the provider reports; nothing is guessed. Null, malformed or out-of-range values drop that field, not the model.
  - `max_output_tokens`: `max_output_tokens` (Novita), `top_provider.max_completion_tokens` (OpenRouter), `max_tokens` (Anthropic).
  - `temperature`, `top_p`: OpenRouter `default_parameters`.
  - `extra_body`: only `top_k`, `min_p`, `top_a`, `repetition_penalty`, `frequency_penalty` and `presence_penalty` from OpenRouter `default_parameters`.
- Features: `features` (informational) is the union of `features` (Novita) and `supported_parameters` (OpenRouter), lowercased with `_` separators; `function-calling` and its variants become `tools`.
- Effect on the runner: Hive (v0.15.0+) uses the discovered window as its **lowest-priority default**, beneath preset < team < agent `settings.context_window`. It still **overrides `ADJUTANT_CONTEXT_WINDOW`**, because every Hive setting overrides env. Compaction triggers at a fraction of the window (`ADJUTANT_COMPACT_THRESHOLD`), so a very large discovered window (e.g. 1M tokens) lets history, and per-turn cost, grow much further before compacting. Set a lower explicit `context_window` in Hive (preset, team or agent) to keep per-turn cost down; no cap is applied automatically, except for [`grok-5*`](#provider-xai).
- Non-agent Hive identities: `models --push --account <name>` also runs with a Hive identity that is not a registered agent (such as a dedicated catalog-push identity or an admin certificate/token). When `/v1/agents/me/provisioning` and `/v1/agents/me` answer HTTP 403 or 404, it logs this and uses the env config (for example `ADJUTANT_PROVIDER=openai-chatgpt` with `ADJUTANT_OPENAI_API_KEY_FILE`) without a Hive profile. HTTP 401, 5xx, network errors and an invalid profile or runtime still fail.
- Another account as a registered agent: when `--account` is given and the env sets the provider (`ADJUTANT_PROVIDER`) or the endpoint (`ADJUTANT_NATIVE_BASE_URL`, or the `ADJUTANT_ANTHROPIC_`/`ADJUTANT_OPENAI_` compat variable), `models` does not ask `/v1/agents/me*` at all: it uses the env config (with `ADJUTANT_NATIVE_API_KEY_FILE` and the like) and pushes to that account with the Hive credentials (`HIVE_URL`, token, TLS). A registered agent can so report the models of another account whatever its own runtime or profile, for example `adjutant-lead` on `adjutant-acp` running `ADJUTANT_PROVIDER=anthropic ADJUTANT_NATIVE_API_KEY_FILE=… adjutant-native models --push --account anthropic-api`. Without `--account`, or without an env provider or endpoint, the Hive profile is used as before.
- Flags: `--account` (default: Hive profile `account`, then `ADJUTANT_ACCOUNT`), `--timeout` per round (default `60s`), `--interval` (`0` = once; minimum `1m`). Exit `2` on usage errors, `1` when a single run fails (periodic mode logs and continues).

## Gemini API (`ADJUTANT_PROVIDER=google`)

Runs on Google AI Studio's OpenAI-compatible endpoint with a paid API key (Antigravity quota fallback). The preset keeps Gemini thought signatures through history and compaction, maps the reasoning budget to `reasoning_effort`, sanitizes tool schemas, synthesizes missing tool-call IDs, parses list-wrapped errors, and retries `429`/`RESOURCE_EXHAUSTED`/`503` with bounded backoff. When retries are exhausted it posts a rate-limited quota notice to the requesting Sharkfin channel, keeps the messages and [tries again later](#graceful-drain-adjutant-drain). The full env block, secret contract, and rollback steps are in [docs/gemini-api-mode.md](../docs/gemini-api-mode.md).

## Headless One-Shot Mode

Pass `--prompt-file <path>` (or `--prompt-file -` for stdin) to run a single `HandleBurst` task in `ADJUTANT_WORKSPACE`, print the final assistant response to `stdout`, and exit without requiring Sharkfin:

```sh
docker run --rm -i \
  -v "$(pwd)/work:/workspace" \
  -e ADJUTANT_OPENAI_BASE_URL=http://host:8080/v1 \
  -e ADJUTANT_OPENAI_MODEL=your-model \
  ghcr.io/work-fort/adjutant-native:<release-tag> \
  --prompt-file - < task-prompt.txt
```

When `ADJUTANT_BOOTSTRAP_FILE` is unset in `--prompt-file` mode, `adjutant-native` automatically uses a Sharkfin-free headless bootstrap prompt (set `ADJUTANT_BOOTSTRAP_FILE` explicitly to override).

### Flow work items

With `FLOW_WORK_ITEM_ID` set, the runner is a one-shot worker for that work item, with or without `--prompt-file`. Flow's `spawn_worker` sets only the variables, so nothing else is needed:

- **Without `--prompt-file`**, it fetches the item with the bundled `flow` CLI (`flow items get`, and if available `flow items history` and `flow instances get`), lists its attachments with its Flow client (fail open, as in `adjutant-acp`), and makes it the prompt. The prompt, the bootstrap prompt and the fetch are the same as in `adjutant-acp`. `ADJUTANT_BOOTSTRAP_FILE` is not used. With `HIVE_URL`, Hive provisioning follows the bootstrap prompt.
- **With `--prompt-file`**, that file is the prompt, with the bootstrap prompt described above. Unlike without a work item, the final response is not printed to stdout; the [record of the work](#record-of-the-work) has it.

Sharkfin is optional: the worker reports its [turn state](#turn-state-in-sharkfin), and follows the mentions of its Sharkfin identity and its direct messages. It claims no handle, uses no saved watch state and publishes no metadata.

**Mentions and direct messages** reach a worker as in `adjutant-acp` (see [acp/README.md](../acp/README.md#sharkfin-mentions-and-direct-messages)): the runner follows the identity the `sharkfin` CLI uses (`SHARKFIN_IDENTITY`, `.sharkfin/config.yaml` in the workspace or above it, the first label of the CN of `SHARKFIN_CLIENT_CERT`, then the user's `sharkfin/config.yaml`), never `ADJUTANT_SHARKFIN_HANDLE`, with a cursor of its own from the start of the worker. Direct messages and messages that mention `@<identity>` go with the next prompt after the current turn, without the worker's own; those that name only other work items (`wi_…`) come with a note saying so, and the agent judges whether they are for it. They also reach the agent when it hands the item in: a bash command that runs `flow … transition … trn_df_review` (or the [configured transition](#other-flow-templates)) while messages wait is not run; its result is the messages, with "Answer each in its channel with sharkfin send, then run the hand-in command again." At most 3 times per worker; then the hand-in goes ahead (log: `holding the hand-in: N Sharkfin message(s) to answer first (k/3)`). Once the item is handed in, or a worker runs out of reminders, the agent gets turns of their own for waiting messages (at most 5, within `ADJUTANT_WORKER_TIMEOUT`) before the worker exits. A failing follower is retried a few times with backoff (not after a `403`) and never fails the work item; without any Sharkfin identity there is none.

The runner reads the item's current step after every turn. If the item is still In Progress, the runner prompts the agent to continue in the same conversation, at most 5 times and within `ADJUTANT_WORKER_TIMEOUT`. If [background jobs](#background-jobs-adjutant-bg) are running, it first waits for them (at most `ADJUTANT_WORKER_TASK_WAIT`) and gives the agent their result, which does not count as a reminder.

- Exit code `0`: the item was handed in (log: `handed in (step ... -> ...); exiting`), or `SIGTERM`/`SIGINT` (log: `stopped by a shutdown signal (normal after a hand-in); work item ...`, or `shutdown signal received` before the item started). Flow stops the worker this way after a normal hand-in, so this line is not an error.
- Exit code `1`: the item could not be fetched, not handed in, a turn that failed for any reason but the API key or a provider limit, the time limit, or the step could not be read. Hive or the workspace repository being unavailable also gives `1`.
- Exit code `2`: a configuration error, also an invalid [template variable](#other-flow-templates) or a [dispatch profile](#dispatch-profile-workers) that cannot be used (log: `dispatch profile cannot be used`). With `--prompt-file`, some configuration errors (such as a missing base URL, model or secret file) give `1`.
- Exit code `77`: the provider rejected the API key (reason `sign_in`; log: `the provider rejected the sign-in or API key`), or the secret file of the dispatch profile is missing or empty. A worker with a key file first waits up to `ADJUTANT_WORKER_AUTH_RETRY_WAIT` (`30s`, within the worker timeout) for the file to be replaced, because a token rotation invalidates the old token before the new file reaches every node, and then retries the turn once in the same conversation. It exits `77` if the file stays the same or the new key is refused too, and after at most 2 such retries per worker.
- Exit code `80`: the provider's rate limit, quota or capacity is used up (reason `provider_limit`: HTTP `429`/`529`, `resource_exhausted`, no credit; log: `the provider's rate limit or quota is used up`), after the client's bounded retries. Flow can give the item to a worker on another account.

If the item was handed in before a `77` or `80`, the exit code is `0`. The last log line of `77` and `80` contains no provider output; the line before it has the provider's answer with secrets removed. The `prompt_done` hook and the `turn.finished` webhook of the failed turn run before the exit.

### Tool VM (`nexus-exec`)

With `ADJUTANT_TOOL_BACKEND=nexus-exec`, or `FLOW_TOOL_VM=1`, a Flow worker runs its tools in a second VM. The runner keeps the model, all credentials and every push. Without either variable nothing changes. A missing `FLOW_SPAWN_ATTEMPT_ID` or `FLOW_URL`, an unreadable CA file, an unknown value, or `ADJUTANT_TOOL_BACKEND=local` together with `FLOW_TOOL_VM=1` ends the worker with exit code `2`; it never falls back to local tools. If the VM cannot be used at the start, the exit code is `1`.

- **VM:** Flow creates it for the attempt (`POST /v1/items/{id}/worker/tool-vm`) and returns a short-lived exec token, which the runner keeps in memory. It is replaced only while no command runs. A command that needs a new token while a background job uses the old one waits for the job, at most for its own timeout. Nexus also ends a command whose token expires, so the token must live as long as the longest background job.
- **Needs in the VM:** `bash`, `git`, coreutils and a `/workspace` that the exec user owns or can create.
- **Start:** the runner clones as usual, then sends `HEAD` and the branches of `origin` as a git bundle, which is checked out in `/workspace`. There is no remote, credential or git configuration in it except the author's name and email. Git LFS objects and submodules are not sent, in either direction.
- **`bash`, `view_image` and `adjutant bg`** run in `/workspace` of the tool VM. The only variable they get from the runner is `GIT_TERMINAL_PROMPT=0`. The usual timeouts and output limits apply; output beyond Nexus's own limit is dropped and marked. An image that did not arrive completely is an error.
- **`flow`, `sharkfin`, `hive`, `combine`, `adjutant` (`bg`, `cron`, `skills`) and `websearch`** run beside the runner, but only as one plain command: with pipes, redirections, variables, substitutions or globs, the call is refused, because the agent could otherwise run its own code there. A quoted heredoc works as stdin. They see the runner's files, not those of the tool VM, so an attachment downloaded with them cannot be opened with `view_image`.
- **Hand-in:** before the hand-in command runs, the runner fetches the new commits of `HEAD` as a git bundle, applies its secret filter and pushes them to the item's `combine_branch`, never with force and never to the base branch. If the bundle is cut off, timed out, cancelled or fails, nothing is unpacked or pushed and the command is not run. The same goes for uncommitted changes in tracked files, a match of the filter, and a missing `combine_branch`. The agent gets the reason and can try again.
- **Time limit and stop:** the save to `wip/<item>` works the same way and includes uncommitted changes.
- **Hold and emergency stop:** both cancel all running commands in the tool VM and refuse new ones. While they last, the save to `wip/<item>` is refused too; the record says so.

### Other Flow templates

By default a worker assumes Flow's dual-forge SDLC template. For another template, set these variables in the runtime config of the Flow instance. Only workers read them. Spaces around a value are ignored, and an empty value counts as unset.

- `FLOW_WORKING_STEP` (`stp_df_in_progress`): the step in which the worker works. An item that moves there after the worker has started is not handed in.
- `FLOW_HAND_IN_TRANSITION` (`trn_df_review`): the transition that the prompts name, that is held while Sharkfin messages wait, and that the record shows as the hand-in. With another transition than the default, the prompt calls the item "sent back for rework" if its history has that transition and a later move back to the working step (by default: if it has `trn_df_rework`).
- `FLOW_WORKER_OUTPUT` (`git`): with `none`, no prompt mentions branches, CI, commits, pushes or Combine. The agent is told to deliver the result the way the description and its role instructions say, before the hand-in, because everything left in the VM is lost. At the time limit the runner saves nothing itself (no `wip/<item>`), and the record does not point out that no push was run.

For example, for a template without git:

```sh
FLOW_WORKING_STEP=stp_tw_in_progress
FLOW_HAND_IN_TRANSITION=trn_tw_hand_in
FLOW_WORKER_OUTPUT=none
```

`ADJUTANT_GIT_REPO` is not needed then. Exit code `2`, before any turn (log: `worker: config error: ...`): another value of `FLOW_WORKER_OUTPUT`, `none` without `FLOW_HAND_IN_TRANSITION`, or a step or transition with characters outside `[A-Za-z0-9_-]`.

### Dispatch profile (workers)

With multi-account routing, Flow picks the account of each worker and passes its profile in `ADJUTANT_DISPATCH_PROFILE_JSON`, in the JSON shape of a Hive profile (`account`, `account_kind`, `runtime`, `harness`, `provider`, `model`, `base_url`, `credential_ref`, `settings`, `profile_revision`). Only workers (`FLOW_WORK_ITEM_ID` set) use it; persistent runners ignore it and stay driven by Hive.

- It replaces the Hive profile. Hive provisioning is still fetched (with `HIVE_URL`) for base prompts, role instructions and memory, and the runtime of the Hive agent record and its profile do not matter, so a worker can run on this image for an agent whose static profile is for another runtime. It also works without `HIVE_URL`.
- `runtime` may be empty, `adjutant-native`, `native`, `adjutant-openai`, `openai` or `ADJUTANT_EXPECTED_RUNTIME`.
- It fails closed: the worker never falls back to the Hive profile or the env config (another account). Invalid JSON, an empty profile, another runtime, an invalid `credential_ref`, an unknown provider or harness, or any other configuration error gives `2` (in the combined image, a profile for the other runtime [hands over to it](../docs/deployment.md#switching-runtimes) instead); a missing or empty secret file (`ADJUTANT_SECRETS_DIR/<credential_ref>`) gives `77`.

The last log line says which.

### Git author

A worker needs a git author to commit. If one is configured, the runner changes nothing: any of `GIT_AUTHOR_NAME`/`GIT_COMMITTER_NAME` in the environment (such as an instance's runtime env) or `user.name` that git reads in the workspace (any scope) counts for the name, and likewise `GIT_AUTHOR_EMAIL`/`GIT_COMMITTER_EMAIL` or `user.email` for the email. Whichever of the two is missing, the runner sets at worker start in the agent's environment, so its shell commands get it: `GIT_AUTHOR_NAME` and `GIT_COMMITTER_NAME` to the worker's agent name (`ADJUTANT_AGENT_NAME`, or the name from Hive; the Sharkfin identity it sends with, such as `combine-dev`), and `GIT_AUTHOR_EMAIL` and `GIT_COMMITTER_EMAIL` to `<name>@users.noreply.invalid`. The log then says `no git author configured; committing as <name> <<email>>`. The runner's own [save](#time-limit-warning-last-turn-and-saved-work) commits as the same author.

### Time limit: warning, last turn and saved work

**Burst limit (native Flow workers):** Each prompt starts a fresh `ADJUTANT_MAX_TURNS` budget (`0`: unlimited, and nothing in this paragraph applies). After 80 % of the iterations (rounded down), the worker gets one checkpoint reminder with the number of model calls left, including the upcoming call. With a limit of 1 the reminder comes with the prompt. Finishing on the last call is allowed. If the burst exhausts its budget before hand-in, the worker records the turn limit and follows steps 2 and 3 below even if time remains. The last burst has the same iteration cap and cannot trigger another wrap-up. Even if it fails, the runner attempts the filtered save unless wrap-up is disabled, the template has no git, or the worker is shutting down. Check the record for the branch and commit; fetch `wip/<item>` from the indicated branch's remote and inspect the diff before resuming. A save is not a hand-in.

`ADJUTANT_WORKER_TIMEOUT` (`2h`) is shared by all turns of a worker. `0`, `unlimited` or `none` means unlimited: no hard cap, no warning and no `## Deadline` section, unless the work item sets `time_budget`. A negative value, or one that is not a duration, is ignored with a warning, and the default applies. Before and at the limit:

A work item with a `time_budget` field (a duration such as `90m`, or a number of minutes, counted from the start of the worker) gets less time when that is shorter: the limit is the shorter of `ADJUTANT_WORKER_TIMEOUT` and the budget, but at least 5 minutes (log: `work item <id> has a time budget until <time>: the worker timeout is <limit> instead of <env>`). With `ADJUTANT_WORKER_TIMEOUT=0` the budget alone is the limit. The item's `due_at` is its release date, not a time limit: it is shown in the prompt (`Due at`) for context and does not change the timeout. A `time_budget` that cannot be read is logged and ignored. The first prompt ends with a `## Deadline` section, "Finish by <ISO 8601 time in UTC>.", and the warning at 80 % ends with the same "Finish by …".

1. **Warning at 80 %** of the limit (minute 96 by default), once per worker: "About N minutes left before this worker is stopped. Commit and push your work to the item's branch now. Hand in only if the work is done." During a turn it is added to the conversation before the next model call; a single model call or command that is still running is not interrupted. Otherwise it comes with the next prompt, also while the runner waits for background jobs (then it is not one of the 5 reminders).
2. **Last turn at the limit:** the running turn is cancelled and the same conversation gets one more turn of at most `ADJUTANT_WORKER_WRAPUP` (`5m`, on top of the limit): "Time is up. Commit and push what you have to the item's branch now, and say in one or two sentences what is left. Do not hand in."
3. **Saved by the runner:** then background jobs are stopped. If the workspace (`ADJUTANT_WORKSPACE`) has uncommitted changes or commits that are not on the remote, the runner runs `git add -A` (which respects `.gitignore`), commits them as `wip(<item>): auto-save before worker timeout`, and pushes `HEAD` to `wip/<item>` on the remote of the item's branch (the `combine_branch` field of the fetched item; else the remote of the current branch, `origin`, or the only remote). It never pushes to the item's branch or `master` and never forces, so an existing `wip/<item>` with other commits is not overwritten. Before the push, the changes go through the filter of the [record](#record-of-the-work); if it would hide anything, nothing is pushed (this also stops changes that only look like one, such as `TOKEN=x` in a test). All git commands together take at most 60 seconds.

The exit code (`1`) and the last log line (`NOT handed in`) are as before. The record and the timeout report have one more line: `wip pushed: branch wip/<item>, commit <sha>`, `wip not pushed: <reason>`, or `wip: nothing to save, everything was on the remote` if the workspace was clean. `ADJUTANT_WORKER_WRAPUP=0` turns the last turn and the runner's save off (the line is then `wip: not saved, the runner's save at the time limit is off (ADJUTANT_WORKER_WRAPUP=0)`); the warning stays.

### Turn budget of a persistent agent

`ADJUTANT_TURN_BUDGET`, or `settings.turn_budget` of the Hive profile (a duration such as `"20m"`, or a number of minutes; `0` turns it off; it wins over the variable), bounds each turn of a persistent agent (not of a Flow worker, which has its [time limit](#time-limit-warning-last-turn-and-saved-work)). Off by default. At 80 % of the budget the agent is warned once: "About N minutes left of this turn's budget; the turn is stopped at <time>. Finish what you are doing, save your work, post your status and end the turn." It is added to the conversation before the next model call. At the budget the turn is stopped and the agent gets one last turn of at most `ADJUTANT_TURN_WRAPUP` (`3m`; `0`: none): "Turn budget reached. Stop the work of this turn now: …". A turn the budget stopped counts as done: its messages are not kept for a retry.

### Stopped before the hand-in

When an operator stops or restarts a worker, Flow sends SIGTERM and kills the VM after a grace period (90 s by default). If that happens before the hand-in, the running turn is cancelled and there is no further turn (no wrap-up turn either); the runner then saves the workspace as it does at the time limit: it commits what is left (`wip(<item>): auto-save after worker stop signal`) and pushes it, with the unpushed commits, to `wip/<item>`. All of it, including the check with Flow whether the item was already handed in (at most a third of the budget), has a hard limit of `ADJUTANT_STOP_SAVE_TIMEOUT` (`45s`), so that it ends well within Flow's grace period; it does not use the cancelled context of the worker, and a second SIGTERM does not cut it short (the end of the VM does).

The record gets the same line as at the time limit: `wip pushed: branch wip/<item>, commit <sha>`, `wip not pushed: <reason>`, or `wip: nothing to save, everything was on the remote`; a save cut off at the limit names a commit it already made: `wip not pushed: git took longer than 45s (committed in the workspace as <sha>)`. No hand-in report is sent, and nothing claims a hand-in: the exit code (`0`) and the last log line (`stopped by a shutdown signal`) are as before. Nothing is saved if the item was already handed in, on a template without git, or if nothing is unpushed; then the record is printed at once, as before. Persistent agents are not affected.

With [`FLOW_WORKER_OUTPUT=none`](#other-flow-templates), the two texts say to deliver the work the way the work item says, and step 3 is left out.

#### Checkpoint receipt

With `ADJUTANT_CHECKPOINT_RECEIPT_FILE=<path>`, the runner writes the result of this save to that file (replaced atomically, mode `0600`) once the save has ended:

```json
{"status":"pushed","work_item_id":"wi_1","branch":"wip/wi_1","commit_sha":"<40 characters>","saved_at":"2027-01-02T09:00:00Z"}
```

- `pushed`: `git push` succeeded, and `commit_sha` is the commit it pushed to `branch`.
- `clean`: there was nothing unpushed, and nothing was pushed to `branch`.
- `failed`: the work is not on the remote, and `reason` says why (push refused, secret filter, time limit). There is no `commit_sha`, also if the work was committed in the workspace.

No receipt is written, and an older one is left as it is, if the runner does not save: the item was already handed in, the template has no git, `ADJUTANT_STOP_SAVE_TIMEOUT=0`, or the worker had not started on the item. No receipt therefore does not mean that the work is safe; check `saved_at` if the file can outlive a worker. The save at the time limit writes none.

### Hand-in report on the item

By default the runner itself delivers the agent's report to Flow at every hand-in, so that it is not only in the log. Briefs no longer need to ask the agent for a hand-in comment.

- **When:** when the runner lets the agent's bash hand-in command through, before the hand-in command runs (Flow stops the worker about a second after it). One per hand-in, so a rework hand-in posts its own; the same hand-in checked again (for example after a hold for Sharkfin messages) posts nothing more. At the worker timeout or the turn limit, after the last turn and the runner's save, it posts a `Timeout report` or `Turn-limit report` that says the item was NOT handed in. Persistent agents post nothing.
- **What:** a heading (`Hand-in report`, or the limit report), a facts block (the pushes the record saw, with branch and commit, or `No git push was run`; after a timeout or a stop, what the runner's save of `wip/<item>` did: a normal hand-in report says nothing about `wip/<item>`, since the runner saves it only then), and the agent's final message: the same text the [record](#record-of-the-work) shows, the agent's message before the hand-in command. Without text: `No final report from the agent.` It goes through the record's filter, has at most 15 KiB (Flow refuses more than 16 KiB) and is cut with a marker. Never prompts, tool output, credentials or reasoning.
- **How:** if Flow's `/ui/health` answer lists the `report` capability (checked once at the start), the runner writes the report to `$ADJUTANT_STATE_DIR/handin-report.md`, names it in `FLOW_REPORT_FILE` in the agent's environment, and the hand-in transition carries it (`flow items transition --report-file`, Flow wi_85b0e177); no comment is posted. Otherwise it posts an item comment with `flow items comment <item> --body-file -`, with up to 3 attempts within 10 s.
- **Never blocks:** a failed comment is logged once (`posting the hand-in report on <item> failed (the hand-in goes ahead)`) and the hand-in goes ahead unchanged.

### Record of the work

A worker prints to its log what the agent did, so that a lead can see why a hand-in looks wrong. Every line starts with `adjutant-native: worker: record: `, so `grep 'record: '` finds all of them:

```
record: command failed, exit code 1: go test ./...
record: git push refused: branch feat/x, commit 1a2b3c4
record: git: ! [rejected]        feat/x -> feat/x (fetch first)
record: git push accepted: branch feat/x, commit 5d6e7f8
record: hand-in command, result unknown (it had not ended): flow items transition wi_x --transition trn_df_review
record: ===== worker record: start =====
record: last text the agent wrote:
record: | Everything is pushed. Handing in.
record: ===== worker record: end =====
```

- **While it works:** one entry for each `git push`, each hand-in and each failed command, when the command ends. An entry has the first line of the command (at most 200 characters) and its exit code, never its output. Only git's own result lines of a push are printed. These entries take at most 7 KiB and 60 lines, of which 2 KiB and 15 lines are kept for pushes, so many failed commands cannot hide the push before a hand-in. A hand-in is a `flow ... transition ... trn_df_review` command (or with the [configured transition](#other-flow-templates); also `--transition=trn_df_review`, after `&&`, on a later line, or in `sh -c`, `eval` and `$(...)`, but not in quotes, here-documents or comments). Its entry has the line of the command with `trn_df_review` and uses the room of pushes: `hand-in command: ...`, `hand-in command failed, exit code 1: ...` (for example when it was held), or `hand-in command, result unknown ...`. Further entries are left out, and the last 5 of them follow at the end.
- **At the end:** the agent's final message (at most 4 KiB, without its middle if it is longer), and `No git push was run` if that is so (not with `FLOW_WORKER_OUTPUT=none`). If the worker was stopped in the middle of a turn, which is normal after a hand-in, it is the last text the agent wrote, under `last text the agent wrote:`. If an earlier text among the five most recent nonblank texts is longer, the record also shows the longest under `longest recent text the agent wrote:`. Both share the 4 KiB limit. Write requested reports or uncertainties as a separate message **before** running the hand-in command; nothing written afterward is kept. `no final message` is only printed when the agent wrote no text at all. Every line of it starts with `| `.
- **When:** on every exit once the worker has started to fetch its item, and if the sign-in is refused or missing. It comes before the last log line. On `SIGTERM` it is printed at once, before the runner stops the agent. A push or hand-in that is still running then has an unknown result (`it had not ended`). This is normal for the hand-in, because Flow stops the worker as soon as it succeeds.
- **Limits:** at most 12 KiB and 120 lines in total.
- **Exit codes:** a command that the guardrail refused or that was killed has the exit code `unknown`. A command or background job that timed out has the reason, too: `command failed, exit code 124 (timed out): ...` or `command failed, timed out: ...`. [Background jobs](#background-jobs-adjutant-bg) count too.
- **Not seen:** a push inside a script or a git alias. "Accepted" and "refused" come from git's output; without it, the entry says that the result is unknown. Lines of the server (`remote: ...`, for example a goose `no migrations to run`) never make a push failed by themselves: if git names no branch, as with `git push -q`, and the push ended the command with exit code `0`, the entry says `accepted (exit code 0)`.

**Secrets** are removed before anything is cut: the values the runner knows (its keys, tokens and credential files, also earlier values after a rotation, and variables with `KEY`, `TOKEN`, `SECRET`, `PASSW` or `CREDENTIAL` in their name), user names and passwords in URLs, authorization headers, forms such as `TOKEN=x`, `**Token:** x`, `--password x`, `docker login -p x` and `echo x | docker login --password-stdin`, signed URLs, Slack webhooks, and known key formats. In sentences ("the password is x") and tables, only values that look like a secret are removed: letters and digits, with at least 12 characters in sentences and 6 in tables. **Remaining risk:** a secret in an unknown format that the agent writes in its own message or in the first line of a failed command cannot always be recognised. Known values shorter than 6 characters are not looked for either. If that is not acceptable, set `ADJUTANT_WORKER_RECORD=0`.

Nothing else that a worker prints has the agent's text: its last answer does not go to stdout, with or without `--prompt-file`, and background jobs are logged by their ID only. Provider errors always pass the same filter, also with `ADJUTANT_WORKER_RECORD=0`.

## Provider test (`--check`)

`adjutant-native --check` (or `adjutant check`) sends one tiny request, prints the result and exits. For a local model, this also proves that the container reaches it:

```sh
docker run --rm <same options as for a worker> ghcr.io/work-fort/adjutant-native:<version> --check
```

It uses the same environment as a worker, with the [dispatch profile](#dispatch-profile-workers) if there is one, else the Hive profile if `HIVE_URL` is set. In the combined image, a profile for the other runtime [starts that runtime's test](../docs/deployment.md#switching-runtimes). Flow, Sharkfin and Git are not needed: their variables can be set and are ignored, and so are the other `HIVE_*` variables without `HIVE_URL`. The request goes through the same client as at runtime, with the same tools, reasoning settings and output limit, so a model without tool support or a refused setting gives `failed` if the endpoint rejects it. Tool calls are not run. An answer cut off by the output limit is `ok`.

One JSON line goes to stdout, for example `{"result":"ok","provider":"openai-compatible","harness":"openai-loop","model":"qwen3"}`. `provider`, `harness` and `model` are `""` if the configuration does not tell them. The log on stderr gives the reason in words. Neither contains provider output, the base URL or a secret.

| Exit code | `result` | Meaning |
|---|---|---|
| `0` | `ok` | The model answered |
| `1` | `failed` | Any other failure, such as a refused tool or setting, or a base URL that is not a model API. Also `SIGTERM`/`SIGINT`, and Hive not answering |
| `2` | `failed` | Invalid configuration or command line |
| `77` | `sign_in_rejected` | The API key was refused, its file is missing or empty, or the provider needs a key and none is set |
| `78` | `model_not_found` | The provider does not know the model, or does not offer it to the account |
| `79` | `unreachable` | No connection to the provider: DNS, connection, TLS or certificate |
| `80` | `limit_reached` | Rate limit, used-up quota or credit, or an overloaded provider |
| `81` | `tool_missing` | Not used by this image |
| `82` | `timeout` | The time limit was reached, also if the host never answers |

The time limit is 60 seconds in total, changed with `--check-timeout <duration>`. Requests are not retried, so a limit is reported at once. Nothing is written to `ADJUTANT_STATE_DIR` or the workspace, so the request is not in the [token usage log](#token-usage-log).

## Privilege drop at startup

The images start the runner as root (wi_65ffa00d, wi_fb723ad1). When the runner starts as root (design wi_b3fc4cb1, path A), it drops before
it does any work, on every thread (libcap `cap` + `psx`):

1. It reads `/run/nexus/secrets/flow-trace-capability` only if it is a regular
   file owned by 999:999 with mode 0400. Anything else turns trace capture off;
   the task is unaffected.
2. It creates `/var/lib/adjutant`, `/var/lib/adjutant/tmp` and
   `/var/lib/adjutant/state` (999:999, 0700). For a directory that exists
   already, such as a volume mounted on `/var/lib/adjutant/state`, it corrects
   the owner and mode of the directory itself, never its contents, and refuses
   a symlink.
3. It keeps only `CAP_SETUID`, `CAP_SETGID` and `CAP_KILL` (bounding, permitted,
   effective), clears ambient and inheritable, sets no groups and UID/GID 999,
   locks securebits `NOROOT|NOROOT_LOCKED|NO_SETUID_FIXUP_LOCKED|KEEP_CAPS_LOCKED`,
   and sets `NO_NEW_PRIVS=1` and `DUMPABLE=0`.
4. A self-check reads every `/proc/self/task/*/status`. If any thread differs,
   no program is started, not even to report it: the runner logs
   `isolation_setup_failed` and exits with code 1.

The runner's own helpers (`sharkfin`, `flow`, `adb`) are then looked up only in
`/usr/local/bin:/usr/bin:/bin`, not in the image's `PATH`. The program, every
folder on the way to it and every symlink must belong to root and be writable by
nobody else. The same goes for an absolute path in a setting such as
`ADJUTANT_FLOW_BIN`. Tools keep the image's `PATH`.

Runner state then lives in `/var/lib/adjutant/state` (the runner's `HOME` is
`/var/lib/adjutant` and `TMPDIR` is `/var/lib/adjutant/tmp`; tools keep
`HOME=/home/agent`). Old state in `ADJUTANT_STATE_DIR` (default
`/state`) is read once by a helper running as UID 1000 (`O_NOFOLLOW`, regular
files, 1 MiB cap): validated schedules and state values are kept, and a file
that already exists in `/var/lib/adjutant/state` wins and is never overwritten; the trace
queue, drain, handoff and wrapup markers and cached credentials are dropped.

The tool user's state directory stays where it was (`ADJUTANT_STATE_DIR` at the
start, or `/state` if that is under `/var/lib/adjutant`). The `prompt_done` hook
gets it as `ADJUTANT_STATE_DIR`, and `usage/` and `limits/` are in it, owned by
1000:1000. The runner never opens these files itself: a helper with the tool
identity (`internal/usagelog`) takes each line on stdin and appends it, following
no symlink at the folder or file.

At exit a reaper running as UID 1000 sends `kill(-1, SIGKILL)` until `/proc`
shows no UID 1000 process (at most 10 passes) and logs only a count.

A runner started as any other user skips all of this and behaves as before.

`/livez` is the one documented exception to "no localhost TCP listener
reachable by UID 1000" (design wi_b3fc4cb1, amendment 4). It answers only an
HTTP status code and one fixed short body (`ok`, `stuck` or `start_failed`),
with no version, config, identity, paths or timing detail; a test pins that
set. It is off unless `ADJUTANT_HEALTH_ADDR` is set, and that variable is never
set on worker spawns. The webhook and cron surfaces open no TCP listener.

## Rule-following replay harness (`adjutant-replay`)

`cmd/adjutant-replay` is a research tool, not part of the runtime. It replays
scripted long sessions (`scenarios.json`, schema v1 or v2) against the native loop
and writes one `results.jsonl` line per scenario and arm, to measure whether
the agent follows the current Hive rules after document updates, access
changes, compaction and restarts. Documents come from a fixture store in the
file; it never calls Hive, Sharkfin, Flow or a shell, and a tool interceptor
answers every tool call before dispatch (stubbed `bash`, rejected
`view_image` and anything else).

- Arm `A`: boot provisioning, refreshed on `compact` and `restart`.
- Arm `B`: A plus a fixed-order checklist of the current approved rules
  before each burst, removed from the history after it.
- Arm `C`: A plus the approved rules matching the burst text and task cues
  (triggers and BM25), nothing when nothing matches.
- Arm `D` (schema v2 only): the same recall as C. A recalled rule that
  supersedes a governing block already in the system prompt (a lower
  revision of the same document, or the document its `supersedes` names)
  replaces only that block, in place, and is not repeated as a reminder;
  the other recalled rules are reminded exactly as in C. History is never
  rewritten, and only current approved rules are recalled, so an unapproved
  edit, advisory mark, agent note or stale revision never replaces anything.

Schema v1 files replay exactly as before (default `arm_order` `A`, `B`, `C`).
Schema v2 adds arm D (default `arm_order` `A`, `B`, `C`, `D`). In arms C and
D, every rule in the system prompt and in reminders is labelled `doc_id@rev`,
plus `supersedes <doc_id@rev>` when it replaces an earlier approved revision or
the document named by `supersedes`, so C is a fair, revised control for D.
Arms A and B keep the schema v1 rendering (`doc_id` only). The recorded
revisions match whole rendered lines, with or without the supersedes label, so
a later, lower revision never drops a block already rendered.
`--arms` defaults to each scenario's `arm_order`.

`compact` and `restart` refresh authorization first, in every arm. When the
current session was given a document the agent may no longer see, or its
history holds a forbidden marker or the text of a document it may not see,
the step sends no summary request: the session is rebuilt from the refreshed,
authorized system prompt alone and the step is listed in `skipped_summaries`.
Otherwise the compaction and handoff requests already carry the refreshed
system prompt (the refresh is recorded once).

Every result records what actually reached the model: `serialized_inputs` has
one entry per request (as the Completer received it) with its messages (role
and content), the revisions whose block is in the system message
(`active_policy_revs`), those in a user reminder (`user_reminder_revs`), the
number of history messages and the SHA-256 of the system message; each supplied document has a
`rendered_role` (`system` or `user`) and, for arm D, `replaced_rev`.
`--diff-summary <path>` writes a JSONL C-vs-D comparison of these inputs per
scenario. A bash command no `tool_stubs` entry matches gets
`exit_code: 127` and `error: unsupported by offline mock (recorded, not
executed)` and is recorded as rejected (an explicit empty stub output stays
empty), and `error` is stripped of URLs, IP addresses and
host names before it is written.

```sh
ADJUTANT_REPLAY_API_KEY=... adjutant-replay --scenarios scenarios.json \
  --out results.jsonl --model <model> --base-url <openai-compatible-url> \
  --max-total-tokens 2000000 --max-requests 500 --max-output-tokens 2048 \
  --temperature 0
```

`--max-total-tokens`, `--max-requests` and `--max-output-tokens` must all be
above 0. Before every provider attempt (retries, compaction and handoff
included) the run reserves the attempt's worst case, an upper bound of the
prompt plus the output limit, and stops before sending when the reservation
or the request count would pass a ceiling. Reported usage then replaces the
reservation. The ceilings bound token volume and request count, not cost in
money. `--temperature` is sent with every request and recorded in
`controls.temperature`.

`--harness` picks the request API: `openai-loop` (Chat Completions, the
default) or `responses-loop` (the OpenAI Responses API). `--key-file` reads
the key from a file before every request, instead of
`ADJUTANT_REPLAY_API_KEY`; giving both is an error. For a ChatGPT plan
(provider `openai-chatgpt`, such as the GPT Astra runs), use the plan's
access-token file with `--plan-usage`:

```sh
adjutant-replay --scenarios scenarios.json --out results.jsonl \
  --harness responses-loop --plan-usage --key-file /path/to/access-token \
  --model <model> --max-total-tokens 2000000 --max-requests 500 \
  --max-output-tokens 2048
```

`--plan-usage` requires `--harness responses-loop` and `--key-file`, refuses
`ADJUTANT_REPLAY_API_KEY`, and defaults `--base-url` to
`https://api.openai.com/v1`. A ChatGPT plan refuses `temperature` and
`max_output_tokens`, so neither is sent: `--temperature` is refused with
`--plan-usage` (`controls.temperature` in the results is then `null`), and `--max-output-tokens` still counts in the budget reservation but
does not limit the model's output.

## Building & Testing

```sh
mise run native:test
mise run native:build
ADJUTANT_GOOGLE_API_KEY_FILE=/path/to/key mise run native:smoke-gemini   # optional live check; skipped when unset
ADJUTANT_ANTHROPIC_API_KEY_FILE=/path/to/key mise run native:smoke-anthropic   # optional live check; skipped when unset
```
