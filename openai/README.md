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
