<!-- SPDX-License-Identifier: Apache-2.0 -->

# adjutant-tools-updater

`ghcr.io/work-fort/adjutant-tools-updater` (built on `registry.fedoraproject.org/fedora-minimal:45` + Node.js 22) installs and updates external agent CLIs (`claude`, `agy`, and `claude-agent-acp`) into a shared volume (`ADJUTANT_TOOLS_DIR`, default `/opt/workfort/tools`) so the public Adjutant runtime images (`adjutant-acp`, `adjutant-openai`) stay 100% free of proprietary binaries.

## Layout & Atomic Updates

```
/opt/workfort/tools/
├── bin/
│   ├── claude           -> ../claude/.local/share/claude/versions/<ver>
│   ├── claude-agent-acp -> ../claude-agent-acp/current/node_modules/.bin/claude-agent-acp
│   ├── agy              -> ../agy/current/agy
│   └── allot-push       -> ../allot-push/current/allot-push   (opt-in)
├── claude/
├── claude-agent-acp/
│   ├── current -> versions/<ver>
│   └── versions/<ver>/node_modules/...
├── agy/
│   ├── current -> versions/<ver>
│   └── versions/
│       └── <ver>/agy
└── allot-push/
    ├── current -> versions/<ver>
    └── versions/<ver>/allot-push
```

- Runs under `umask 0022` and explicitly applies `chmod 0755` / `a+rX` so directories and binaries remain world-readable and executable when exported read-only over NFSv4.2 with `root_squash`.
- Stages downloads/copies and updates symlinks via `mktemp` + `mv -Tf`, avoiding `ETXTBSY` and broken links for concurrently running containers.

## Configuration

| Env var | Default | Meaning |
|---|---|---|
| `ADJUTANT_TOOLS_DIR` | `/opt/workfort/tools` | Target volume path |
| `TOOLS_ENABLED` | `claude,agy,claude-agent-acp` | Comma/space-separated handlers under `TOOLS_HANDLERS_DIR` |
| `UPDATE_INTERVAL` | `0` | Seconds between cycles (`0` = run once and exit) |
| `TOOLS_FAIL_ON_ERROR` | `0` | When `UPDATE_INTERVAL > 0`, set `1` to exit on cycle error |
| `TOOLS_HANDLERS_DIR` | `/usr/local/lib/adjutant-tools-updater/tools` | Directory of `<tool>.sh` scripts |
| `CLAUDE_INSTALL_CMD` | `curl -fsSL https://claude.ai/install.sh \| bash` | Bootstrap command when `claude` is not yet installed |
| `CLAUDE_AGENT_ACP_PKG` | `@agentclientprotocol/claude-agent-acp` | npm package installed by `claude-agent-acp.sh` |
| `CLAUDE_AGENT_ACP_VERSION` | `latest` | npm version or dist-tag passed to `npm install` |
| `AGY_DOWNLOAD_URL` | `""` | Optional tarball (`.tar.gz`/`.tgz`/`.tar.xz`) or raw binary URL |
| `AGY_DOWNLOAD_SHA256` | `""` | Optional expected SHA-256 hex digest for `AGY_DOWNLOAD_URL` |
| `AGY_SOURCE_BIN` | `/host-tools/agy` | Fallback read-only seed path (e.g., host `/usr/bin/agy`) |
| `AGY_SELF_UPDATE` | `auto` | Run staged `agy update`: `auto`, `1` (strict), or `0` (skip) |
| `ALLOT_PUSH_DOWNLOAD_URL` | `""` | Optional `allot-push` tarball (`.tar.gz`/`.tgz`/`.tar.xz`) or raw binary URL |
| `ALLOT_PUSH_DOWNLOAD_SHA256` | `""` | Optional expected SHA-256 hex digest for `ALLOT_PUSH_DOWNLOAD_URL` (mismatch aborts without touching `current`) |
| `ALLOT_PUSH_SOURCE_BIN` | `/host-tools/allot-push` | Fallback read-only seed path when no download URL is set |

### `allot-push` (opt-in)

`tools/allot-push.sh` stages the Qt-free `allot-push` binary from `KazW/allot` Slice 5 (`docs/fleet-rollup.md`), which pushes per-turn usage readings to `allot hub`. It is **not** in the default `TOOLS_ENABLED` until Slice 5 publishes a release artifact; opt in with `TOOLS_ENABLED=claude,agy,claude-agent-acp,allot-push`. The version directory comes from `allot-push --version` (sanitized), falling back to `sha256-<12hex>`. If no URL or seed is available but a previous install exists, the handler keeps it and exits 0.

The runners invoke it through the `prompt_done` hook (`ADJUTANT_PROMPT_DONE_HOOK`); see `acp/README.md` / `openai/README.md`.

## Usage

One-shot host sync (seeding `agy` from host read-only mount and fetching `claude` standalone binary):

```bash
docker run --rm \
  -v /srv/workfort-tools:/opt/workfort/tools:rw \
  -v /usr/bin/agy:/host-tools/agy:ro \
  ghcr.io/work-fort/adjutant-tools-updater:v0.5.0
```

Test offline locally:

```bash
mise run tools-updater:test
```
