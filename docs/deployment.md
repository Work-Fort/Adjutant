# Deployment & Secret Hygiene Guide

This guide defines the runtime authentication, secret-handling, and container mount patterns across all Adjutant variants (`openai/`, `acp/`, `claude-cli/`, and `tools-updater/`).

## Secret Hygiene Rules

1. **Never pass secrets in `argv`.** Command-line flags are visible via `/proc/<pid>/cmdline`, `ps`, and container inspect logs. Pass credentials via mounted `0600` files (preferred), environment variables, or MCP `env` blocks — never inside `args` arrays or URLs.
2. **Prefer TLS 1.3 mTLS (`step-ca` or internal CA).** Configure shared client certificate paths (`ADJUTANT_TLS_CERT`, `ADJUTANT_TLS_KEY`, `ADJUTANT_TLS_CA`) or per-service overrides (`SHARKFIN_CLIENT_*`, `HIVE_CLIENT_*`, `ADJUTANT_OPENAI_TLS_*`).
3. **Use scoped key/file fallback when mTLS is unavailable.** Mount read-only `0600` secret files (`ADJUTANT_OPENAI_API_KEY_FILE`, `SHARKFIN_CREDENTIALS_FILE` / `SHARKFIN_TOKEN_FILE` / `.sharkfin/`, `HIVE_TOKEN_FILE`, `ADJUTANT_GIT_TOKEN_FILE`).
4. **Never bake credentials or proprietary binaries into public images.**
5. **Isolate untrusted model sandboxes.** Keep upstream LLM provider keys (and, where possible, comms credentials) outside untrusted/research sandboxes behind an authenticated proxy bound to a per-sandbox identity/token.

## Variant Summary

### 1. `openai/` (`ghcr.io/work-fort/adjutant-openai`)
- **Inbound ports:** None.
- **Required env:** `ADJUTANT_OPENAI_BASE_URL`, `ADJUTANT_OPENAI_MODEL` (unless provided by `HIVE_URL`); optionally set `ADJUTANT_AGENT_NAME` when running standalone without Hive.
- **Mounts:** Writable `/state` (Sharkfin watch cursor and file-backed `git-askpass.sh`) and `/workspace`; read-only `0600` key/cert files.
- **Git:** `GIT_TERMINAL_PROMPT=0` and `GIT_CONFIG_NOSYSTEM=1` are baked in; set `ADJUTANT_GIT_REPO` plus mounted `ADJUTANT_GIT_SSH_KEY_FILE` or `ADJUTANT_GIT_TOKEN_FILE`.

### 2. `acp/` (`ghcr.io/work-fort/adjutant-acp`)
- **Binary mount & presets:** Proprietary CLIs are not baked in; mount shared tools read-only at `/opt/workfort/tools:ro` (`$ADJUTANT_TOOLS_DIR/bin/agy` or `$ADJUTANT_TOOLS_DIR/bin/claude-agent-acp` checked automatically based on `ADJUTANT_ACP_MODE`) or set `ADJUTANT_ACP_BIN`. Set `ADJUTANT_AGENT_NAME` when running without Hive.
- **State mount:** One private, writable `/state` drive per instance (`--gemini-dir /state/gemini` for `agy`; `CLAUDE_CONFIG_DIR=/state/claude` for `claude-agent-acp` unless `ANTHROPIC_API_KEY_FILE` is set). Never share an OAuth state directory across concurrent processes.
- **Headless keyring bypass:** `DBUS_SESSION_BUS_ADDRESS=unix:path=/nonexistent` is set unconditionally so `agy` writes file-backed tokens (`0600`). To authenticate interactively via container/VM PTY:
  ```sh
  DBUS_SESSION_BUS_ADDRESS=unix:path=/nonexistent /opt/workfort/tools/bin/agy acp --login --gemini-dir /state/gemini
  ```

### 3. `claude-cli/` (`ghcr.io/work-fort/adjutant-claude-cli`)
- **Binary mount:** Proprietary `claude` is not baked in; mount `/opt/workfort/tools:ro` (populated by `adjutant-tools-updater`) or set `ADJUTANT_RUNTIME_INSTALL_CLAUDE=1` for standalone per-instance runtime install under `${ADJUTANT_STATE_DIR:-/state}/claude`.
- **Auth:** `entrypoint.sh` generates `/root/.claude.json` (`0600`) putting `SHARKFIN_*` and `HIVE_*` settings in each MCP server's `env` block (`args: ["mcp-bridge", "--log-level", "disabled"]`), never in `args`.
- **Boot DNS resilience:** Hive `/v1/agents/me` fetches retry up to `ADJUTANT_HIVE_RETRY_ATTEMPTS` (`10`) every `ADJUTANT_HIVE_RETRY_INTERVAL` (`2s`) using `curl -K -` stdin headers (never `-H` in `argv`) and `--tlsv1.3` for HTTPS.
- **Claude OAuth:** Mount per-agent credentials at `/root/.claude/.credentials.json`.

### 4. `tools-updater/` (`ghcr.io/work-fort/adjutant-tools-updater`)
- **Role:** Runs as a one-shot (`UPDATE_INTERVAL=0`) or periodic container writing external CLIs (`claude`, `agy`) into a shared tools volume (`ADJUTANT_TOOLS_DIR=/opt/workfort/tools`) with `umask 0022` and `0755`/`0644` permissions suitable for NFSv4.2 `root_squash` read-only cluster mounts (`:ro`).
