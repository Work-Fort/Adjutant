#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
set -euo pipefail

# Installs or updates the voidable CLI from the latest (or pinned) GitHub
# release of VoidableUI/Voidable into <TOOLS_DIR>/voidable/versions/<ver>/voidable
# and atomically swaps <TOOLS_DIR>/voidable/current and <TOOLS_DIR>/bin/voidable
# so running containers never hit ETXTBSY or broken symlinks. The release
# archive voidable_linux_<arch>.tar.gz is verified against the release's
# checksums.txt; installation is refused when verification fails.
umask 0022

# shellcheck source-path=SCRIPTDIR source=../lib/github-release.sh
. "$(dirname "$(readlink -f "${BASH_SOURCE[0]}")")/../lib/github-release.sh"

TOOL=voidable
TU_PREFIX=VOIDABLE
TU_REPO=VoidableUI/Voidable
TU_CHECKSUMS=checksums.txt
tu_asset_name() { printf '%s' "${TOOL}_linux_$1.tar.gz"; }

tu_github_release_install "$@"
