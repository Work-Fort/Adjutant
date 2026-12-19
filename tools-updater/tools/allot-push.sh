#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
set -euo pipefail

# Installs or updates the Qt-free allot-push binary (KazW/allot Slice 5,
# docs/fleet-rollup.md) into <TOOLS_DIR>/allot-push/versions/<ver>/allot-push
# and atomically swaps <TOOLS_DIR>/allot-push/current and
# <TOOLS_DIR>/bin/allot-push so running containers never hit ETXTBSY or broken
# symlinks. KazW/allot publishes allot-push-linux-<arch>.xz with SHA256SUMS on
# its GitHub releases (since v0.28.1); the download is verified against
# SHA256SUMS (or ALLOT_PUSH_DOWNLOAD_SHA256) and refused when verification
# fails. Opt-in: not part of the default TOOLS_ENABLED.
#
# Host-seed mode (backwards compatible): when neither ALLOT_PUSH_DOWNLOAD_URL
# nor ALLOT_PUSH_VERSION is set and ${ALLOT_PUSH_SOURCE_BIN:-/host-tools/allot-push}
# exists, the binary is staged from that file instead of GitHub.
umask 0022

# shellcheck source-path=SCRIPTDIR source=../lib/github-release.sh
. "$(dirname "$(readlink -f "${BASH_SOURCE[0]}")")/../lib/github-release.sh"

TOOL=allot-push
TU_PREFIX=ALLOT_PUSH
TU_REPO=KazW/allot
TU_CHECKSUMS=SHA256SUMS
tu_asset_name() { printf '%s' "${TOOL}-linux-$1.xz"; }

# Stages <TOOLS_DIR>/allot-push from the host-provided binary $2.
seed_from_host() {
  local source_bin="$2"
  TOOLS_DIR="${1:-${ADJUTANT_TOOLS_DIR:-/opt/workfort/tools}}"
  BIN_DIR="${TOOLS_DIR}/bin"
  TOOL_DIR="${TOOLS_DIR}/${TOOL}"
  VERSIONS_DIR="${TOOL_DIR}/versions"

  step "could not write to the tools folder"
  mkdir -p "${TOOLS_DIR}" "${BIN_DIR}" "${TOOL_DIR}" "${VERSIONS_DIR}"
  tu_ensure_dirs "${TOOLS_DIR}" "${BIN_DIR}" "${TOOL_DIR}" "${VERSIONS_DIR}"

  stage_dir=$(mktemp -d "${TOOL_DIR}/.stage.XXXXXX")
  # stage_dir is global so the EXIT trap still sees it.
  trap 'rm -rf "${stage_dir}"' EXIT

  local staged_bin="${stage_dir}/${TOOL}"
  log "seeding from ${source_bin}"
  step "could not copy allot-push from the host"
  cp -f "${source_bin}" "${staged_bin}"
  chmod 0755 "${staged_bin}"

  local raw_ver ver
  # Bounded: a hung binary must not block the update cycle.
  raw_ver=$(timeout "${TU_VERSION_PROBE_TIMEOUT}" "${staged_bin}" --version 2>/dev/null </dev/null | head -n1 | awk '{for(i=1;i<=NF;i++){v=$i; sub(/^v/,"",v); if(v ~ /^[0-9]/){print v; exit}}}' || true)
  ver=$(printf '%s' "${raw_ver}" | tr -cd 'A-Za-z0-9._-')
  if ! tu_valid_version "${ver}"; then
    ver="sha256-$(sha256sum "${staged_bin}" | awk '{print substr($1,1,12)}')"
  fi

  step "could not write the new version to the tools folder"
  local dest_dir="${VERSIONS_DIR}/${ver}" tmp_dest tmp_current tmp_bin
  mkdir -p "${dest_dir}"
  tu_ensure_dirs "${dest_dir}"

  tmp_dest=$(mktemp "${dest_dir}/.${TOOL}.XXXXXX")
  cp -f "${staged_bin}" "${tmp_dest}"
  chmod 0755 "${tmp_dest}"
  mv -Tf "${tmp_dest}" "${dest_dir}/${TOOL}"

  tmp_current=$(mktemp "${TOOL_DIR}/.current.XXXXXX")
  ln -sfn "versions/${ver}" "${tmp_current}"
  mv -Tf "${tmp_current}" "${TOOL_DIR}/current"

  tmp_bin=$(mktemp "${BIN_DIR}/.${TOOL}.XXXXXX")
  ln -sfn "../${TOOL}/current/${TOOL}" "${tmp_bin}"
  mv -Tf "${tmp_bin}" "${BIN_DIR}/${TOOL}"

  log "ready at ${BIN_DIR}/${TOOL} -> versions/${ver}/${TOOL}"
}

SOURCE_BIN="${ALLOT_PUSH_SOURCE_BIN:-/host-tools/allot-push}"
if [ -z "${ALLOT_PUSH_DOWNLOAD_URL:-}" ] && [ -z "${ALLOT_PUSH_VERSION:-}" ] && [ -f "${SOURCE_BIN}" ]; then
  seed_from_host "${1:-}" "${SOURCE_BIN}"
else
  tu_github_release_install "$@"
fi
