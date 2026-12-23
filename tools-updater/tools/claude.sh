#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
set -euo pipefail

# Installs or updates Claude Code into <TOOLS_DIR>/claude and exposes an
# atomic symlink at <TOOLS_DIR>/bin/claude.
#
# Canary rollouts (see README.md, "Canarying a Claude Code version"):
# CLAUDE_VERSION=<ver> (or latest/stable) and CLAUDE_STAGE_ONLY=1 install the
# exact version into <TOOLS_DIR>/versions/<ver>/claude, from the vendor's
# release files and only when the download matches the SHA-256 in the
# vendor's manifest for this platform (anything else is refused and
# reported). With CLAUDE_STAGE_ONLY=1, bin/claude stays where it is: agents
# whose Hive profile pins settings.claude_code_version=<ver> run the staged
# version, everyone else the default. Without it, a pinned version also
# becomes the default. CLAUDE_PROMOTE_VERSION=<ver> points bin/claude (and,
# when claude-agent-acp was staged with that version, bin/claude-agent-acp)
# at an already staged version without downloading anything; it wins over
# the other two and also rolls back. With none of them set, the installed
# Claude Code updates itself as before.
umask 0022

# shellcheck source-path=SCRIPTDIR source=../lib/perms.sh
. "$(dirname "$(readlink -f "${BASH_SOURCE[0]}")")/../lib/perms.sh"

TOOLS_DIR="${1:-${ADJUTANT_TOOLS_DIR:-/opt/workfort/tools}}"
INSTALL_ROOT="${TOOLS_DIR}/claude"
BIN_DIR="${TOOLS_DIR}/bin"
INSTALL_CMD="${CLAUDE_INSTALL_CMD:-curl -fsSL https://claude.ai/install.sh | bash}"

# The result file shows this text as the reason when the next step fails. Keep
# it fixed text: no URLs, paths from the environment or program output.
step() {
  [ -z "${TOOLS_REASON_FILE:-}" ] || printf '%s\n' "$1" > "${TOOLS_REASON_FILE}" || true
}

VERSIONS_DIR="${TOOLS_DIR}/versions"
PIN="${CLAUDE_VERSION:-}"
STAGE_ONLY_RAW="${CLAUDE_STAGE_ONLY:-0}"
PROMOTE_VERSION="${CLAUDE_PROMOTE_VERSION:-}"
DOWNLOAD_BASE_URL="${CLAUDE_DOWNLOAD_BASE_URL:-https://downloads.claude.ai/claude-code-releases}"
# A plain version: the same rule as the runner's settings.claude_code_version.
VERSION_RE='^[0-9]+(\.[0-9]+){1,3}(-[0-9A-Za-z][0-9A-Za-z.]*)?$'

case "${STAGE_ONLY_RAW}" in
  0|false|no) stage_only=0 ;;
  1|true|yes) stage_only=1 ;;
  *)
    step "CLAUDE_STAGE_ONLY is not valid"
    echo "tools-updater[claude]: invalid CLAUDE_STAGE_ONLY='${STAGE_ONLY_RAW}' (expected 0|1)" >&2
    exit 2
    ;;
esac
if [ -n "${PIN}" ] && [ "${PIN}" != latest ] && [ "${PIN}" != stable ] && [[ ! "${PIN}" =~ ${VERSION_RE} ]]; then
  step "CLAUDE_VERSION is not valid"
  echo "tools-updater[claude]: invalid CLAUDE_VERSION (expected a version such as 2.1.356, latest or stable)" >&2
  exit 2
fi

# Point <BIN_DIR>/<name> at <target> (relative to BIN_DIR) atomically.
link_bin() {
  local name="$1" target="$2" tmp
  tmp=$(mktemp "${BIN_DIR}/.${name}.XXXXXX")
  ln -sfn "${target}" "${tmp}"
  mv -Tf "${tmp}" "${BIN_DIR}/${name}"
}

