# Design: Minimal Bash-First ACP Cluster Runner (`acp/`)

Status: **Stage 2 Design — queued behind Stage 1 (`openai/` OpenAI-compatible runner).**

## Goal & Philosophy

Provide a lightweight, container/VM-native runtime (`acp/`, image `ghcr.io/work-fort/adjutant-acp`) that drives Agent Client Protocol (ACP) coding agents (`agy acp` first, then `claude-agent-acp` or any stdio ACP binary) over Sharkfin without inner `bwrap` sandboxing or heavy framework wrappers.

- **Bash as the primary interface:** The container ships self-documenting CLI tools (`sharkfin`, `hive`, `git`, `mise`, `jq`, `curl`) directly on `PATH` instead of wrapping every tool behind an in-process harness.
- **Container/VM isolation boundary:** Outer VM/container boundaries replace host-level `bwrap`.
- **Zero idle LLM burn:** The Go supervisor blocks on `sharkfin watch --once --burst 3s` and only dispatches an ACP `session/prompt` turn when messages arrive.

## Base Image & Binary Packaging

- **glibc Base (no Alpine musl/`gcompat`):**
  - Local inspection of `antigravity-cli` (`1.5.27-1`, `x86_64`) confirmed `/usr/bin/agy` is a single self-contained `x86_64` ELF executable dynamically linked solely against standard glibc libraries (`GLIBC_2.26` max symbol version).
  - Target either an Arch/CachyOS `glibc` base (where `antigravity-cli` is packaged natively for cluster-built images) or `debian:bookworm-slim` (`linux/amd64`, `linux/arm64`; glibc 2.36) with `/usr/local/bin/agy` mounted read-only at runtime.
- **Included tools:** `bash`, `git`, `curl`, `jq`, `openssh-client`, `ca-certificates`, `mise`, static Go supervisor `/usr/local/bin/adjutant-acp` (`CGO_ENABLED=0`), plus `/usr/local/bin/sharkfin` (`v0.33.0`) and `/usr/local/bin/hive` (`v0.10.1`).
- **Proprietary ACP binaries (`agy`):** Because `agy` carries a proprietary license (`LicenseRef-Google-Antigravity`), the public `ghcr.io/work-fort/adjutant-acp` image must not redistribute `agy`; operators mount shared tools populated by `adjutant-tools-updater` at `/opt/workfort/tools:ro` (`$ADJUTANT_TOOLS_DIR/bin/agy` checked automatically), mount `/usr/local/bin/agy` read-only, or set `ADJUTANT_ACP_BIN`.

## Auth & Secret Hygiene (Zero Secrets in `argv`)

- **Sharkfin:** mTLS (`SHARKFIN_DAEMON=https://...`, `SHARKFIN_CLIENT_CERT`, `SHARKFIN_CLIENT_KEY`, `SHARKFIN_CA_CERT`) or `0600` credentials files (`SHARKFIN_CREDENTIALS_FILE`, `SHARKFIN_TOKEN_FILE`, or `.sharkfin/`).
- **Hive (optional):** mTLS (`HIVE_URL`, `HIVE_CLIENT_CERT`, `HIVE_CLIENT_KEY`, `HIVE_CA_CERT`) or `HIVE_TOKEN_FILE` / `HIVE_TOKEN`, with bounded boot retry (10 attempts, 2s apart).
- **Git / GitHub:** `GIT_TERMINAL_PROMPT=0`, `GIT_CONFIG_NOSYSTEM=1`, mounted single-repo SSH deploy key (`BatchMode=yes`) or `0600` file-backed `GIT_ASKPASS` (`ADJUTANT_GIT_TOKEN_FILE`) — never URL-embedded tokens or `argv` secrets.
- **ACP OAuth state (`/state`):**
  - Mount one private, writable persistent volume at `/state` per app instance (`--gemini-dir /state/gemini`). Never share an OAuth state directory across concurrent `agy` processes (token refresh writes atomically over `antigravity-oauth-token`).
  - Set `DBUS_SESSION_BUS_ADDRESS=unix:path=/nonexistent` unconditionally so `agy` skips desktop keyring probing and writes file-backed tokens (`0600`) under `/state/gemini`.
  - Keep subscription-OAuth ACP instances strictly separate from untrusted/research-model sandboxes.

## Thin Go Supervisor (`acp/cmd/adjutant-acp`, ~200–300 lines)

1. **Bootstrap & runtime gate:** Load config from env (`ADJUTANT_ACP_BIN`, `ADJUTANT_ACP_ARGS`, `ADJUTANT_STATE_DIR=/state`, `ADJUTANT_WORKSPACE=/workspace`, `ADJUTANT_GIT_REPO`). If Hive is configured, fetch `/v1/agents/me` with bounded 10×2s retry and verify runtime matches `acp`.
2. **Auth readiness gate (`pending-auth`):** Poll for the OAuth token sentinel (e.g., `/state/gemini/antigravity-cli/antigravity-oauth-token`) every 5s so an operator can attach via interactive container/VM PTY and run `agy acp --login --gemini-dir /state/gemini` (with `DBUS_SESSION_BUS_ADDRESS=unix:path=/nonexistent`).
3. **Workspace sync:** Clone/fetch `ADJUTANT_GIT_REPO` into `/workspace`.
4. **Watch & ACP stdio loop:** Spawn `<ADJUTANT_ACP_BIN> --stdio --gemini-dir /state/gemini`, complete ACP JSON-RPC 2.0 `initialize` + `session/new`, block on `sharkfin watch --once --burst 3s`, forward bursts as `session/prompt` turns, and propagate `SIGTERM`/`SIGINT`.

## Network & Storage Profile

- **Inbound ports:** None.
- **Outbound destinations:** Sharkfin daemon, optional Hive daemon, Git remote (`443`/`22`), `oauth2.googleapis.com:443` (~1h token refresh), and `daily-cloudcode-pa.googleapis.com:443` (inference).
- **Persistent storage:** One private writable `/state` volume per instance.
