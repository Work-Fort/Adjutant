#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
set -euo pipefail

# Installs or updates the flow CLI from the latest (or pinned) GitHub
# release of work-fort/flow into <TOOLS_DIR>/flow/versions/<ver>/flow
# and atomically swaps <TOOLS_DIR>/flow/current and <TOOLS_DIR>/bin/flow
# so running containers never hit ETXTBSY or broken symlinks. The release
# xz-compressed binary flow-linux-<arch>.xz is verified against the release's
# SHA256SUMS; installation is refused when verification fails.
umask 0022

# shellcheck source-path=SCRIPTDIR source=../lib/github-release.sh
. "$(dirname "$(readlink -f "${BASH_SOURCE[0]}")")/../lib/github-release.sh"

TOOL=flow
TU_PREFIX=FLOW
TU_REPO=work-fort/flow
TU_CHECKSUMS=SHA256SUMS
tu_asset_name() { printf '%s' "${TOOL}-linux-$1.xz"; }

tu_github_release_install "$@"
