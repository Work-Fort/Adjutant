# Adjutant — Minimal ACP Runner

Image: `ghcr.io/work-fort/adjutant-acp`

Thin Go supervisor (`CGO_ENABLED=0`) that runs stdio Agent Client Protocol (ACP) coding agents (`agy acp` first, `claude-agent-acp` or generic stdio ACP binaries next) inside containers/VMs with zero inner `bwrap`, `sharkfin watch --once --burst 3s` wake-ups, and persistent `/state` credential storage.

Because `agy` (`antigravity-cli`) and `claude-agent-acp` (via `@anthropic-ai/claude-agent-sdk`) depend on proprietary binaries/SDKs, the public `adjutant-acp` image ships only the open-source `registry.fedoraproject.org/fedora-minimal:45` runtime + Node.js 22 (`nodejs`/`nodejs-npm`) + WorkFort CLIs (`sharkfin`, `hive`, `combine`, `flow`, `starport`, `scope-browser`) + standardized Bash tools (`rg`, `fd`, `jq`, `yq`, `git-lfs`, `ps`, `lsof`, `ip`, `zstd`, `unzip`, `patch`, `mise`) + `adjutant-acp` supervisor; mount `/opt/workfort/tools` read-only (populated by `adjutant-tools-updater`, checked first at `$ADJUTANT_TOOLS_DIR/bin/agy` or `$ADJUTANT_TOOLS_DIR/bin/claude-agent-acp`), mount binaries read-only, or point `ADJUTANT_ACP_BIN` to a custom binary path.

## Environment Variables

