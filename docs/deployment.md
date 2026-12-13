# Deployment & Secret Hygiene Guide

This guide defines the runtime authentication, secret-handling, and container mount patterns across all active Adjutant variants (`openai/`, `acp/`, and `tools-updater/`).

## Secret Hygiene Rules

1. **Never pass secrets in `argv`.** Command-line flags are visible via `/proc/<pid>/cmdline`, `ps`, and container inspect logs. Pass credentials via mounted `0600` files (preferred), environment variables, or MCP `env` blocks — never inside `args` arrays or URLs.
2. **Prefer TLS 1.3 mTLS (`step-ca` or internal CA).** Configure shared client certificate paths (`ADJUTANT_TLS_CERT`, `ADJUTANT_TLS_KEY`, `ADJUTANT_TLS_CA`) or per-service overrides (`SHARKFIN_CLIENT_*`, `HIVE_CLIENT_*`, `ADJUTANT_OPENAI_TLS_*`). All runtime images are based on `registry.fedoraproject.org/fedora-minimal:45` and ensure `/etc/ssl/certs/ca-certificates.crt` exists (symlinked to Fedora's CA bundle) for seamless `SSL_CERT_FILE`, `HIVE_CA_CERT`, and container CA bind-mounts.
3. **Use scoped key/file fallback when mTLS is unavailable.** Mount read-only `0600` secret files (`ADJUTANT_OPENAI_API_KEY_FILE`, `SHARKFIN_CREDENTIALS_FILE` / `SHARKFIN_TOKEN_FILE` / `.sharkfin/`, `HIVE_TOKEN_FILE`, `ADJUTANT_GIT_TOKEN_FILE`).
4. **Never bake credentials or proprietary binaries into public images.**
5. **Isolate untrusted model sandboxes.** Keep upstream LLM provider keys (and, where possible, comms credentials) outside untrusted/research sandboxes behind an authenticated proxy bound to a per-sandbox identity/token.

## Variant Summary

### 1. `openai/` (`ghcr.io/work-fort/adjutant-openai`)
- **Inbound ports:** None.
- **Required env:** `ADJUTANT_OPENAI_BASE_URL`, `ADJUTANT_OPENAI_MODEL` (unless provided by `HIVE_URL`); optionally set `ADJUTANT_AGENT_NAME` when running standalone without Hive and `ADJUTANT_HIVE_MEMORY_MAX_BYTES` (default `16384`) to bound inline Hive memory hydration. When `HIVE_URL` is set, `adjutant-openai` fetches `/v1/agents/me/provisioning` (falling back to `/v1/agents/me` on HTTP `403`/`404`) and refreshes after context compaction without disturbing the compaction prefix cache.
- **Lifecycle & guardrails:** Runs under `catatonit` (`PID 1` zombie reaper), bundles `sharkfin:v0.49.0`, claims its Sharkfin role handle once at boot (`ADJUTANT_SHARKFIN_HANDLE` override) and releases on `SIGTERM`, blocks unbounded polling loops (`guard.CheckBashCommand`) before `bash` execution, kills child process groups on timeout, and injects urgent human `@mentions` directly into conversation history between tool steps without cancelling the active turn.
- **Mounts:** Writable `/state` (Sharkfin watch cursor and file-backed `git-askpass.sh`) and `/workspace`; read-only `0600` key/cert files.
- **Git:** `GIT_TERMINAL_PROMPT=0` and `GIT_CONFIG_NOSYSTEM=1` are baked in; set `ADJUTANT_GIT_REPO` plus mounted `ADJUTANT_GIT_SSH_KEY_FILE` or `ADJUTANT_GIT_TOKEN_FILE`.

### 2. `acp/` (`ghcr.io/work-fort/adjutant-acp`)
- **Binary mount & presets:** Proprietary CLIs are not baked in; mount shared tools read-only at `/opt/workfort/tools:ro` (`$ADJUTANT_TOOLS_DIR/bin/agy` or `$ADJUTANT_TOOLS_DIR/bin/claude-agent-acp` checked automatically based on `ADJUTANT_ACP_MODE`) or set `ADJUTANT_ACP_BIN`. Set `ADJUTANT_AGENT_NAME` when running without Hive. When `HIVE_URL` is set, `adjutant-acp` fetches `/v1/agents/me/provisioning` (falling back to `/v1/agents/me` on HTTP `403`/`404`, bounded by `ADJUTANT_HIVE_MEMORY_MAX_BYTES`) and refreshes on fresh ACP session restarts.
- **Lifecycle & guardrails:** Runs under `catatonit` (`PID 1` zombie reaper), bundles `sharkfin:v0.49.0`, claims/releases its Sharkfin role handle fail-open, merges `BASH_DEFAULT_TIMEOUT_MS` (`120000`), `BASH_MAX_TIMEOUT_MS` (`300000`), and the `adjutant-acp --guard-bash` `PreToolUse` hook into `$CLAUDE_CONFIG_DIR/settings.json` (plus `session/request_permission` command filtering), sends `session/cancel` when ACP stdout stays idle past `ADJUTANT_IDLE_TURN_TIMEOUT` (`5m`), kills subprocess groups on `Close()`, and keeps `sharkfin watch` running concurrently so direct human `@mentions` after `ADJUTANT_PREEMPT_GRACE` (`15s`) trigger a medium redirect (`session/cancel` that keeps the live `sessionId` open when the ACP server settles cleanly within grace, resetting the session only on cancel timeout or subprocess exit).
- **State mount:** One private, writable `/state` drive per instance (`--gemini-dir /state/gemini` for `agy`; `CLAUDE_CONFIG_DIR=/state/claude` for `claude-agent-acp` unless `ANTHROPIC_API_KEY_FILE` is set) so per-VM sessions, locks, and transcripts stay isolated. For single-operator shared-auth clusters, run one dedicated `adjutant-acp --auth-keeper` VM holding private `/state/claude` refresh tokens that refreshes proactively by invoking the unmodified `claude` CLI and publishes `refreshToken`-stripped worker JSON files atomically into a shared `:rw` mount (`ADJUTANT_AUTH_KEEPER_CLAUDE_OUT`). Worker VMs mount that share `:ro` with `ADJUTANT_CLAUDE_CREDENTIALS_FILE` (or `ADJUTANT_GEMINI_TOKEN_FILE` for generic atomic `0600` sync), waiting in `pending-auth`, atomically copying (`0600` temp + `rename`) into private `/state/...`, restarting the ACP session whenever rotated tokens arrive, and re-syncing/retrying once on expiry-boundary errors. Never allow concurrent writers to race on OAuth token refreshes.
- **Headless keyring bypass:** `DBUS_SESSION_BUS_ADDRESS=unix:path=/nonexistent` is set unconditionally so `agy` writes file-backed tokens (`0600`). To authenticate interactively via container/VM PTY:
  ```sh
  DBUS_SESSION_BUS_ADDRESS=unix:path=/nonexistent /opt/workfort/tools/bin/agy acp --login --gemini-dir /state/gemini
  ```

### 3. `tools-updater/` (`ghcr.io/work-fort/adjutant-tools-updater`)
- **Role:** Runs as a one-shot (`UPDATE_INTERVAL=0`) or periodic container writing external CLIs (`claude`, `agy`, `claude-agent-acp`) into a shared tools volume (`ADJUTANT_TOOLS_DIR=/opt/workfort/tools`) with `umask 0022` and `0755`/`0644` permissions suitable for NFSv4.2 `root_squash` read-only cluster mounts (`:ro`).
