#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
set -euo pipefail

# Installs or updates the Qt-free allot-push binary (KazW/allot Slice 5,
# docs/fleet-rollup.md) into <TOOLS_DIR>/allot-push/versions/<ver>/allot-push
# and atomically swaps <TOOLS_DIR>/allot-push/current and
# <TOOLS_DIR>/bin/allot-push so running containers never hit ETXTBSY or broken
# symlinks. Opt-in: not part of the default TOOLS_ENABLED until Slice 5 ships a
# release artifact.
umask 0022

# shellcheck source-path=SCRIPTDIR source=../lib/perms.sh
. "$(dirname "$(readlink -f "${BASH_SOURCE[0]}")")/../lib/perms.sh"

TOOLS_DIR="${1:-${ADJUTANT_TOOLS_DIR:-/opt/workfort/tools}}"
BIN_DIR="${TOOLS_DIR}/bin"
AP_DIR="${TOOLS_DIR}/allot-push"
VERSIONS_DIR="${AP_DIR}/versions"
SOURCE_BIN="${ALLOT_PUSH_SOURCE_BIN:-/host-tools/allot-push}"

# The result file shows this text as the reason when the next step fails. Keep
# it fixed text: no URLs, paths from the environment or program output.
step() {
  [ -z "${TOOLS_REASON_FILE:-}" ] || printf '%s\n' "$1" > "${TOOLS_REASON_FILE}" || true
}

step "could not write to the tools folder"
mkdir -p "${TOOLS_DIR}" "${BIN_DIR}" "${AP_DIR}" "${VERSIONS_DIR}"
tu_ensure_dirs "${TOOLS_DIR}" "${BIN_DIR}" "${AP_DIR}" "${VERSIONS_DIR}"

stage_dir=$(mktemp -d "${AP_DIR}/.stage.XXXXXX")
cleanup() {
  rm -rf "${stage_dir}"
}
trap cleanup EXIT

staged_bin="${stage_dir}/allot-push"

extract_from_archive() {
  local flags="$1" archive="$2" extracted
  mkdir -p "${stage_dir}/extract"
  tar "${flags}" "${archive}" -C "${stage_dir}/extract"
  extracted=$(find "${stage_dir}/extract" -type f -name allot-push | head -n1 || true)
  if [ -z "${extracted}" ]; then
    echo "tools-updater[allot-push]: no 'allot-push' binary found in archive" >&2
    exit 1
  fi
  cp -f "${extracted}" "${staged_bin}"
}

if [ -n "${ALLOT_PUSH_DOWNLOAD_URL:-}" ]; then
  echo "tools-updater[allot-push]: downloading ${ALLOT_PUSH_DOWNLOAD_URL}" >&2
  dl_file="${stage_dir}/artifact"
  step "could not download allot-push"
  curl -fsSL "${ALLOT_PUSH_DOWNLOAD_URL}" -o "${dl_file}"

  if [ -n "${ALLOT_PUSH_DOWNLOAD_SHA256:-}" ]; then
    step "the checksum of the download does not match"
    if ! printf '%s  %s\n' "${ALLOT_PUSH_DOWNLOAD_SHA256}" "${dl_file}" | sha256sum -c - >/dev/null 2>&1; then
      echo "tools-updater[allot-push]: SHA-256 mismatch for downloaded artifact" >&2
      exit 1
    fi
  fi

  step "could not unpack the allot-push download"
  case "${ALLOT_PUSH_DOWNLOAD_URL}" in
    *.tar.gz|*.tgz) extract_from_archive -xzf "${dl_file}" ;;
    *.tar.xz)       extract_from_archive -xJf "${dl_file}" ;;
    *)              cp -f "${dl_file}" "${staged_bin}" ;;
  esac
elif [ -f "${SOURCE_BIN}" ]; then
  echo "tools-updater[allot-push]: seeding from ${SOURCE_BIN}" >&2
  step "could not copy allot-push from the host"
  cp -f "${SOURCE_BIN}" "${staged_bin}"
elif [ -x "${AP_DIR}/current/allot-push" ]; then
  echo "tools-updater[allot-push]: no new source; keeping ${AP_DIR}/current/allot-push" >&2
  exit 0
else
  step "no source to install allot-push from"
  echo "tools-updater[allot-push]: no ALLOT_PUSH_DOWNLOAD_URL, no ${SOURCE_BIN}, and no existing ${AP_DIR}/current/allot-push" >&2
  exit 1
fi

chmod 0755 "${staged_bin}"

raw_ver=$(timeout "${TU_VERSION_PROBE_TIMEOUT:-10s}" "${staged_bin}" --version 2>/dev/null </dev/null | head -n1 | awk '{for(i=1;i<=NF;i++){v=$i; sub(/^v/,"",v); if(v ~ /^[0-9]/){print v; exit}}}' || true)
ver=$(printf '%s' "${raw_ver}" | tr -cd 'A-Za-z0-9._-')
if [ -z "${ver}" ]; then
  ver="sha256-$(sha256sum "${staged_bin}" | awk '{print substr($1,1,12)}')"
fi

step "could not write the new version to the tools folder"
dest_dir="${VERSIONS_DIR}/${ver}"
mkdir -p "${dest_dir}"
tu_ensure_dirs "${dest_dir}"

tmp_dest=$(mktemp "${dest_dir}/.allot-push.XXXXXX")
cp -f "${staged_bin}" "${tmp_dest}"
chmod 0755 "${tmp_dest}"
mv -Tf "${tmp_dest}" "${dest_dir}/allot-push"

tmp_current=$(mktemp "${AP_DIR}/.current.XXXXXX")
ln -sfn "versions/${ver}" "${tmp_current}"
mv -Tf "${tmp_current}" "${AP_DIR}/current"

tmp_bin=$(mktemp "${BIN_DIR}/.allot-push.XXXXXX")
ln -sfn "../allot-push/current/allot-push" "${tmp_bin}"
mv -Tf "${tmp_bin}" "${BIN_DIR}/allot-push"

echo "tools-updater[allot-push]: ready at ${BIN_DIR}/allot-push -> versions/${ver}/allot-push"  >&2
