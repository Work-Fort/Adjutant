#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
set -euo pipefail

# Installs or updates the nexus CLI from the latest (or pinned) GitHub
# release of work-fort/nexus into <TOOLS_DIR>/nexus/versions/<ver>/nexus
# and atomically swaps <TOOLS_DIR>/nexus/current and <TOOLS_DIR>/bin/nexus
# so running containers never hit ETXTBSY or broken symlinks. The release
# tarball nexus-linux-<arch>.tar.xz is verified against the release's
# SHA256SUMS; installation is refused when verification fails. Only the nexus
# binary is installed from the tarball (the nexus-* helpers are not).
umask 0022

# shellcheck source-path=SCRIPTDIR source=../lib/github-release.sh
. "$(dirname "$(readlink -f "${BASH_SOURCE[0]}")")/../lib/github-release.sh"

TOOL=nexus
TU_PREFIX=NEXUS
TU_REPO=work-fort/nexus
TU_CHECKSUMS=SHA256SUMS
tu_asset_name() { printf '%s' "${TOOL}-linux-$1.tar.xz"; }

tu_github_release_install "$@"
