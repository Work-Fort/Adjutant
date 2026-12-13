# Remaining Work — Adjutant

Tracks active priorities, known bugs, and follow-ups across adjutant runtime variants. Items are priority-ordered within each section.

---

## Active Priorities

1. **Cluster live validation for Console/API key paths (`acp/`, `openai/`)** — Exercise `ADJUTANT_ACP_MODE=claude-agent-acp` with `ANTHROPIC_API_KEY_FILE` (skipping interactive `.credentials.json` auth gate) and evaluate Gemini Developer API key compatibility per [docs/tos-compliance.md](tos-compliance.md).
2. **Ongoing provider TOS compliance checks** — Re-verify [docs/tos-compliance.md](tos-compliance.md) (last checked `2026-12-13`) monthly and before any new auth mode, OAuth storage pattern, or runtime preset ships.

---

## Shipped Recently

- **Sharkfin `v0.49.0`, role handles, Bash guardrails, idle cancel, human preemption & `catatonit` (`acp/`, `acp-media/`, `openai/`, `v0.9.0`)** — Bumped `SHARKFIN_IMAGE` to `v0.49.0`, wrapped runtime `ENTRYPOINT`s with `catatonit`, wired fail-open role-handle boot claim + `SIGTERM` release (`ADJUTANT_SHARKFIN_HANDLE`), enforced `PreToolUse` / `session/request_permission` / `openai` unbounded-loop blocking (`--guard-bash`, `internal/guard/bash.go`), set `BASH_DEFAULT_TIMEOUT_MS`/`BASH_MAX_TIMEOUT_MS`, added `ADJUTANT_IDLE_TURN_TIMEOUT` (`5m`) `session/cancel` + `Setpgid` process-group teardown, and kept `sharkfin watch` running concurrently to preempt active turns on urgent human `@mentions`.

- **Atomic worker credential sync + CLI-backed `--auth-keeper` (`acp/`, `acp-media/`, `v0.8.3`)** — Replaced `v0.8.2` symlinks with `0600` temp + `rename` atomic copy (`SyncFileAtomic`) at boot and before turns (automatically restarting ACP sessions on rotation + 1x re-sync retry across expiry boundaries), added `adjutant-acp --auth-keeper` (`internal/auth/keeper.go`) holding private `/state/claude` refresh tokens and refreshing proactively via unmodified `claude -p` before publishing `refreshToken`-stripped worker credentials, and updated [docs/tos-compliance.md](tos-compliance.md).
- **Opt-in shared cluster credentials (`acp/`, `acp-media/`, `v0.8.2`)** — Added `ADJUTANT_CLAUDE_CREDENTIALS_FILE` and `ADJUTANT_GEMINI_TOKEN_FILE` in `adjutant-acp` so authorized VMs wait on shared `workfort-auth` sentinels into per-VM isolated `/state/claude` or `/state/gemini` directories.
- **UI/media variant `acp-media/` + CLI updates (`v0.8.1`)** ([docs/2026-12-12-acp-media-variant.md](2026-12-12-acp-media-variant.md)) — Bumped `sharkfin:v0.44.0` and `combine:v0.2.1` across runtime images, and shipped multi-arch `ghcr.io/work-fort/adjutant-acp-media` adding `chromium-headless` (`/usr/bin/chromium`), Playwright system libs, `ffmpeg-free` + `openh264`, `python3-cairo`, `uv`, and SHA-256-pinned `resvg` `v0.51.0`.
- **Complete 4-CLI WorkFort bundle (`openai/`, `acp/`, `v0.8.0`)** — Added `/usr/local/bin/flow` (`flow:v0.11.0`) alongside `sharkfin:v0.43.2`, `hive:v0.11.4`, and `combine:v0.2.0` (`combine repos import|upstream|publish`, `flow skills` + `flow access`) in both runtime images, `.mise/tasks` build overrides, and `bootstrap.md`.
- **Headless one-shot eval mode (`openai/`, `v0.7.1`)** — Added `--prompt-file <path>` (`-` for stdin) to `adjutant-openai`, running a single `HandleBurst` turn against `ADJUTANT_WORKSPACE` without Sharkfin, using a headless bootstrap prompt by default, and writing the final response to `stdout`.
- **Fedora 45 base image + standardized Bash CLI toolset (`v0.7.0`)** ([docs/2026-12-12-fedora-minimal-base-image.md](2026-12-12-fedora-minimal-base-image.md)) — Migrated `openai/`, `acp/`, and `tools-updater/` onto `registry.fedoraproject.org/fedora-minimal:45`, installed standardized CLI tools (`rg`, `fd`, `jq`, `yq`, `git-lfs`, `ps`, `lsof`, `ip`, `zstd`, `unzip`, `patch`, `which`, `nodejs` v22), added `combine:v0.1.1` alongside `hive:v0.11.3` and `sharkfin:v0.43.1`, and preserved `/etc/ssl/certs/ca-certificates.crt` compatibility.
- **Stage 3 live cluster validation (`openai/` + `acp/` `v0.6.0` + live Hive)** — Verified both `adjutant-acp:v0.6.0` and `adjutant-openai:v0.6.0` in cluster Kata microVMs against live Hive provisioning: 2-tier inherited role chain, active `current_assignment` lease, inline bounded memory, and `Additional Memory` overflow lookups via `hive memory get` in Bash (`stage3-hive-memory-ok`).
- **Stage 2b live cluster validation (`acp/` + `claude-agent-acp`)** — Verified `adjutant-acp:v0.5.2` (`ADJUTANT_ACP_MODE=claude-agent-acp`) on a cluster Kata microVM with NFS-staged `claude` + `claude-agent-acp`, remote interactive `/login` over Nexus WebSocket PTY into `/state/claude/.credentials.json`, automatic `pending-auth` clearance, workspace clone, and live Sharkfin round-trip.
- **Hive provisioning & role/memory hydration (`openai/`, `acp/`, `v0.6.0`)** ([docs/2026-12-12-hive-provisioning-hydration.md](2026-12-12-hive-provisioning-hydration.md)) — Upgraded both `openai/` and `acp/` to `GET /v1/agents/me/provisioning` (with `403`/`404` fallback to `/v1/agents/me`), root-to-leaf role chain composition, active assignment headers, `ADJUTANT_HIVE_MEMORY_MAX_BYTES`-bounded memory hydration, post-compaction / session-restart refresh hooks, and bundled `hive:v0.11.2` + `sharkfin:v0.42.2`.
- **Unified Claude onto `acp/` + `claude-cli/` retirement (`v0.5.2`)** — Added `claude-agent-acp` handler (`tools-updater/tools/claude-agent-acp.sh`), bundled `node:22-bookworm-slim` runtime in `acp/` and `tools-updater/`, enforced Vulture's `sk-ant-oat` OAuth refusal on `ANTHROPIC_API_KEY`, retired `claude-cli/` in favor of `adjutant-acp` (`ADJUTANT_ACP_MODE=claude-agent-acp`), and removed `adjutant-claude-cli` from GHCR.

