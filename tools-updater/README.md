<!-- SPDX-License-Identifier: Apache-2.0 -->

# adjutant-tools-updater

`ghcr.io/work-fort/adjutant-tools-updater` (built on `registry.fedoraproject.org/fedora-minimal:45` + Node.js 22) installs and updates external agent CLIs (`claude`, `agy`, `claude-agent-acp`, `voidable` and `sharkfin`; opt-in `copilot`, `grok`, `hive`, `flow`, `combine`, `starport`, `scope-browser`, `nexus`, `allot` and `allot-push`) into a shared volume (`ADJUTANT_TOOLS_DIR`, default `/opt/workfort/tools`) so the public Adjutant runtime images (`adjutant-acp`, `adjutant-native`) stay 100% free of proprietary binaries.

## Layout & Atomic Updates

```
/opt/workfort/tools/
├── bin/
│   ├── claude           -> ../claude/.local/share/claude/versions/<ver>   (self-updating)
│   │                       or ../versions/<ver>/claude   (after CLAUDE_VERSION or a promote)
│   ├── claude-agent-acp -> ../claude-agent-acp/current/node_modules/.bin/claude-agent-acp
│   ├── agy              -> ../agy/current/agy
│   ├── copilot          -> ../copilot/current/node_modules/.bin/copilot   (opt-in)
│   ├── grok             -> ../grok/current/grok           (opt-in)
│   ├── voidable         -> ../voidable/current/voidable
│   ├── sharkfin         -> ../sharkfin/current/sharkfin
│   ├── hive             -> ../hive/current/hive           (opt-in)
│   ├── flow             -> ../flow/current/flow           (opt-in)
│   ├── combine          -> ../combine/current/combine     (opt-in)
│   ├── starport         -> ../starport/current/starport   (opt-in)
│   ├── scope-browser    -> ../scope-browser/current/scope-browser (opt-in)
│   ├── nexus            -> ../nexus/current/nexus         (opt-in)
│   ├── allot            -> ../allot/current/allot         (opt-in)
│   └── allot-push       -> ../allot-push/current/allot-push   (opt-in)
├── claude/
├── versions/                                            (Claude Code canaries)
│   ├── .latest-staged                                   (the version staged last)
│   └── <ver>/
│       ├── claude                                       (checked against the vendor's manifest)
│       └── claude-agent-acp -> ../../claude-agent-acp/versions/<acp ver>/node_modules/.bin/claude-agent-acp
├── claude-agent-acp/
│   ├── current -> versions/<ver>
│   └── versions/<ver>/node_modules/...
├── copilot/                                             (opt-in)
│   ├── current -> versions/<ver>
│   └── versions/<ver>/node_modules/...
├── grok/                                                (opt-in)
│   ├── current -> versions/<ver>
│   └── versions/<ver>/grok
├── agy/
│   ├── current -> versions/<ver>
│   └── versions/
│       └── <ver>/agy
├── voidable/
│   ├── current -> versions/<ver>
│   └── versions/<ver>/voidable
├── sharkfin/
│   ├── current -> versions/<ver>
│   └── versions/<ver>/sharkfin
├── hive/
│   ├── current -> versions/<ver>
│   └── versions/<ver>/hive
├── flow/
│   ├── current -> versions/<ver>
│   └── versions/<ver>/flow
├── combine/
│   ├── current -> versions/<ver>
│   └── versions/<ver>/combine
├── starport/
│   ├── current -> versions/<ver>
│   └── versions/<ver>/starport
├── scope-browser/
│   ├── current -> versions/<ver>
│   └── versions/<ver>/scope-browser
├── nexus/
│   ├── current -> versions/<ver>
│   └── versions/<ver>/nexus
├── allot/                                               (opt-in)
│   ├── current -> versions/<ver>
│   └── versions/<ver>/allot
└── allot-push/
    ├── current -> versions/<ver>
    └── versions/<ver>/allot-push
```

- Runs under `umask 0022` and explicitly applies `chmod 0755` / `a+rX` so directories and binaries remain world-readable and executable when exported read-only over NFSv4.2 with `root_squash`.
- Only changes the mode of folders and files that the running user owns. A folder that belongs to another UID (a mount point, a group-writable or ACL folder) is left as it is when others can already read and search it (`0755`, `0775`, ...); otherwise the log shows a warning. A tools folder that the running user cannot write to stops the updater at once with exit code `2` and a hint naming the folder and the user's UID:GID (see [User and rootless Podman](#user-and-rootless-podman)).
- Stages downloads/copies and updates symlinks via `mktemp` + `mv -Tf`, avoiding `ETXTBSY` and broken links for concurrently running containers.

## Configuration

