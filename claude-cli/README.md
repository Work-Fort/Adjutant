# Adjutant — Claude CLI variant

Image: `ghcr.io/work-fort/adjutant-claude-cli`

Runs Claude Code CLI inside the container without baking any proprietary binary into the public image. Provide the `claude` binary at runtime via the shared tools mount (`ADJUTANT_TOOLS_DIR=/opt/workfort/tools`, populated by `adjutant-tools-updater`), or set `ADJUTANT_RUNTIME_INSTALL_CLAUDE=1` for standalone per-instance bootstrap into `${ADJUTANT_STATE_DIR:-/state}/claude`. Per iteration of the responder loop, a fresh `claude -p` invocation:

1. Reads the bootstrap prompt (`/etc/adjutant/bootstrap.md`).
2. Calls `hive.get_provisioning` to fetch identity + role document + memory.
3. Calls `sharkfin.wait_for_messages` (60s timeout) to block for input.
4. Responds per the role document's rules and exits.

The outer shell loop then re-invokes `claude -p` for the next iteration. Claude itself has no memory between iterations — that's intentional; Hive is the source of truth.

## Authentication & Environment

`entrypoint.sh` supports TLS 1.3 mTLS (preferred) and scoped key/file fallback (zero secrets in `argv`), retrying Hive `/v1/agents/me` up to `ADJUTANT_HIVE_RETRY_ATTEMPTS` (`10`) every `ADJUTANT_HIVE_RETRY_INTERVAL` (`2s`) to survive cold-start DNS warmups.

| Variable | Required | Default | Purpose |
|---|---|---|---|
| `HIVE_URL` | no | `http(s)://${ADJUTANT_HIVE_HOST}:${ADJUTANT_HIVE_PORT}` | Hive base URL (`https://` auto-selected when TLS certs are set) |
| `HIVE_CLIENT_CERT` / `_KEY` / `HIVE_CA_CERT` | mTLS | `ADJUTANT_TLS_*` | Hive TLS 1.3 mTLS PEM paths |
| `HIVE_TOKEN_FILE` / `HIVE_TOKEN` | key fallback | — | Scoped Hive token (`HIVE_TOKEN_FILE` preferred) |
| `SHARKFIN_DAEMON` | no | `sharkfin.nexus:16000` | Sharkfin daemon address/URL (`https://...` for TLS) |
| `SHARKFIN_CLIENT_CERT` / `_KEY` / `SHARKFIN_CA_CERT` | mTLS | `ADJUTANT_TLS_*` | Sharkfin TLS 1.3 mTLS PEM paths |
| `SHARKFIN_CREDENTIALS_FILE` / `SHARKFIN_TOKEN_FILE` / `SHARKFIN_API_KEY` | key fallback | — | Scoped Sharkfin credentials file (`0600`) or API key |
| `ADJUTANT_TOOLS_DIR` | no | `/opt/workfort/tools` | Shared tools mount (`<dir>/bin` prepended to `PATH`) |
| `ADJUTANT_RUNTIME_INSTALL_CLAUDE` | no | `0` | Set `1` to bootstrap `claude` into `$ADJUTANT_STATE_DIR/claude` when absent |

See [docs/deployment.md](../docs/deployment.md) for secret-hygiene and mount details.

## What's in the image

- Debian `bookworm-slim` (`glibc`) base + `bash`, `ca-certificates`, `curl`, `git`, `jq`, `openssh-client`, `mise`
- `/usr/local/bin/sharkfin` — Sharkfin MCP bridge binary (`v0.33.0`)
- `/usr/local/bin/hive` — Hive MCP bridge binary (`v0.10.1`)
- Zero baked proprietary binaries (`claude` comes from `$ADJUTANT_TOOLS_DIR/bin` or opt-in runtime install)

## Signal handling

The loop script runs as PID 1 and installs a `SIGTERM`/`SIGINT` trap that forwards to the current `claude` child so container stop returns promptly.
