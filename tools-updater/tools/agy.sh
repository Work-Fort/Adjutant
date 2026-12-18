#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
set -euo pipefail

# Installs or updates the agy ACP binary into <TOOLS_DIR>/agy/versions/<ver>/agy
# and atomically swaps <TOOLS_DIR>/agy/current and <TOOLS_DIR>/bin/agy so
# running containers never hit ETXTBSY or broken symlinks. The binary comes from
# the first of: AGY_DOWNLOAD_URL, AGY_SOURCE_BIN, the installed version (which
# then updates itself), Google's own installer.
#
# AGY_STAGE_ONLY=1 installs the new version into versions/<ver>/agy but leaves
# current and bin/agy alone, so it can be checked first. AGY_PROMOTE_VERSION=<ver>
# then points current and bin/agy at an already staged version (also an older
# one, to roll back) without downloading anything; it wins over AGY_STAGE_ONLY.
umask 0022

# shellcheck source-path=SCRIPTDIR source=../lib/perms.sh
. "$(dirname "$(readlink -f "${BASH_SOURCE[0]}")")/../lib/perms.sh"

TOOLS_DIR="${1:-${ADJUTANT_TOOLS_DIR:-/opt/workfort/tools}}"
BIN_DIR="${TOOLS_DIR}/bin"
AGY_DIR="${TOOLS_DIR}/agy"
VERSIONS_DIR="${AGY_DIR}/versions"
SOURCE_BIN="${AGY_SOURCE_BIN:-/host-tools/agy}"
SELF_UPDATE="${AGY_SELF_UPDATE:-auto}"
INSTALLER_URL="${AGY_INSTALLER_URL:-https://antigravity.google/cli/install.sh}"
STAGE_ONLY_RAW="${AGY_STAGE_ONLY:-0}"
PROMOTE_VERSION="${AGY_PROMOTE_VERSION:-}"

# The result file shows this text as the reason when the next step fails. Keep
# it fixed text: no URLs, paths from the environment or program output.
step() {
  [ -z "${TOOLS_REASON_FILE:-}" ] || printf '%s\n' "$1" > "${TOOLS_REASON_FILE}" || true
}

# Google's installer picks the build for this machine, checks its SHA-512 and
# then runs `agy install`, which edits shell profiles: give it a scratch HOME.
install_from_google() {
  local installer="${stage_dir}/install.sh" log="${stage_dir}/install.log"
  local scratch_home="${stage_dir}/home" out_dir="${stage_dir}/google"

  echo "tools-updater[agy]: installing with ${INSTALLER_URL}" >&2
  step "could not download Google's agy installer"
  curl -fsSL "${INSTALLER_URL}" -o "${installer}"

  step "Google's agy installer failed"
  mkdir -p "${scratch_home}" "${out_dir}"
  if ! HOME="${scratch_home}" bash "${installer}" --dir "${out_dir}" 2>&1 | tee "${log}" >&2; then
    if grep -qi 'checksum does not match' "${log}"; then
      step "the checksum of the download does not match"
    elif grep -qi 'unsupported architecture' "${log}"; then
      step "this processor architecture is not supported"
    elif grep -qiE 'could not connect|failed to download' "${log}"; then
      step "could not download agy from Google"
    fi
    return 1
  fi
  if [ ! -f "${out_dir}/agy" ]; then
    echo "tools-updater[agy]: Google's installer left no agy binary" >&2
    step "Google's agy installer left no agy program"
    return 1
  fi
  mv -f "${out_dir}/agy" "${staged_bin}"
}

case "${STAGE_ONLY_RAW}" in
  0|false|no) stage_only=0 ;;
  1|true|yes) stage_only=1 ;;
  *)
    step "AGY_STAGE_ONLY is not valid"
    echo "tools-updater[agy]: invalid AGY_STAGE_ONLY='${STAGE_ONLY_RAW}' (expected 0|1)" >&2
    exit 2
    ;;
esac

# Point <AGY_DIR>/current and <BIN_DIR>/agy at versions/<ver> atomically.
link_version() {
  local ver="$1" tmp_current tmp_bin
  tmp_current=$(mktemp "${AGY_DIR}/.current.XXXXXX")
  ln -sfn "versions/${ver}" "${tmp_current}"
  mv -Tf "${tmp_current}" "${AGY_DIR}/current"

  tmp_bin=$(mktemp "${BIN_DIR}/.agy.XXXXXX")
  ln -sfn "../agy/current/agy" "${tmp_bin}"
  mv -Tf "${tmp_bin}" "${BIN_DIR}/agy"
}

if [ -n "${PROMOTE_VERSION}" ]; then
  if [[ ! "${PROMOTE_VERSION}" =~ ^[A-Za-z0-9][A-Za-z0-9._-]*$ ]]; then
    step "AGY_PROMOTE_VERSION is not valid"
    echo "tools-updater[agy]: invalid AGY_PROMOTE_VERSION (expected a version such as 1.5.31)" >&2
    exit 2
  fi
  promote_bin="${VERSIONS_DIR}/${PROMOTE_VERSION}/agy"
  if [ ! -f "${promote_bin}" ] || [ ! -x "${promote_bin}" ]; then
    step "requested agy version is not staged"
    echo "tools-updater[agy]: ${promote_bin} is missing or not executable; stage it first" >&2
    exit 1
  fi
  step "could not write to the tools folder"
  mkdir -p "${TOOLS_DIR}" "${BIN_DIR}" "${AGY_DIR}"
  tu_ensure_dirs "${TOOLS_DIR}" "${BIN_DIR}" "${AGY_DIR}"
  link_version "${PROMOTE_VERSION}"
  echo "tools-updater[agy]: promoted ${BIN_DIR}/agy -> versions/${PROMOTE_VERSION}/agy" >&2
  exit 0
