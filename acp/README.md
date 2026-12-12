# Adjutant — Minimal ACP Runner

Image: `ghcr.io/work-fort/adjutant-acp`

Thin Go supervisor (`CGO_ENABLED=0`) that runs stdio Agent Client Protocol (ACP) coding agents (`agy acp` first, `claude-agent-acp` or generic stdio ACP binaries next) inside containers/VMs with zero inner `bwrap`, `sharkfin watch --once --burst 3s` wake-ups, and persistent `/state` credential storage.

Because `agy` (`antigravity-cli`) carries a proprietary license, the public image does not bake `agy`; mount `/usr/local/bin/agy` read-only at runtime (or build a private derived image) and point `ADJUTANT_ACP_BIN` to it.

## Environment Variables

| Variable | Required | Default | Purpose |
|---|---|---|---|
| `ADJUTANT_ACP_BIN` | no | `/usr/local/bin/agy` | Path to mounted or baked ACP CLI binary |
| `ADJUTANT_ACP_MODE` | no | `agy` | `agy` (default `acp --stdio --gemini-dir ...` + token sentinel gate) or `generic` |
| `ADJUTANT_ACP_ARGS` | no | mode default | Explicit space-separated args passed to `ADJUTANT_ACP_BIN` |
| `ADJUTANT_STATE_DIR` | no | `/state` | Private writable directory for `/state/gemini` and `/state/sharkfin-watch.state` |
| `ADJUTANT_GEMINI_DIR` | no | `/state/gemini` | Writable persistent `--gemini-dir` passed to `agy acp` |
| `ADJUTANT_AUTH_SENTINEL` | no | `<gemini-dir>/antigravity-cli/antigravity-oauth-token` | File polled before starting ACP session (`pending-auth` gate) |
| `ADJUTANT_WORKSPACE` | no | `/workspace` | Working directory for ACP session and Git repo |
| `ADJUTANT_GIT_REPO` | no | — | Git repository URL cloned into `ADJUTANT_WORKSPACE` |
| `ADJUTANT_GIT_SSH_KEY_FILE` | no | — | Mounted single-repo SSH deploy key (`BatchMode=yes`) |
| `ADJUTANT_GIT_TOKEN_FILE` | no | — | Mode `0600` token file wired via `GIT_ASKPASS` (never in URL/`argv`) |
| `HIVE_URL` | no | — | Optional Hive URL (`/v1/agents/me` with 10×2s boot retry) |
| `HIVE_TOKEN_FILE` / `HIVE_TOKEN` | no | — | Optional Hive Bearer token (`HIVE_CLIENT_CERT/KEY`, `HIVE_CA_CERT` for TLS 1.3 mTLS) |

## Interactive Headless Auth (`agy`)

When `ADJUTANT_AUTH_SENTINEL` is missing, `adjutant-acp` pauses in `pending-auth` and polls every 5s. Attach an interactive container/VM PTY and run:

```sh
DBUS_SESSION_BUS_ADDRESS=unix:path=/nonexistent /usr/local/bin/agy acp --login --gemini-dir /state/gemini
```

## Building & Testing

```sh
mise run acp:test
mise run acp:build
```
