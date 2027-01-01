#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
set -euo pipefail

# Installs or updates the scope-browser CLI from the latest (or pinned) GitHub
# release of Work-Fort/Scope into <TOOLS_DIR>/scope-browser/versions/<ver>/scope-browser
# and atomically swaps <TOOLS_DIR>/scope-browser/current and
# <TOOLS_DIR>/bin/scope-browser so running containers never hit ETXTBSY or broken
# symlinks. The release tarball scope-browser-linux-<arch>.tar.xz is verified
# against the release's SHA256SUMS; installation is refused when verification fails.
umask 0022

# shellcheck source-path=SCRIPTDIR source=../lib/github-release.sh
. "$(dirname "$(readlink -f "${BASH_SOURCE[0]}")")/../lib/github-release.sh"

TOOL=scope-browser
TU_PREFIX=SCOPE_BROWSER
TU_REPO=Work-Fort/Scope
TU_CHECKSUMS=SHA256SUMS
tu_asset_name() { printf '%s' "${TOOL}-linux-$1.tar.xz"; }

tu_github_release_install "$@"