fi

step "could not write to the tools folder"
mkdir -p "${TOOLS_DIR}" "${BIN_DIR}" "${AGY_DIR}" "${VERSIONS_DIR}"
tu_ensure_dirs "${TOOLS_DIR}" "${BIN_DIR}" "${AGY_DIR}" "${VERSIONS_DIR}"

stage_dir=$(mktemp -d "${AGY_DIR}/.stage.XXXXXX")
cleanup() {
  rm -rf "${stage_dir}"
}
trap cleanup EXIT

staged_bin="${stage_dir}/agy"
seeded=0

if [ -n "${AGY_DOWNLOAD_URL:-}" ]; then
  echo "tools-updater[agy]: downloading ${AGY_DOWNLOAD_URL}" >&2
  dl_file="${stage_dir}/artifact"
  step "could not download agy"
  curl -fsSL "${AGY_DOWNLOAD_URL}" -o "${dl_file}"

  if [ -n "${AGY_DOWNLOAD_SHA256:-}" ]; then
    step "the checksum of the download does not match"
    printf '%s  %s\n' "${AGY_DOWNLOAD_SHA256}" "${dl_file}" | sha256sum -c - >/dev/null
  fi

  step "could not unpack the agy download"
  case "${AGY_DOWNLOAD_URL}" in
    *.tar.gz|*.tgz)
      mkdir -p "${stage_dir}/extract"
      tar -xzf "${dl_file}" -C "${stage_dir}/extract"
      extracted=$(find "${stage_dir}/extract" -type f -name agy | head -n1 || true)
      if [ -z "${extracted}" ]; then
        echo "tools-updater[agy]: no 'agy' binary found in archive" >&2
        exit 1
      fi
      cp -f "${extracted}" "${staged_bin}"
      ;;
    *.tar.xz)
      mkdir -p "${stage_dir}/extract"
      tar -xJf "${dl_file}" -C "${stage_dir}/extract"
      extracted=$(find "${stage_dir}/extract" -type f -name agy | head -n1 || true)
      if [ -z "${extracted}" ]; then
        echo "tools-updater[agy]: no 'agy' binary found in archive" >&2
        exit 1
      fi
      cp -f "${extracted}" "${staged_bin}"
      ;;
    *)
      cp -f "${dl_file}" "${staged_bin}"
      ;;
  esac
  seeded=1
elif [ -f "${SOURCE_BIN}" ]; then
  echo "tools-updater[agy]: seeding from ${SOURCE_BIN}" >&2
  step "could not copy agy from the host"
  cp -f "${SOURCE_BIN}" "${staged_bin}"
  seeded=1
elif [ -x "${AGY_DIR}/current/agy" ]; then
  echo "tools-updater[agy]: staging existing ${AGY_DIR}/current/agy for update" >&2
  cp -f "${AGY_DIR}/current/agy" "${staged_bin}"
else
  install_from_google
  seeded=1
fi

chmod 0755 "${staged_bin}"

step "agy could not update itself"
case "${SELF_UPDATE}" in
  0|false|no)
    ;;
  1|true|yes)
    echo "tools-updater[agy]: running staged 'agy update'" >&2
    "${staged_bin}" update
    chmod 0755 "${staged_bin}"
    ;;
  auto)
    echo "tools-updater[agy]: running staged 'agy update' (auto)" >&2
    if ! "${staged_bin}" update; then
      if [ "${seeded}" -eq 1 ]; then
        echo "tools-updater[agy]: warning: staged 'agy update' failed; keeping seeded copy" >&2
      else
        echo "tools-updater[agy]: staged 'agy update' failed without fallback seed" >&2
        exit 1
      fi
    fi
    chmod 0755 "${staged_bin}"
    ;;
  *)
    step "AGY_SELF_UPDATE is not valid"
    echo "tools-updater[agy]: invalid AGY_SELF_UPDATE='${SELF_UPDATE}' (expected auto|0|1)" >&2
    exit 2
    ;;
esac

step "could not write the new version to the tools folder"
raw_ver=$(timeout "${TU_VERSION_PROBE_TIMEOUT:-10s}" "${staged_bin}" --version 2>/dev/null </dev/null | head -n1 | awk '{for(i=1;i<=NF;i++) if($i ~ /^[0-9]/){print $i; exit}}' || true)
ver=$(printf '%s' "${raw_ver}" | tr -cd 'A-Za-z0-9._-')
if [ -z "${ver}" ]; then
  ver="sha256-$(sha256sum "${staged_bin}" | awk '{print substr($1,1,12)}')"
fi

dest_dir="${VERSIONS_DIR}/${ver}"
mkdir -p "${dest_dir}"
tu_ensure_dirs "${dest_dir}"

tmp_dest=$(mktemp "${dest_dir}/.agy.XXXXXX")
cp -f "${staged_bin}" "${tmp_dest}"
chmod 0755 "${tmp_dest}"
mv -Tf "${tmp_dest}" "${dest_dir}/agy"

if [ "${stage_only}" -eq 1 ]; then
  # Keep the staged version from being pruned in this same cycle.
  if [ -n "${TOOLS_PROTECT_VERSION_FILE:-}" ]; then
    printf '%s\n' "${ver}" > "${TOOLS_PROTECT_VERSION_FILE}" || true
  fi
  current_target=$(readlink "${AGY_DIR}/current" 2>/dev/null || true)
  echo "tools-updater[agy]: staged ${dest_dir}/agy (AGY_STAGE_ONLY); current unchanged -> ${current_target:-none}" >&2
  exit 0
fi

link_version "${ver}"

echo "tools-updater[agy]: ready at ${BIN_DIR}/agy -> versions/${ver}/agy" >&2