| Variable | Required | Default | Purpose |
|---|---|---|---|
| `ADJUTANT_ACP_BIN` | no | `<ToolsDir>/bin/agy` (`agy`), `<ToolsDir>/bin/claude-agent-acp` (`claude-agent-acp`) or `<ToolsDir>/bin/copilot` (`copilot`), else `/usr/local/bin/...`; `grok`: see [Grok Build](#grok-build-grok) | Path to mounted ACP CLI binary |
| `ADJUTANT_TOOLS_DIR` | no | `/opt/workfort/tools` | Shared tools directory checked for `bin/<cli>` (`bin/` also on `PATH`) |
| `ADJUTANT_ACP_MODE` | no | `agy` | `agy`, `claude-agent-acp` (or `claude`), `copilot` (GitHub Copilot CLI, see [GitHub Copilot](#github-copilot-copilot)), `grok` (Grok Build CLI, see [Grok Build](#grok-build-grok)), or `generic` |
| `ADJUTANT_PROVIDER` | no | provider of the mode | Only shown as `provider` in the [agent metadata](#agent-metadata-in-sharkfin): `anthropic`, `google`, `openai-compatible`, `github-copilot` or `xai`. Other values are not published. A Hive profile overrides it |
| `ADJUTANT_ACP_ARGS` | no | mode default (`copilot`: `--acp --stdio`, plus `--available-tools` / `--excluded-tools` when set below; `grok`: `agent --no-leader stdio`) | Explicit space-separated args passed to `ADJUTANT_ACP_BIN` |
| `ADJUTANT_AGENT_NAME` | no | `adjutant-acp` | Identity name used in bootstrap prompt when `HIVE_URL` is unset (overridden by Hive `.Name` when set) |
| `ADJUTANT_SHARKFIN_HANDLE` | no | auto (`agent-<project>-<runtime>`) | Override Sharkfin role handle claimed once at boot (`sharkfin handle claim <h>`) and kept across routine restarts (no release on `SIGTERM`; Sharkfin's listen grace covers the gap; step down with `sharkfin handle release <h>`); set to empty string (`""`) to skip |
| `ADJUTANT_PROMPT_TIMEOUT` | no | `15m` | Hard wall-clock cap per ACP turn |
| `ADJUTANT_IDLE_TURN_TIMEOUT` | no | `5m` | Inactivity cap with zero ACP stdout updates before sending `session/cancel` (`<= 0` disables) |
| `ADJUTANT_SELF_TURN_QUIET` | no | `30s` | Silence that ends a [self-started turn](#self-started-turns) of an agent that does not report the end itself (not used for Claude) |
| `ADJUTANT_BASH_DEFAULT_TIMEOUT_MS` | no | `120000` | `BASH_DEFAULT_TIMEOUT_MS` merged into `$CLAUDE_CONFIG_DIR/settings.json` for Claude ACP modes |
| `ADJUTANT_BASH_MAX_TIMEOUT_MS` | no | `300000` | `BASH_MAX_TIMEOUT_MS` merged into `$CLAUDE_CONFIG_DIR/settings.json` for Claude ACP modes |
| `ADJUTANT_CLAUDE_SETTINGS_JSON` | no | — | JSON object deep-merged into `$CLAUDE_CONFIG_DIR/settings.json` for Claude ACP modes (see [deployment](../docs/deployment.md#claude-code-settings-overlay)) |
| `ADJUTANT_CLAUDE_SETTINGS_JSON_FILE` | no | — | File with such a JSON object; `ADJUTANT_CLAUDE_SETTINGS_JSON` takes precedence |
| `ADJUTANT_PREEMPT_GRACE` | no | `15s` | Minimum active turn age before direct human `@mention` bursts issue `session/cancel` for a clean medium redirect (preserves the live `sessionId` when the cancel reply lands within grace, resetting the session only on timeout or exit) |
| `ADJUTANT_STATE_DIR` | no | `/state` | Private writable directory for `/state/gemini`, `/state/claude`, `/state/copilot`, `/state/grok` and the runner's own state. After a root start, runner state is in a folder of its own: see [Privilege drop at startup](#privilege-drop-at-startup) |
| `ADJUTANT_GEMINI_DIR` | no | `/state/gemini` | Writable persistent `--gemini-dir` passed to `agy acp` |
| `ADJUTANT_GEMINI_TOKEN_FILE` | no | — | Opt-in shared Antigravity token file (e.g. `/run/workfort-auth/gemini/antigravity-oauth-token`) atomically copied (`0600`) into `ADJUTANT_GEMINI_DIR/antigravity-cli/antigravity-oauth-token` and used as the default `pending-auth` sentinel |
| `ADJUTANT_CLAUDE_CONFIG_DIR` | no | `/state/claude` | `CLAUDE_CONFIG_DIR` passed to `claude-agent-acp` |
| `ADJUTANT_CLAUDE_CREDENTIALS_FILE` | no | — | Opt-in shared Claude credentials file (e.g. `/run/workfort-auth/claude/.credentials.json`) atomically copied (`0600`) into `ADJUTANT_CLAUDE_CONFIG_DIR/.credentials.json` and used as the default `pending-auth` sentinel when `ANTHROPIC_API_KEY_FILE` is unset |
| `ANTHROPIC_API_KEY_FILE` / `ANTHROPIC_API_KEY` | no | — | Mode `0600` key file (preferred) or env var for `claude-agent-acp` (skips OAuth `.credentials.json` sentinel when set) |
| `ADJUTANT_COPILOT_CONFIG_DIR` | no | `/state/copilot` | `COPILOT_HOME` of the Copilot CLI (`copilot` mode): its sign-in (`config.json`) and the Adjutant guard hook (`hooks/adjutant-guard.json`) |
| `ADJUTANT_COPILOT_GITHUB_TOKEN_FILE` / `COPILOT_GITHUB_TOKEN` | no | — | GitHub token for the Copilot CLI: a mode `0600` file (preferred; it wins when both are set, read anew for every session so a rotated token is used) or the variable. Given to the CLI only as `COPILOT_GITHUB_TOKEN` in its environment, never in its arguments or the log. Without either, the CLI uses its own sign-in in `ADJUTANT_COPILOT_CONFIG_DIR` |
| `ADJUTANT_COPILOT_AVAILABLE_TOOLS` | no | — | Passed as `--available-tools <value>` to the Copilot CLI |
| `ADJUTANT_COPILOT_EXCLUDED_TOOLS` | no | — | Passed as `--excluded-tools <value>` to the Copilot CLI |
| `ADJUTANT_GROK_CONFIG_DIR` | no | `/state/grok` | `GROK_HOME` of the Grok Build CLI (`grok` mode, mode `0700`): its sign-in (`auth.json`), its conversations and the Adjutant guard hook (`hooks/adjutant-guard.json`) |
| `ADJUTANT_GROK_AUTH_FILE` | no | — | Shared Grok sign-in (the `auth.json` that the keeper publishes), copied atomically (`0600`) to `<grok-config-dir>/auth.json` before each session and when it changes. It wins over `XAI_API_KEY`. Never use a file that still has its refresh token: each use replaces that token, so copies would sign each other out |
| `GROK_EXECUTABLE` | no | `<ToolsDir>/bin/grok`, then `PATH`, then `/usr/local/bin/grok` | Path of the Grok Build CLI |
| `XAI_API_KEY` | no | — | xAI API key, billed per use. Used only in `grok` mode without a Hive profile and without `ADJUTANT_GROK_AUTH_FILE`; otherwise removed |
| `CLAUDE_CODE_EXECUTABLE` | no | `<ToolsDir>/bin/claude` if present | Explicit `claude` binary path passed to `claude-agent-acp` |
| `ADJUTANT_AUTH_SENTINEL` | no | `<gemini-dir>/antigravity-cli/antigravity-oauth-token` (`agy`) or `<claude-config-dir>/.credentials.json` (`claude-agent-acp` without API key); `copilot`: the token file, none with `COPILOT_GITHUB_TOKEN`, else `<copilot-config-dir>/config.json`; `grok`: `<grok-config-dir>/auth.json` or the shared file, none with `XAI_API_KEY` | File polled before starting ACP session (`pending-auth` gate) |
| `ADJUTANT_WORKSPACE` | no | `/workspace` | Working directory for ACP session and Git repo |
| `ADJUTANT_AUTH_SHARE_DIR` | no | `/run/workfort-auth` | Parent of the credential folders that a [Hive profile](#hive-profile) selects with `credential_ref` (Claude, `agy`, `copilot`, `grok`); only its entry names are reported as `auth_refs` by [`adjutant drain --status --json`](#graceful-drain-adjutant-drain) |
| `ADJUTANT_SECRETS_DIR` | no | `/run/secrets` | Folder of secret files (Hive `secret_refs`) used as a fallback by a `copilot` [Hive profile](#hive-profile): `<dir>/<ref>` holds the GitHub token; only its entry names are reported as `secret_refs` by [`adjutant drain --status --json`](#graceful-drain-adjutant-drain) |
| `ADJUTANT_PROFILE_RETRY_INTERVAL` | no | `5s` | First delay between attempts to run on an unusable profile; Hive is polled for a new revision at least every 6 intervals |
| `ADJUTANT_NOTICE_CHANNEL` | no | project of the Hive agent id (`<project>-lead`, `-dev`, `-worker`), else the role handle | Sharkfin channel for the notice about an unusable profile; `none` disables it |
| `ADJUTANT_EXPECTED_RUNTIME` | no | `acp` and the names of the `ADJUTANT_ACP_MODE` agent | Pins the runtime of the Hive agent record; a mismatch exits `2`. When unset, a Hive profile decides instead |
| `ADJUTANT_GIT_REPO` | no | — | Git repository URL cloned into `ADJUTANT_WORKSPACE` |
| `ADJUTANT_GIT_SSH_KEY_FILE` | no | — | Mounted single-repo SSH deploy key (`BatchMode=yes`) |
| `ADJUTANT_GIT_TOKEN_FILE` | no | — | Mode `0600` token file wired via `GIT_ASKPASS` (never in URL/`argv`) |
| `ADJUTANT_PROXY_FILE` | no | — | File with `HTTP_PROXY`, `HTTPS_PROXY` and `NO_PROXY` for the runner and all programs it starts. See [Company proxy and extra certificates](../docs/deployment.md#company-proxy-and-extra-certificates) |
| `ADJUTANT_EXTRA_CA_FILE` | no | — | PEM certificates that the runner and all programs it starts trust in addition to the normal ones |
| `HIVE_URL` | no | — | Optional Hive URL, also for [pauses and emergency stops](#pause-and-emergency-stop-from-hive) (`/v1/agents/me/provisioning` with `/v1/agents/me` `403`/`404` fallback and 10×2s boot retry) |
| `HIVE_TOKEN_FILE` / `HIVE_TOKEN` | no | — | Optional Hive Bearer token (`HIVE_CLIENT_CERT/KEY`, `HIVE_CA_CERT` for TLS 1.3 mTLS) |
| `ADJUTANT_HIVE_MEMORY_MAX_BYTES` | no | `16384` | Max bytes of Hive memory documents hydrated inline on session start (`<= 0` for unlimited) |
| `ADJUTANT_HIVE_TEAM_MEMORY_MAX_BYTES` | no | `8192` | Max bytes of Hive team memory documents hydrated inline on session start, separate from agent memory (`<= 0` for unlimited) |
| `ADJUTANT_HIVE_ORG_MEMORY_MAX_BYTES` | no | `8192` | Max bytes of Hive organization memory documents hydrated inline on session start, a separate budget (`<= 0` for unlimited) |
| `ADJUTANT_HIVE_PROJECT_MEMORY_MAX_BYTES` | no | `8192` | Max bytes of Hive project memory documents hydrated inline on session start, a separate budget (`<= 0` for unlimited) |
| `ADJUTANT_DRAIN_IDLE_TIMEOUT` | no | `15m` | How long a [drained](#graceful-drain-adjutant-drain) runner waits to be stopped before it cancels the drain and resumes work (`<= 0` disables) |
| `ADJUTANT_DRAIN_SOCKET` | no | `<state-dir>/run/adjutant-drain.sock`, where `<state-dir>` is the [folder of runner state](#privilege-drop-at-startup) | Control socket used by `adjutant drain`, which finds the default one by itself. Keep it out of `ADJUTANT_WORKSPACE`; Unix limits the path to 107 bytes |
| `ADJUTANT_TOOLS_SOCKET` | no | `/run/adjutant-tools/tools.sock` when the runner drops privileges itself, otherwise `<state-dir>/run/adjutant-tools.sock` | Tool-only socket used by `adjutant cron`. The runner exports the path to tools; clients dial only this socket and never fall back to the drain socket |
| `ADJUTANT_HEALTH_ADDR` | no | — (off) | Listen address of the [`/livez` endpoint](#liveness-endpoint-livez), for example `:17990` |
| `ADJUTANT_HANDOFF_TIMEOUT` | no | `2m` | Time limit for the turn that saves a [handoff note](#handoff-note) during a drain (`<= 0` disables that turn). Needs `HIVE_URL` |
| `ADJUTANT_RECENT_MESSAGES_MAX` | no | `20` | Most messages in the list of [recent messages](#recent-messages-after-a-restart) (`<= 0` switches the list off) |
| `ADJUTANT_RECENT_MESSAGES_MAX_BYTES` | no | `4096` | Highest size of that list, including its introduction (`<= 0` switches it off) |
| `ADJUTANT_SESSION_START_TIMEOUT` | no | `90s` | Time limit for each step of an agent session start (`initialize`, `session/load`, `session/new`, the model setting), each on its own. A step that runs out fails with an error naming it, e.g. `session/new did not answer within 1m30s`. `<= 0` or unparsable falls back to `90s` |
| `ADJUTANT_CRON_MAX_SCHEDULES` | no | `10` | [Schedules](#reminders-adjutant-cron) that may exist (`<= 0` disables them; saved ones are kept but do not fire) |
| `ADJUTANT_CRON_MIN_INTERVAL` | no | `5m` | Shortest time allowed between two firings of a repeating schedule |
| `ADJUTANT_CRON_MAX_PROMPT_BYTES` | no | `8192` | Highest size of a schedule's prompt |
| `ADJUTANT_PROMPT_DONE_HOOK` | no | `""` (disabled) | Post-turn `prompt_done` hook executable; `auto` = `<ToolsDir>/bin/allot-push`; `off`/`none` force-disable. When unset, enabled only if `ALLOT_HUB_URL` is set **and** `<ToolsDir>/bin/allot-push` exists. See [Post-turn `prompt_done` hook](#post-turn-prompt_done-hook) |
| `ADJUTANT_PROMPT_DONE_ARGS` | no | — | Whitespace-split argv passed to the hook (never put secrets here) |
| `ADJUTANT_PROMPT_DONE_TIMEOUT` | no | `15s` | Hard cap per hook run; on expiry the hook's whole process group is `SIGKILL`ed |
| `ADJUTANT_WEBHOOK_URLS` | no | — (disabled) | Comma-separated `http`/`https` sinks for the `workfort.adjutant.v1` Standard Webhooks (`turn.finished`, `agent.state_changed`). See [Outbound webhooks](#outbound-webhooks-workfortadjutantv1) |
| `ADJUTANT_WEBHOOK_SECRET_FILE` | no | — (unsigned) | File with a Standard Webhooks signing secret (`whsec_<base64>`); sets `webhook-signature` |
| `ADJUTANT_WEBHOOK_EVENTS` | no | `turn.finished,agent.state_changed` | Comma-separated event filter |
| `ADJUTANT_WEBHOOK_TIMEOUT` | no | `5s` | Time limit of one delivery request |
| `FLOW_WORK_ITEM_ID` | no | — | Enables one-shot [ephemeral worker mode](#ephemeral-flow-worker-mode---work-item) for this Flow work item (overridden by `--work-item`) |
| `FLOW_INSTANCE_ID` | no | item's `instance_id` | Flow instance for worker mode (overridden by `--flow-instance`) |
| `FLOW_WORKING_STEP` | no | `stp_df_in_progress` | Workers only: the step in which the worker works. See [Other Flow templates](#other-flow-templates) |
| `FLOW_HAND_IN_TRANSITION` | no | `trn_df_review` | Workers only: the transition that hands the item in. Required with `FLOW_WORKER_OUTPUT=none` |
| `FLOW_WORKER_OUTPUT` | no | `git` | Workers only: `git` (the result is a pushed branch) or `none` (there is no git repository for the item) |
| `ADJUTANT_DISPATCH_PROFILE_JSON` | no | — | Workers only: the [dispatch profile](#dispatch-profile-workers) Flow chose for this work item, which replaces the Hive profile. Persistent agents ignore it |
| `ADJUTANT_WORKER_TIMEOUT` | no | `2h` | Hard cap on all turns of a worker together, lowered by the item's `time_budget`; `0`, `unlimited` or `none`: unlimited, unless the item sets `time_budget` (replaces `ADJUTANT_PROMPT_TIMEOUT`; `ADJUTANT_IDLE_TURN_TIMEOUT` still applies to each turn) |
| `ADJUTANT_WORKER_TASK_WAIT` | no | `10m` | How long a worker whose turn ended waits for the agent's background tasks before it reminds the agent to continue |
| `ADJUTANT_WORKER_AUTH_RETRY_WAIT` | no | `30s` | How long a worker whose sign-in was refused waits for its mounted credential file (Claude, Antigravity, Copilot or Grok) to be replaced, before it retries once or exits `77`. `0`: no wait. See [worker mode](#ephemeral-flow-worker-mode---work-item) |
| `ADJUTANT_WORKER_WRAPUP` | no | `5m` | Last turn after `ADJUTANT_WORKER_TIMEOUT`, after which the runner pushes what is left to `wip/<item>`; `0` turns both off (the warning at 80 % stays). See [Time limit](#time-limit-warning-last-turn-and-saved-work) |
| `ADJUTANT_TURN_BUDGET` | no | `0` (off) | Persistent agents: hard cap on each turn, with a warning at 80 % and a last turn (Hive `settings.turn_budget` wins). See [Turn budget](#turn-budget-of-a-persistent-agent) |
| `ADJUTANT_TURN_WRAPUP` | no | `3m` | Last turn after `ADJUTANT_TURN_BUDGET`; `0`: none |
| `ADJUTANT_SLEEP_AFTER` | no | `0` (off) | Persistent agents with `FLOW_URL` and a Hive wake spec: go to sleep (drain and exit `75`) after this much idle time (Hive `settings.sleep_after` wins). See [Sleep when idle](#sleep-when-idle) |
| `ADJUTANT_STOP_SAVE_TIMEOUT` | no | `45s` | When a worker is stopped (SIGTERM/SIGINT) before its hand-in, the runner pushes what is left to `wip/<item>` within this limit, without another turn; `0` turns it off. See [Stopped before the hand-in](#stopped-before-the-hand-in) |
| `ADJUTANT_CHECKPOINT_RECEIPT_FILE` | no | — | File to which the runner writes the result of that save as JSON, for whoever stopped the worker. See [Checkpoint receipt](#checkpoint-receipt) |
| `ADJUTANT_WORKER_RECORD` | no | on | `0` turns off the [record of the work](#record-of-the-work) that a Flow worker prints to its log |
| `ADJUTANT_FLOW_BIN` | no | `flow` | Flow CLI used to fetch the work item (inherits `FLOW_*` mTLS/token env; nothing secret in argv) |
| `ADJUTANT_FLOW_RETRY_ATTEMPTS` / `ADJUTANT_FLOW_RETRY_INTERVAL` | no | `5` / `2s` | Bounded retry for `flow items get`: at the start on transport/5xx errors (4xx fails fast), after a turn on every error |

Hive does not send memory documents with `load: reference`. For each memory level that has some, the hydrated prompt ends that level's section with their number and the `hive memory search` command to find them. This line does not count toward the `ADJUTANT_HIVE_*_MEMORY_MAX_BYTES` budgets.

When Hive turned memory off for the agent's team or project, provisioning carries `memory_disabled: true`. The hydrated prompt then has no memory sections and no reference document lines, and the runner drops every bootstrap line that names `hive memory`. Without the field, or with `false`, nothing changes.

### Agent environment

The ACP agent, hooks and every tool they run start from an allowlist of the runner's environment, not the whole of it (`acp/internal/spawn`). A variable reaches the agent when its name is one of these, or starts with one of the prefixes:

- **Basics:** `PATH`, `USER`, `LOGNAME`, `LANG`, `LANGUAGE`, `TERM`, `SHELL`, `TZ`, `LC_*`, `MISE_*`, `XDG_*` (base directories; not `XDG_RUNTIME_DIR`, which is the runner's). `HOME` is the tool user's home.
- **Git:** `GIT_TERMINAL_PROMPT`, `GIT_CONFIG_NOSYSTEM`, `GIT_EDITOR`, `GIT_PAGER`, `EDITOR`, `VISUAL`, `GIT_AUTHOR_*`, `GIT_COMMITTER_*`, and git's mTLS to Combine: `GIT_SSL_*`, `GIT_CONFIG_COUNT`, `GIT_CONFIG_KEY_*`, `GIT_CONFIG_VALUE_*`. Other `GIT_*` (such as `GIT_DIR`) are dropped.
- **WorkFort CLIs:** `SHARKFIN_*`, `FLOW_*`, `COMBINE_*`, `HIVE_*`, `NEXUS_*` (the Nexus CLI's URL, CA, client certificate and key, VM ID and device lease). `NEXUS_REMOTE_DEVICES_FILE` is the list of lent devices that `scope-browser` reads on every run; the runner sets it when `ADJUTANT_REMOTE_DEVICES_FILE` names a custom one. It never passes on a `NEXUS_DEVICE_BROWSER`. For `starport`, only the address and the agent's own sign-in: `STARPORT_URL`, `STARPORT_PYLON_URL`, `STARPORT_CATALOG_URL`, `STARPORT_CATALOG_ID`, `STARPORT_TOKEN`, `STARPORT_TOKEN_FILE`, `STARPORT_CREDENTIALS_FILE`, `STARPORT_CA_CERT`, `STARPORT_CLIENT_CERT`, `STARPORT_CLIENT_KEY`. `SHARKFIN_SENDER_*` is never inherited: an agent acts as itself, not as the sender of a message.
- **Tool caches and settings:** `GOCACHE`, `GOPATH`, `GOFLAGS`, `GOMODCACHE`, `GOPROXY`, `GOPRIVATE`, `GONOSUMDB`, `GONOPROXY`, `GOMEMLIMIT`, `GOTOOLCHAIN`, `COREPACK_HOME`, `COREPACK_ENABLE_AUTO_PIN`, `CHROME_BIN`.
- **Network:** `HTTP_PROXY`, `HTTPS_PROXY`, `NO_PROXY`, `ALL_PROXY` (and lower case), `SSL_CERT_FILE`, `SSL_CERT_DIR`, `NODE_EXTRA_CA_CERTS`, `REQUESTS_CA_BUNDLE`.
- **Providers and devices:** `ANTHROPIC_*`, `CLAUDE_*`, `GEMINI_*`, `GOOGLE_*`, `AGY_*`, `COPILOT_*`, `OPENAI_*`, `CODEX_*`, `GH_TOKEN`, `GITHUB_TOKEN`, `ANDROID_SERIAL` (account variables a profile replaces are left out, see [Hive profile](#hive-profile)).

Git client certificates and the Nexus client certificate are tool-usable credentials, like git credentials and the Sharkfin identity. Runner-only settings never pass: every other `ADJUTANT_*` (such as `ADJUTANT_TLS_KEY` and `ADJUTANT_WORKER_TRACE_JSON`), `LD_*`, and the session bus (`DBUS_SESSION_BUS_ADDRESS` is set to `unix:path=/nonexistent`). Values the runner sets for the agent itself (such as `ADJUTANT_HANDIN_SOCKET` or `FLOW_REPORT_FILE`) are added on top.

## Hive profile

When Hive provisioning returns a `profile`, the runner applies it over the environment at boot. A later change applies at the next turn when it can, see [profile changes](#profile-changes-between-turns), else at the next restart. Without a profile the environment variables above apply unchanged. If Hive answers provisioning with `403` or `404`, the runner cannot see a profile, says so in the log and uses the environment.

| Profile field | Effect |
|---|---|
| `runtime` | Must be `adjutant-acp` |
| `harness` | `claude-agent-acp`, `agy`, `copilot` or `grok` (without it, `provider` `github-copilot` selects `copilot` and `xai` selects `grok`); replaces `ADJUTANT_ACP_MODE`. `ADJUTANT_ACP_BIN` and `ADJUTANT_ACP_ARGS` are ignored if that changes the agent, or if the binary has the name of another harness's program (`claude-agent-acp`, `agy`, `copilot` or `grok`) |
| `model` | Set in every ACP session, see below |
| `credential_ref` | Folder name below `ADJUTANT_AUTH_SHARE_DIR`, for example `claude` for `/run/workfort-auth/claude/.credentials.json` (Claude), `gemini` for `.../gemini/antigravity-oauth-token` (`agy`), `work` for `.../work/github-token` (`copilot`, see Account below), or `.../work/auth.json` (`grok`). This is not the account name. Required for Claude; without it `agy` uses its own login in `ADJUTANT_GEMINI_DIR` `copilot` its own sign-in in `ADJUTANT_COPILOT_CONFIG_DIR` and `grok` its own in `ADJUTANT_GROK_CONFIG_DIR` |
| `account`, `profile_revision` | Logged and reported |
| `settings.context_window` | Claude harness only: the context window of Claude Code, see below |
| `settings.claude_code_version` | Claude harness only: the Claude Code version to run, for canary rollouts, see below |
| `settings.turn_budget` | Persistent agents: the [turn budget](#turn-budget-of-a-persistent-agent); wins over `ADJUTANT_TURN_BUDGET`. A value that cannot be read is ignored (and logged with the ignored keys) |
| `settings.sleep_after` | Persistent agents: [sleep when idle](#sleep-when-idle); wins over `ADJUTANT_SLEEP_AFTER`. A value that cannot be read is ignored (and logged with the ignored keys) |
| `base_url`, other `settings` | For API runtimes only. Ignored; the names of the ignored keys are logged once |

**Context window (Claude).** `settings.context_window` of the profile (agents, Flow workers with a dispatch profile, and `check`) is passed to Claude Code as its auto-compact window, in `CLAUDE_CODE_AUTO_COMPACT_WINDOW` in the agent's environment, so subagents get it too. Checked with Claude Code 2.1.353 and `getContextUsage()` (no prompt, no sign-in needed): the variable wins over `autoCompactWindow` in `settings.json`, but an `env.CLAUDE_CODE_AUTO_COMPACT_WINDOW` in `settings.json` would win over the variable, so the runner removes that entry when Hive has a value. Claude Code limits the window to the model's own size (400000 on a 200000 model stays 200000) and compacts about 33000 tokens before it. Its minimum is 100000: a smaller value is raised to it. Without a `context_window` in the profile nothing is changed and Claude Code uses its default for the model. Every session start logs the window and where it comes from. A changed value restarts the session at the next turn boundary (the variable cannot change in a running agent), like a changed account.

**Claude Code version (Claude).** `settings.claude_code_version` pins the Claude Code version of the agent, a plain version string such as `2.1.356`. Hive stores it unchecked and merges it like any setting (default settings < preset < team < agent), so a canary ring is just where the pin is set: a few agents' profiles, or a team default. When `<ADJUTANT_TOOLS_DIR>/versions/<ver>/claude` is installed (the [tools updater](../tools-updater/README.md#canarying-a-claude-code-version) stages it there), the runner passes it to `claude-agent-acp` as `CLAUDE_CODE_EXECUTABLE`, and runs `versions/<ver>/claude-agent-acp` instead of the default connector when one was staged with that version. Unset, `null` or empty means the promoted default in `<ADJUTANT_TOOLS_DIR>/bin`. A version that is not installed logs `claude_code_version <ver> is not installed: using the default`; a value that is not a plain version string (`latest`, a path, a number) is logged and ignored. Neither is a profile error, so the agent keeps working on the default. An explicit `CLAUDE_CODE_EXECUTABLE` in the environment wins over the pin (logged). Every session start logs the version and where it runs from. A change that gives another program (a new pin, a cleared pin, or a pinned version that got installed since) restarts Claude Code at the next turn boundary, never mid-turn.

**Account.** Credentials from the environment (`ANTHROPIC_API_KEY`, `ADJUTANT_CLAUDE_CREDENTIALS_FILE`, `ADJUTANT_GEMINI_TOKEN_FILE`, `ADJUTANT_COPILOT_GITHUB_TOKEN_FILE`, `COPILOT_GITHUB_TOKEN`, `ADJUTANT_GROK_AUTH_FILE`, `XAI_API_KEY`, `ADJUTANT_AUTH_SENTINEL`, and variables such as `ANTHROPIC_AUTH_TOKEN`, `GEMINI_API_KEY`, `GH_TOKEN` or `GITHUB_TOKEN`) are not used and not passed to the agent. A Claude `settings.json` in `ADJUTANT_CLAUDE_CONFIG_DIR` with an `apiKeyHelper` or such a variable in `env` is an error. Without a `credential_ref`, `agy` and `grok` refuse a token with any shared marker, including a legacy marker, to avoid signing in as the wrong account. After signing in personally, clear `.adjutant-shared-token` to use that login without a reference.

After a profile starts successfully at boot or on live reload, `adjutant-acp` removes shared sign-in copies for inactive harnesses. It marks its copies beside the Antigravity token (`.adjutant-shared-token`), the Claude credentials (`.adjutant-shared-credentials`) and the Grok sign-in (`.adjutant-shared-auth`). Each private marker records the SHA-256 digest of the copied bytes. A changed file (including a personal replacement or CLI refresh), or one with a missing or legacy marker, is kept unless it exactly matches a still-mounted shared file. Cleanup skips the shared source itself, including aliases. A failed switch keeps the previous harness’s sign-in. Switching to `adjutant-native` does not run this cleanup.

For a Copilot profile with a `credential_ref`, put the GitHub token on one line in `<ADJUTANT_AUTH_SHARE_DIR>/<credential_ref>/github-token`. Only if that file is absent does the runner use `<ADJUTANT_SECRETS_DIR>/<credential_ref>`. An empty account file blocks fallback. The runner logs the source (account folder or secret file), never the token. Each new ACP session reads the token again, including the retry after a `sign_in` failure. A running session keeps its token. Workers wait up to 30 seconds for a missing or empty sign-in, then exit `77`.

**Model.** The runner selects the model with ACP `session/set_config_option` after `session/new`, and logs what the agent selected. Variables are not reliable: in `claude-agent-acp` (checked live with 0.117.1) `env.ANTHROPIC_MODEL` in `settings.json` wins over the process environment, and a name that matches nothing silently gives the default model. The ACP option wins over both, and the agent refuses a model it cannot use. When the setting fails with a network error (code `-32603`, no `errorKind`, and a message such as `Network error` or `connection refused`), the runner tries again after 1, 2 and 4 seconds, within `ADJUTANT_SESSION_START_TIMEOUT`; any other error fails at once, and `--check` does not retry. `ANTHROPIC_MODEL` (and `AGY_CLI_MODEL`, `COPILOT_MODEL`) is therefore not passed on when the profile has a model. On Antigravity the profile model `default` (exactly this text) means "set no model": the runner does not call `session/set_config_option` at session start, in `--check` or on a profile reload, and `agy` uses the account's own default; the model that `agy` reports is logged, and `default` is still reported to Hive as the applied model. Changing from a named model to `default` in a live session starts a new session. Claude's `default` is a real alias and is set as usual. `agy acp` (1.5.31) has no model flag; the option may be given by value or by display name. Setting it is not tested live with a logged-in `agy`.

**Unusable profile.** Another runtime, a missing agent binary, an invalid `credential_ref`, a folder that is not mounted, or an agent that does not start or refuses the model: the runner logs the missing part and starts no agent, so it never works on another account. It stays up, retries with a delay that doubles up to 5 minutes (30 seconds while only files are missing), and retries at once when Hive has another `profile_revision`. It posts one Sharkfin notice per revision, without the reason, which can name the credential. Messages stay in Sharkfin until the runner works. Ephemeral workers do the same, except that they exit `77` if the sign-in file stays missing or the provider refuses the sign-in, see [exit codes](#ephemeral-flow-worker-mode---work-item).

### Profile changes between turns

A profile saved in Hive with `apply_immediately: false` gets a new `profile_revision` without a VM replacement. A persistent runner that runs on a Hive profile asks Hive for provisioning before each turn (one request, at most 5 seconds; a failure is logged once and the turn goes ahead on the current profile). On a new revision it applies the profile over the environment again:

- Same agent and credentials, other `model`: the live session selects it with `session/set_config_option` and keeps its context. If the agent refuses, a new session starts.
- Another `credential_ref` that is mounted, or another installed harness: the credentials are synced and a new session starts, as after a refresh of shared credentials.
- Same agent, account and model, other `settings.context_window` (Claude): the session restarts, because the window is set in the agent's environment.
- Other `settings.claude_code_version` (Claude) that changes the installed version that runs: Claude Code restarts on the new version (a pin that is not installed changes nothing and is logged).
- Only `base_url`, other `settings`, `allot_account` or `allot_provider` changed: the live session is kept and the revision is taken; new Allot slugs reach the next `prompt_done` hook.

Afterwards `adjutant drain --status --json` and `agent.state_changed` carry the new `profile_revision`, Sharkfin's agent metadata the new model, and Hive gets the [applied profile](#applied-profile-report). A revision that needs a replacement is skipped: another `runtime`, a harness that is not installed, a `credential_ref` that is not mounted, an invalid profile, or an agent that does not start on it (the runner then goes back to its profile). The runner logs that once per revision and keeps running on its profile, which stays the applied one, so Hive keeps showing the drift until the agent is replaced (`apply_immediately: true` or `POST /v1/agents/:id/replace`). Ephemeral workers never check.

### Applied profile report

A persistent runner with `HIVE_URL` and a Hive profile tells Hive what it runs on with `PUT /v1/agents/me/applied-profile` (`applied_profile_revision`, `runtime`, `harness` = the ACP mode, `model`): when the agent is ready at boot or after a failed start, and after each change between turns. It is sent in the background with a 5-second limit and never delays a boot or a turn; failures are logged, and a Hive without the endpoint (`404`, `405`, `501`) is logged once and not asked again. Workers do not report.

## Reminders (`adjutant cron`)

Lets the agent set up its own wake-ups, repeating or one-time. It is a CLI called from Bash, the same as in [`adjutant-native`](../native/README.md#reminders-adjutant-cron), with the same output and behaviour.

```sh
adjutant cron add --name triage --every 1h -- 'Check the Flow board for stuck items.'   # prints the schedule ID at once
adjutant cron add --schedule '0 9 * * MON-FRI' -- 'Post the daily summary.'             # cron expression, always UTC
adjutant cron add --in 20m -- 'Check whether CI on #42 is green.'                       # once, then removed
adjutant cron add --at 2026-12-17T09:00:00Z -- 'Ask the lead about the release.'             # once, at an RFC 3339 time
adjutant cron list
adjutant cron rm <id>
```

Exit codes: `0` done, `1` the runner is unreachable or refused (for example over a limit), `2` usage error. Exactly one of `--every`, `--schedule`, `--in` and `--at` is given. Expressions have five fields with `*`, lists, ranges, steps (`*/15`, `8-18/2`) and English month and day names; a day needs to match only one of day-of-month and day-of-week if both are restricted. `--every` counts from the moment the schedule was added.

- **Firing:** the runner owns the timer, so the agent handles messages as usual in between. An idle agent gets a turn with the saved prompt; a busy one gets it after the current turn, also after a [self-started turn](#self-started-turns).
- **Not a user message:** the notice says that it is the agent's own reminder, with the schedule ID, name and time. It waits in its own file, `pending-jobs.json`, so it never counts as a mention and never redirects a turn. If no ACP session can take it, or the turn is [kept for a retry](#graceful-drain-adjutant-drain), it is sent again with that retry.
- **No backlog:** a schedule has at most one undelivered reminder; firings in the meantime are skipped. Firings missed while the runner was down or drained become one reminder per schedule on the next boot (or after `--cancel`).
- **Persistence:** schedules are in `ADJUTANT_STATE_DIR/cron.json` (`0600`) and repeat until removed, across restarts and replacements that keep the state directory. Removing a schedule also withdraws its undelivered reminder.
- **One-time reminders:** `--in` and `--at` must be at least `1m` ahead (a usage error otherwise). They fire once and then remove themselves, also when they fire as a missed firing on the next boot. `list` shows them as `once` with their time under `NEXT`. They count towards `ADJUTANT_CRON_MAX_SCHEDULES`; `ADJUTANT_CRON_MIN_INTERVAL` applies only to repeating schedules.
- **Workers:** [one-shot workers](#ephemeral-flow-worker-mode---work-item) have no schedules; `adjutant cron` is refused there.
- **Guardrail:** the Bash guardrail (`--guard-bash`) does not read the prompt of `adjutant cron`, which is only text, so it may mention `sleep` or loops.

### Schedules in Flow (`FLOW_URL`)

With `FLOW_URL` set (and the runner not a one-shot worker), Flow keeps the schedules ([Work-Fort/Proto](https://github.com/Work-Fort/Proto) `workfort.flow.v1`, centralized heartbeat) instead of `cron.json`, and the runner runs no timer of its own:

- **CLI:** `adjutant cron` calls Flow directly, with the same flags, output and exit codes (`1` when Flow is unreachable or refuses): `add` is `POST /v1/schedules` (scheduled for the caller; `--in` is sent as `run_at`), `list` is `GET /v1/schedules?enabled=true` (one-time schedules that fired are hidden), and `rm` is `DELETE /v1/schedules/{id}`. Flow enforces the limits.
- **Wakes:** the runner keeps one outbound stream open, `GET /v1/agents/me/wakes/stream` (Server-Sent Events, no inbound port), and reconnects with backoff and `Last-Event-ID`. A wake with reason `schedule` (or `manual` with a prompt) is saved as a reminder in `pending-jobs.json` before it is acknowledged (`POST /v1/wakes/{wake_id}/ack`), is delivered between turns like the reminders above, and is never queued twice for the same wake. A `mention` wake is only acknowledged: Sharkfin's watch delivers the message itself.
- **Drain:** while the runner drains or is drained it reads and acknowledges no wakes, so Flow keeps them for the replacement; after `--cancel` it follows them again.
- **Authentication:** the client certificate `FLOW_CLIENT_CERT`, `FLOW_CLIENT_KEY` and CA `FLOW_CA_CERT` (falling back to `ADJUTANT_TLS_CERT`, `ADJUTANT_TLS_KEY`, `ADJUTANT_TLS_CA`; the CA is added to the system roots, TLS 1.3), and optionally a bearer token from `FLOW_TOKEN`, or from the file named by `FLOW_TOKEN_FILE` or `FLOW_CREDENTIALS_FILE` (the raw token or JSON `{"token": ...}`).
- **Old local schedules:** a non-empty `cron.json` is logged once at boot and does not fire; add those schedules again with `adjutant cron add`.

`adjutant version` (or `adjutant-acp --version`) prints the runner's release, the same string as `adjutant_version` in [Sharkfin](#agent-metadata-in-sharkfin).

## Built-in guides (`adjutant skills`)

Short guides for the agent itself, as in `sharkfin`, `hive`, `combine` and `flow`:

```sh
adjutant skills list          # one line per guide: name, tab, description
adjutant skills show <name>   # the guide as Markdown
```

| Guide | About |
|---|---|
| `adjutant-flow-worker` | Working as a [one-shot Flow worker](#ephemeral-flow-worker-mode---work-item) |
| `adjutant-runtime` | Messages, restarts, `adjutant drain`, profile changes, `adjutant check` and the environment |
| `adjutant-schedules` | [`adjutant cron`](#reminders-adjutant-cron) |
| `adjutant-web-search` | [`websearch`](#web-search-websearch) |

They are part of the binary and need no configuration, network or running runner, so they also work in one-shot workers. Exit codes: `0` done, `1` unknown guide, `2` usage error. The guides are the same as in [`adjutant-native`](../native/README.md#built-in-guides-adjutant-skills) except where the runners differ; that image has one more, for background jobs. The files are in `internal/skills`; tests check that the commands and flags in them exist and that both copies stay the same.

## Web search (`websearch`)

The standard web search tool for agents (wi_821aa583). `websearch` (a link to the runner; `adjutant websearch` is the same) prints one JSON object whatever provider answers, and the same in [`adjutant-native`](../native/README.md#web-search-websearch):

```sh
websearch --count 5 --freshness pw --site go.dev 'net/http timeouts'
# {"query":"net/http timeouts","provider":"brave","results":[{"rank":1,"title":"…","url":"https://…","snippet":"…","provider":"brave"}]}
websearch --providers   # {"providers":[{"name":"brave","default":true,"ready":true}]}
```

When nothing is found `results` is left out (`{"query":"…","provider":"brave"}`), so read it with `jq '.results[]?'`. On failure it prints `{"query","provider","error":{"code","message"}}` and exits `1` provider error, `2` usage error, `77` key missing or rejected, `79` unreachable, `80` rate limit or quota, `81` provider tool missing, `82` timeout (the codes of [`--check`](#provider-test---check)). The output is the Proto type `workfort.adjutant.v1.WebSearchResponse` (`--providers`: `WebSearchProviders`), written with Proto's `wire` helpers.

**Brave** (default, the only provider so far) runs Brave's own CLI [`bx`](https://github.com/brave/brave-search-cli) (MPL-2.0), pinned to v1.8.0 with checksums in the image (`BX_*` build args). Tested on that release: it reads `api_key` from the file given with `--config`, sends exactly one request per call (no retries, also not on `429`), never prints the key, and exits `2` before any request when the key is missing. It runs with stdin closed and without `BRAVE_SEARCH_*` variables, so the key comes only from a file and requests go only to Brave. `websearch` checks the key file before it starts `bx`, so `bx` never asks for a key. `bx`'s own messages are never passed on: they suggest `bx config show-key`, which prints the key. Results come from `bx web` (title, URL and description, with tags removed).

The key file is mounted read-only and readable by the agent user (UID 1000), because `websearch` runs as the agent. Where it is, and its format, depend on whether the runner has Hive (`HIVE_URL`):

- **With Hive** the key comes only from the agent's Hive tool binding (Proto `workfort.hive.v1.ToolBinding`, Hive v0.100.0+) for the tool `web-search.brave`. The runner reads the bindings from the provisioning response (`tool_bindings`) at session start and from `GET /v1/agents/me/tool-bindings` when it reloads the profile (a failed refresh keeps the bindings it had), and hands them to the agent's tools as `ADJUTANT_TOOL_BINDINGS_JSON` (the ProtoJSON of a `ListToolBindingsResponse`) with `ADJUTANT_TOOL_CREDENTIALS_DIR` (the runner's `ADJUTANT_AUTH_SHARE_DIR`, default `/run/workfort-auth`). A change from a reload reaches the tools when the agent's ACP session next starts. A binding's `credential_source` must be of kind `file`. Its `ref` is a bare folder name (Hive's `credential_ref` pattern, `^[a-z0-9][a-z0-9._-]*$`) on the read-only auth share, and the key is the plain text in `<share>/<ref>/api-key`, the same as a model `credential_ref` (decision 0062). For example, `ref: "brave-search"` is `/run/workfort-auth/brave-search/api-key`. `websearch` writes the key into a private temporary `bx` config (folder `0700`, file `0600`), passes it with `--config`, and removes it after the search. It fails closed: no binding, an unknown kind, a `ref` that isn't a bare name (or contains `..`), or a missing, empty or multi-line key file all exit `77` (`key_missing`) before any request. The fixed paths below are not used.
- **Without Hive** (single host) the key file is a JSON object `{"api_key": "…"}`, and the first of these files that exists is used:
  1. `$XDG_CONFIG_HOME/brave-search/config.json`, else `~/.config/brave-search/config.json` (`bx`'s own place; `/home/agent/.config/…` in the images)
  2. `/run/workfort-auth/brave-search/config.json`: a Brave Search tool account mounted like the other logins

Each search that reaches the provider writes one usage line on stderr, for usage accounting (Allot keys tool usage on the Hive tool account, wi_da5cff1e). It counts invocations, not API requests, and holds no query, result or key; `tool_account_id` is `none` without Hive:

```
websearch: usage provider=brave tool=web-search.brave tool_account_id=tac_0123456789abcdef scope=invocation outcome=ok results=5
```

Never put the key in an environment variable, a compose file or a flag.

## Graceful drain (`adjutant drain`)

Lets a rolling update replace the runner without interrupting a turn. The command is the same in every image (`adjutant` links to `adjutant-acp`), talks to the running runner over a `0600` unix socket, and returns immediately. The drain itself lives in the runner.

```sh
adjutant drain            # finish the current turn, start no new ones
adjutant drain --status   # prints exactly one word: running, draining or drained
adjutant drain --cancel   # return to normal work
```

Exit codes: `0` with the state on stdout; `1` with a message on stderr when the runner is unreachable or refuses; `2` for usage errors. The runner answers from early in its boot, so `running` does not mean that the agent has started: use `ready` below for that.

`--json` prints an object instead, for example `{"state":"running","since":"...","profile_revision":7,"ready":true,"healthy":true,"auth_refs":["claude"]}` (the Proto type `workfort.adjutant.v1.DrainStatus`, written with Proto's `wire` helpers, which leave out empty lists and strings):

- `profile_revision`: the [Hive profile](#hive-profile) revision this process runs on (applied at boot or between turns); `0` when there is no profile and the environment is used.
- `ready`: `true` once the agent session started with that configuration. The runner starts it at boot, without waiting for a message. It stays `true` if a later session fails.
- `error`: only while the runner cannot start on its configuration: a short reason without secrets. `ready` is then `false`. The runner also answers, and can be drained, in this state. While it is still starting or waits for a sign-in without a Hive profile, `ready` is `false` and there is no `error`.
- `healthy`: always present. Whether the agent gets work done. It is only reported and changes nothing in the runner, and `ready` and `error` do not depend on it. It becomes `false` while `ready` is `false`, after a sign-in failure, after 3 failed prompts in a row, and when a later session does not start. After a first start that failed, it is `true` again as soon as the agent is ready. After any other failure only a completed turn makes it `true`, not a new session.

When `healthy` is `false`:

- `unhealthy_reason`:

  | Value | Meaning |
  | --- | --- |
  | `starting` | No start of the agent has succeeded or failed yet, and it does not wait for a sign-in |
  | `start_failed` | The agent, or a later session, did not start |
  | `sign_in` | The provider refused the credentials, or an agent without a [Hive profile](#hive-profile) waits for its sign-in file (`ADJUTANT_AUTH_SENTINEL`) |
  | `provider_limit` | Rate limit, used-up quota or credit, or overload |
  | `prompt_failed` | Prompts fail for any other reason, including idle and prompt timeouts |
  | `watch_stalled` | The runner's `sharkfin watch` loop has failed for 1 minute in a row (cannot connect, refused, exits at once), so no Sharkfin messages reach the agent. Cleared once a watch runs for 1 minute without failing or returns messages. Also reported at once when `sharkfin-watch.state` cannot be saved (such as on a full disk or quota); messages still arrive once each, and it clears when the file is saved again |
  | `cron_failed` | [Schedules](#reminders-adjutant-cron) do not reach the agent: the saved schedules could not be loaded or saved (a firing may repeat after a restart), or the schedule timer has not run for 3 minutes. With `FLOW_URL`: the Flow wake stream has been down for 2 minutes, or a wake could not be saved. Cleared once that is over |

- `unhealthy_since`: when it became unhealthy. Further failures do not move it.

  `watch_stalled` and `cron_failed` are runner conditions outside the agent session: they are reported only while the agent is otherwise healthy (the agent's own reasons come first, then `watch_stalled`, then `cron_failed`), a completed turn does not clear them, and they change nothing in the runner. Ephemeral Flow workers have neither the watch loop nor schedules, so they never report them.
- `unhealthy_detail`: the latest failure in short, without secrets. Missing for `starting`.
- `auth_refs` and `secret_refs`: sorted; a missing key means none are mounted. The names (never the contents) of the credential refs mounted right now, rescanned on every request, readable by the runner (`999`) or by the tool user (`1000`): `auth_refs` are folders under `ADJUTANT_AUTH_SHARE_DIR` with at least one readable non-empty file (dotfiles such as `.credentials.json` count), `secret_refs` are readable non-empty files under `ADJUTANT_SECRETS_DIR`. Symlinks are followed; names outside `^[a-z0-9][a-z0-9._-]*$` are left out. Hive uses them to check a `credential_ref` before it assigns a profile (Hive v0.106.1 or later; an older Hive takes a missing list as not reported and skips the check).
- `background_tasks` and `background_task_count`: the background tasks running right now, a list of `{"type","name"}` (`type` is the agent's task type (for example `subagent`, `shell`, `monitor`); names on one line, cut to 200 characters, no output paths; the name is the agent's own description of the task, which for a shell task can be the start of its command). The list has at most 20 entries and `background_task_count` the full number. Read `background_task_count` first: `0` means none run (`background_tasks` is then left out), and a missing count means the runner cannot tell, never read it as none. Only for an agent that reports its tasks (`claude-agent-acp`), from the live session: a new session does not show the old one's tasks, and a task that ends leaves the list. The count is missing for an agent that does not (such as `agy`), without an agent session yet, and from an older runner. **`drained` does not cover background tasks:** a drain waits for the agent's own turn, not for them, and the replacement ends them. There is no option to wait for them, since the agent would be unreachable meanwhile and a task's end often starts a new turn with new tasks. Check `adjutant drain --status --json` **before** draining, and come back later if any run.

The reason and detail are those of the latest failure. A prompt that is retried with fresh shared credentials counts once, and a self-started turn counts like a prompt. Turns that were cancelled, redirected by an urgent mention, or cut off by a drain or shutdown do not count, and neither does a failed handoff turn. The sign-in and limit reasons come from the ACP error codes `-32000` and `-32003`, from `claude-agent-acp`'s `errorKind`, or else from the error text. The error texts of `agy` are not tested live, so it may report `prompt_failed` instead.

- **Current turn:** always finishes, including its `prompt_done` hook. An urgent human `@mention` does not cancel it.
- **[Self-started turns](#self-started-turns):** a drain also waits for a turn the agent started by itself. It does not wait for background tasks. If one ends after the last turn and wakes the agent, the runner cancels that turn right away, so `drained` stays true.
- **Drained:** the runner stays up but idle and keeps its Sharkfin role handle. It does not exit, because a restart policy of `always` would boot the old image.
- **During boot,** while it waits for Hive, for the sign-in file or for `git clone`, there is no turn to finish, so a drain completes at once. The boot pauses before its next step and goes on after `--cancel`. If a step fails meanwhile, the runner exits only after the drain has ended.
- **Not stopped in time:** after `ADJUTANT_DRAIN_IDLE_TIMEOUT` the runner cancels the drain and resumes work.
- **`SIGTERM`/`SIGINT`:** still stop the runner immediately, cutting off an active turn. While drained it exits `0` within seconds.
- **Workers:** Ephemeral Flow workers (`FLOW_WORK_ITEM_ID` or `--work-item`) refuse every form of the command.

**No lost messages.** `sharkfin watch` moves its cursor past a message before printing it, so Sharkfin never delivers it twice. The runner therefore writes every received message to `pending-messages.json` in `ADJUTANT_STATE_DIR` as it arrives (atomically, mode `0600`), draining or not. It is removed once the prompt was written to the ACP agent. Anything left is delivered on the next boot or after `--cancel`, and `drained` is only reported once it is on disk. If no ACP session can be started, the messages stay saved and are retried every 30s.

**Interrupted by the sign-in or a provider limit.** When a turn fails with the [reason](#graceful-drain-adjutant-drain) `sign_in` or `provider_limit`, the runner keeps its messages and tries again by itself until it works. No other failure is retried like this.

- **Waits:** 30 seconds, doubling up to 5 minutes, until a turn completes. There is no limit on tries. ACP agents do not report how long the provider asked to wait.
- **Newer messages** wait for the next try and come after the kept ones in the same prompt. They neither start it early nor reset the wait, also when they are urgent.
- **The agent is told** that this is a retry and what interrupted the earlier turn, and to check what was done before it repeats anything, above all approvals, merges and posts.
- **Restart:** the messages are in `retry-messages.json` in `ADJUTANT_STATE_DIR` from the first failure until a retry ends, so a restart during a wait or a retry loses nothing. The next boot tries at once. The restart may change the account, model or harness, and also switch between the `acp` and `native` runners if they share the state directory.
- **Drain:** waiting is not a turn. A drain completes at once, without a [handoff](#handoff-note) turn, which would fail too. `--cancel` goes back to waiting.
- **Status:** each try counts as a prompt for `healthy`, and one that completes makes it `true`. Sharkfin shows `idle` during the wait.
- **[Handoff note](#handoff-note):** a resume turn interrupted this way is retried too, and does not count as one of the note's 3 attempts.
- **Shared credentials:** the immediate retry with refreshed credentials comes first; the waits start after it fails. Every later try copies the shared credentials again.
- **Ephemeral Flow workers** keep nothing.

## Liveness endpoint (`/livez`)

With `ADJUTANT_HEALTH_ADDR` set, for example to `:17990`, the runner answers `GET` and `HEAD /livez` over plain HTTP. It fails **only when a restart could help**, so a supervisor such as Nexus can restart the VM on it. For why an agent gets no work done, use `healthy` in [`adjutant drain --status --json`](#graceful-drain-adjutant-drain).

| Status | Body | When |
| --- | --- | --- |
| `503` | `start_failed` | Every attempt to start the agent has failed for 5 minutes. The runner retries by itself every 30 seconds (with a [Hive profile](#hive-profile), after growing delays) |
| `503` | `stuck` | The main loop has made no progress for 45 minutes by default, see below |
| `200` | `ok` | Everything else, including `starting`, `sign_in`, `provider_limit`, `prompt_failed`, a long turn, draining and drained |

- **During boot:** it listens from process start and answers `200` while the runner waits for Hive or for sign-in files. `adjutant drain --status --json` shows a missing sign-in file as `sign_in`. With a Hive profile, that means a credential file that is missing or empty in its mounted folder, and it is shown as `start_failed`. A folder that is not mounted does count as a failed start.
- **Drain:** attempts to start the agent pause during a drain, so the 5 minutes begin again when it is cancelled. A last turn that is stuck is still reported, because that drain would never finish.
- **Access:** there is no authentication, so the body is only ever one of these words. `:17990` listens on all interfaces, which a check from the VM host needs. Do not expose the port any further.
- **Address not usable:** logged once; the runner works without the endpoint.
- **Not served:** by ephemeral Flow workers and by `--auth-keeper`.

**When the loop counts as stuck.** Every turn has a time limit. Progress is recorded before and after each step. The limits are `ADJUTANT_PROMPT_TIMEOUT` (`15m`), `ADJUTANT_HANDOFF_TIMEOUT` and `ADJUTANT_PROMPT_DONE_TIMEOUT`. The limit is the longest of these plus 30 minutes. The time limits run on the clock, so they end a step on time however slow the VM is. What is left between them (saving files, starting processes, reading answers) normally takes seconds, and 30 minutes leaves room for builds that take most of the CPU and memory for a long time. Raising one of the settings raises the limit with it. Waiting for messages, or drained for a stop, is never stuck. The check starts with the main loop, so a long `git clone` at boot does not count.

An answer comes from memory: it runs no command, calls no service and takes no lock, so it does not depend on what the agent is doing.

## Self-started turns

An idle agent can start a turn without a prompt, usually because a background task ended. The runner reads the agent's output and answers its requests all the time, and treats such a turn like a prompted one: `ADJUTANT_PROMPT_TIMEOUT`, `ADJUTANT_IDLE_TURN_TIMEOUT`, urgent mentions, `prompt_done` and drain all apply. Messages wait until the turn ends. A turn that starts just as a prompt is sent becomes part of that prompt.

How the runner finds the start and end depends on the agent:

- **Claude** (`claude-agent-acp`, checked live with 0.117.1): the runner declares the adapter's `asyncTasks` extension (`clientCapabilities._meta.jetbrains.air`). The adapter then sends `async_task_spawned` with `taskType: "turn"` at the start and `async_task_state_update` at the end, and reports background tasks the same way. Without the extension it marks neither.
- **Claude, background subagents** (checked live with 0.118.1): by default the adapter holds `session/prompt` open until every subagent that the turn started in the background (Agent tool with `run_in_background`) has ended, long after the agent's final reply. Messages would wait for the subagent all that time. Outside worker mode the runner therefore also declares `backgroundSubagents`: the prompt ends at the agent's reply, and the subagent runs on. Its output arrives between turns, with the Agent tool call in `_meta.claudeCode.parentToolUseId`, and neither starts nor extends a turn. Its end starts a self-started turn (`async_task_spawned`, `taskType: "turn"`), which Claude Code also takes into a prompt that runs then. One-shot workers keep the hold, because their hand-in check waits for those subagents. The adapter does not report subagents as background tasks, so a drain does not wait for them.
- **Other agents, including `agy`:** a message, thought, tool call or permission request outside of a prompt starts the turn. It ends once no tool call is open and there was no output for `ADJUTANT_SELF_TURN_QUIET`. Usage, title and command list updates do not start a turn. Two limits follow: a model that is silent for longer is taken for finished, and messages and drains wait for the quiet period.

What the agents do:

- **Claude, prompt during such a turn:** Claude Code takes the prompt into the running turn and gives one mixed answer, or drops the rest of the turn's own answer. This is why messages wait. `session/cancel` ends the turn and keeps the session.
- **`agy`** (from the 1.5.31 changelog, not tested live): a background task or subagent that ends does wake an idle agent, and its output and permission requests are sent at once. A prompt stays open until its background tasks are done, except for daemon tasks such as dev servers, so wake-ups between prompts are rarer. `session/cancel` also stops the session's background tasks.

**Usage:** ACP gives no token counts for a self-started turn. Claude's `usage_update` only has the context size and the total cost of the session. `prompt_done` therefore gets the status and duration as usual, and a hook must read tokens from the agent's own files, as it does for prompted turns. Without an end marker, the duration ends at the last output.

## Resuming the session after a restart

A persistent agent continues its ACP session after a restart, for example an image update, if the agent program reports `agentCapabilities.loadSession` (`claude-agent-acp` does). The runner logs at startup whether it does.

- **Saved:** `session-state.json` in the [runner state folder](#privilege-drop-at-startup) (mode `0600`) names the session with its harness, account, workspace and context window. It is written when a session starts and after each completed turn. The conversation itself is in the provider's folder, for example `/state/claude`. Both must be on an attached drive.
- **On boot:** once Hive has accepted the agent, and if the harness, account, workspace and context window are the same, the runner sends `session/load` instead of `session/new`, sets the model again and logs `resumed ACP session <id>`. The bootstrap prompt is not sent again, so changes to it (instructions, memory) since the session began reach the agent only with its next new session. If the session never completed a turn, the bootstrap is sent. The history that the agent replays during `session/load` starts no turn, runs no hook and changes no reported model.
- **Handoff note:** a pending [handoff note](#handoff-note) is removed, because the conversation says more. No turn starts by itself; the next prompt begins with a short notice of the restart.
- **If it fails** (no `loadSession`, the transcript is gone, no answer in time), the runner logs one line and opens a new session with the bootstrap, the handoff note and the [recent messages](#recent-messages-after-a-restart).
- **Forgotten:** the session is dropped, and the next one is new, when a profile change needs a new session (harness, account, context window, Claude Code version, a model the live session does not take), when Hive rejects the agent's authorization, when a failed turn or a Flow hold resets the session, and when another runtime takes over. A stop, a drain, sleep and a rotated sign-in keep it.

Flow workers never save or resume a session.

## Handoff note

With `HIVE_URL` set and a Hive that supports it, a drain also carries the agent's work over the restart. The note lives in Hive (`/v1/agents/me/handoff`). Its content is never logged.

**On drain**, between the last turn and `drained`:

1. The runner removes any used note from Hive and fetches the current `shutdown_handoff_prompt`, or uses a short built-in prompt.
2. The agent gets one turn (`ADJUTANT_HANDOFF_TIMEOUT`, with `prompt_done` as usual) to save its note with `hive handoff set --content-file -`. The prompt asks it to list the background tasks that are still running, and names those the agent reported to the runner.
3. The runner checks that the note arrived. If not, it saves the agent's final message, if the turn ended normally.

A failure is logged and never keeps the runner from reaching `drained`. The turn is skipped when the current ACP session has not completed a turn, while an [interrupted turn](#graceful-drain-adjutant-drain) waits for its retry, or when the last note has not been resumed yet. If the drain is cancelled or times out, the note is removed again, and cancelling also stops a handoff turn in progress.

**On boot**, unless the [session itself is resumed](#resuming-the-session-after-a-restart), a note is put in the session bootstrap prompt under "Handoff Note", marked as the agent's own notes, and a resume turn starts without waiting for a message. Saved messages follow in the next turn.

- **Success:** the note is deleted from Hive and left out of later prompts.
- **Failure:** the note is kept, and the next turn or boot tries again. `handoff-resume.json` in `ADJUTANT_STATE_DIR` counts the attempts; after 3 the note is ignored, but it stays in Hive until the next handoff.

An older Hive without these endpoints is logged once and the runner restarts without a note. Ephemeral Flow workers never use handoff notes.

## Pause and emergency stop from Hive

With `HIVE_URL` set, the runner follows the pause state of its agent in Hive (the Fort's, the team's and its own, combined by Hive): `agent_pause` of the provisioning at boot, then the long poll `GET /v1/agents/me/pause/watch?after_revision=<n>` (`workfort.hive.v1.AgentPauseState`). It needs no Flow: persistent agents and Flow workers do this with or without `FLOW_URL` and `FLOW_HOLD_TARGET`. There is nothing to configure.

| State in Hive | What the runner does |
|---|---|
| Paused, `AGENT_PAUSE_MODE_AFTER_TURN` | The running turn finishes, with its tools. No other turn starts. The agent stays up; a turn that it [starts by itself](#self-started-turns) meanwhile is stopped, and it is told so after the resume. |
| Paused, `AGENT_PAUSE_MODE_IMMEDIATE` (emergency stop) | At once cancels the running turn (`session/cancel`, then the agent is closed) and kills the agent's process tree with all its tools. No other turn starts. |
| Running | Turns start again. |

- **While paused:** messages, reminders and wakes are kept, `/livez` stays up, and a worker's hand-in is refused. A runner that boots while its agent is paused opens no session and starts no turn; it is not reported as ready until the agent is resumed.
- **After an emergency stop:** the cancelled turn is not resumed or retried. The next message starts a new session. A worker starts again on its work item and is told that it was stopped. Its time limit goes on during a pause.
- **A stop that the runner missed:** each turn notes the revision at which it started. When `last_stop_revision` is newer, the turn is cancelled even if the agent was resumed before the runner saw the stop.
- **Flow holds** are separate: turns start only when neither a Flow hold nor a pause is in force, and ending one does not end the other.
- **Hive is away:** the runner keeps the last state and tries again after 1 to 45 seconds. A paused agent stays paused, also over a restart (`hive-pause.json` in the state directory). With a Hive that has no pauses (`404`) the runner works as before.
- **Safety:** the requests use the runner's Hive token and TLS settings, and redirects are refused.

## Sleep when idle

`ADJUTANT_SLEEP_AFTER`, or `settings.sleep_after` of the Hive profile (a duration such as `"30m"`, or a number of minutes; `0` turns it off; it wins over the variable, and a value that cannot be read is logged and ignored, never a profile error), lets a persistent runner go to sleep by itself when it has nothing to do. Off by default. One-shot workers never sleep.

**When it may sleep.** Only with `FLOW_URL` set (Flow keeps the [schedules](#schedules-in-flow-flow_url) and wakes the agent) and when Hive's provisioning says that it keeps a wake spec for the agent (`"wakeable": true`, at the top level or in `agent`). A Hive that does not say so means no. Otherwise the runner never sleeps and logs that once: `sleep: sleep_after is 30m, but the runner never sleeps: <reason>`.

**Idle** means: no turn runs, nothing is queued (messages, reminders and Flow wakes, a self-started turn, a retry), no background task runs (that the agent reported), the runner does not wait for a sign-in and its agent has started, no drain is in progress, and no Flow hold or [pause](#pause-and-emergency-stop-from-hive) closed admission. Anything else resets the idle time. The runner logs one line when the idle time starts counting (`sleep: idle; the runner goes to sleep at <time> if nothing happens until then`).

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

When a persistent agent starts with a new session (`session/new`), its first turn has a short list of earlier Sharkfin messages, so that the agent knows which conversations it was in. This happens when the agent program cannot load sessions, `session/load` failed, or the harness or account changed. With a [handoff note](#handoff-note) the list is added to the resume turn. Without one, for example after a crash, it waits for the first message or reminder: the list never starts a turn. A [resumed session](#resuming-the-session-after-a-restart) gets no list, and Sharkfin is not asked for one.

Each line has the message's `#channel#seq`, sender, timestamp and first 120 characters, never the full text. The list says that these are not new requests, and ends with the `sharkfin history` command for reading more. It comes after the bootstrap and before the new messages.

- **Which messages:** the agent's own, and those that mention it or a role handle it holds, from the channels in `sharkfin watch list` except those at level `none`. All direct messages count, too. The last 200 messages of each channel are searched. There is no maximum age. Messages from service accounts, such as CI and release notices, are left out.
- **Limits:** the newest `ADJUTANT_RECENT_MESSAGES_MAX` messages that fit in `ADJUTANT_RECENT_MESSAGES_MAX_BYTES`, oldest first.
- **New messages are not listed:** neither those saved for a turn nor those Sharkfin had yet to deliver at boot. The runner recognises the latter by the cursor in `sharkfin-watch.state`. Reading the history moves no cursor.
- **Direct messages and channels that are not watched:** Sharkfin also delivers direct messages, and mentions from public channels the agent does not watch. `sharkfin watch list` shows neither, so the runner finds them by replaying what Sharkfin delivered in the last 1000 message IDs (of all channels together) up to the cursor, with `sharkfin watch --once --no-state --since <id>`. This takes at most 2.5 seconds, changes no cursor and takes no messages away from the agent. Conversations that had no delivery in that range are left out, as are all of these without a saved cursor.
- **Failed first turn:** it ends its session, so the next session gets the same list again, until a turn completes. New sessions later on, for example after a failed turn or a profile change, get none.
- **Failures:** all calls together may take 5 seconds. Channels that fail are left out and logged, without message contents. If the replay fails, that is logged too, and the watched channels are still listed. In every case the runner starts as usual.

Ephemeral Flow workers get no list. The runner does not save the list.

## Turn state in Sharkfin

The runner reports `working` when a turn starts and `idle` when it ends, with `sharkfin set-state`, so that `sharkfin who` shows which agents are busy.

- **Turns:** prompted, [self-started](#self-started-turns), resume and handoff turns. A self-started turn that a drain cancels right away is not reported. However a turn ends (error, timeout, cancel, quota stop), `idle` follows. It is reported 1 second later and skipped if another turn starts by then.
- **Boot and shutdown:** `idle` is reported at boot, which also corrects a `working` left by a crash, and once more at shutdown if needed (at most 2 seconds). A runner that cannot start on its [Hive profile](#hive-profile) is `idle`.
- **Best effort:** turns never wait for a report. One background sender makes the calls (at most 10 seconds each), one at a time and always for the latest state, so a late `working` cannot follow an `idle`. A failure is logged once and retried after 30 seconds, then up to every 5 minutes. A CLI or server without this feature is logged once and not tried again until the next start.
- **Repeated `working`:** Sharkfin (checked with v0.67.1) forgets the state when the last connection of an identity closes, and `sharkfin watch --once` closes its connection after every burst. The runner therefore repeats `working` 1 second after each watch restart during a turn. If the connection drops inside a running `sharkfin watch`, the state can be missing until the next message or turn.
- **Ephemeral Flow workers:** report `working --work-item <id>`, never `idle`. All workers of a project use the same Sharkfin identity (`<project>-dev`), so the `idle` of one would hide that another is working. With several workers, the work item shown is that of the last one to report. Sharkfin (checked with v0.68.1) shows no state for an identity without a connection, and one-shot workers have none, so `sharkfin who` does not show their reports. Use `flow workers list` for them.

## Agent metadata in Sharkfin

The runner publishes what it really runs on with `sharkfin metadata set`, so that Sharkfin can show it for the agent and on each message.

| Key | Value |
|---|---|
| `runtime` | `adjutant-acp` |
| `harness` | ACP agent: `claude-agent-acp`, `agy`, `copilot`, `grok` or `generic` |
| `harness_version` | Version the agent reports in its `initialize` response |
| `model` | Model the agent confirmed for the session, under the agent's own name. Omitted for an acknowledgement without a model. Without a model in the Hive profile this can be an alias such as `default` |
| `requested_model` | Original selection at launch or last successful reselection, before alias matching; absent for an implicit default |
| `resolved_model` | Versioned ID reported by the current session. An alias or an acknowledgement without a model is not version evidence |
| `provider` | `provider` of the [Hive profile](#hive-profile), or `ADJUTANT_PROVIDER` without a profile; if unset, `anthropic` for Claude, `google` for `agy`, `github-copilot` for `copilot` and `xai` for `grok` |
| `adjutant_version` | Release of the image, or the commit of a local build |
| `account` | Hive account name in use (such as `claude-work`): the account of the [Hive profile](#hive-profile), or of a worker's dispatch profile, which replaces the Hive one; without one the profile's `allot_account`, then an inherited `ALLOT_ACCOUNT`. An account change (profile edit or Hive `auto_switch`) restarts the session and updates it before the next turn. Only a plain name is published, never a credential, token or email; removed while unknown |
| `profile_revision` | Revision of the applied Hive profile, as a decimal string (`"13"`); left out for a dispatch profile, which has none, and while unknown (never `""` or `"0"`) |
| `hold_target` | Flow hold target of this run, copied from `FLOW_HOLD_TARGET` (read once at startup; Flow sets `worker:wkr_<item>` for workers, the launcher `agent:<Hive agent ID>` for persistent agents). Only `^(agent\|worker):[A-Za-z0-9._-]{1,128}$` is published, unchanged and never shortened; the runner never builds one and never sends an attempt, VM or spawn ID. Removed (null in presence, left out of the snapshot) when missing or invalid. Sharkfin must accept the key |
| `label` | `<harness> · <model>` |

- **When:** once a session has started, on a main-session model update (even during a turn), and on reselection, for example because the agent fell back to another model. Models of subagents do not count. Nothing is sent if Sharkfin already has the values.
- **Unknown values are removed,** so an old model is never shown as current. While no session can be started, for example on an unusable profile, only `runtime` and `adjutant_version` are set. A stopped runner leaves its last values.
- **Best effort:** a call can hold up the start or a turn for about 2 seconds at most, because Sharkfin copies the values onto each message as it is sent. A failure is logged once and tried again before the next turn. A CLI or server without this feature (older than v0.63.0) is logged once and not called again until the next start.
- **Limits:** Sharkfin allows 128 bytes per value and 1 KB in total. Longer values are shortened and end in `…`.
- **Private:** endpoints, host names, credentials and `credential_ref` are never published; only the Hive account name is. Sharkfin must accept the `account` key (older servers refuse unknown keys). A value that contains a URL is left out.
- **Sender snapshot:** every agent gets `SHARKFIN_SENDER_METADATA_FILE` (in `ADJUTANT_STATE_DIR`), which the Sharkfin CLI reads on each send, ask and card answer: workers share their Sharkfin identity, and Sharkfin does not copy presence into a message's `account`. The runner writes the snapshot of the current session before each turn and rewrites it on a profile reload or session restart, so each message keeps the account it was generated with. Workers do not publish shared presence. Unknown keys are omitted from the snapshot; a missing file means no account, never one from presence.

## Provider refusals and model changes

The runner reports, for operators only, when the provider refuses a turn or the main session runs on another model than the one requested. It changes nothing: no retry, no other model, no rerouting (Flow owns placement). Details and the signal inventory: [docs/2026-12-22-acp-model-signals.md](../docs/2026-12-22-acp-model-signals.md).

| Category | Typed signal |
|---|---|
| `provider_refusal` | `session/prompt` ended with `stopReason: "refusal"`; once until a turn ends with `end_turn` again |
| `model_changed` | Main-session model (`usage_update` `_meta["_claude/model"]`, or a `config_option_update`) differs from the requested one without an operator selection |
| `model_restored` | Back on the requested model after a change |
| `model_unavailable` | `errorKind: "model_not_found"`, or `-32602` to the model selection |
| `provider_fallback` | A typed fallback announcement. claude-agent-acp sends none to this runner (see the doc), so a fallback shows as `model_changed` |

- **Never from prose:** the agent's messages are never read. A mismatch is reported as a change, never with a reason. Quota, rate-limit, overload, billing and sign-in errors are not refusals (they go to the [health report](#graceful-drain-adjutant-drain)). Subagent models, other sessions and repeated updates are skipped; an operator selection (start or [profile change](#profile-changes-between-turns)) is a new request, not a change. An alias (`opus`) matches any model of its family; `default` matches any model.
- **Where:** one log line per transition, `adjutant-acp: model event <category>: requested=<id> observed=<id> at=<RFC 3339> session=<ACP session> turn=<n>`; for a worker also in the facts of the [hand-in report](#hand-in-report-on-the-item) (the last 4).
- **What:** only allowlisted model IDs (versioned Claude, Gemini and GPT IDs and the agents' aliases; anything else is `unknown`), the category, the time and the correlation. No payload, prompt, output, credential or reason text.
- **Not yet:** no webhook, Sharkfin or Flow event: typed events across services wait for agreement with Proto, Hive, Flow and Sharkfin.

## Post-turn `prompt_done` hook

After every turn, prompted or [self-started](#self-started-turns) (success, redirect/cancel, idle or prompt timeout, error — and on `SIGTERM` shutdown mid-turn, so ephemeral workers still flush final usage) the runner synchronously runs the resolved `ADJUTANT_PROMPT_DONE_HOOK`, intended for `allot-push` (`KazW/allot` Slice 5, staged by `tools-updater` with `TOOLS_ENABLED=...,allot-push`).

- **Strictly fail-open:** a missing binary, non-zero exit, or timeout only logs a one-line warning; the turn and runner are never failed.
- **Bounded:** runs in its own process group with `cwd=ADJUTANT_WORKSPACE`, detached from shutdown cancellation but capped by `ADJUTANT_PROMPT_DONE_TIMEOUT`.
- **Environment:** inherits the runner environment (so `ALLOT_*`, `ADJUTANT_TLS_*`, `FLOW_*` pass through) minus direct secret variables (`ANTHROPIC_API_KEY`, `ADJUTANT_NATIVE_API_KEY`, `ADJUTANT_OPENAI_API_KEY`, `ADJUTANT_ANTHROPIC_API_KEY`, `OPENAI_API_KEY`, `ADJUTANT_XAI_API_KEY`, `XAI_API_KEY`, `HIVE_TOKEN`, `CLAUDE_CODE_OAUTH_TOKEN`, `GH_TOKEN`, `GITHUB_TOKEN`, `COPILOT_GITHUB_TOKEN`); use file-based credentials such as `ALLOT_TOKEN_FILE` or mTLS cert/key paths. Account attribution must come from an explicit non-secret `ALLOT_ACCOUNT`. The runner sets:
  - `ADJUTANT_HOOK_EVENT=prompt_done`, `ADJUTANT_RUNTIME=acp`, `ADJUTANT_AGENT_NAME`, `ADJUTANT_STATE_DIR`, `ADJUTANT_WORKSPACE`
  - `ADJUTANT_STATE_DIR` is the state directory of the tool user, which the hook runs as and which holds the provider folders: after a root start the directory the runner was started with (`/state`), never the runner's private `/var/lib/adjutant/state`
  - `ADJUTANT_AGENT_NAME` is the agent slug/identity, never the Hive display name: an explicit `ADJUTANT_AGENT_NAME`, else the Hive agent ID, else `adjutant-acp`. `ADJUTANT_AGENT_DISPLAY_NAME` carries the Hive display name (such as `ShowRunner Lead`) when Hive provides one and is left out otherwise. `ADJUTANT_AGENT_ID` is Hive's stable agent ID, whatever `ADJUTANT_AGENT_NAME` is set to; it is left out when Hive has not provided one (standalone), never replaced by a name. All three follow provisioning refreshes, and inherited values of these names are never passed through
  - `FLOW_WORKER_RUN_ID`, `FLOW_TEAM_ID` and `FLOW_PROJECT_ID`, which Flow sets for each worker attempt, pass through unchanged and are absent when unset
  - `ALLOT_SINGLE_RUN=1` only when every transcript that `allot-push` can find is from this Flow worker run, so that it may attribute them all to `FLOW_WORKER_RUN_ID`; otherwise it is left out. The runner decides once at its start, before it prepares or starts the agent, and all of this must hold:
    - `FLOW_WORKER_RUN_ID` is not empty
    - `FLOW_ISOLATED_TRANSCRIPT_STATE=1`, with which Flow states that the transcript state is mounted for this run alone
    - `<ADJUTANT_CLAUDE_CONFIG_DIR>/projects` and `<ADJUTANT_GEMINI_DIR>/antigravity-cli/brain` are both missing or empty, whatever the harness
    - both paths are absolute, without `..` or symlinks, not in `ADJUTANT_AUTH_SHARE_DIR`, and have no other filesystem mounted at or below the Claude or Gemini folder (or between it and `ADJUTANT_STATE_DIR`)

    A failed check or a read error only leaves the variable out, with one log line if Flow gave its proof; no file is changed or deleted. A runner restarted after a turn therefore no longer sets it. Inherited values of `ALLOT_SINGLE_RUN` and `FLOW_ISOLATED_TRANSCRIPT_STATE` never reach the hook. `adjutant-native` strips both too and never sets `ALLOT_SINGLE_RUN`
  - `ADJUTANT_TURN_STATUS=ok|cancelled|timeout|error`, `ADJUTANT_TURN_DURATION_MS`
  - `ADJUTANT_ACP_MODE`, plus `CLAUDE_CONFIG_DIR` (Claude modes), `ADJUTANT_GEMINI_DIR` (`agy` mode) `COPILOT_HOME` (`copilot` mode) or `GROK_HOME` (`grok` mode); an inherited `COPILOT_HOME` or `GROK_HOME` is never passed through
  - `ADJUTANT_ACCOUNT`, `ADJUTANT_PROVIDER`, `ADJUTANT_MODEL`: account, provider and model of the effective profile (a worker's [dispatch profile](#dispatch-profile-workers), else the Hive profile or the env config); `ADJUTANT_MODEL` falls back to the model the agent chose. Unset values are left out, and inherited values of these names are never passed through. `ALLOT_ACCOUNT` and `ALLOT_PROVIDER` come from the effective profile's `allot_account` and `allot_provider` (Hive v0.48.0+, trimmed; also in a dispatch profile) and replace inherited values of the same name, so each appears once; a profile reload that changes only these takes effect at the next hook. When the profile does not set one (older Hive, env-only runners), the inherited value (for example `ALLOT_ACCOUNT` set by Flow from Hive's `allot.account`) passes through unchanged. `ADJUTANT_ACCOUNT` stays the Hive account name, which can differ from `ALLOT_ACCOUNT`

## Outbound webhooks (`workfort.adjutant.v1`)

With `ADJUTANT_WEBHOOK_URLS` set, the runner sends its events from [Work-Fort/Proto](https://github.com/Work-Fort/Proto) `v0.8.0` `workfort.adjutant.v1` as [Standard Webhooks](https://www.standardwebhooks.com/) (`POST`, `Content-Type: application/json`, body `{"type", "timestamp", "data"}` encoded with `wire.MarshalStandardWebhook`) to every sink:

- **`turn.finished`** (`TurnFinished`): after every turn, next to the [`prompt_done` hook](#post-turn-prompt_done-hook), which both stay unchanged. It carries `runtime=adjutant-acp`, harness, provider, account, model, `session_id`, `turn_id`, `status` (`ok|cancelled|timeout|error`), `started_at`, `finished_at`, `duration` and a redacted `error` when the status is not `ok`. `tokens` is set only for [Grok Build](#grok-build-grok); it is absent for the other agents, for self-started turns and when the agent reported no usage.
- **`agent.state_changed`** (`AgentStateChanged`): at start (`state=starting`, `reason=boot`), on every change of the drain state (`drain_requested`, `drained`, `drain_cancelled`, `idle_timeout`), of readiness or the boot result (`boot`), of health (`health_changed`, only when `healthy` or `unhealthy_reason` changes, not per failure), and at exit (`state=stopped`, `reason=shutdown`). States are `starting` (not ready yet), `running`, `draining`, `drained` and `stopped`; it also carries `ready`, `healthy`, `unhealthy_*`, `profile_revision`, `awaiting_sign_in`, a redacted `boot_error` and, in the event's `metadata`, `background_task_count` (the number of running background tasks at the change; left out when the runner cannot tell; never their names; a task starting or ending sends no event).

**Agent.** Both events carry `agent_id`, Hive's stable agent ID, next to `agent_name`. It follows provisioning refreshes and is empty when Hive has not provided one (standalone, and the first `starting` event, which is sent before Hive answers); it never falls back to `ADJUTANT_AGENT_NAME` or the display name.

**Headers.** `webhook-id` (`msg_…`, one per event, the same for every sink; repeated in `data.meta.metadata.event_id`, and used as `turn_id` when the runtime has no turn ID), `webhook-timestamp` (Unix seconds) and, with `ADJUTANT_WEBHOOK_SECRET_FILE`, `webhook-signature: v1,<base64 HMAC-SHA256 of "<id>.<timestamp>.<body>">`. Without a secret file the header is left out: sinks behind mTLS need no shared `whsec_`.

**Labels.** Every event has `labels`: `agent` (`ADJUTANT_AGENT_NAME`), `project` (the name of the `ADJUTANT_WORKSPACE` directory, reduced to `[A-Za-z0-9._-]`, never a path), `work_item` (`FLOW_WORK_ITEM_ID` or `--work-item`), `flow_instance` (`FLOW_INSTANCE_ID`), `flow_worker_run` (`FLOW_WORKER_RUN_ID`), `flow_team_id` (`FLOW_TEAM_ID`) and `flow_project_id` (`FLOW_PROJECT_ID`). Values are trimmed and unset ones are left out. The last three are what Flow recorded for this worker attempt; sessions Flow did not spawn, or an older Flow, have none, and they are never filled in from the workspace or current ownership. They are for attribution only, not for deduplication or permissions.

**TLS.** With `ADJUTANT_TLS_CA`, `ADJUTANT_TLS_CERT` and `ADJUTANT_TLS_KEY` the client verifies sinks with that CA and presents the client certificate (Step B mTLS, for example to `allot-hub`). Without them the system roots apply, which include `ADJUTANT_EXTRA_CA_FILE`.

**Fail-open and bounded.** Events are queued without waiting (256 at most; a full queue drops events with one warning). Each request is limited by `ADJUTANT_WEBHOOK_TIMEOUT` and is not retried; redirects are not followed. A failed delivery (error or non-2xx answer) only logs one line naming the sink by its position, never its URL. At exit the runner waits at most twice the timeout (10 s at most) for queued events. An invalid `ADJUTANT_WEBHOOK_*` setting is logged and disables the webhooks; the runner starts anyway. Payloads and logs never carry API keys, tokens, the signing secret or host paths.

## Ephemeral Flow Worker Mode (`--work-item`)

When `FLOW_WORK_ITEM_ID` (or `--work-item <id>`) is set, as Flow `v0.13.0`'s `spawn_worker` runtime hook does for ephemeral `worker-<wi>` VMs, the runner performs the usual boot stages (Hive provisioning, auth gate, credential sync, workspace sync, Claude settings) and then:

1. Fetches the item with `flow items get <id> --json` (required; bounded retry), plus best-effort `flow items history` (rework/rejection reasons) and `flow instances get` (name, template, Combine repo). It also lists the item's attachments with its Flow client (`GET /v1/items/{id}/attachments`, read as a bare array or as the `ListWorkItemAttachmentsResponse` wrapper) and puts their name, type, size and ID in the prompt, with a `flow items attachments <id> --json` command that fetches a fresh signed link. Signed links (`url`, `download_url`, `url_expires_at`) and Flow's answer never reach the prompt or the log; names and types are cleaned of control and backtick characters and cut short. If the list cannot be read, the worker goes ahead and the prompt says only that it is unavailable (log: `attachments of <id> unavailable (continuing)`).
2. Never claims a Sharkfin handle or uses the saved watch state. It reports its [turn state](#turn-state-in-sharkfin), and gives the agent the [mentions and direct messages](#sharkfin-mentions-and-direct-messages) of its Sharkfin identity after each turn.
3. Sends one ACP prompt: a worker-specific bootstrap preamble, Hive provisioning, and the formatted work item with instructions to branch, implement, run CI, push to Combine and finish with `flow items transition <id> --transition trn_df_review` (for other templates, see [Other Flow templates](#other-flow-templates)).
4. Runs the `prompt_done` hook after every turn, including when `SIGTERM` (Flow `teardown_worker`) interrupts it.
5. Reads the item's current step after every turn. Once it left In Progress, the item is handed in and the worker exits.
6. Otherwise waits for background tasks the agent reported (at most `ADJUTANT_WORKER_TASK_WAIT`) and follows the turn their end starts. If the item is still not handed in, it prompts the same session to continue, at most 5 times.

| Exit code | Meaning | Last log line contains |
|---|---|---|
| `0` | The item was handed in | `handed in (step ... -> ...); exiting` |
| `0` | `SIGTERM`/`SIGINT` teardown | `stopped by a shutdown signal (normal after a hand-in)`, or `shutdown signal received` before the item started |
| `1` | Not handed in after 5 reminders, idle timeout, `ADJUTANT_WORKER_TIMEOUT`, or a prompt that failed for any reason but the sign-in or a provider limit | `NOT handed in` |
| `1` | The step could not be read after a turn | `cannot tell whether work item` |
| `1` | The item could not be fetched, or no session could be started (with the dispatch profile or the Hive profile; a worker does not wait for a new profile and posts no Sharkfin notice) | `fetch work item ... failed`, `session start failed`, `did not start with the dispatch profile`, `did not start with the Hive profile` |
| `2` | The Hive agent record is for another runtime (or an invalid command line, with a usage message) | `hive bootstrap failed` |
| `2` | An invalid [template variable](#other-flow-templates) | `worker: config error` |
| `2` | The [dispatch profile](#dispatch-profile-workers) cannot be used: invalid JSON, empty, another runtime, an invalid `credential_ref`, an unknown harness or a credential folder that is not mounted | `dispatch profile cannot be used` |
| `2` | Without a dispatch profile, the [Hive profile](#hive-profile) cannot be used (for example its credential folder is not mounted: an ephemeral VM's mounts do not change, so the worker does not wait) | `Hive profile cannot be used` |
| `77` | The provider rejected the sign-in or API key (reason `sign_in`), in a turn or when starting a session | `the provider rejected the sign-in or API key` |
| `77` | The sign-in file is missing or empty, also after waiting 30 seconds for it | `the sign-in is missing` |
| `80` | The provider's rate limit, quota or capacity is used up (reason `provider_limit`: ACP error `-32003`, `rate_limit`, `overloaded` or `billing_error`), in a turn or when starting a session. Flow can give the item to a worker on another account | `the provider's rate limit or quota is used up` |

**Refused sign-in with a mounted credential file:** a token rotation invalidates the old token before the new file reaches every node. The worker therefore waits up to `ADJUTANT_WORKER_AUTH_RETRY_WAIT` (`30s`, within the worker timeout) for the file to be replaced, also if that happened while the session ran, then copies it again and retries the turn or session start once in a new session. It exits `77` if the file stays the same or the replaced sign-in is refused too. After a completed turn, a later refusal gets a retry again, at most 2 per worker. Without a credential file (such as an inline API key) it exits at once. With `ADJUTANT_WORKER_AUTH_RETRY_WAIT=0` it does not wait for a change: shared credentials are synced again and tried once more after 2 seconds.

Any other failed turn with shared credentials is re-synced and retried once, and only then ends the worker; a provider limit is not retried. A worker whose item was handed in exits `0`, also if that turn is then rejected or over a limit. The last log line of exit codes `77` and `80` contains no provider output; the line before it has the provider's answer with secrets removed. The `prompt_done` hook and the `turn.finished` webhook of the failed turn run before the exit.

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

With multi-account routing, Flow picks the account of each worker and passes its profile in `ADJUTANT_DISPATCH_PROFILE_JSON`, in the JSON shape of a [Hive profile](#hive-profile) (`account`, `account_kind`, `runtime`, `harness`, `provider`, `model`, `base_url`, `credential_ref`, `settings`, `profile_revision`). Only workers (`FLOW_WORK_ITEM_ID` or `--work-item`) use it; persistent agents ignore it and stay driven by Hive.

- It replaces the Hive profile. Hive provisioning is still fetched (with `HIVE_URL`) for base prompts, role instructions and memory, and the runtime of the Hive agent record and its profile do not matter, so a worker can run on this image for an agent whose static profile is for another runtime. It also works without `HIVE_URL`.
- `runtime` may be empty, `adjutant-acp` or one of the Hive runtimes this runner accepts (`ADJUTANT_EXPECTED_RUNTIME`, by default `acp` and the names of the agent of `ADJUTANT_ACP_MODE`).
- It fails closed: the worker never falls back to the Hive profile or the env config (another account), never waits for a new profile revision, and Hive refreshes never replace it. A profile that cannot be used ends the worker with `2` (in the combined image, a profile for the other runtime [hands over to it](../docs/deployment.md#switching-runtimes) instead); a missing sign-in file of the account with `77`, after the usual 30-second wait.

A worker waits at most 30 seconds in total for a sign-in file that is missing or empty (`ADJUTANT_AUTH_SENTINEL` or its default, a shared credential file, or the sign-in of a [Hive profile](#hive-profile)), and then exits `77`. That covers a file that is being replaced, but not a sign-out: workers that share a sign-in folder all end. `SIGTERM` during the wait gives `0`. Persistent agents wait without a limit.

### Git author

A worker needs a git author to commit. If one is configured, the runner changes nothing: any of `GIT_AUTHOR_NAME`/`GIT_COMMITTER_NAME` in the environment (such as an instance's runtime env) or `user.name` that git reads in the workspace (any scope) counts for the name, and likewise `GIT_AUTHOR_EMAIL`/`GIT_COMMITTER_EMAIL` or `user.email` for the email. Whichever of the two is missing, the runner sets at worker start in the agent's environment, so its shell commands get it: `GIT_AUTHOR_NAME` and `GIT_COMMITTER_NAME` to the worker's `ADJUTANT_AGENT_NAME` (the Sharkfin identity it sends with, such as `combine-dev`; never the Hive display name, such as `Combine Dev`), and `GIT_AUTHOR_EMAIL` and `GIT_COMMITTER_EMAIL` to `<name>@users.noreply.invalid`, where `<name>` is that name lowercased with whitespace and characters not valid in an email address replaced by `-` (`adjutant-worker` if nothing is left). The log then says `no git author configured; committing as <name> <<email>>`. The runner's own [save](#time-limit-warning-last-turn-and-saved-work) commits as the same author.

### Sharkfin mentions and direct messages

A worker is reachable on Sharkfin while it runs, under the Sharkfin identity its `sharkfin` CLI uses (`<project>-dev` in live configs, the same name as `ADJUTANT_AGENT_NAME`). The runner finds it like the CLI: `SHARKFIN_IDENTITY`, the `identity` of the first `.sharkfin/config.yaml` from the workspace (`ADJUTANT_WORKSPACE`, where the agent runs its `sharkfin` CLI) upwards, then from the runner's working directory upwards, the first label of the subject CN of `SHARKFIN_CLIENT_CERT` (its Sharkfin username: `combine-dev` for a CN of `combine-dev.agents.example.net`), then `identity` in `$XDG_CONFIG_HOME/sharkfin/config.yaml` (default `~/.config/sharkfin`). It never uses `ADJUTANT_SHARKFIN_HANDLE`: that is the Lead's role handle, which workers never claim and whose mentions they never get.

- **Following:** from the start of the worker, `sharkfin watch --no-state --format json` runs in the workspace with a cursor of its own, from the time it starts; messages sent more than 30 seconds before the follower started are skipped (and logged), in case the CLI replays older ones. It never reads or moves the saved watch state of the identity, which other workers and the Lead share. It stops with the worker (`SIGTERM`, at most 2 seconds), also when the VM is slow to go down.
- **What reaches the agent:** direct messages, and messages in channels the identity's default watches cover that mention `@<identity>` itself. The worker's own messages are left out. Messages that name work items (`wi_…`) but not the worker's own reach the agent too, with a note that they name another item: they may be about a tracking or parent item, or meant for another worker of the same identity, and the agent answers them if they are for it or says briefly that they are not.
- **When:** messages wait for the end of the current turn and then go with the next prompt, with `#<channel>#<seq>`, sender and time, so the agent can answer with `sharkfin send <channel>`. The first prompt tells the agent its identity and how to answer.
- **At the hand-in:** when the agent runs a command that hands the item in (`flow … transition … trn_df_review`, or the [configured transition](#other-flow-templates), in any order of the arguments, also `--transition=trn_df_review`; not in quotes, heredocs or comments) while messages wait, the runner refuses the command and gives the agent the messages in the refusal instead, with "Answer each in its channel with sharkfin send, then run the hand-in command again." This happens at most 3 times per worker; after that the hand-in goes ahead and the messages still waiting come in the turns before exit. Each hold is logged as `holding the hand-in: N Sharkfin message(s) to answer first (k/3)`, without the messages. Claude Code's Bash guard hook (`adjutant-acp --guard-bash`) runs as a process of its own and asks the runner on the unix socket `$ADJUTANT_STATE_DIR/handin.sock` (mode `0600`, named in `ADJUTANT_HANDIN_SOCKET` in the agent's environment); if the runner does not answer, the hand-in goes ahead. The Copilot CLI and `agy` have the same hook (`agy`: `adjutant-guard` in `<gemini dir>/config/hooks.json`, a `PreToolUse` hook on `run_command`; it answers `{"decision":"allow"}` or `{"decision":"deny","reason":...}`; other entries are kept, and a file that is not valid JSON is left as it is, with a log line). `agy` runs with `--dangerously-skip-permissions` and does not send `session/request_permission`, so for it the hook is the only hold and guardrail. Other ACP agents that ask permission for the command (`session/request_permission`) get it refused, and the messages come with the next prompt after the turn.
- **Before exit:** once the item is handed in, also when that happened in the turn, and before a worker that was not handed in after its reminders exits, the agent gets turns of their own for the waiting messages, at most 5 and within `ADJUTANT_WORKER_TIMEOUT`, checking for new ones after each turn. `SIGTERM` ends this at once like any turn.
- **Failures:** a `sharkfin watch` that fails is started again with a doubling wait (1 to 30 seconds), at most 6 times in a row; a refusal (`403`) or an unknown command is not retried. Either way the worker only logs it and goes on with its work item.
- **Without an identity** (no Sharkfin configuration at all), the runner logs that once and follows nothing, as before. The [turn state](#turn-state-in-sharkfin) is reported as before in both cases.

### Time limit: warning, last turn and saved work

`ADJUTANT_WORKER_TIMEOUT` (`2h`) is shared by all turns of a worker. `0`, `unlimited` or `none` means unlimited: no hard cap, no warning and no `## Deadline` section, unless the work item sets `time_budget`. A negative value, or one that is not a duration, is ignored with a warning, and the default applies. Before and at the limit:

A work item with a `time_budget` field (a duration such as `90m`, or a number of minutes, counted from the start of the worker) gets less time when that is shorter: the limit is the shorter of `ADJUTANT_WORKER_TIMEOUT` and the budget, but at least 5 minutes (log: `work item <id> has a time budget until <time>: the worker timeout is <limit> instead of <env>`). With `ADJUTANT_WORKER_TIMEOUT=0` the budget alone is the limit. The item's `due_at` is its release date, not a time limit: it is shown in the prompt (`Due at`) for context and does not change the timeout. A `time_budget` that cannot be read is logged and ignored. The first prompt ends with a `## Deadline` section, "Finish by <ISO 8601 time in UTC>.", and the warning at 80 % ends with the same "Finish by …".

1. **Warning at 80 %** of the limit (minute 96 by default), once per worker: "About N minutes left before this worker is stopped. Commit and push your work to the item's branch now. Hand in only if the work is done." A turn that is still running then is cancelled, and the same session is prompted with the warning, so the agent keeps its context. This prompt is not one of the 5 reminders. If no turn is running, the warning comes with the next prompt.
2. **Last turn at the limit:** the running turn is cancelled and the same session gets one more turn of at most `ADJUTANT_WORKER_WRAPUP` (`5m`, on top of the limit): "Time is up. Commit and push what you have to the item's branch now, and say in one or two sentences what is left. Do not hand in." If the agent did not stop the cancelled turn, there is no last turn.
3. **Saved by the runner:** then the agent is stopped. If the workspace (`ADJUTANT_WORKSPACE`) has uncommitted changes or commits that are not on the remote, the runner runs `git add -A` (which respects `.gitignore`), commits them as `wip(<item>): auto-save before worker timeout`, and pushes `HEAD` to `wip/<item>` on the remote of the item's branch (the `combine_branch` field; else the remote of the current branch, `origin`, or the only remote). It never pushes to the item's branch or `master` and never forces, so an existing `wip/<item>` with other commits is not overwritten. Before the push, the changes go through the filter of the [record](#record-of-the-work); if it would hide anything, nothing is pushed (this also stops changes that only look like one, such as `TOKEN=x` in a test). All git commands together take at most 60 seconds.

The exit code (`1`) and the last log line (`NOT handed in`) are as before. The record and the timeout report have one more line: `wip pushed: branch wip/<item>, commit <sha>`, `wip not pushed: <reason>`, or `wip: nothing to save, everything was on the remote` if the workspace was clean. `ADJUTANT_WORKER_WRAPUP=0` turns the last turn and the runner's save off (the line is then `wip: not saved, the runner's save at the time limit is off (ADJUTANT_WORKER_WRAPUP=0)`); the warning stays.

### Turn budget of a persistent agent

`ADJUTANT_TURN_BUDGET`, or `settings.turn_budget` of the Hive profile (a duration such as `"20m"`, or a number of minutes; `0` turns it off; it wins over the variable), bounds each turn of a persistent agent (not of a Flow worker, which has its [time limit](#time-limit-warning-last-turn-and-saved-work)). Off by default. At 80 % of the budget the agent is warned once: "About N minutes left of this turn's budget; the turn is stopped at <time>. Finish what you are doing, save your work, post your status and end the turn." A turn that is still running then is cancelled, and the same session is prompted with the warning. At the budget the turn is stopped and the agent gets one last turn of at most `ADJUTANT_TURN_WRAPUP` (`3m`; `0`: none): "Turn budget reached. Stop the work of this turn now: …". A turn the budget stopped counts as done: its messages are not kept for a retry.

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

- **When:** when the hand-in [hold](#sharkfin-mentions-and-direct-messages) lets the agent's hand-in command through (also through Claude Code's, Copilot's, Grok's and `agy`'s guard hook, whose timeout is 20 s for this), before the hand-in command runs (Flow stops the worker about a second after it). One per hand-in, so a rework hand-in posts its own; the same hand-in checked again (for example after a hold for Sharkfin messages) posts nothing more. At the worker timeout, after the last turn and the runner's save, it posts a `Timeout report` that says the item was NOT handed in. Persistent agents post nothing.
- **What:** a heading (`Hand-in report`, `Wrap-up hand-in report` after the worker timeout, or the limit report), a facts block (the pushes the record saw, with branch and commit, or `No git push was run`; after a timeout or a stop, what the runner's save of `wip/<item>` did: a normal hand-in report says nothing about `wip/<item>`, since the runner saves it only then), and the agent's final message: the same text the [record](#record-of-the-work) shows, the agent's message before the hand-in command. Without text: `No final report from the agent.` It goes through the record's filter, has at most 15 KiB (Flow refuses more than 16 KiB) and is cut with a marker. Never prompts, tool output, credentials or reasoning.
- **How:** if Flow's `/ui/health` answer lists the `report` capability (checked once at the start), the runner writes the report to `$ADJUTANT_STATE_DIR/handin-report.md`, names it in `FLOW_REPORT_FILE` in the agent's environment, and the hand-in transition carries it (`flow items transition --report-file`, Flow wi_85b0e177); no comment is posted. Otherwise it posts an item comment with `flow items comment <item> --body-file -`, with up to 3 attempts within 10 s.
- **Never blocks:** a failed comment is logged once (`posting the hand-in report on <item> failed (the hand-in goes ahead)`) and the hand-in goes ahead unchanged.

### Record of the work

A worker prints to its log what the agent did, so that a lead can see why a hand-in looks wrong. Every line starts with `adjutant-acp: worker: record: `, so `grep 'record: '` finds all of them:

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
- **Exit codes:** `agy` reports them. `claude-agent-acp` only names them in the text of a failed command; a command that was refused has the exit code `unknown`. If the tool says that it ended the command (`Command timed out`, `Command killed`, `Command was aborted`, a user interruption), the entry has the reason instead: `command failed, timed out: ...` or `command failed, stopped: ...`. Commands of subagents and in the background count too.
- **Not seen:** a push inside a script or a git alias. "Accepted" and "refused" come from git's output; without it, the entry says that the result is unknown. Lines of the server (`remote: ...`, for example a goose `no migrations to run`) never make a push failed by themselves: if git names no branch, as with `git push -q`, and the push ended the command with exit code `0`, the entry says `accepted (exit code 0)`. Claude Code's Bash tool sends no exit code for a command that succeeded, only for one that failed; a Bash command it reports as completed (not one in the background) counts as exit code `0`, so `git push -q` with no output gives `accepted (exit code 0, no output from git)`.

**Secrets** are removed before anything is cut: the values the runner knows (its keys, tokens and credential files, also earlier values after a rotation, and variables with `KEY`, `TOKEN`, `SECRET`, `PASSW` or `CREDENTIAL` in their name), user names and passwords in URLs, authorization headers, forms such as `TOKEN=x`, `**Token:** x`, `--password x`, `docker login -p x` and `echo x | docker login --password-stdin`, signed URLs, Slack webhooks, and known key formats. In sentences ("the password is x") and tables, only values that look like a secret are removed: letters and digits, with at least 12 characters in sentences and 6 in tables. **Remaining risk:** a secret in an unknown format that the agent writes in its own message or in the first line of a failed command cannot always be recognised. Known values shorter than 6 characters are not looked for either. If that is not acceptable, set `ADJUTANT_WORKER_RECORD=0`.

The agent's own log (stderr) and provider errors go to the worker's log, too, because they explain failures. In a worker they always pass the same filter, also with `ADJUTANT_WORKER_RECORD=0`.

## Provider test (`--check`)

`adjutant-acp --check` (or `adjutant check`) starts the agent like a worker, sends one tiny prompt, prints the result and exits:

```sh
docker run --rm <same options as for a worker> ghcr.io/work-fort/adjutant-acp:<version> --check
```

It uses the same environment as a worker, with the [dispatch profile](#dispatch-profile-workers) if there is one, else the Hive profile if `HIVE_URL` is set. In the combined image, a profile for the other runtime [starts that runtime's test](../docs/deployment.md#switching-runtimes). Flow, Sharkfin and Git are not needed: their variables can be set and are ignored, and so are the other `HIVE_*` variables without `HIVE_URL`. The prompt uses no tools, and requests for a permission are refused.

One JSON line goes to stdout, for example `{"result":"ok","provider":"anthropic","harness":"claude-agent-acp","model":"claude-opus-5-5"}`. `provider`, `harness` and `model` are `""` if the configuration does not tell them. The log on stderr gives the reason in words. Neither contains provider output, the base URL or a secret.

| Exit code | `result` | Meaning |
|---|---|---|
| `0` | `ok` | The model answered |
| `1` | `failed` | Any other failure. Also `SIGTERM`/`SIGINT`, and Hive not answering |
| `2` | `failed` | Invalid configuration or command line |
| `77` | `sign_in_rejected` | The sign-in or API key is missing or was refused. A check does not wait for a missing one |
| `78` | `model_not_found` | The provider does not know the model, or does not offer it to the account |
| `79` | `unreachable` | No connection to the provider: DNS, connection, TLS or certificate |
| `80` | `limit_reached` | Rate limit, used-up quota or credit, or an overloaded provider |
| `81` | `tool_missing` | The agent (or Claude Code, or the interpreter of its script) is not installed or cannot be run |
| `82` | `timeout` | The time limit was reached, also if the host never answers |

- **Time limit:** 60 seconds in total, changed with `--check-timeout <duration>`. A quarter of it, at most 5 seconds, is kept for stopping the agent, which may be saving a renewed sign-in. No process of the agent is left. Retries of the agent are switched off, so a limit is reported at once.
- **Next to running workers:** a check can use the same sign-in folder. It treats the sign-in files exactly like a worker: shared credentials are copied to the agent's own folder, and the agent itself may renew its sign-in.
- **Copilot CLI:** unless `ADJUTANT_ACP_ARGS` is set, a check starts it with `--available-tools ""` (no tools), because it may run a tool without asking for the permission that the check refuses. A model comes from the profile or `COPILOT_MODEL`.
- **Grok Build CLI:** a check uses its normal arguments. It runs commands without asking, so a check depends on its prompt and the guard hook to keep it from running any. A model comes from the profile.
- **Session record:** `claude-agent-acp` saves no transcript of a check. `agy` offers no way to delete a session, so each check leaves a short conversation in `ADJUTANT_GEMINI_DIR`.
- **Working folder:** `ADJUTANT_WORKSPACE`, or a temporary folder if it does not exist. No repository is cloned, and the `prompt_done` hook does not run.

## GitHub Copilot (`copilot`)

`ADJUTANT_ACP_MODE=copilot` runs the GitHub Copilot CLI as the ACP agent (`copilot --acp --stdio`; Hive harness `copilot`, provider `github-copilot`, accepted Hive runtimes `acp` and `copilot`). Adjutant images never contain the CLI: install it from the vendor with the tools-updater handler `copilot` (`TOOLS_ENABLED=...,copilot`, see `tools-updater/README.md`), which puts it at `<ToolsDir>/bin/copilot`.

- **Sign-in:** a GitHub token in `ADJUTANT_COPILOT_GITHUB_TOKEN_FILE` (or a [Hive profile](#hive-profile)'s `credential_ref` from the account folder or fallback secret file), or `COPILOT_GITHUB_TOKEN`; else the CLI's own sign-in, done once in the container: `COPILOT_HOME=/state/copilot copilot login`. The runner waits in `pending-auth` until the token file or `config.json` exists. Refused tokens are reported as `sign_in_rejected`.
- **Environment of the CLI:** `COPILOT_HOME=$ADJUTANT_COPILOT_CONFIG_DIR` and, with a token, `COPILOT_GITHUB_TOKEN`. With a Hive profile, inherited `COPILOT_GITHUB_TOKEN`, `GH_TOKEN` and `GITHUB_TOKEN` are removed, and `COPILOT_MODEL` when the profile sets a model.
- **Guardrail, two layers:** the runner checks every shell command that the CLI asks permission for (`session/request_permission`) with the Bash guardrail and the worker's hand-in hold. Because the CLI can run tools without asking, the runner also writes a `preToolUse` hook to `$COPILOT_HOME/hooks/adjutant-guard.json` (mode `0600`; other entries of the file are kept) that runs `adjutant-acp --guard-bash`. For the CLI's shell tools (`bash`, `shell`, `powershell`, `run_shell_command`) it answers `{"permissionDecision":"deny","permissionDecisionReason":"..."}` for a refused command, or a command it cannot read, and prints nothing otherwise.
- **Metadata:** `harness` `copilot` and `provider` `github-copilot` in Sharkfin and `--check`; the `prompt_done` hook gets `ADJUTANT_ACP_MODE=copilot` and `COPILOT_HOME`.

## Grok Build (`grok`)

`ADJUTANT_ACP_MODE=grok` runs xAI's Grok Build CLI as the ACP agent (`grok agent --no-leader stdio`; Hive account kind `grok-acp`, harness `grok`, provider `xai`, runtime `adjutant-acp`). `--no-leader` keeps the CLI from handing the session to a shared background process. Adjutant images never contain the CLI: install it from the vendor with the tools-updater handler `grok` (`TOOLS_ENABLED=...,grok`, see `tools-updater/README.md`).

- **Sign-in:** a subscription sign-in from a [Hive profile](#hive-profile)'s `credential_ref` (`<share>/<credential_ref>/auth.json`) or `ADJUTANT_GROK_AUTH_FILE`; else the CLI's own, done once in the container: `GROK_HOME=/state/grok grok login --device-auth`. The runner waits in `pending-auth` until the file exists. It copies a shared file before each session and when it changes, and never writes to the share. A refused sign-in is reported as `sign_in_rejected`; a [worker](#ephemeral-flow-worker-mode---work-item) exits `77`.
- **No fallback to an API key:** with a subscription, the runner removes `XAI_API_KEY` and the CLI's other account variables and sets `GROK_DISABLE_API_KEY_AUTH=1`, so the CLI also refuses a key in its own files. `XAI_API_KEY` is used only without a Hive profile and without a shared file.
- **Access token only:** the shared copy has no refresh token. Checked with `grok` 1.0.122 against a local test server: the CLI works without it, does not change the file, and a running CLI reads the replaced file once its old token has less than 5 minutes left. The keeper renews 10 minutes before the end. With less than 5 minutes left and no new file, the CLI starts no session.
- **Long turns:** the runner copies a renewed sign-in between turns, not during one. If it expires during a turn and the turn fails, the runner copies the keeper's current file and retries.
- **Guardrail:** the CLI runs shell commands in ACP mode without asking. The runner therefore writes a `PreToolUse` hook to `$GROK_HOME/hooks/adjutant-guard.json` that runs `adjutant-acp --guard-bash`, and does not start the CLI if it cannot write it. The hook checks the commands of `run_terminal_command` and `monitor`, and refuses a command that it cannot read or that the CLI cut off.
- **Repository files:** with `GROK_FOLDER_TRUST=1` the CLI does not run hooks, MCP servers or plugins from the checked-out repository. It also leaves out that repository's own instructions and skills for the CLI.
- **Environment of the CLI:** `GROK_HOME`, `GROK_DISABLE_AUTOUPDATER=1` (the version is the one that tools-updater installed) and `GROK_TELEMETRY_ENABLED=0`.
- **Model and resume:** the model is set with `session/set_config_option`, and a conversation is resumed with `session/load`.
- **Limits:** the CLI's "rate limited" (429) and "payment required" (402) errors are reported as a provider limit.
- **Token usage:** the CLI reports the tokens of a turn in the `session/prompt` result (checked with `grok` 1.0.122: in `_meta.usage`, also for a cancelled turn). The runner sends them as `tokens` of the [`turn.finished` webhook](#outbound-webhooks-workfortadjutantv1). Cached input is part of the input tokens and reasoning is part of the output tokens. A turn that ends with an error, or that the CLI starts by itself, has no counts. `provider` is `xai`, as everywhere: `runtime`, `harness` and `account` tell a subscription from the use of an xAI API key in `adjutant-native`.
- **Metadata:** `harness` `grok` and `provider` `xai` in Sharkfin and `--check`; the `prompt_done` hook gets `ADJUTANT_ACP_MODE=grok` and `GROK_HOME`.

## Interactive Headless Auth (`agy`)

When `ADJUTANT_AUTH_SENTINEL` is missing, `adjutant-acp` pauses in `pending-auth` and polls every 5s (an ephemeral worker gives up after 30 seconds). Attach an interactive container/VM PTY and run:

```sh
DBUS_SESSION_BUS_ADDRESS=unix:path=/nonexistent /usr/local/bin/agy acp --login --gemini-dir /state/gemini
```

## Auth-Keeper Mode (`--auth-keeper`)

Run a single designated auth-keeper instance (`adjutant-acp --auth-keeper`, or `ADJUTANT_AUTH_KEEPER=true`) for single-operator cluster auth distribution: the keeper holds the sole private `refreshToken` inside `ADJUTANT_CLAUDE_CONFIG_DIR` (`/state/claude/.credentials.json`), invokes the **unmodified** `claude` binary (`claude -p`) ahead of expiry so `claude` rotates and persists credentials to `/state/claude/.credentials.json` on disk, and atomically writes (`0600` temp + `rename`) a `refreshToken`-stripped copy to a shared `:rw` directory (`ADJUTANT_AUTH_KEEPER_CLAUDE_OUT`). Worker VMs mount that share `:ro` via `ADJUTANT_CLAUDE_CREDENTIALS_FILE`, atomically copy it into `/state/claude/.credentials.json`, restart ACP sessions automatically when rotated tokens arrive, and re-sync/retry once if a turn crosses an expiry boundary. (Active `agy` keeper refresh is deferred; worker `ADJUTANT_GEMINI_TOKEN_FILE` atomic `0600` file sync remains supported.)

| Variable | Default | Purpose |
|---|---|---|
| `ADJUTANT_AUTH_KEEPER` | `false` | Enables keeper mode (`--auth-keeper` flag also enables) |
| `ADJUTANT_AUTH_KEEPER_CLAUDE_OUT` | `ADJUTANT_CLAUDE_CREDENTIALS_FILE` | Output path for `refreshToken`-stripped Claude worker credentials |
| `ADJUTANT_AUTH_KEEPER_INTERVAL` | `15s` | Poll and expiry check cadence |
| `ADJUTANT_AUTH_KEEPER_REFRESH_LEAD` | `5m` | Time window before `expiresAt` to invoke `claude` CLI refresh |
| `ADJUTANT_AUTH_KEEPER_REFRESH_TIMEOUT` | `2m` | Timeout per unmodified `claude` CLI refresh invocation |
| `ADJUTANT_AUTH_KEEPER_OUTPUT_MODE` | `0600` | File permissions applied to published worker credential files |
| `ADJUTANT_AUTH_KEEPER_CLAUDE_ARGS` | `-p --no-session-persistence --output-format text Reply OK` | Optional space-separated args passed to `claude` for proactive refresh |
| `CLAUDE_CODE_EXECUTABLE` | `<ToolsDir>/bin/claude` | Unmodified `claude` binary path invoked by `--auth-keeper` |
| `ADJUTANT_ACCOUNT` | – | With `HIVE_URL`: the Hive account(s) whose model list the keeper reports (see below) |

### Sign-ins started from the UI (several accounts)

With `ADJUTANT_AUTH_KEEPER_SHARE_DIR` set, `adjutant-acp --auth-keeper` serves **all accounts that Hive lists for it** (`GET /v1/catalog/sign-ins`, every 5 s) instead of the single Claude folder. It needs `HIVE_URL` and `HIVE_TOKEN_FILE` (or `HIVE_TOKEN`). Without the variable the keeper behaves as described above, unchanged.

- Kinds served: `claude-acp`, `agy-acp`, `github-copilot` and `grok-acp` (`signin.ServedKinds`, the list a stack's manifest should show). Other kinds are skipped (logged once per account).
- When a user starts a sign-in in the UI, the keeper runs the provider's own, unmodified login program (`claude auth login`, `agy login --no-browser`, `copilot login --device-code`, `grok login --device-auth`) in a private temporary home, passes the link to Hive (`PUT .../sign-in/request`, with an age public key), takes the user's sealed code or callback URL back, gives it to the program and keeps the result. The link, codes and files never appear in logs or reports. At most one login per account and three at once; a fourth is reported `failed` at once.
- A failed attempt never breaks a working sign-in: the kept one is only replaced after a new one succeeded. A renewal and a replacement of the same account never run at the same time.
- Private sign-ins live in `ADJUTANT_STATE_DIR/signin/` (`0700`, one folder per account). Published to `<share>/<credential_ref>/`: `.credentials.json` for Claude (without the refresh token; renewed by the keeper), `antigravity-oauth-token` for Antigravity (whole; each agent's copy renews itself), `github-token` for GitHub Copilot (one line, the file the runner reads), `auth.json` for Grok (without the refresh token; renewed by the keeper).
- **GitHub Copilot** (`github-copilot`): the Copilot CLI's device login. The keeper passes Hive the link (`github.com` or a subdomain only) and the one-time code as `url` and `user_code`, with `needs_input` false: the user types the code on GitHub's page, nothing comes back to the keeper, and the program ends by itself once the user approved (at the latest when the request expires). The private home gets a Copilot `settings.json` with `storeTokenPlaintext: true` (and `autoUpdate: false`), so the CLI uses no system keychain and doesn't ask whether it may store the token in a plain file (it can't ask without a terminal). The keeper takes the token from the CLI's `config.json` and accepts only one token in a GitHub format the CLI supports (`gho_`, `ghu_`, `github_pat_`; not classic `ghp_`). The CLI is looked up like the others: `<ADJUTANT_TOOLS_DIR>/bin/copilot` (tools-updater handler `copilot`), then `PATH`. Renewal: the keeper does not renew a Copilot token (as with the runner's reading of it in v0.79.0); when it stops working the user signs in again.
- **Grok** (`grok-acp`): the Grok Build CLI's device login. The keeper passes Hive the link (`x.ai` or a subdomain only) and the one-time code as `url` and `user_code`, with `needs_input` false; the program ends by itself once the user approved. Only the sign-in of a subscription is accepted, never an API key or a file with more than one sign-in. Renewal: 10 minutes before the access token expires, the keeper runs the unmodified `grok models` in the account's private home, because the CLI stops using a token 5 minutes before the end. The refresh token changes with every renewal and stays with the keeper. When xAI refuses the renewal, the CLI empties its own file; the keeper then reports the account as `failed`, and the user signs in again.
- After a restart the keeper deletes left-over temporary homes, reports an interrupted sign-in as `failed` and keeps serving the known accounts while Hive cannot be reached.
- The keeper looks up `claude`, `agy`, `copilot` and `grok` each time a sign-in or a renewal needs them: the explicit path (`CLAUDE_CODE_EXECUTABLE`, `GROK_EXECUTABLE`), then `<ADJUTANT_TOOLS_DIR>/bin/<name>`, then `PATH`. A program added later is found without a restart. An explicit path is never replaced by another program; if it is missing, the sign-in fails with the program-missing text. The model reports use the same lookup.
- A sign-in that a restart of the sign-in service interrupted is reported as failed with "the sign-in service restarted; please start again".
- Reports that Hive could not take are kept, also over a restart, and sent again. A Claude sign-in that has expired and can't be renewed is reported `failed`, and `connected` once it works again.
- A sign-in that the keeper did not write stays on the share until a new sign-in of that account has succeeded. When Hive no longer lists an account, the keeper takes its own file off the share at once and deletes its private copy after an hour.
- The models of the listed `claude-acp` accounts are reported to Hive at first sight and then every 6 h. `ADJUTANT_ACCOUNT` keeps its meaning without the share variable.

| Variable | Default | Meaning |
|---|---|---|
| `ADJUTANT_AUTH_KEEPER_SHARE_DIR` | (unset) | Switches this mode on; the folder that receives `<credential_ref>/` per account |
| `ADJUTANT_AUTH_KEEPER_POLL` | `5s` | Time between asks of Hive |
| `ADJUTANT_AUTH_KEEPER_OUTPUT_MODE` | `0600` | Mode of the published files (folders get search permission to the same readers) |
| `HIVE_URL`, `HIVE_TOKEN_FILE` | | Hive and the keeper's own identity |

**For Scope and Infrastructure:**

- A local stack runs **two keepers**: this one (Claude/Antigravity) and the ChatGPT and API-key keeper (`adjutant-native`), each with its own Hive identity, its own state folder and its own share folder, side by side. Never point both at one share folder.
- Mount an account's **folder** (`<share>/<credential_ref>/`) into an agent, not the single file: a replaced file (atomic rename) is not seen through a file mount.
- `adjutant-acp`'s accounts that have a keeper here must be left out of the refresh job.

## Model list for Hive (`adjutant-acp models`)

`adjutant-acp models` reports the whole current model list of a Hive account of kind `claude-acp`, so that Hive can retire the models that are gone. It always asks `claude-agent-acp` (its binary and arguments, as `ADJUTANT_ACP_MODE=claude` would choose them), whatever `ADJUTANT_ACP_MODE` says (the default is `agy`); an explicit `ADJUTANT_ACP_BIN` or `ADJUTANT_ACP_ARGS` is kept only when the mode is Claude. `--auth-keeper` model reports do the same. It asks the connector with its ACP request `_providers/models`, which needs no session, no prompt and no sign-in, and it needs no agent profile in Hive: a Hive identity that is not an agent works (`HIVE_URL`, `HIVE_TOKEN` or `HIVE_TOKEN_FILE`).

```sh
adjutant-acp models --account claude-max                  # print what the connector knows
adjutant-acp models --push --account claude-max           # PUT .../models with "complete": true
adjutant-acp models --push --account a --account b --interval 6h
```

Flags: `--push`, `--account` (repeatable), `--json`, `--interval` (0 = once, minimum 1m), `--timeout` (per round, default 60s).

Each round:

1. Reads the account's models from Hive (`GET /v1/catalog/accounts/{account}/models`, including those with `unavailable_since`) and its kind from the same answer (only if it is missing there, from the list of accounts; with no kind, nothing is sent). The kind must be `claude-acp`, otherwise it refuses. The account's own models are required. The command adds the models of the accounts of kind `anthropic-api` as candidates when it can read them; a 403 or 404 there is normal, not a failure. `--auth-keeper` never asks for other accounts.
2. Starts a **new** connector process in a new, empty `CLAUDE_CONFIG_DIR` (never the real one, which holds the keeper's refresh token) and without Claude credentials (`ANTHROPIC_API_KEY`, `ANTHROPIC_AUTH_TOKEN`, `CLAUDE_CODE_OAUTH_TOKEN`; `CLAUDE_CODE_EXECUTABLE` is kept), sends `initialize` and `_providers/models` with the candidates, and stops it, also after an error or a timeout. The connector caches its answers for the life of its process, so a process is never asked twice.
3. Sends `PUT /v1/catalog/accounts/{account}/models` with `"complete": true`: the `knownModels` (ID and name), plus each model already listed for the account that the connector knows only as another name of a known model (`knownCandidates`), so that a working alias is not retired. Each model also gets its real `context_window`, read from Claude Code (the control request behind the Agent SDK's `getContextUsage()`, `rawMaxTokens`; no prompt, no sign-in) in the same empty config folder, without credentials and with no auto-compact window (`CLAUDE_CODE_AUTO_COMPACT_WINDOW` is removed), so it is the model's real size. A model whose size cannot be read is sent without the field, and Hive keeps its stored value. All size reads of a round together get at most half of the round's remaining time (`--timeout`); when that is used up, the report is sent without the missing sizes. Sizes are read once per pass (not again for each account) and again in the next pass. The size is informational: Hive's preset window (400,000) still wins over it. No default settings are sent.

It sends **nothing** if any step fails, if the candidates cannot be read, if the connector knows no model or does not know the method (JSON-RPC `-32601`); the reason is logged, and with `--interval` the next round goes on.

**Run one reporter for each account.** What the connector knows depends on the installed Claude Code version, so two reporters with different versions for the same account would overwrite each other. Ordinary agents do not report.

`--auth-keeper` also runs these rounds (at start, then every 6h) when `HIVE_URL` and `ADJUTANT_ACCOUNT` (the account, or several separated by commas) are set, for installations without a separate timer. A failure there is only logged and never disturbs the sign-in work. The keeper identity must be set explicitly as the keeper of the `claude-acp` account in Hive (or have `agent:configure`); on a 403 the log says so.

**GitHub Copilot accounts (sign-in keeper).** The sign-in keeper (`ADJUTANT_AUTH_KEEPER_SHARE_DIR`) also reports the models of its `github-copilot` accounts, so that a wizard that saves the first reported model (Copilot has no fixed default) has a list. Such an account is left out until its sign-in is on the share (`<share>/<credential_ref>/github-token`); it is reported then (within 30 seconds), every 6h after that, and again right after each new sign-in. A round reads the account's models and kind from Hive as above, starts the bundled `copilot --acp --stdio --available-tools ""` (no tools) in a new empty `COPILOT_HOME` with the account's token in `COPILOT_GITHUB_TOKEN` (inherited `COPILOT_GITHUB_TOKEN`, `GH_TOKEN`, `GITHUB_TOKEN` and `COPILOT_HOME` are removed), opens a session, and sends the models that the session offers (its `model` config option, or the older `models.availableModels`), with `"complete": true` and without context sizes. Nothing is sent without a token, with a file that is not a GitHub token, or when the session offers no model; the token is never logged. `adjutant-acp models` refuses `github-copilot` accounts, since it has no sign-ins.

**Grok accounts (sign-in keeper).** The sign-in keeper also reports the models of its `grok-acp` accounts, at the same times as for Copilot. It starts the Grok Build CLI in a new empty `GROK_HOME` that has only the published sign-in (no refresh token), opens a session and sends the models that the session offers. Nothing is sent without a usable sign-in. `adjutant-acp models` refuses `grok-acp` accounts.

**Antigravity accounts (sign-in keeper).** The sign-in keeper also reports the models of its `agy-acp` accounts: the list depends on the account's plan (Gemini Neon, for example, is not on Free and Plus). Such an account is left out until the keeper keeps a sign-in of it (one made through the keeper's own login); it is reported then (within 30 seconds), every 6h after that, and again right after each new sign-in. A round runs `agy models` (the agy found like the login program: `<tools>/bin/agy`, then `PATH`) under the account's lock, so never at the same time as a renewal or a new sign-in of the account, in a private home inside the account's folder of the keeper state (`<state>/signin/accounts/<account>/models-home`) that holds only a copy of the kept sign-in and is deleted again afterwards. It sends the listed models with `"complete": true` and without context sizes. The output is read strictly: one model per line, its ID first, optionally followed by its display name, with the progress line and the `Available models:` heading skipped (JSON is read too). Nothing is sent when `agy models` fails, prints a line that is not understood, or lists no model, since an incomplete list would retire working models; neither its output nor the sign-in is ever logged. `adjutant-acp models` refuses `agy-acp` accounts, since it has no sign-ins.

## Privilege drop at startup

The image starts the runner as root (wi_fb723ad1). When the runner starts as root (design wi_b3fc4cb1, path A), it drops before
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

**Runner state** then lives in one of two folders (999:999, 0700):

- `/var/lib/adjutant/state` if a drive is mounted there (it is on another
  filesystem than `/`), or if `ADJUTANT_STATE_DIR` is under `/var/lib/adjutant`.
- Otherwise `.adjutant-state` in `ADJUTANT_STATE_DIR` (default `/state`), so one
  state drive is enough to keep it across image updates. The runner makes the
  folder while it is still root, without following a symlink. A folder there that
  belongs to another user is kept as `.adjutant-state.old-<time>`. UID 999 must be
  able to pass through the drive's own folder (0755, or 0711). If it cannot, the
  runner logs `runner state is not kept across image updates` and uses
  `/var/lib/adjutant/state`.

Tools (UID 1000) cannot read or change what is in the folder. They own the state
drive, though, so a tool can rename the folder; the runner then starts with an empty
one at the next boot. Mount a drive at `/var/lib/adjutant/state` to rule that out.
In the combined image, a runtime switch moves the state files to or from
`/var/lib/adjutant/state`, where `adjutant-native` keeps them.

The runner's `HOME` is `/var/lib/adjutant` and `TMPDIR` is
`/var/lib/adjutant/tmp`; tools keep `HOME=/home/agent`. Old state in
`ADJUTANT_STATE_DIR` itself is read by a helper running as UID 1000 (`O_NOFOLLOW`,
regular files, 1 MiB cap), only once per runner folder (`.migrated` in it records
that; a folder that already holds state files is not migrated again): validated
schedules and state values are kept, and a file that already exists in the runner's folder wins
and is never overwritten; the trace
queue, drain, handoff and wrapup markers and cached credentials are dropped.
At exit a reaper running as UID 1000 sends `kill(-1, SIGKILL)` until `/proc`
shows no UID 1000 process (at most 10 passes) and logs only a count.

**Provider folders.** The provider CLI runs as UID 1000, so its config folders
stay the tool user's (`/state/claude`, `/state/gemini`, `/state/copilot`, `/state/grok`,
1000:1000, 0700) when runner state moves. If only runner state is mounted
(`ADJUTANT_STATE_DIR` under `/var/lib/adjutant`), they are in `/state`. The
`prompt_done` hook gets that state directory as `ADJUTANT_STATE_DIR`. The runner
never opens these folders or the shared sign-ins itself: a tool could plant a
symlink there to get a copy of a runner file. Whole operations (write the settings
and guard hooks, copy or check a sign-in, read a file) run in a helper with the
tool identity (`internal/toolfs`). The request goes to its stdin and its answer is
bounded and treated as untrusted. A file it replaces must be a regular file, not a
symlink.

**Not a security boundary for the sign-in.** The provider CLI and its tools share
UID 1000. A tool can still read the provider sign-in and edit the guard hooks; see
[the credential exposure note](../docs/2026-12-30-acp-provider-credential-exposure.md).

**Keeper and `models`.** `--auth-keeper`, `ADJUTANT_AUTH_KEEPER` and
`adjutant-acp models` started as root become 1000:1000 for good instead, with no
capabilities, and keep their state in `ADJUTANT_STATE_DIR`. The provider CLIs they
start do not get the settings of the WorkFort services (`HIVE_*`, `FLOW_*`,
`SHARKFIN_*`, `COMBINE_*`, `NEXUS_*`, `STARPORT_*`). If the drop fails, or the mode turns out to
be another one once the configuration is read, the process exits.

A runner started as any other user skips all of this and behaves as before.

`/livez` is the one documented exception to "no localhost TCP listener
reachable by UID 1000" (design wi_b3fc4cb1, amendment 4). It answers only an
HTTP status code and one fixed short body (`ok`, `stuck` or `start_failed`),
with no version, config, identity, paths or timing detail; a test pins that
set. It is off unless `ADJUTANT_HEALTH_ADDR` is set, and that variable is never
set on worker spawns. The webhook and cron surfaces open no TCP listener.

## Claude conversations: kept and backed up

Claude Code deletes transcripts older than `cleanupPeriodDays` (30 days by
default) from `CLAUDE_CONFIG_DIR` whenever it starts. Adjutant protects them in
two ways (Claude harness only):

1. **Setting.** Before every start, `settings.json` gets
   `"cleanupPeriodDays": 100000` (about 270 years). It wins over
   `settings.json` and over `ADJUTANT_CLAUDE_SETTINGS_JSON`. It is never 0:
   Claude Code rejects 0, and older versions took it as "save no transcripts".
2. **Backup.** The runner copies Claude's conversation files into
   `<state>/.adjutant-backup/claude` on the state drive (so it survives image
   updates and VM replacement), right before every start of Claude Code (at most
   30 s, so a turn never waits long; a cut pass goes on at the next one) and
   every hour. With the privilege drop the runner creates that folder as
   999:999, 0700 while it is still root (`ADJUTANT_STATE_DIR`, default
   `/state`), without following a symlink. A folder there that belongs to
   another user, such as the backup of a version that ran as 1000:1000, is kept
   as `.adjutant-backup.old-<time>` and a new backup is started; delete the old
   one when you no longer need it. The backup is off if it is not such a folder: Claude Code and its
   tools (UID 1000) can neither read nor change it, and the source is read by a
   helper running as UID 1000 (directories and files opened with
   `O_NOFOLLOW`, regular files only, 1 GiB per file). Without the drop the
   backup is in the same place, and the runner logs once that it is not
   protected from the binary.

What is copied: `projects/` (the transcripts, `<project>/<session>.jsonl`),
`history.jsonl`, `todos/` and `plans/`. Never `.credentials.json`,
`settings.json` or anything else; symlinks are never followed.

The backup only adds and updates. A file deleted from `CLAUDE_CONFIG_DIR` stays.
A file that grew at its end replaces its copy. A file that shrank or changed
otherwise gets a new copy, and the earlier one is kept as
`<name>.prev-<UTC time>`. Unchanged files (same size and mtime) are skipped.

```
.adjutant-backup/claude/
  index.json                        what each copy was made from (size, mtime, sha256)
  files/projects/<project>/<session>.jsonl
  files/projects/<project>/<session>.jsonl.prev-20261223T040535.000000000Z
  files/history.jsonl
```

**Restore a conversation.** As the runner user (or root), copy the transcript
back into Claude's folder for the tool user, then resume it:

```sh
b=/state/.adjutant-backup/claude/files            # $ADJUTANT_STATE_DIR/.adjutant-backup/claude/files
c=/state/claude                                   # ADJUTANT_CLAUDE_CONFIG_DIR
install -D -m 0600 -o 1000 -g 1000 "$b/projects/<project>/<session>.jsonl" "$c/projects/<project>/<session>.jsonl"
CLAUDE_CONFIG_DIR=$c claude --resume <session>    # as UID 1000, in the project's folder
```

To restore an earlier copy, copy the `.prev-<time>` file to the
`<session>.jsonl` name instead.

## Building & Testing

```sh
mise run acp:test
mise run acp:build
```
