#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
set -euo pipefail

# Installs or updates @agentclientprotocol/claude-agent-acp into
# <TOOLS_DIR>/claude-agent-acp/versions/<ver>/node_modules and atomically swaps
# <TOOLS_DIR>/claude-agent-acp/current and <TOOLS_DIR>/bin/claude-agent-acp
# (zero ETXTBSY or partial npm trees for peer NFSv4.2 root_squash containers).
umask 0022

# shellcheck source-path=SCRIPTDIR source=../lib/perms.sh
. "$(dirname "$(readlink -f "${BASH_SOURCE[0]}")")/../lib/perms.sh"

TOOLS_DIR="${1:-${ADJUTANT_TOOLS_DIR:-/opt/workfort/tools}}"
PKG_NAME="${CLAUDE_AGENT_ACP_PKG:-@agentclientprotocol/claude-agent-acp}"
PKG_VERSION="${CLAUDE_AGENT_ACP_VERSION:-latest}"
PKG_ROOT="${TOOLS_DIR}/claude-agent-acp"
VERSIONS_DIR="${PKG_ROOT}/versions"
BIN_DIR="${TOOLS_DIR}/bin"

# The result file shows this text as the reason when the next step fails. Keep
# it fixed text: no URLs, paths from the environment or program output.
step() {
  [ -z "${TOOLS_REASON_FILE:-}" ] || printf '%s\n' "$1" > "${TOOLS_REASON_FILE}" || true
}

step "could not write to the tools folder"
mkdir -p "${TOOLS_DIR}" "${PKG_ROOT}" "${VERSIONS_DIR}" "${BIN_DIR}"
tu_ensure_dirs "${TOOLS_DIR}" "${PKG_ROOT}" "${VERSIONS_DIR}" "${BIN_DIR}"

stage_dir=$(mktemp -d "${PKG_ROOT}/.stage.XXXXXX")
cleanup() {
  rm -rf "${stage_dir}"
}
trap cleanup EXIT

step "npm could not download or install claude-agent-acp"
if [ -n "${CLAUDE_AGENT_ACP_INSTALL_CMD:-}" ]; then
  echo "tools-updater[claude-agent-acp]: running custom install command into ${stage_dir}" >&2
  CLAUDE_AGENT_ACP_STAGE_DIR="${stage_dir}" bash -c "${CLAUDE_AGENT_ACP_INSTALL_CMD}"
else
  pkg_spec="${PKG_NAME}"
  if [ -n "${PKG_VERSION}" ]; then
    pkg_spec="${PKG_NAME}@${PKG_VERSION}"
  fi
  echo "tools-updater[claude-agent-acp]: installing ${pkg_spec}" >&2
  npm_config_cache="${stage_dir}/.npm-cache" \
    npm install --prefix "${stage_dir}" --no-audit --no-fund --no-save "${pkg_spec}" >/dev/null
fi

pkg_json="${stage_dir}/node_modules/${PKG_NAME}/package.json"
bin_in_stage="${stage_dir}/node_modules/.bin/claude-agent-acp"
step "the installed package has no claude-agent-acp program"
if [ ! -e "${bin_in_stage}" ]; then
  echo "tools-updater[claude-agent-acp]: missing ${bin_in_stage} after install" >&2
  exit 1
fi

raw_ver=""
if [ -f "${pkg_json}" ]; then
  raw_ver=$(jq -r '.version // empty' "${pkg_json}" 2>/dev/null || true)
fi
ver=$(printf '%s' "${raw_ver}" | tr -cd 'A-Za-z0-9._-')
if [ -z "${ver}" ]; then
  real_bin=$(readlink -f "${bin_in_stage}")
  ver="sha256-$(sha256sum "${real_bin}" | awk '{print substr($1,1,12)}')"
fi

step "could not write the new version to the tools folder"
chmod -R a+rX "${stage_dir}/node_modules"
real_bin=$(readlink -f "${bin_in_stage}")
chmod 0755 "${real_bin}"

dest_dir="${VERSIONS_DIR}/${ver}"
tmp_ver=$(mktemp -d "${VERSIONS_DIR}/.ver.XXXXXX")
mkdir -p "${tmp_ver}"
mv "${stage_dir}/node_modules" "${tmp_ver}/node_modules"
chmod 0755 "${tmp_ver}" "${tmp_ver}/node_modules"

if [ -e "${dest_dir}" ]; then
  old_dir=$(mktemp -d "${VERSIONS_DIR}/.old.XXXXXX")
  rmdir "${old_dir}"
  mv "${dest_dir}" "${old_dir}"
  mv "${tmp_ver}" "${dest_dir}"
  rm -rf "${old_dir}"
else
  mv "${tmp_ver}" "${dest_dir}"
fi

tmp_current=$(mktemp "${PKG_ROOT}/.current.XXXXXX")
ln -sfn "versions/${ver}" "${tmp_current}"
mv -Tf "${tmp_current}" "${PKG_ROOT}/current"

tmp_bin=$(mktemp "${BIN_DIR}/.claude-agent-acp.XXXXXX")
ln -sfn "../claude-agent-acp/current/node_modules/.bin/claude-agent-acp" "${tmp_bin}"
mv -Tf "${tmp_bin}" "${BIN_DIR}/claude-agent-acp"

echo "tools-updater[claude-agent-acp]: ready at ${BIN_DIR}/claude-agent-acp -> versions/${ver}" >&2
