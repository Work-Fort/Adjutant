#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
set -euo pipefail

# Installs or updates the agy ACP binary into <TOOLS_DIR>/agy/versions/<ver>/agy
# and atomically swaps <TOOLS_DIR>/agy/current and <TOOLS_DIR>/bin/agy so
# running containers never hit ETXTBSY or broken symlinks.
umask 0022

TOOLS_DIR="${1:-${ADJUTANT_TOOLS_DIR:-/opt/workfort/tools}}"
BIN_DIR="${TOOLS_DIR}/bin"
AGY_DIR="${TOOLS_DIR}/agy"
VERSIONS_DIR="${AGY_DIR}/versions"
SOURCE_BIN="${AGY_SOURCE_BIN:-/host-tools/agy}"
SELF_UPDATE="${AGY_SELF_UPDATE:-auto}"

mkdir -p "${TOOLS_DIR}" "${BIN_DIR}" "${AGY_DIR}" "${VERSIONS_DIR}"
chmod 0755 "${TOOLS_DIR}" "${BIN_DIR}" "${AGY_DIR}" "${VERSIONS_DIR}"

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
  curl -fsSL "${AGY_DOWNLOAD_URL}" -o "${dl_file}"

  if [ -n "${AGY_DOWNLOAD_SHA256:-}" ]; then
    printf '%s  %s\n' "${AGY_DOWNLOAD_SHA256}" "${dl_file}" | sha256sum -c - >/dev/null
  fi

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
  cp -f "${SOURCE_BIN}" "${staged_bin}"
  seeded=1
elif [ -x "${AGY_DIR}/current/agy" ]; then
  echo "tools-updater[agy]: staging existing ${AGY_DIR}/current/agy for update" >&2
  cp -f "${AGY_DIR}/current/agy" "${staged_bin}"
else
  echo "tools-updater[agy]: no AGY_DOWNLOAD_URL, no ${SOURCE_BIN}, and no existing ${AGY_DIR}/current/agy" >&2
  exit 1
fi

chmod 0755 "${staged_bin}"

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
    echo "tools-updater[agy]: invalid AGY_SELF_UPDATE='${SELF_UPDATE}' (expected auto|0|1)" >&2
    exit 2
    ;;
esac

raw_ver=$("${staged_bin}" --version 2>/dev/null | head -n1 | awk '{for(i=1;i<=NF;i++) if($i ~ /^[0-9]/){print $i; exit}}' || true)
ver=$(printf '%s' "${raw_ver}" | tr -cd 'A-Za-z0-9._-')
if [ -z "${ver}" ]; then
  ver="sha256-$(sha256sum "${staged_bin}" | awk '{print substr($1,1,12)}')"
fi

dest_dir="${VERSIONS_DIR}/${ver}"
mkdir -p "${dest_dir}"
chmod 0755 "${dest_dir}"

tmp_dest=$(mktemp "${dest_dir}/.agy.XXXXXX")
cp -f "${staged_bin}" "${tmp_dest}"
chmod 0755 "${tmp_dest}"
mv -Tf "${tmp_dest}" "${dest_dir}/agy"

tmp_current=$(mktemp "${AGY_DIR}/.current.XXXXXX")
ln -sfn "versions/${ver}" "${tmp_current}"
mv -Tf "${tmp_current}" "${AGY_DIR}/current"

tmp_bin=$(mktemp "${BIN_DIR}/.agy.XXXXXX")
ln -sfn "../agy/current/agy" "${tmp_bin}"
mv -Tf "${tmp_bin}" "${BIN_DIR}/agy"

echo "tools-updater[agy]: ready at ${BIN_DIR}/agy -> versions/${ver}/agy" >&2