if [ -n "${PROMOTE_VERSION}" ]; then
  if [[ ! "${PROMOTE_VERSION}" =~ ${VERSION_RE} ]]; then
    step "CLAUDE_PROMOTE_VERSION is not valid"
    echo "tools-updater[claude]: invalid CLAUDE_PROMOTE_VERSION (expected a version such as 2.1.356)" >&2
    exit 2
  fi
  promote_bin="${VERSIONS_DIR}/${PROMOTE_VERSION}/claude"
  if [ ! -f "${promote_bin}" ] || [ ! -x "${promote_bin}" ]; then
    step "requested Claude Code version is not staged"
    echo "tools-updater[claude]: ${promote_bin} is missing or not executable; stage it first" >&2
    exit 1
  fi
  step "could not write to the tools folder"
  mkdir -p "${TOOLS_DIR}" "${BIN_DIR}"
  tu_ensure_dirs "${TOOLS_DIR}" "${BIN_DIR}"
  # The connector staged with this version becomes the default with it.
  acp_link="${VERSIONS_DIR}/${PROMOTE_VERSION}/claude-agent-acp"
  acp_target=$(readlink "${acp_link}" 2>/dev/null || true)
  if [[ "${acp_target}" =~ ^\.\./\.\./claude-agent-acp/versions/([^/]+)/node_modules/\.bin/claude-agent-acp$ ]] \
      && [ -x "${acp_link}" ]; then
    acp_ver="${BASH_REMATCH[1]}"
    tmp_current=$(mktemp "${TOOLS_DIR}/claude-agent-acp/.current.XXXXXX")
    ln -sfn "versions/${acp_ver}" "${tmp_current}"
    mv -Tf "${tmp_current}" "${TOOLS_DIR}/claude-agent-acp/current"
    link_bin claude-agent-acp "../claude-agent-acp/current/node_modules/.bin/claude-agent-acp"
    echo "tools-updater[claude]: promoted ${BIN_DIR}/claude-agent-acp -> versions/${acp_ver} (staged with Claude Code ${PROMOTE_VERSION})" >&2
  fi
  link_bin claude "../versions/${PROMOTE_VERSION}/claude"
  echo "tools-updater[claude]: promoted ${BIN_DIR}/claude -> versions/${PROMOTE_VERSION}/claude" >&2
  exit 0
fi

# The vendor's name for this machine in its manifest.
claude_platform() {
  local arch
  if [ -n "${CLAUDE_PLATFORM:-}" ]; then
    printf '%s\n' "${CLAUDE_PLATFORM}"
    return 0
  fi
  case "$(uname -m)" in
    x86_64|amd64) arch=x64 ;;
    arm64|aarch64) arch=arm64 ;;
    *) return 1 ;;
  esac
  if [ -f /lib/libc.musl-x86_64.so.1 ] || [ -f /lib/libc.musl-aarch64.so.1 ]; then
    printf 'linux-%s-musl\n' "${arch}"
  else
    printf 'linux-%s\n' "${arch}"
  fi
}

# Install the exact version (PIN, or the vendor's latest) into
# versions/<ver>/claude, refusing anything whose SHA-256 is not the one in the
# vendor's manifest. Sets ver.
install_verified() {
  local target="${PIN:-latest}" stage platform checksum actual named dest tmp
  ver="${target}"
  if [ "${target}" = latest ] || [ "${target}" = stable ]; then
    step "could not ask the vendor for the newest Claude Code version"
    ver=$(curl -fsSL "${DOWNLOAD_BASE_URL}/${target}" | head -n1 | tr -d '[:space:]')
    if [[ ! "${ver}" =~ ${VERSION_RE} ]]; then
      echo "tools-updater[claude]: the vendor's ${target} is not a version" >&2
      exit 1
    fi
  fi

  step "this processor architecture is not supported"
  platform=$(claude_platform)

  step "could not write to the tools folder"
  mkdir -p "${TOOLS_DIR}" "${VERSIONS_DIR}"
  tu_ensure_dirs "${TOOLS_DIR}" "${VERSIONS_DIR}"
  stage=$(mktemp -d "${VERSIONS_DIR}/.stage.XXXXXX")
  # shellcheck disable=SC2064 # expand now: stage is local
  trap "rm -rf '${stage}'" EXIT

  step "could not download the vendor's manifest for this Claude Code version"
  curl -fsSL "${DOWNLOAD_BASE_URL}/${ver}/manifest.json" -o "${stage}/manifest.json"
  step "the vendor's manifest has no checksum for this platform"
  named=$(jq -r '.version // empty' "${stage}/manifest.json" 2>/dev/null || true)
  checksum=$(jq -r --arg p "${platform}" '.platforms[$p].checksum // empty' "${stage}/manifest.json" 2>/dev/null || true)
  if [[ ! "${checksum}" =~ ^[a-f0-9]{64}$ ]] || { [ -n "${named}" ] && [ "${named}" != "${ver}" ]; }; then
    echo "tools-updater[claude]: refusing Claude Code ${ver}: the manifest has no SHA-256 for ${platform} or names another version" >&2
    exit 1
  fi

  dest="${VERSIONS_DIR}/${ver}/claude"
  if [ -f "${dest}" ] && [ "$(sha256sum "${dest}" | awk '{print $1}')" = "${checksum}" ]; then
    echo "tools-updater[claude]: ${dest} is already installed and matches the vendor's checksum" >&2
    return 0
  fi

  step "could not download Claude Code"
  curl -fsSL "${DOWNLOAD_BASE_URL}/${ver}/${platform}/claude" -o "${stage}/claude"
  actual=$(sha256sum "${stage}/claude" | awk '{print $1}')
  if [ "${actual}" != "${checksum}" ]; then
    step "the checksum of the download does not match"
    echo "tools-updater[claude]: refusing Claude Code ${ver} for ${platform}: SHA-256 ${actual} is not the vendor's ${checksum}" >&2
    exit 1
  fi

  step "could not write the new version to the tools folder"
  mkdir -p "${VERSIONS_DIR}/${ver}"
  tu_ensure_dirs "${VERSIONS_DIR}/${ver}"
  tmp=$(mktemp "${VERSIONS_DIR}/${ver}/.claude.XXXXXX")
  cp -f "${stage}/claude" "${tmp}"
  chmod 0755 "${tmp}"
  mv -Tf "${tmp}" "${dest}"
  echo "tools-updater[claude]: installed ${dest} (SHA-256 matches the vendor's manifest)" >&2
}