- **Stage 1 & Stage 2 live cluster validation + `v0.5.1` (`openai/`, `acp/`)** — Verified `adjutant-openai:v0.5.0` (Kata microVM + local `qwen3.8-27b`) and `adjutant-acp:v0.5.0` (Kata microVM + `/opt/workfort/tools` NFS `agy` + live Google ACP) end-to-end on the cluster, including bounded bot-to-bot Sharkfin exchange; added `ADJUTANT_AGENT_NAME` fallback when `HIVE_URL` is unset and `claude-agent-acp` preset defaults (`ADJUTANT_ACP_MODE=claude-agent-acp`, `ADJUTANT_CLAUDE_CONFIG_DIR`, `ANTHROPIC_API_KEY_FILE`, `CLAUDE_CODE_EXECUTABLE`).
- **Proprietary-free images + `tools-updater/` (`v0.5.0`)** (`tools-updater/README.md`) — Standardized `claude-cli/`, `acp/`, and `openai/` on `debian:bookworm-slim`, `sharkfin:v0.33.0`, `hive:v0.10.1`, and `$ADJUTANT_TOOLS_DIR/bin` on `PATH` (`ADJUTANT_RUNTIME_INSTALL_CLAUDE=1` fallback in `claude-cli`), stripped `@anthropic-ai/claude-code` out of baked images, and shipped modular `ghcr.io/work-fort/adjutant-tools-updater` (`claude.sh`, `agy.sh`, `umask 0022` for NFS `root_squash`).
- **Stage 1 (`openai/`)** (`docs/2026-12-12-openai-bash-runner-design.md`) — Minimal Bash-first OpenAI-compatible Go loop with KV-preserving self-compaction, TLS 1.3 mTLS, bounded Hive boot retry, and GitHub workspace sync.
- **Stage 2 (`acp/`)** (`docs/2026-12-12-agy-acp-runner-design.md`) — Minimal Go ACP stdio supervisor with `DBUS_SESSION_BUS_ADDRESS=unix:path=/nonexistent`, `pending-auth` sentinel gate, `session/request_permission` handling, and `sharkfin watch --once --burst 3s` loop.
- **`claude-cli` auth migration, DNS retry & deployment guide** (`docs/deployment.md`) — Migrated `claude-cli/entrypoint.sh` off Passport onto TLS 1.3 mTLS + scoped key/file fallback (zero `argv` secrets), added bounded 10×2s Hive `/v1/agents/me` retry, and documented container deployment & secret hygiene.

---

## Deferred Design

- [ ] **Per-agent Claude credentials + durable drive + `auth_state`** (`docs/2026-04-17-per-agent-claude-credentials.md`) — Shares the per-instance `/state` drive + interactive PTY `pending-auth` pattern established by `acp/`.
