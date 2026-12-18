#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
set -euo pipefail

# Installs or updates the combine CLI from the latest (or pinned) GitHub
# release of work-fort/combine into <TOOLS_DIR>/combine/versions/<ver>/combine
# and atomically swaps <TOOLS_DIR>/combine/current and <TOOLS_DIR>/bin/combine
# so running containers never hit ETXTBSY or broken symlinks. The release
# xz-compressed binary combine-linux-<arch>.xz is verified against the release's
# SHA256SUMS; installation is refused when verification fails.
umask 0022

# shellcheck source-path=SCRIPTDIR source=../lib/github-release.sh
. "$(dirname "$(readlink -f "${BASH_SOURCE[0]}")")/../lib/github-release.sh"

TOOL=combine
TU_PREFIX=COMBINE
TU_REPO=work-fort/combine
TU_CHECKSUMS=SHA256SUMS
tu_asset_name() { printf '%s' "${TOOL}-linux-$1.xz"; }

tu_github_release_install "$@"
