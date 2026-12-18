#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
set -euo pipefail

# Installs or updates the allot CLI from the latest (or pinned) GitHub
# release of KazW/allot into <TOOLS_DIR>/allot/versions/<ver>/allot
# and atomically swaps <TOOLS_DIR>/allot/current and <TOOLS_DIR>/bin/allot
# so running containers never hit ETXTBSY or broken symlinks. The release
# xz-compressed binary allot-linux-<arch>.xz is verified against the release's
# SHA256SUMS; installation is refused when verification fails.
umask 0022

# shellcheck source-path=SCRIPTDIR source=../lib/github-release.sh
. "$(dirname "$(readlink -f "${BASH_SOURCE[0]}")")/../lib/github-release.sh"

TOOL=allot
TU_PREFIX=ALLOT
TU_REPO=KazW/allot
TU_CHECKSUMS=SHA256SUMS
tu_asset_name() { printf '%s' "${TOOL}-linux-$1.xz"; }

tu_github_release_install "$@"
