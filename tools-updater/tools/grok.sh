#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
set -euo pipefail

# Installs the Grok Build CLI (xAI's own npm package for this processor; never
# bundled in an Adjutant image) into <TOOLS_DIR>/grok/versions/<ver>/grok and
# atomically swaps <TOOLS_DIR>/grok/current and <TOOLS_DIR>/bin/grok, so running
# containers never hit ETXTBSY or broken symlinks.
#
# The version is pinned here with the SHA-256 of each package. Another version
# needs its checksum too; there is no "latest". A download that does not match is
# refused, and any failure keeps the installed version.
# Opt-in: not in the default TOOLS_ENABLED.
umask 0022

# shellcheck source-path=SCRIPTDIR source=../lib/perms.sh
. "$(dirname "$(readlink -f "${BASH_SOURCE[0]}")")/../lib/perms.sh"

PINNED_VERSION=1.0.122
PINNED_SHA256_AMD64=56249b3fdb0e9b197ea609b9f09d9bc1c22648619962662091b1eca554d0cf09
PINNED_SHA256_ARM64=e4bcb025d7c8231737aa2263b3017f7ee817ccea9aee8bfa96143faa3e91f381

TOOLS_DIR="${1:-${ADJUTANT_TOOLS_DIR:-/opt/workfort/tools}}"
TOOL_DIR="${TOOLS_DIR}/grok"
VERSIONS_DIR="${TOOL_DIR}/versions"
BIN_DIR="${TOOLS_DIR}/bin"
REGISTRY_URL="${GROK_REGISTRY_URL:-https://registry.npmjs.org}"

log() { echo "tools-updater[grok]: $*" >&2; }

# The result file shows this text as the reason when the next step fails. Keep
# it fixed text: no URLs, paths from the environment or program output.
step() {
  [ -z "${TOOLS_REASON_FILE:-}" ] || printf '%s\n' "$1" > "${TOOLS_REASON_FILE}" || true
}

step "this processor architecture is not supported"
host_arch=$(uname -m)
arch="${GROK_ARCH:-${host_arch}}"
case "${arch}" in
  x86_64 | amd64) arch=amd64 npm_arch=x64 sha="${PINNED_SHA256_AMD64}" ;;
  aarch64 | arm64) arch=arm64 npm_arch=arm64 sha="${PINNED_SHA256_ARM64}" ;;
  *)
    log "unsupported architecture '${arch}' (expected amd64 or arm64)"
    exit 1
    ;;
esac

# The version becomes a folder name and a part of the URL.
step "the version number is not valid"
ver="${GROK_VERSION:-${PINNED_VERSION}}"
ver="${ver#v}"
if ! [[ "${ver}" =~ ^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.]+)?$ ]]; then
  log "invalid version '${ver}' (expected an exact version such as ${PINNED_VERSION})"
  exit 1
fi
step "GROK_VERSION is set without a valid GROK_SHA256"
if [ -n "${GROK_SHA256:-}" ]; then
  sha="${GROK_SHA256,,}"
elif [ "${ver}" != "${PINNED_VERSION}" ]; then
  log "version ${ver} needs GROK_SHA256, the SHA-256 of its ${arch} package; refusing unverified install"
  exit 1
fi
if ! [[ "${sha}" =~ ^[0-9a-f]{64}$ ]]; then
  log "GROK_SHA256 is not a SHA-256 checksum"
  exit 1
fi

step "could not write to the tools folder"
mkdir -p "${TOOLS_DIR}" "${TOOL_DIR}" "${VERSIONS_DIR}" "${BIN_DIR}"
tu_ensure_dirs "${TOOLS_DIR}" "${TOOL_DIR}" "${VERSIONS_DIR}" "${BIN_DIR}"

stage_dir=$(mktemp -d "${TOOL_DIR}/.stage.XXXXXX")
trap 'rm -rf "${stage_dir}"' EXIT

dest_dir="${VERSIONS_DIR}/${ver}"
if [ -x "${dest_dir}/grok" ] && [ "$(cat "${dest_dir}/package.sha256" 2>/dev/null)" = "${sha}" ]; then
  log "${ver} is already installed"
else
  name="grok-linux-${npm_arch}"
  url="${REGISTRY_URL%/}/@xai-official/${name}/-/${name}-${ver}.tgz"
  log "downloading ${url}"
  step "could not download the Grok Build CLI"
  curl -fsSL "${url}" -o "${stage_dir}/package.tgz"

  step "the download does not match its checksum"
  got=$(sha256sum "${stage_dir}/package.tgz" | awk '{print $1}')
  if [ "${got}" != "${sha}" ]; then
    log "SHA-256 mismatch for ${name} ${ver}: expected ${sha}, got ${got}; keeping the installed version"
    exit 1
  fi

  step "the package has no usable grok program"
  mkdir "${stage_dir}/new"
  tar -xzf "${stage_dir}/package.tgz" -C "${stage_dir}" package/bin/grok.br
  node -e '
    const fs = require("node:fs"), zlib = require("node:zlib");
    require("node:stream").pipeline(
      fs.createReadStream(process.argv[1]), zlib.createBrotliDecompress(), fs.createWriteStream(process.argv[2]),
      (err) => { if (err) { console.error(err.message); process.exitCode = 1; } });
  ' "${stage_dir}/package/bin/grok.br" "${stage_dir}/new/grok"
  chmod 0755 "${stage_dir}/new" "${stage_dir}/new/grok"
  case "${arch}:${host_arch}" in
    amd64:x86_64 | arm64:aarch64 | arm64:arm64)
      # In an empty home, so that it reads and writes nothing of the user's.
      mkdir "${stage_dir}/home"
      reported=$(HOME="${stage_dir}/home" GROK_HOME="${stage_dir}/home/.grok" GROK_DISABLE_AUTOUPDATER=1 \
        timeout "${TU_VERSION_PROBE_TIMEOUT:-10s}" "${stage_dir}/new/grok" --version 2>/dev/null </dev/null || true)
      if ! grep -qwF -- "${ver}" <<<"${reported}"; then
        log "the staged program does not report version ${ver}; keeping the installed version"
        exit 1
      fi
      ;;
    *) log "not running the staged ${arch} program on ${host_arch}" ;;
  esac
  printf '%s\n' "${sha}" > "${stage_dir}/new/package.sha256"
  chmod 0644 "${stage_dir}/new/package.sha256"

  step "could not write the new version to the tools folder"
  if [ -e "${dest_dir}" ]; then
    mv "${dest_dir}" "${stage_dir}/old"
  fi
  if ! mv -T "${stage_dir}/new" "${dest_dir}"; then
    [ ! -e "${stage_dir}/old" ] || mv -T "${stage_dir}/old" "${dest_dir}"
    exit 1
  fi
fi

step "could not write the new version to the tools folder"
ln -s "versions/${ver}" "${stage_dir}/current"
mv -Tf "${stage_dir}/current" "${TOOL_DIR}/current"
tmp_bin=$(mktemp -u "${BIN_DIR}/.grok.XXXXXX")
ln -s "../grok/current/grok" "${tmp_bin}"
mv -Tf "${tmp_bin}" "${BIN_DIR}/grok"

log "ready at ${BIN_DIR}/grok -> versions/${ver}"
