<!-- SPDX-License-Identifier: Apache-2.0 -->

# adjutant-tools-updater

`ghcr.io/work-fort/adjutant-tools-updater` (built on `registry.fedoraproject.org/fedora-minimal:45` + Node.js 22) installs and updates external agent CLIs (`claude`, `agy`, and `claude-agent-acp`) into a shared volume (`ADJUTANT_TOOLS_DIR`, default `/opt/workfort/tools`) so the public Adjutant runtime images (`adjutant-acp`, `adjutant-openai`) stay 100% free of proprietary binaries.

## Layout & Atomic Updates

```
/opt/workfort/tools/
├── bin/
│   ├── claude           -> ../claude/.local/share/claude/versions/<ver>
│   ├── claude-agent-acp -> ../claude-agent-acp/current/node_modules/.bin/claude-agent-acp
│   └── agy              -> ../agy/current/agy
├── claude/
├── claude-agent-acp/
│   ├── current -> versions/<ver>
│   └── versions/<ver>/node_modules/...
└── agy/
    ├── current -> versions/<ver>
    └── versions/
        └── <ver>/agy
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