if [ -n "${PIN}" ] || [ "${stage_only}" -eq 1 ]; then
  ver=""
  install_verified
  if [ "${stage_only}" -eq 1 ]; then
    # Keep the staged version from being pruned in this same cycle, and tell
    # claude-agent-acp (when it is staged too) which version to pair with.
    if [ -n "${TOOLS_PROTECT_VERSION_FILE:-}" ]; then
      printf '%s\n' "${ver}" > "${TOOLS_PROTECT_VERSION_FILE}" || true
    fi
    tmp_staged=$(mktemp "${VERSIONS_DIR}/.latest-staged.XXXXXX")
    printf '%s\n' "${ver}" > "${tmp_staged}"
    chmod 0644 "${tmp_staged}"
    mv -Tf "${tmp_staged}" "${VERSIONS_DIR}/.latest-staged"
    current_target=$(readlink "${BIN_DIR}/claude" 2>/dev/null || true)
    echo "tools-updater[claude]: staged ${VERSIONS_DIR}/${ver}/claude (CLAUDE_STAGE_ONLY); bin/claude unchanged -> ${current_target:-none}" >&2
    exit 0
  fi
  step "could not write to the tools folder"
  mkdir -p "${BIN_DIR}"
  tu_ensure_dirs "${BIN_DIR}"
  link_bin claude "../versions/${ver}/claude"
  echo "tools-updater[claude]: ready at ${BIN_DIR}/claude -> ../versions/${ver}/claude (CLAUDE_VERSION)" >&2
  exit 0
fi

step "could not write to the tools folder"
mkdir -p "${TOOLS_DIR}" "${INSTALL_ROOT}" "${INSTALL_ROOT}/.local/bin" "${BIN_DIR}"
tu_ensure_dirs "${TOOLS_DIR}" "${INSTALL_ROOT}" "${INSTALL_ROOT}/.local" "${INSTALL_ROOT}/.local/bin" "${BIN_DIR}"

find_claude_bin() {
  local candidate
  for candidate in "${INSTALL_ROOT}/.local/bin/claude" "${INSTALL_ROOT}/bin/claude"; do
    if [ -e "${candidate}" ] && [ ! -d "${candidate}" ]; then
      printf '%s\n' "${candidate}"
      return 0
    fi
  done
  return 1
}

existing_bin=""
if existing_bin=$(find_claude_bin); then
  echo "tools-updater[claude]: running self-update via ${existing_bin}" >&2
  step "Claude Code could not update itself"
  HOME="${INSTALL_ROOT}" "${existing_bin}" update
else
  echo "tools-updater[claude]: bootstrapping Claude Code into ${INSTALL_ROOT}" >&2
  step "Claude Code's installer could not be downloaded or failed"
  # pipefail: without it a failed download of the installer looks like success.
  HOME="${INSTALL_ROOT}" bash -o pipefail -c "${INSTALL_CMD}"
fi

step "the installer left no claude program"
installed_bin=""
if ! installed_bin=$(find_claude_bin); then
  echo "tools-updater[claude]: claude binary not found under ${INSTALL_ROOT}" >&2
  exit 1
fi

resolved_bin=$(readlink -f "${installed_bin}")
if [ ! -f "${resolved_bin}" ]; then
  echo "tools-updater[claude]: resolved claude target ${resolved_bin} is missing" >&2
  exit 1
fi

step "could not write the new version to the tools folder"
# Ensure all directories/files stay world-readable and executable under NFS root_squash.
tu_chmod_tree_a_rX "${INSTALL_ROOT}"
tu_ensure_exec "${resolved_bin}"

# If the installer wrote an absolute symlink inside .local/bin/claude pointing
# inside INSTALL_ROOT, leave the resolved target clean; either way point
# <TOOLS_DIR>/bin/claude via a path relative to <TOOLS_DIR>/bin.
rel_target=""
case "${resolved_bin}" in
  "${INSTALL_ROOT}/"*)
    rel_target="../claude/${resolved_bin#"${INSTALL_ROOT}/"}"
    ;;
  *)
    rel_target="${resolved_bin}"
    ;;
esac

tmp_link=$(mktemp "${BIN_DIR}/.claude.XXXXXX")
ln -sfn "${rel_target}" "${tmp_link}"
mv -Tf "${tmp_link}" "${BIN_DIR}/claude"

ver=$(timeout "${TU_VERSION_PROBE_TIMEOUT:-10s}" "${BIN_DIR}/claude" --version 2>/dev/null </dev/null | head -n1 || true)
echo "tools-updater[claude]: ready at ${BIN_DIR}/claude -> ${rel_target} (${ver:-version unknown})" >&2
