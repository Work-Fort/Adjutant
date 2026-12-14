<!-- SPDX-License-Identifier: Apache-2.0 -->

# Fedora 45 Base Image & Standardized CLI Toolset (`v0.7.0`)

**Date:** 2026-12-12
**Scope:** `openai/` (`adjutant-openai`), `acp/` (`adjutant-acp`), `tools-updater/` (`adjutant-tools-updater`), `acp-media/` (`adjutant-acp-media`, non-root user section)
**Depends on:** `registry.fedoraproject.org/fedora-minimal:45`, `sharkfin:v0.43.1`, `hive:v0.11.3`, `combine:v0.1.1`

## Rationale

`v0.6.x` used `debian:bookworm-slim` (`openai/`) and `node:22-bookworm-slim` (`acp/`, `tools-updater/`). Migrating all three images to `registry.fedoraproject.org/fedora-minimal:45` (`linux/amd64` + `linux/arm64`) unifies the base OS around Fedora 45 glibc, recent userland versions (`bash` 5.3, `git` 2.56, `curl` 8.21, Node.js `v22.23.x`), and native RPM packaging for the entire standardized Bash-first CLI toolset.

## Packaging Choices (Fedora 45 Verified)

1. **Native RPMs via `microdnf install --nodocs --setopt=install_weak_deps=0`:**
   - Already present in `fedora-minimal:45`: `bash`, `coreutils`, `findutils`, `grep`, `sed`, `gawk`, `curl`, `ca-certificates`.
   - Installed explicitly across `openai/` and `acp/`: `diffutils`, `fd-find` (provides `/usr/bin/fd` directly — no `fdfind` alias needed), `git`, `git-lfs`, `gzip`, `iproute` (`ip`), `jq`, `lsof`, `openssh-clients`, `patch`, `procps-ng` (`ps`), `ripgrep` (`rg`), `tar`, `unzip`, `which`, `xz`, `yq` (ships native `mikefarah/yq` Go v4 binary cleanly as a Fedora RPM), and `zstd`.
   - Installed additionally in `acp/` and `tools-updater/`: `nodejs` + `nodejs-npm` (Fedora 45 resolves both to Node `v22.23.x` / npm `10.9.x` cleanly).
   - Installed additionally in `tools-updater/`: `bash`, `ca-certificates`, `coreutils`, `curl`, `findutils`, `gzip`, `jq`, `nodejs`, `nodejs-npm`, `tar`, `xz`.
2. **WorkFort CLI Binaries (`openai/` and `acp/`):**
   - `/usr/local/bin/sharkfin` from `ghcr.io/work-fort/sharkfin:v0.43.1`
   - `/usr/local/bin/hive` from `ghcr.io/work-fort/hive:v0.11.3`
   - `/usr/local/bin/combine` from `ghcr.io/work-fort/combine:v0.1.1`
   - `/usr/local/bin/mise` via `mise.run`
3. **TLS CA Bundle Compatibility:**
   - Fedora 45 ships `/etc/ssl/certs/ca-certificates.crt` symlinked to `/etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem`. Dockerfiles also guard `[ -e /etc/ssl/certs/ca-certificates.crt ] || ln -s /etc/pki/tls/certs/ca-bundle.crt /etc/ssl/certs/ca-certificates.crt` so `SSL_CERT_FILE`, `HIVE_CA_CERT`, `SHARKFIN_CA_CERT`, and container CA bind-mounts work unchanged.
4. **Non-root runtime user (`USER 1000:1000`, added 2026-12-14):**
   - All four images (`acp/`, `acp-media/`, `openai/`, `tools-updater/`) end with a numeric `USER 1000:1000` and set `HOME=/home/agent`. `fedora-minimal:45` has no `shadow-utils` (`useradd`/`groupadd`), so the Dockerfiles append `agent:x:1000:` to `/etc/group` and `agent:x:1000:1000:Adjutant agent:/home/agent:/bin/bash` to `/etc/passwd` idempotently, failing the build if UID or GID `1000` is already in use.
   - The user must be numeric because Nexus `parseNumericUser` reads the image config without mounting the rootfs and rejects names; a bare `USER 1000` would leave the GID at `0`.
   - `PATH` uses `/home/agent/.local/share/mise/shims` instead of `/root/...`. `/home/agent`, `/state`, and `/workspace` (and `/opt/workfort/tools` in `tools-updater/`) are owned `1000:1000`; `/etc/adjutant` and `/usr/local/bin/*` stay root-owned and world-readable.
   - Derived images switch to `USER 0` around `microdnf` or `/usr/local` installs and restore `USER 1000:1000` at the end. See [deployment.md](deployment.md#non-root-runtime-user-user-10001000) for migrating existing VMs.
