# Remaining Work — Adjutant

Tracks active priorities, known bugs, and follow-ups across adjutant runtime variants. Items are priority-ordered within each section.

---

## Active Priorities

1. **Cluster live integration & smoke testing** — Verify `adjutant-openai:v0.3.0` and `adjutant-acp:v0.3.0` (`agy acp --login --gemini-dir /state/gemini` PTY UX) on the cluster once inference endpoint and runtime mode are wired.
2. **Next ACP presets (`acp/`)** — Add preset defaults for `claude-agent-acp` alongside `agy` once `agy` cluster validation completes.

---

## Shipped Recently

- **Proprietary-free images + `tools-updater/` (`v0.5.0`)** (`tools-updater/README.md`) — Standardized `claude-cli/`, `acp/`, and `openai/` on `debian:bookworm-slim`, `sharkfin:v0.33.0`, `hive:v0.10.1`, and `$ADJUTANT_TOOLS_DIR/bin` on `PATH` (`ADJUTANT_RUNTIME_INSTALL_CLAUDE=1` fallback in `claude-cli`), stripped `@anthropic-ai/claude-code` out of baked images, and shipped modular `ghcr.io/work-fort/adjutant-tools-updater` (`claude.sh`, `agy.sh`, `umask 0022` for NFS `root_squash`).
- **Stage 1 (`openai/`)** (`docs/2026-12-12-openai-bash-runner-design.md`) — Minimal Bash-first OpenAI-compatible Go loop with KV-preserving self-compaction, TLS 1.3 mTLS, bounded Hive boot retry, and GitHub workspace sync.
- **Stage 2 (`acp/`)** (`docs/2026-12-12-agy-acp-runner-design.md`) — Minimal Go ACP stdio supervisor with `DBUS_SESSION_BUS_ADDRESS=unix:path=/nonexistent`, `pending-auth` sentinel gate, `session/request_permission` handling, and `sharkfin watch --once --burst 3s` loop.
- **`claude-cli` auth migration, DNS retry & deployment guide** (`docs/deployment.md`) — Migrated `claude-cli/entrypoint.sh` off Passport onto TLS 1.3 mTLS + scoped key/file fallback (zero `argv` secrets), added bounded 10×2s Hive `/v1/agents/me` retry, and documented container deployment & secret hygiene.

---

## Deferred Design

- [ ] **Per-agent Claude credentials + durable drive + `auth_state`** (`docs/2026-04-17-per-agent-claude-credentials.md`) — Shares the per-instance `/state` drive + interactive PTY `pending-auth` pattern established by `acp/`.
