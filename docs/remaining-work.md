# Remaining Work — Adjutant

Tracks active priorities, known bugs, and follow-ups across adjutant runtime variants. Items are priority-ordered within each section.

---

## Active Priorities

1. **Stage 1 — `openai/` Minimal Bash-First OpenAI-Compatible Runner (`docs/2026-12-12-openai-bash-runner-design.md`)** — Static Go loop (`debian:bookworm-slim`) targeting local/proxied OpenAI-compatible endpoints with `bash` as the primary tool, `sharkfin watch --once --burst 3s`, bounded boot DNS retry, env/file-only auth (zero `argv` secrets), Git workspace sync, and KV-preserving client-side self-compaction.
2. **Stage 2 — `acp/` `agy` Cluster Runner (`docs/2026-12-12-agy-acp-runner-design.md`)** — Thin Go ACP supervisor leading with `agy acp` (`antigravity-cli`, `GLIBC_2.26`, per-instance private `/state/gemini` drive, `DBUS_SESSION_BUS_ADDRESS=unix:path=/nonexistent`, `agy acp --login` PTY readiness), followed by `claude-agent-acp`.
3. **`claude-cli` auth migration, DNS retry & deployment docs** — Migrate `claude-cli/entrypoint.sh` off Passport (`ADJUTANT_TOKEN`) onto generic mTLS (`SHARKFIN_CLIENT_*` / `HIVE_CLIENT_*`) + scoped key/file fallback (`SHARKFIN_CREDENTIALS_FILE` / `SHARKFIN_API_KEY`, `HIVE_TOKEN_FILE` / `HIVE_TOKEN`), add bounded 10×2s retry for the Hive `/v1/agents/me` boot DNS race, and add a `docs/` deployment guide using `env` blocks (superseding the archived codex `vm-claude-code-setup.md` guide).

---

## Open Bugs & Deferred Design

### Bugs
- [ ] **Boot-time DNS race in `claude-cli/entrypoint.sh`** — Single unretried `curl` to Hive `/v1/agents/me` exits 1 on cold-start CoreDNS warmup. Fix: wrap in bounded retry (10 attempts, 2s apart).

### Deferred Design
- [ ] **Per-agent Claude credentials + durable drive + `auth_state`** (`docs/2026-04-17-per-agent-claude-credentials.md`) — Deferred behind Stage 1 (`openai/`) and Stage 2 (`acp/`).
