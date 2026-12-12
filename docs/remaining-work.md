# Remaining Work — Adjutant

Tracks active priorities, known bugs, and follow-ups across adjutant runtime variants. Items are priority-ordered within each section.

---

## Active Priorities

1. **`claude-cli` auth migration, DNS retry & deployment docs** — Migrate `claude-cli/entrypoint.sh` off Passport (`ADJUTANT_TOKEN`) onto generic mTLS (`SHARKFIN_CLIENT_*` / `HIVE_CLIENT_*`, TLS 1.3) + scoped key/file fallback (`SHARKFIN_CREDENTIALS_FILE` / `SHARKFIN_API_KEY`, `HIVE_TOKEN_FILE` / `HIVE_TOKEN`), add bounded 10×2s retry for the Hive `/v1/agents/me` boot DNS race, and add a `docs/` deployment guide using `env` blocks (superseding the archived codex `vm-claude-code-setup.md` guide).
2. **Stage 2 cluster verification (`acp/`)** — Verify `agy acp --login --gemini-dir /state/gemini` headless PTY OAuth UX inside a container/VM and add `claude-agent-acp` preset defaults once verified.

---

## Shipped Recently

- **Stage 1 (`openai/`)** (`docs/2026-12-12-openai-bash-runner-design.md`) — Minimal Bash-first OpenAI-compatible Go loop with KV-preserving self-compaction, TLS 1.3 mTLS, bounded Hive boot retry, and GitHub workspace sync.
- **Stage 2 (`acp/`)** (`docs/2026-12-12-agy-acp-runner-design.md`) — Minimal Go ACP stdio supervisor with `DBUS_SESSION_BUS_ADDRESS=unix:path=/nonexistent`, `pending-auth` sentinel gate, `session/request_permission` handling, and `sharkfin watch --once --burst 3s` loop.

---

## Open Bugs & Deferred Design

### Bugs
- [ ] **Boot-time DNS race in `claude-cli/entrypoint.sh`** — Single unretried `curl` to Hive `/v1/agents/me` exits 1 on cold-start CoreDNS warmup. Fix: wrap in bounded retry (10 attempts, 2s apart).

### Deferred Design
- [ ] **Per-agent Claude credentials + durable drive + `auth_state`** (`docs/2026-04-17-per-agent-claude-credentials.md`) — Shares the per-instance `/state` drive + interactive PTY `pending-auth` pattern established by `acp/`.
