# Adjutant — OpenAI-Compatible Bash Runner

Image: `ghcr.io/work-fort/adjutant-openai`

Minimal, container-native Go runtime (`CGO_ENABLED=0`) built on `registry.fedoraproject.org/fedora-minimal:45` that connects OpenAI-compatible inference endpoints to Sharkfin and Git repositories using `bash` as the primary tool interface, with KV-cache-preserving client-side self-compaction, WorkFort CLIs (`sharkfin`, `hive`, `combine`, `flow`), and the standardized Bash CLI toolset (`rg`, `fd`, `jq`, `yq`, `git-lfs`, `ps`, `lsof`, `ip`, `zstd`, `unzip`, `patch`, `mise`).

## Environment Variables

| Variable | Required | Default | Purpose |
|---|---|---|---|
| `ADJUTANT_OPENAI_BASE_URL` | yes | — | Base URL for OpenAI Chat Completions (e.g., `http://host:8080/v1`) |
| `ADJUTANT_OPENAI_MODEL` | unless `HIVE_URL` sets it | — | Model identifier sent on normal and compaction requests |
| `ADJUTANT_OPENAI_API_KEY_FILE` | no | — | Mode `0600` file containing bearer API key (preferred over env) |
| `ADJUTANT_OPENAI_API_KEY` | no | — | Direct bearer API key (optional for keyless proxies/local endpoints) |
| `ADJUTANT_TLS_CERT` / `_KEY` / `_CA` | no | — | Fallback mTLS client cert/key/CA PEM paths (`ADJUTANT_OPENAI_TLS_*` overrides) |
| `HIVE_URL` | no | — | Optional Hive base URL for `/v1/agents/me/provisioning` (10×2s boot retry, falling back to `/v1/agents/me` on HTTP `403`/`404`) |
| `HIVE_TOKEN_FILE` / `HIVE_TOKEN` | no | — | Optional Hive Bearer token (`HIVE_CLIENT_CERT/KEY`, `HIVE_CA_CERT` for mTLS) |
| `ADJUTANT_HIVE_MEMORY_MAX_BYTES` | no | `16384` | Max bytes of Hive memory documents hydrated inline in the system prompt (`<= 0` for unlimited) |
| `SHARKFIN_DAEMON` | no | — | Passed through to `sharkfin` CLI (`https://...` with `SHARKFIN_CLIENT_*` or `SHARKFIN_CREDENTIALS_FILE` / `.sharkfin/`) |
| `ADJUTANT_AGENT_NAME` | no | `adjutant-openai` | Identity name used in bootstrap prompt when `HIVE_URL` is unset (overridden by Hive `.Name` when set) |
| `ADJUTANT_SHARKFIN_HANDLE` | no | auto (`agent-<project>-<runtime>`) | Override Sharkfin role handle claimed once at boot (`sharkfin handle claim <h>`) and released on `SIGTERM`; set to empty string (`""`) to skip |
| `ADJUTANT_PREEMPT_GRACE` | no | `15s` | Retained for env compatibility; urgent human `@mention` bursts inject softly between tool steps without cancelling the active turn |
| `ADJUTANT_GIT_REPO` | no | — | Git repository URL cloned into `ADJUTANT_WORKSPACE` at startup |
| `ADJUTANT_GIT_BRANCH` | no | — | Optional branch to clone |
| `ADJUTANT_GIT_SSH_KEY_FILE` | no | — | Mounted single-repo SSH deploy key (`BatchMode=yes`) |
| `ADJUTANT_GIT_TOKEN_FILE` | no | — | Mode `0600` token file wired via `GIT_ASKPASS` (never in URL/`argv`) |
| `ADJUTANT_STATE_DIR` | no | `/state` | Persistent directory for watch cursor and git askpass helper |
| `ADJUTANT_WORKSPACE` | no | `/workspace` | Working directory for `bash` tool and Git repo |
| `ADJUTANT_CONTEXT_WINDOW` | no | `102400` | Context window size in tokens |
| `ADJUTANT_COMPACT_THRESHOLD` | no | `0.75` | Fraction of `ADJUTANT_CONTEXT_WINDOW` triggering proactive compaction |
| `ADJUTANT_REASONING_BUDGET_TOKENS` | no | `4096` | Normal-turn thinking budget (`0` omits field) |
| `ADJUTANT_COMPACT_REASONING_BUDGET_TOKENS` | no | `512` | Compaction-turn thinking budget (keeps KV prefix cache active) |
| `ADJUTANT_COMPACT_MAX_BYTES` | no | `8192` | Max summary size before issuing a shorter-summary retry |
| `ADJUTANT_TOOLS_DIR` | no | `/opt/workfort/tools` | Shared tools volume used to locate `bin/allot-push` |
| `ADJUTANT_PROMPT_DONE_HOOK` | no | `""` (disabled) | Post-turn `prompt_done` hook executable; `auto` = `<ToolsDir>/bin/allot-push`; `off`/`none` force-disable. When unset, enabled only if `ALLOT_HUB_URL` is set **and** `<ToolsDir>/bin/allot-push` exists. See [Post-turn `prompt_done` hook](#post-turn-prompt_done-hook) |
| `ADJUTANT_PROMPT_DONE_ARGS` | no | — | Whitespace-split argv passed to the hook (never put secrets here) |
| `ADJUTANT_PROMPT_DONE_TIMEOUT` | no | `15s` | Hard cap per hook run; on expiry the hook's whole process group is `SIGKILL`ed |

## Post-turn `prompt_done` hook

After every turn (success, redirect/cancel, idle or prompt timeout, error — and on `SIGTERM` shutdown mid-turn, so ephemeral workers still flush final usage) the runner synchronously runs the resolved `ADJUTANT_PROMPT_DONE_HOOK`, intended for `allot-push` (`KazW/allot` Slice 5, staged by `tools-updater` with `TOOLS_ENABLED=...,allot-push`).

- **Strictly fail-open:** a missing binary, non-zero exit, or timeout only logs a one-line warning; the turn and runner are never failed.
- **Bounded:** runs in its own process group with `cwd=ADJUTANT_WORKSPACE`, detached from shutdown cancellation but capped by `ADJUTANT_PROMPT_DONE_TIMEOUT`.
- **Environment:** inherits the runner environment (so `ALLOT_*`, `ADJUTANT_TLS_*`, `FLOW_*` pass through) minus direct secret variables (`ANTHROPIC_API_KEY`, `ADJUTANT_OPENAI_API_KEY`, `OPENAI_API_KEY`, `HIVE_TOKEN`, `CLAUDE_CODE_OAUTH_TOKEN`, `GH_TOKEN`, `GITHUB_TOKEN`); use file-based credentials such as `ALLOT_TOKEN_FILE` or mTLS cert/key paths. Account attribution must come from an explicit non-secret `ALLOT_ACCOUNT`. The runner sets:
  - `ADJUTANT_HOOK_EVENT=prompt_done`, `ADJUTANT_RUNTIME=openai`, `ADJUTANT_AGENT_NAME`, `ADJUTANT_STATE_DIR`, `ADJUTANT_WORKSPACE`
  - `ADJUTANT_TURN_STATUS=ok|cancelled|timeout|error`, `ADJUTANT_TURN_DURATION_MS`
  - `ADJUTANT_OPENAI_MODEL`, `ADJUTANT_TURN_PROMPT_TOKENS`, `ADJUTANT_TURN_COMPLETION_TOKENS`, `ADJUTANT_TURN_TOTAL_TOKENS` (summed across every tool step and compaction call of the burst; also in `--prompt-file` mode)

## Headless One-Shot Mode

Pass `--prompt-file <path>` (or `--prompt-file -` for stdin) to run a single `HandleBurst` task in `ADJUTANT_WORKSPACE`, print the final assistant response to `stdout`, and exit without requiring Sharkfin:

```sh
docker run --rm -i \
  -v "$(pwd)/work:/workspace" \
  -e ADJUTANT_OPENAI_BASE_URL=http://host:8080/v1 \
  -e ADJUTANT_OPENAI_MODEL=your-model \
  ghcr.io/work-fort/adjutant-openai:v0.7.1 \
  --prompt-file - < task-prompt.txt
```

When `ADJUTANT_BOOTSTRAP_FILE` is unset in `--prompt-file` mode, `adjutant-openai` automatically uses a Sharkfin-free headless bootstrap prompt (set `ADJUTANT_BOOTSTRAP_FILE` explicitly to override).

## Building & Testing

```sh
mise run openai:test
mise run openai:build
```