| Env var | Default | Meaning |
|---|---|---|
| `ADJUTANT_TOOLS_DIR` | `/opt/workfort/tools` | Target volume path |
| `TOOLS_ENABLED` | `claude,agy,claude-agent-acp,voidable,sharkfin` | Comma/space-separated handlers under `TOOLS_HANDLERS_DIR` |
| `UPDATE_INTERVAL` | `0` | Seconds between cycles (`0` = run once and exit) |
| `TOOLS_FAIL_ON_ERROR` | `0` | When `UPDATE_INTERVAL > 0`, set `1` to exit on cycle error |
| `TOOLS_LOCK_TIMEOUT` | `300` | Seconds to wait for another run on the same folder to finish (see [One run per folder](#one-run-per-folder)) |
| `TOOLS_KEEP_VERSIONS` | `0` | Keep at most this many entries in each `<tool>/versions/` (`0` = keep all). See [Old versions](#old-versions) |
| `ADJUTANT_PROXY_FILE` | — | File with `HTTP_PROXY`, `HTTPS_PROXY` and `NO_PROXY` for all downloads. See [Company proxy and extra certificates](../docs/deployment.md#company-proxy-and-extra-certificates) |
| `ADJUTANT_EXTRA_CA_FILE` | — | PEM certificates to trust in addition to the normal ones |
| `TOOLS_HANDLERS_DIR` | `/usr/local/lib/adjutant-tools-updater/tools` | Directory of `<tool>.sh` scripts |
| `CLAUDE_INSTALL_CMD` | `curl -fsSL https://claude.ai/install.sh \| bash` | Bootstrap command when `claude` is not yet installed |
| `CLAUDE_AGENT_ACP_PKG` | `@agentclientprotocol/claude-agent-acp` | npm package installed by `claude-agent-acp.sh` |
| `CLAUDE_VERSION` | `""` | Install this exact Claude Code version (or `latest`/`stable`) into `versions/<ver>/claude`, checked against the vendor's manifest, and make it the default unless `CLAUDE_STAGE_ONLY=1`. Empty: the installed Claude Code updates itself. See [Canarying a Claude Code version](#canarying-a-claude-code-version) |
| `CLAUDE_STAGE_ONLY` | `0` | `1`/`true`/`yes`: install the version (`CLAUDE_VERSION`, else the vendor's latest) into `versions/<ver>/claude` without moving `bin/claude` |
| `CLAUDE_PROMOTE_VERSION` | `""` | Point `bin/claude` (and the connector staged with it) at the already staged `versions/<ver>`, without downloading anything. Wins over the other two |
| `CLAUDE_DOWNLOAD_BASE_URL` | `https://downloads.claude.ai/claude-code-releases` | The vendor's release files (`<base>/latest`, `<base>/<ver>/manifest.json`, `<base>/<ver>/<platform>/claude`) |
| `CLAUDE_PLATFORM` | from `uname -m` | The vendor's platform name (`linux-x64`, `linux-arm64`, `-musl` variants) |
| `CLAUDE_AGENT_ACP_VERSION` | `latest` | npm version or dist-tag; the tarball is installed only when it matches the registry's published integrity |
| `CLAUDE_AGENT_ACP_STAGE_ONLY` | `0` | `1`/`true`/`yes`: install into `claude-agent-acp/versions/<ver>` without moving `current`, and pair it with the Claude Code version staged last |
| `CLAUDE_AGENT_ACP_PROMOTE_VERSION` | `""` | Point `claude-agent-acp/current` and `bin/claude-agent-acp` at an already staged version |
| `COPILOT_PKG` | `@github/copilot` | npm package installed by `copilot.sh` (opt-in, see [`copilot`](#copilot-opt-in)) |
| `COPILOT_VERSION` | `latest` | npm version or dist-tag of the Copilot CLI passed to `npm install` |
| `COPILOT_INSTALL_CMD` | — | Replaces `npm install`: a command that installs into `node_modules` of `$COPILOT_STAGE_DIR` |
| `GROK_VERSION` | pinned in `grok.sh` | Exact version of the Grok Build CLI (opt-in, see [`grok`](#grok-opt-in)). Any version but the pinned one needs `GROK_SHA256` |
| `GROK_SHA256` | pinned in `grok.sh` | SHA-256 of the npm package for this processor |
| `GROK_ARCH` | from `uname -m` | `amd64` or `arm64`; a program for another processor is checked but not started |
| `GROK_REGISTRY_URL` | `https://registry.npmjs.org` | npm registry to download from |
| `AGY_DOWNLOAD_URL` | `""` | Optional tarball (`.tar.gz`/`.tgz`/`.tar.xz`) or raw binary URL |
| `AGY_DOWNLOAD_SHA256` | `""` | Optional expected SHA-256 hex digest for `AGY_DOWNLOAD_URL` |
| `AGY_SOURCE_BIN` | `/host-tools/agy` | Read-only seed path (e.g., host `/usr/bin/agy`), used when `AGY_DOWNLOAD_URL` is not set |
| `AGY_INSTALLER_URL` | `https://antigravity.google/cli/install.sh` | Google's installer, used for a first install when there is no other source |
| `AGY_SELF_UPDATE` | `auto` | Run staged `agy update`: `auto`, `1` (strict), or `0` (skip) |
| `AGY_STAGE_ONLY` | `0` | `1`/`true`/`yes`: install new versions into `agy/versions/<ver>/agy` only, without moving `agy/current` or `bin/agy`. See [Stage, check, promote](#stage-check-promote) |
| `AGY_PROMOTE_VERSION` | `""` | Point `agy/current` and `bin/agy` at the already staged `versions/<ver>`, without downloading or updating anything. Wins over `AGY_STAGE_ONLY` |
| `VOIDABLE_VERSION` | `""` (latest) | Pin a release (`0.23.0` or `v0.23.0`); unset resolves the newest published `v*` release |
| `VOIDABLE_DOWNLOAD_URL` | `""` | Override artifact URL (tarball, `.xz` or raw binary); requires `VOIDABLE_DOWNLOAD_SHA256` |
| `VOIDABLE_DOWNLOAD_SHA256` | `""` | Expected SHA-256 for `VOIDABLE_DOWNLOAD_URL` |
| `VOIDABLE_RELEASES_URL` | `https://github.com/VoidableUI/Voidable/releases` | Release download base (`<base>/download/v<ver>/<asset>`) |
| `VOIDABLE_API_URL` | `https://api.github.com/repos/VoidableUI/Voidable/releases?per_page=50` | Latest-release lookup: first non-draft, non-prerelease entry whose tag matches `v<version>`. A single release object (e.g. a `releases/latest` URL) uses its `.tag_name` |
| `VOIDABLE_ARCH` | `uname -m` | Architecture override (`amd64`/`x86_64`, `arm64`/`aarch64`) |
| `SHARKFIN_VERSION` | `""` (latest) | Pin a release (`0.58.0` or `v0.58.0`); unset resolves the newest published `v*` release |
| `SHARKFIN_DOWNLOAD_URL` | `""` | Override artifact URL (`.xz`, tarball or raw binary); requires `SHARKFIN_DOWNLOAD_SHA256` |
| `SHARKFIN_DOWNLOAD_SHA256` | `""` | Expected SHA-256 for `SHARKFIN_DOWNLOAD_URL` |
| `SHARKFIN_RELEASES_URL` | `https://github.com/work-fort/sharkfin/releases` | Release download base |
| `SHARKFIN_API_URL` | `https://api.github.com/repos/work-fort/sharkfin/releases?per_page=50` | Latest-release lookup: first non-draft, non-prerelease entry whose tag matches `v<version>`. A single release object (e.g. a `releases/latest` URL) uses its `.tag_name` |
| `SHARKFIN_ARCH` | `uname -m` | Architecture override |
| `HIVE_VERSION` | `""` (latest) | Pin a release (`0.28.0` or `v0.28.0`); unset resolves the newest published `v*` release |
| `HIVE_DOWNLOAD_URL` | `""` | Override artifact URL (`.xz`, tarball or raw binary); requires `HIVE_DOWNLOAD_SHA256` |
| `HIVE_DOWNLOAD_SHA256` | `""` | Expected SHA-256 for `HIVE_DOWNLOAD_URL` |
| `HIVE_RELEASES_URL` | `https://github.com/work-fort/hive/releases` | Release download base |
| `HIVE_API_URL` | `https://api.github.com/repos/work-fort/hive/releases?per_page=50` | Latest-release lookup: first non-draft, non-prerelease entry whose tag matches `v<version>`. A single release object (e.g. a `releases/latest` URL) uses its `.tag_name` |
| `HIVE_ARCH` | `uname -m` | Architecture override |
| `FLOW_VERSION` | `""` (latest) | Pin a release (`0.41.3` or `v0.41.3`); unset resolves the newest published `v*` release |
| `FLOW_DOWNLOAD_URL` | `""` | Override artifact URL (`.xz`, tarball or raw binary); requires `FLOW_DOWNLOAD_SHA256` |
| `FLOW_DOWNLOAD_SHA256` | `""` | Expected SHA-256 for `FLOW_DOWNLOAD_URL` |
| `FLOW_RELEASES_URL` | `https://github.com/work-fort/flow/releases` | Release download base |
| `FLOW_API_URL` | `https://api.github.com/repos/work-fort/flow/releases?per_page=50` | Latest-release lookup: first non-draft, non-prerelease entry whose tag matches `v<version>`. A single release object (e.g. a `releases/latest` URL) uses its `.tag_name` |
| `FLOW_ARCH` | `uname -m` | Architecture override |
| `COMBINE_VERSION` | `""` (latest) | Pin a release (`0.13.0` or `v0.13.0`); unset resolves the newest published `v*` release |
| `COMBINE_DOWNLOAD_URL` | `""` | Override artifact URL (`.xz`, tarball or raw binary); requires `COMBINE_DOWNLOAD_SHA256` |
| `COMBINE_DOWNLOAD_SHA256` | `""` | Expected SHA-256 for `COMBINE_DOWNLOAD_URL` |
| `COMBINE_RELEASES_URL` | `https://github.com/work-fort/combine/releases` | Release download base |
| `COMBINE_API_URL` | `https://api.github.com/repos/work-fort/combine/releases?per_page=50` | Latest-release lookup: first non-draft, non-prerelease entry whose tag matches `v<version>`. A single release object (e.g. a `releases/latest` URL) uses its `.tag_name` |
| `COMBINE_ARCH` | `uname -m` | Architecture override |
| `STARPORT_VERSION` | `""` (latest) | Pin a release (`0.18.0` or `v0.18.0`); unset resolves the newest published `v*` release |
| `STARPORT_DOWNLOAD_URL` | `""` | Override artifact URL (`.xz`, tarball or raw binary); requires `STARPORT_DOWNLOAD_SHA256` |
| `STARPORT_DOWNLOAD_SHA256` | `""` | Expected SHA-256 for `STARPORT_DOWNLOAD_URL` |
| `STARPORT_RELEASES_URL` | `https://github.com/work-fort/starport/releases` | Release download base |
| `STARPORT_API_URL` | `https://api.github.com/repos/work-fort/starport/releases?per_page=50` | Latest-release lookup: first non-draft, non-prerelease entry whose tag matches `v<version>`. A single release object (e.g. a `releases/latest` URL) uses its `.tag_name` |
| `STARPORT_ARCH` | `uname -m` | Architecture override |
| `SCOPE_BROWSER_VERSION` | `""` (latest) | Pin a release (`0.185.0` or `v0.185.0`); unset resolves the newest published `v*` release |
| `SCOPE_BROWSER_DOWNLOAD_URL` | `""` | Override artifact URL (tarball, `.xz` or raw binary); requires `SCOPE_BROWSER_DOWNLOAD_SHA256` |
| `SCOPE_BROWSER_DOWNLOAD_SHA256` | `""` | Expected SHA-256 for `SCOPE_BROWSER_DOWNLOAD_URL` |
| `SCOPE_BROWSER_RELEASES_URL` | `https://github.com/Work-Fort/Scope/releases` | Release download base |
| `SCOPE_BROWSER_API_URL` | `https://api.github.com/repos/Work-Fort/Scope/releases?per_page=50` | Latest-release lookup: first non-draft, non-prerelease entry whose tag matches `v<version>`. A single release object (e.g. a `releases/latest` URL) uses its `.tag_name` |
| `SCOPE_BROWSER_ARCH` | `uname -m` | Architecture override |
| `NEXUS_VERSION` | `""` (latest) | Pin a release (`0.42.0` or `v0.42.0`); unset resolves the newest published `v*` release |
| `NEXUS_DOWNLOAD_URL` | `""` | Override artifact URL (tarball, `.xz` or raw binary); requires `NEXUS_DOWNLOAD_SHA256` |
| `NEXUS_DOWNLOAD_SHA256` | `""` | Expected SHA-256 for `NEXUS_DOWNLOAD_URL` |
| `NEXUS_RELEASES_URL` | `https://github.com/work-fort/nexus/releases` | Release download base |
| `NEXUS_API_URL` | `https://api.github.com/repos/work-fort/nexus/releases?per_page=50` | Latest-release lookup: first non-draft, non-prerelease entry whose tag matches `v<version>`. A single release object (e.g. a `releases/latest` URL) uses its `.tag_name` |
| `NEXUS_ARCH` | `uname -m` | Architecture override |
| `ALLOT_VERSION` | `""` (latest) | Pin a release (`0.1.0` or `v0.1.0`); unset resolves the newest published `v*` release |
| `ALLOT_DOWNLOAD_URL` | `""` | Override artifact URL (`.xz`, tarball or raw binary); requires `ALLOT_DOWNLOAD_SHA256` |
| `ALLOT_DOWNLOAD_SHA256` | `""` | Expected SHA-256 for `ALLOT_DOWNLOAD_URL` |
| `ALLOT_RELEASES_URL` | `https://github.com/KazW/allot/releases` | Release download base |
| `ALLOT_API_URL` | `https://api.github.com/repos/KazW/allot/releases?per_page=50` | Latest-release lookup: first non-draft, non-prerelease entry whose tag matches `v<version>`. A single release object (e.g. a `releases/latest` URL) uses its `.tag_name` |
| `ALLOT_ARCH` | `uname -m` | Architecture override |
| `ALLOT_PUSH_VERSION` | `""` (latest) | Pin an `allot-push` release (`0.28.1` or `v0.28.1`); unset resolves the newest published `v*` release |
| `ALLOT_PUSH_DOWNLOAD_URL` | `""` | Override artifact URL (`.xz`, `.tar.gz`/`.tgz`/`.tar.xz` or raw binary); requires `ALLOT_PUSH_DOWNLOAD_SHA256` |
| `ALLOT_PUSH_DOWNLOAD_SHA256` | `""` | Expected SHA-256 for `ALLOT_PUSH_DOWNLOAD_URL` (mismatch aborts without touching `current`) |
| `ALLOT_PUSH_RELEASES_URL` | `https://github.com/KazW/allot/releases` | Release download base |
| `ALLOT_PUSH_API_URL` | `https://api.github.com/repos/KazW/allot/releases?per_page=50` | Latest-release lookup: first non-draft, non-prerelease entry whose tag matches `v<version>`. A single release object (e.g. a `releases/latest` URL) uses its `.tag_name` |
| `ALLOT_PUSH_ARCH` | `uname -m` | Architecture override |
| `ALLOT_PUSH_SOURCE_BIN` | `/host-tools/allot-push` | Optional host seed: used instead of GitHub when the file exists and neither `ALLOT_PUSH_VERSION` nor `ALLOT_PUSH_DOWNLOAD_URL` is set |

### Canarying a Claude Code version

By default the installed Claude Code updates itself, so every agent gets a new release at the next updater run. To give it to a few agents first:

1. **Stage.** Run the scheduled updater with `CLAUDE_STAGE_ONLY=1` and `CLAUDE_AGENT_ACP_STAGE_ONLY=1` (accepted: `0|false|no`, `1|true|yes`; anything else stops the handler with exit code `2`). The claude handler downloads the vendor's newest version (or `CLAUDE_VERSION`) into `<TOOLS_DIR>/versions/<ver>/claude` (mode `0755`) and leaves `bin/claude` alone. It installs only when the download's SHA-256 is the one in the vendor's `manifest.json` for this platform, and the manifest names that version; otherwise it refuses, installs nothing and the result file says why (`the checksum of the download does not match`, `the vendor's manifest has no checksum for this platform`). A version already there whose SHA-256 still matches is not downloaded again. The claude-agent-acp handler installs the connector into `claude-agent-acp/versions/<ver>` only when the tarball matches the integrity (`sha512-…`) the npm registry publishes, and links it as `<TOOLS_DIR>/versions/<claude ver>/claude-agent-acp` for the Claude Code version staged last (`CLAUDE_VERSION`, else the one the claude handler recorded in `versions/.latest-staged`). Neither moves `bin/`, so the result file shows `unchanged`.
2. **Pin a few profiles.** Set `settings.claude_code_version` to `<ver>` in the Hive profiles of the canary agents (or a team default). The runner restarts Claude Code on the staged version between turns; see [Claude Code version](../acp/README.md#hive-profile). Which agents are the canaries and how long the soak lasts is the operators' call.
3. **Soak.** Watch the canaries. To roll back, set their pin back (or clear it): they restart on the default.
4. **Promote.** Run the updater once with `CLAUDE_PROMOTE_VERSION=<ver>` (under the [lock](#one-run-per-folder); it downloads nothing and also works with `CLAUDE_STAGE_ONLY=1` in a shared env file). It points `bin/claude` at `../versions/<ver>/claude` and, when a connector was staged with that version, `claude-agent-acp/current` and `bin/claude-agent-acp` at it too. A promoted version that turns out bad is rolled back the same way, with an older version still in `versions/`. `CLAUDE_AGENT_ACP_PROMOTE_VERSION=<ver>` promotes a connector on its own.
5. **Clear the pins** once everyone runs the promoted version.

```bash
# promote (rootless Podman: run as the owner of the tools folder, see below)
docker run --rm \
  -v /srv/workfort-tools:/opt/workfort/tools:rw \
  -e TOOLS_ENABLED=claude -e CLAUDE_PROMOTE_VERSION=<ver> \
  ghcr.io/work-fort/adjutant-tools-updater:latest
```

`CLAUDE_VERSION` and `CLAUDE_PROMOTE_VERSION` must be plain versions (`^[0-9]+(\.[0-9]+){1,3}(-[0-9A-Za-z][0-9A-Za-z.]*)?$`; `CLAUDE_VERSION` also takes `latest` and `stable`), else the handler stops with exit code `2`. Promoting a version without an executable `versions/<ver>/claude` fails with `requested Claude Code version is not staged`; nothing changes. The first promote moves `bin/claude` off the self-updating install in `<TOOLS_DIR>/claude`: from then on a run without these settings still lets that install update itself, but `bin/claude` only moves with `CLAUDE_VERSION` or a promote.

### `agy`

`tools/agy.sh` takes the binary from the first of these that is there:

1. `AGY_DOWNLOAD_URL`
2. `AGY_SOURCE_BIN`
3. the installed version, which then updates itself (`agy update`)
4. Google's installer (`AGY_INSTALLER_URL`), so a first install needs no settings

Google's installer picks the build for the machine (`amd64` or `arm64`) and checks its SHA-512. It also edits shell profiles, so it runs with a scratch `HOME` that is deleted afterwards. When a download, checksum or update fails, the installed version stays as it was.

#### Stage, check, promote

By default a new `agy` becomes current as soon as it is installed. On a cluster, set `AGY_STAGE_ONLY=1` (accepted: `0|false|no`, `1|true|yes`; anything else stops the handler with exit code `2` before it changes the tools folder) on the scheduled updater: it fetches and updates as usual and installs the result into `<TOOLS_DIR>/agy/versions/<ver>/agy` (mode `0755`), but leaves `agy/current` and `bin/agy` alone. The log names the staged binary and the unchanged `current` target (or `none`). The result file then shows `unchanged` (with `version: null` on a folder where `agy` was never made current).

Check the staged binary, then promote it under the [lock](#one-run-per-folder):

```bash
# 1. canary
ADJUTANT_ACP_MODE=agy ADJUTANT_ACP_BIN=/opt/workfort/tools/agy/versions/<ver>/agy adjutant-acp --check

# 2. promote (also works with AGY_STAGE_ONLY=1 in a shared env file)
docker run --rm \
  -v /srv/workfort-tools:/opt/workfort/tools:rw \
  -e TOOLS_ENABLED=agy -e AGY_PROMOTE_VERSION=<ver> \
  ghcr.io/work-fort/adjutant-tools-updater:latest
```

On a rootless Podman host, promote as the host user that owns the tools folder (see [User and rootless Podman](#user-and-rootless-podman)):

```bash
podman run --rm --user 0:0 \
  -v /srv/workfort-tools:/opt/workfort/tools:rw \
  -e TOOLS_ENABLED=agy -e AGY_PROMOTE_VERSION=<ver> \
  ghcr.io/work-fort/adjutant-tools-updater:latest
```

`AGY_PROMOTE_VERSION` downloads nothing, seeds nothing and does not run `agy update`; it only swaps `agy/current` -> `versions/<ver>` and `bin/agy` -> `../agy/current/agy` atomically. Rolling back is the same command with an older version still in `versions/`. The version must match `^[A-Za-z0-9][A-Za-z0-9._-]*$` (exit code `2`, reason `AGY_PROMOTE_VERSION is not valid`) and `versions/<ver>/agy` must be an executable file (exit code `1`, reason `requested agy version is not staged`); otherwise nothing changes.

With [`TOOLS_KEEP_VERSIONS`](#old-versions), a version staged in the same run is never pruned in that run, even with `TOOLS_KEEP_VERSIONS=1`. Later runs count it like any other version, so use `2` or more to keep a rollback target next to a staged version.

### `voidable`, `sharkfin`, `hive`, `flow`, `combine`, `starport`, `scope-browser`, `nexus` and `allot`

`tools/voidable.sh`, `tools/sharkfin.sh`, `tools/hive.sh`, `tools/flow.sh`, `tools/combine.sh`, `tools/starport.sh`, `tools/scope-browser.sh`, `tools/nexus.sh` and `tools/allot.sh` install the latest (or pinned) GitHub release for `linux/amd64` or `linux/arm64` (chosen by `uname -m`):

| Tool | Release | Asset | Checksums |
|---|---|---|---|
| `voidable` | `VoidableUI/Voidable` | `voidable_linux_<arch>.tar.gz` | `checksums.txt` |
| `sharkfin` | `work-fort/sharkfin` | `sharkfin-linux-<arch>.xz` | `SHA256SUMS` |
| `hive` (opt-in) | `work-fort/hive` | `hive-linux-<arch>.xz` | `SHA256SUMS` |
| `flow` (opt-in) | `work-fort/flow` | `flow-linux-<arch>.xz` | `SHA256SUMS` |
| `combine` (opt-in) | `work-fort/combine` | `combine-linux-<arch>.xz` | `SHA256SUMS` |
| `starport` (opt-in) | `work-fort/starport` | `starport-linux-<arch>.xz` | `SHA256SUMS` |
| `scope-browser` (opt-in) | `Work-Fort/Scope` | `scope-browser-linux-<arch>.tar.xz` | `SHA256SUMS` |
| `nexus` (opt-in) | `work-fort/nexus` | `nexus-linux-<arch>.tar.xz` | `SHA256SUMS` |
| `allot` (opt-in) | `KazW/allot` | `allot-linux-<arch>.xz` | `SHA256SUMS` |

The asset's SHA-256 must match its entry in the release checksum file; a mismatch or missing entry aborts without touching `current`. With `<TOOL>_DOWNLOAD_URL`, `<TOOL>_DOWNLOAD_SHA256` is mandatory. When the resolved version equals the installed `current`, the handler exits 0 without downloading. Version directories use the release tag without the leading `v` (or the binary's `--version` for URL overrides). The latest-release lookup reads the newest 50 releases (one unauthenticated GitHub API call, 60 requests/hour per IP) and takes the first published, non-prerelease release tagged `v<version>`, so submodule releases such as `client/go/v0.17.0` are skipped even when GitHub marks them latest; a `<TOOL>_API_URL` returning a single release object (`releases/latest`) still works. A resolved tag that is not a valid version fails the run without touching `current`; pin `<TOOL>_VERSION` or keep `UPDATE_INTERVAL` long on shared egress.

`hive`, `flow`, `combine`, `starport`, `scope-browser`, `nexus` and `allot` are not in the default `TOOLS_ENABLED`; opt in by listing them, for example at image build time with pinned versions:

```sh
TOOLS_ENABLED=hive,flow,combine,starport,scope-browser,nexus HIVE_VERSION=0.28.0 FLOW_VERSION=0.41.3 \
  COMBINE_VERSION=0.13.0 STARPORT_VERSION=0.18.0 SCOPE_BROWSER_VERSION=0.185.0 NEXUS_VERSION=0.42.0 adjutant-tools-updater
```

The `nexus` tarball also contains the `nexus-*` host helpers and `nexus.service`; only the `nexus` binary is installed.

`allot` is the standalone Qt-free Linux `allot` CLI. It coexists with [`allot-push`](#allot-push-opt-in): the two are separate handlers with separate `TOOLS_ENABLED` entries, folders (`allot/`, `allot-push/`) and settings (`ALLOT_VERSION`, `ALLOT_DOWNLOAD_URL`, ... vs. `ALLOT_PUSH_DOWNLOAD_URL`, ...), and enabling `allot` does not change how `allot-push` is installed.

### `copilot` (opt-in)

`tools/copilot.sh` installs the GitHub Copilot CLI straight from the vendor's npm package (`@github/copilot`) into `copilot/versions/<ver>/node_modules` and points `copilot/current` and `bin/copilot` at it, in the same way as `claude-agent-acp`. Adjutant images never contain the CLI. It is **not** in the default `TOOLS_ENABLED`; opt in by listing it, for example `TOOLS_ENABLED=claude,agy,claude-agent-acp,voidable,sharkfin,copilot` (pin with `COPILOT_VERSION=<ver>`). `adjutant-acp` runs it with `ADJUTANT_ACP_MODE=copilot`; see `acp/README.md`.

### `grok` (opt-in)

`tools/grok.sh` installs xAI's Grok Build CLI from the vendor's npm package for the processor (`linux/amd64` or `linux/arm64`) into `grok/versions/<ver>/grok`, and points `grok/current` and `bin/grok` at it. Adjutant images never contain the CLI. It is **not** in the default `TOOLS_ENABLED`; opt in by listing it, for example `TOOLS_ENABLED=claude,agy,claude-agent-acp,voidable,sharkfin,grok`.

The handler pins one version and the SHA-256 of each package. There is no `latest`: another `GROK_VERSION` needs its `GROK_SHA256`. The links move only after the checksum matches and, on the same processor, the program starts and reports that version. After any failure the installed version stays. `adjutant-acp` runs it with `ADJUTANT_ACP_MODE=grok` and its own updates turned off; see `acp/README.md`.

### `allot-push` (opt-in)

`tools/allot-push.sh` installs the Qt-free `allot-push` binary from `KazW/allot` Slice 5 (`docs/fleet-rollup.md`), which pushes per-turn usage readings to `allot hub`. `KazW/allot` publishes `allot-push-linux-<arch>.xz` with `SHA256SUMS` on its GitHub releases (since `v0.28.1`); the handler installs the latest (or `ALLOT_PUSH_VERSION`-pinned) release for `linux/amd64` or `linux/arm64` through the same shared installer as `allot`, verifies the download against `SHA256SUMS`, and skips the download when that version is already installed. `ALLOT_PUSH_DOWNLOAD_URL` (`.xz`, tarball or raw binary) overrides the release lookup and requires `ALLOT_PUSH_DOWNLOAD_SHA256`.

For backwards compatibility, when neither `ALLOT_PUSH_VERSION` nor `ALLOT_PUSH_DOWNLOAD_URL` is set and `ALLOT_PUSH_SOURCE_BIN` (default `/host-tools/allot-push`) exists, the binary is staged from that host seed instead; its version directory comes from `allot-push --version` (sanitized), falling back to `sha256-<12hex>`.

`allot-push` is **not** in the default `TOOLS_ENABLED`; opt in with `TOOLS_ENABLED=claude,agy,claude-agent-acp,voidable,sharkfin,allot-push`.

The runners invoke it through the `prompt_done` hook (`ADJUTANT_PROMPT_DONE_HOOK`); see `acp/README.md` / `native/README.md`.

## Result file

Each run writes `$ADJUTANT_TOOLS_DIR/tools-updater-result.json` for programs that show progress or offer a retry. The file is replaced atomically, so a reader never sees half a file. It is written when the run starts, when each tool starts and finishes, and when the run ends. With `UPDATE_INTERVAL`, each cycle starts a new file.

```json
{
  "schema": 1,
  "started_at": "2026-12-16T01:21:43Z",
  "finished_at": null,
  "tools": [
    {"name": "claude", "state": "installed", "version": "2.1.348", "reason": null,
     "started_at": "2026-12-16T01:21:43Z", "finished_at": "2026-12-16T01:22:00Z"},
    {"name": "agy", "state": "running", "version": null, "reason": null,
     "started_at": "2026-12-16T01:22:00Z", "finished_at": null},
    {"name": "sharkfin", "state": "skipped", "version": "0.69.1", "reason": "not selected in TOOLS_ENABLED",
     "started_at": null, "finished_at": "2026-12-16T01:21:43Z"}
  ]
}
```

`tools` lists the tools in `TOOLS_ENABLED` in that order, then the other tools this updater knows.

| `state` | Meaning |
|---|---|
| `pending` | Selected, not started yet |
| `running` | Being installed or updated now |
| `installed` | First install worked |
| `updated` | A different version is now installed |
| `unchanged` | The handler worked and the version is the same |
| `failed` | `reason` says why; an earlier version, if any, is still installed |
| `skipped` | Not selected in `TOOLS_ENABLED` |

- `version` is what is installed at that moment, also for `failed` and `skipped`; `null` means the tool is not installed. A tool that does not report a version has `sha256-<12hex>` or `unknown`.
- `reason` is a short fixed text for `failed` and `skipped`, otherwise `null`. It never contains URLs or program output; those are in the container log.
- These reasons are about the [company network](../docs/deployment.md#company-proxy-and-extra-certificates):

  | `reason` | Meaning |
  |---|---|
  | `the proxy settings are missing or not valid` | `ADJUTANT_PROXY_FILE` cannot be used. Every selected tool has this reason and the exit code is `2` |
  | `the extra certificates are missing or not valid` | The same for `ADJUTANT_EXTRA_CA_FILE` |
  | `the proxy could not be reached or refused the connection` | Wrong address or password, or the proxy blocks the host |
  | `a certificate is not trusted; the company's certificates may be missing` | Usually a proxy that inspects traffic, without a matching `ADJUTANT_EXTRA_CA_FILE` |

  The last two are recognized from what the programs print, so a tool can also fail there with its general reason.
- `finished_at` at the top is `null` until the run ends. If the container has stopped and it is still `null`, the run was interrupted.
- To retry one tool, run the updater again with only that tool in `TOOLS_ENABLED`.
- A run that waited too long for the lock (see below) does not touch this file, which belongs to the run that holds the lock; it only logs `another tools-updater run held <folder>/.updater.lock for more than <n>s` and exits with code `2`.

The exit code does not depend on this file: with `UPDATE_INTERVAL=0` it is the number of tools that failed, and `2` if the proxy or certificate file cannot be used or the lock was not free in time.

## One run per folder

Two updater runs never work on the same tools folder at once. Each cycle holds an exclusive lock (`flock`) on `$ADJUTANT_TOOLS_DIR/.updater.lock` from its first result to its last; with `UPDATE_INTERVAL`, the lock is released while the updater sleeps. A second run waits up to `TOOLS_LOCK_TIMEOUT` seconds (`0` = do not wait) for the lock, then fails without installing anything. With `UPDATE_INTERVAL`, a cycle that could not get the lock counts as a failed cycle (retried after the interval, or exit with `TOOLS_FAIL_ON_ERROR=1`). The lock is per folder: runs on different folders do not wait for each other. Handlers do not inherit the lock, so a process they leave running does not keep it.

A handler sets the reason by writing one line to the file named in `$TOOLS_REASON_FILE` before a step that can fail. Without it, the reason is the handler's exit code.

## Old versions

By default every version stays in `<tool>/versions/`. With `TOOLS_KEEP_VERSIONS=<n>` (`n > 0`), each time a tool's handler finishes without an error, the updater deletes the oldest entries of that tool's `versions/` until `n` are left. It always keeps:

1. the version that `<tool>/current` points to;
2. when `n >= 2`, the version that was current before this run (the one to go back to);
3. a version that a handler staged in this run without making it current (`AGY_STAGE_ONLY`, `CLAUDE_STAGE_ONLY`, `CLAUDE_AGENT_ACP_STAGE_ONLY`), whatever `n` is;
4. for `claude-agent-acp`, every version paired with a staged Claude Code version (`versions/<ver>/claude-agent-acp`);
5. then the most recently installed others (by the modification time of their folder, not by version number).

This applies to every tool with the `<tool>/current -> versions/<ver>` layout (`agy`, `claude-agent-acp`, `copilot`, `grok`, `voidable`, `sharkfin`, `hive`, `flow`, `combine`, `starport`, `scope-browser`, `nexus`, `allot`, `allot-push`), and to Claude Code's `<TOOLS_DIR>/versions/` once `bin/claude` points into it (current: the version of `bin/claude`). The updater does not know which versions Hive profiles pin: keep `n` large enough for them, or a pinned agent falls back to the default after its version is pruned. A self-updating `claude` (in `<TOOLS_DIR>/claude`) manages its own versions and is never pruned; nor is a tool whose `current` link is missing or does not point into `versions/`. Entries starting with `.` are left alone. Pruning happens under the [lock](#one-run-per-folder); a version that cannot be deleted only causes a warning in the log. A program already running from a deleted version keeps the files it has open, but can fail when it loads more (such as `claude-agent-acp`'s Node.js modules), and `TOOLS_KEEP_VERSIONS=1` leaves nothing to roll back to; prefer `2` or more. A value that is not a whole number stops the updater with exit code `2` before anything runs.

## Usage

### User and rootless Podman

Since `v0.15.0` the image runs as the numeric non-root user `USER 1000:1000` (Nexus only accepts a numeric `UID:GID` from the image config). The tools folder must be writable by that user.

Under rootless Podman, UID 1000 in the container maps to a subordinate UID on the host, not to the host user who owns the folder, so the updater cannot write to it (or change its mode). Run the container as the container's root, which rootless Podman maps to the host user, or keep the host user's UID inside the container:

```bash
podman run --rm --user 0:0 \
  -v /srv/workfort-tools:/opt/workfort/tools:rw \
  -e TOOLS_ENABLED=claude,claude-agent-acp,agy \
  ghcr.io/work-fort/adjutant-tools-updater:latest

# or: podman run --rm --userns=keep-id ...
```

Alternatively, make the folder writable by the mapped UID 1000 (for example `podman unshare chown 1000:1000 /srv/workfort-tools`). With Docker or rootful Podman, the folder must be writable by UID 1000 on the host (`chown 1000:1000`), or pass `--user` with the folder owner's UID:GID.

### Examples

First install of only the tools you pick, straight from the vendors, into an empty folder that user 1000 can write to:

```bash
docker run --rm \
  -v /srv/workfort-tools:/opt/workfort/tools:rw \
  -e TOOLS_ENABLED=claude,claude-agent-acp,agy \
  ghcr.io/work-fort/adjutant-tools-updater:latest
```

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
