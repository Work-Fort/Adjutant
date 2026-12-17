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

# shellcheck source-path=SCRIPTDIR source=../lib/perms.sh
. "$(dirname "$(readlink -f "${BASH_SOURCE[0]}")")/../lib/perms.sh"

TOOL=voidable
TOOLS_DIR="${1:-${ADJUTANT_TOOLS_DIR:-/opt/workfort/tools}}"
BIN_DIR="${TOOLS_DIR}/bin"
TOOL_DIR="${TOOLS_DIR}/${TOOL}"
VERSIONS_DIR="${TOOL_DIR}/versions"
RELEASES_URL="${VOIDABLE_RELEASES_URL:-https://github.com/VoidableUI/Voidable/releases}"
API_URL="${VOIDABLE_API_URL:-https://api.github.com/repos/VoidableUI/Voidable/releases/latest}"
CHECKSUMS_NAME="checksums.txt"
PIN_VERSION="${VOIDABLE_VERSION:-}"

log() { echo "tools-updater[${TOOL}]: $*" >&2; }

# The result file shows this text as the reason when the next step fails. Keep
# it fixed text: no URLs, paths from the environment or program output.
step() {
  [ -z "${TOOLS_REASON_FILE:-}" ] || printf '%s\n' "$1" > "${TOOLS_REASON_FILE}" || true
}

detect_arch() {
  local arch="${VOIDABLE_ARCH:-$(uname -m)}"
  case "${arch}" in
    x86_64|amd64) echo amd64 ;;
    aarch64|arm64) echo arm64 ;;
    *) log "unsupported architecture '${arch}' (expected amd64 or arm64)"; return 1 ;;
  esac
}

installed_version() {
  local link
  [ -x "${TOOL_DIR}/current/${TOOL}" ] || return 0
  link=$(readlink "${TOOL_DIR}/current" 2>/dev/null || true)
  printf '%s' "${link#versions/}"
}

step "could not write to the tools folder"
mkdir -p "${TOOLS_DIR}" "${BIN_DIR}" "${TOOL_DIR}" "${VERSIONS_DIR}"
tu_ensure_dirs "${TOOLS_DIR}" "${BIN_DIR}" "${TOOL_DIR}" "${VERSIONS_DIR}"

stage_dir=$(mktemp -d "${TOOL_DIR}/.stage.XXXXXX")
cleanup() {
  rm -rf "${stage_dir}"
}
trap cleanup EXIT

staged_bin="${stage_dir}/${TOOL}"
dl_file="${stage_dir}/artifact"
ver="${PIN_VERSION#v}"
current_ver=$(installed_version)

if [ -n "${VOIDABLE_DOWNLOAD_URL:-}" ]; then
  step "VOIDABLE_DOWNLOAD_URL is set without VOIDABLE_DOWNLOAD_SHA256"
  if [ -z "${VOIDABLE_DOWNLOAD_SHA256:-}" ]; then
    log "VOIDABLE_DOWNLOAD_URL requires VOIDABLE_DOWNLOAD_SHA256; refusing unverified install"
    exit 1
  fi
  if [ -n "${ver}" ] && [ "${ver}" = "${current_ver}" ]; then
    log "${ver} already installed; skipping"
    exit 0
  fi
  url="${VOIDABLE_DOWNLOAD_URL}"
  expected_sha="${VOIDABLE_DOWNLOAD_SHA256}"
  log "downloading ${url}"
  step "could not download voidable"
  curl -fsSL "${url}" -o "${dl_file}"
else
  step "this processor architecture is not supported"
  arch=$(detect_arch)
  step "could not find the latest voidable release"
  if [ -z "${ver}" ]; then
    tag=$(curl -fsSL -H 'Accept: application/vnd.github+json' "${API_URL}" | jq -r '.tag_name // empty')
    if [ -z "${tag}" ]; then
      log "could not resolve latest release from ${API_URL}"
      exit 1
    fi
    ver="${tag#v}"
  fi
  step "the version number is not valid"
  if ! [[ "${ver}" =~ ^[0-9][A-Za-z0-9._-]*$ ]]; then
    log "invalid version '${ver}'"
    exit 1
  fi
  if [ "${ver}" = "${current_ver}" ]; then
    log "${ver} already installed; skipping"
    exit 0
  fi

  asset="${TOOL}_linux_${arch}.tar.gz"
  base="${RELEASES_URL}/download/v${ver}"
  url="${base}/${asset}"
  log "downloading ${url}"
  step "could not download the voidable checksums"
  curl -fsSL "${base}/${CHECKSUMS_NAME}" -o "${stage_dir}/${CHECKSUMS_NAME}"
  expected_sha=$(awk -v a="${asset}" '$2 == a || $2 == "*" a {print $1; exit}' "${stage_dir}/${CHECKSUMS_NAME}")
  step "the voidable release has no checksum for this download"
  if [ -z "${expected_sha}" ]; then
    log "no ${asset} entry in ${CHECKSUMS_NAME}; refusing to install"
    exit 1
  fi
  step "could not download voidable"
  curl -fsSL "${url}" -o "${dl_file}"
fi

step "the checksum of the download does not match"
if ! printf '%s  %s\n' "${expected_sha}" "${dl_file}" | sha256sum -c - >/dev/null 2>&1; then
  log "SHA-256 mismatch for ${url}; refusing to install"
  exit 1
fi

step "could not unpack the voidable download"
case "${url}" in
  *.tar.gz|*.tgz|*.tar.xz)
    mkdir -p "${stage_dir}/extract"
    case "${url}" in
      *.tar.xz) tar -xJf "${dl_file}" -C "${stage_dir}/extract" ;;
      *)        tar -xzf "${dl_file}" -C "${stage_dir}/extract" ;;
    esac
    extracted=$(find "${stage_dir}/extract" -type f -name "${TOOL}" | head -n1 || true)
    if [ -z "${extracted}" ]; then
      log "no '${TOOL}' binary found in archive"
      exit 1
    fi
    cp -f "${extracted}" "${staged_bin}"
    ;;
  *.xz)
    xz -dc "${dl_file}" > "${staged_bin}"
    ;;
  *)
    cp -f "${dl_file}" "${staged_bin}"
    ;;
esac

chmod 0755 "${staged_bin}"

if [ -z "${ver}" ]; then
  raw_ver=$("${staged_bin}" --version 2>/dev/null | head -n1 | awk '{for(i=1;i<=NF;i++){v=$i; sub(/^v/,"",v); if(v ~ /^[0-9]/){print v; exit}}}' || true)
  ver=$(printf '%s' "${raw_ver}" | tr -cd 'A-Za-z0-9._-')
  if [ -z "${ver}" ]; then
    ver="sha256-$(sha256sum "${staged_bin}" | awk '{print substr($1,1,12)}')"
  fi
fi

step "could not write the new version to the tools folder"
dest_dir="${VERSIONS_DIR}/${ver}"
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
