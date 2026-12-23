#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
set -euo pipefail

# Installs or updates @agentclientprotocol/claude-agent-acp into
# <TOOLS_DIR>/claude-agent-acp/versions/<ver>/node_modules and atomically swaps
# <TOOLS_DIR>/claude-agent-acp/current and <TOOLS_DIR>/bin/claude-agent-acp
# (zero ETXTBSY or partial npm trees for peer NFSv4.2 root_squash containers).
#
# The package is installed only when the tarball matches the integrity
# (SHA-512) that the npm registry publishes for it; anything else is refused
# and reported. CLAUDE_AGENT_ACP_VERSION pins the version (default latest).
#
# CLAUDE_AGENT_ACP_STAGE_ONLY=1 installs into versions/<ver> but leaves
# current and bin/claude-agent-acp alone, and pairs the staged version with
# the Claude Code version staged last (CLAUDE_VERSION, else the claude
# handler's versions/.latest-staged): <TOOLS_DIR>/versions/<claude ver>/
# claude-agent-acp then points at it, so agents pinned to that Claude Code
# version run both. CLAUDE_AGENT_ACP_PROMOTE_VERSION=<ver> points current and
# bin/claude-agent-acp at an already staged version (also an older one, to
# roll back) without downloading anything; it wins over the stage-only mode.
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

STAGE_ONLY_RAW="${CLAUDE_AGENT_ACP_STAGE_ONLY:-0}"
PROMOTE_VERSION="${CLAUDE_AGENT_ACP_PROMOTE_VERSION:-}"
CLAUDE_VERSIONS_DIR="${TOOLS_DIR}/versions"
CLAUDE_VERSION_RE='^[0-9]+(\.[0-9]+){1,3}(-[0-9A-Za-z][0-9A-Za-z.]*)?$'

case "${STAGE_ONLY_RAW}" in
  0|false|no) stage_only=0 ;;
  1|true|yes) stage_only=1 ;;
  *)
    step "CLAUDE_AGENT_ACP_STAGE_ONLY is not valid"
    echo "tools-updater[claude-agent-acp]: invalid CLAUDE_AGENT_ACP_STAGE_ONLY='${STAGE_ONLY_RAW}' (expected 0|1)" >&2
    exit 2
    ;;
esac

# Point <PKG_ROOT>/current and <BIN_DIR>/claude-agent-acp at versions/<ver>.
link_version() {
  local ver="$1" tmp_current tmp_bin
  tmp_current=$(mktemp "${PKG_ROOT}/.current.XXXXXX")
  ln -sfn "versions/${ver}" "${tmp_current}"
  mv -Tf "${tmp_current}" "${PKG_ROOT}/current"

  tmp_bin=$(mktemp "${BIN_DIR}/.claude-agent-acp.XXXXXX")
  ln -sfn "../claude-agent-acp/current/node_modules/.bin/claude-agent-acp" "${tmp_bin}"
  mv -Tf "${tmp_bin}" "${BIN_DIR}/claude-agent-acp"
}

if [ -n "${PROMOTE_VERSION}" ]; then
  if [[ ! "${PROMOTE_VERSION}" =~ ^[A-Za-z0-9][A-Za-z0-9._-]*$ ]]; then
    step "CLAUDE_AGENT_ACP_PROMOTE_VERSION is not valid"
    echo "tools-updater[claude-agent-acp]: invalid CLAUDE_AGENT_ACP_PROMOTE_VERSION (expected a version such as 0.118.0)" >&2
    exit 2
  fi
  promote_bin="${VERSIONS_DIR}/${PROMOTE_VERSION}/node_modules/.bin/claude-agent-acp"
  if [ ! -x "${promote_bin}" ]; then
    step "requested claude-agent-acp version is not staged"
    echo "tools-updater[claude-agent-acp]: ${promote_bin} is missing or not executable; stage it first" >&2
    exit 1
  fi
  step "could not write to the tools folder"
  mkdir -p "${TOOLS_DIR}" "${PKG_ROOT}" "${BIN_DIR}"
  tu_ensure_dirs "${TOOLS_DIR}" "${PKG_ROOT}" "${BIN_DIR}"
  link_version "${PROMOTE_VERSION}"
  echo "tools-updater[claude-agent-acp]: promoted ${BIN_DIR}/claude-agent-acp -> versions/${PROMOTE_VERSION}" >&2
  exit 0
fi

step "could not write to the tools folder"
mkdir -p "${TOOLS_DIR}" "${PKG_ROOT}" "${VERSIONS_DIR}" "${BIN_DIR}"
tu_ensure_dirs "${TOOLS_DIR}" "${PKG_ROOT}" "${VERSIONS_DIR}" "${BIN_DIR}"

stage_dir=$(mktemp -d "${PKG_ROOT}/.stage.XXXXXX")
cleanup() {
  rm -rf "${stage_dir}"
}
trap cleanup EXIT

# Download the package's tarball and install it only when it matches the
# integrity the registry publishes (sha512-<base64>). npm itself checks the
# dependencies against the registry's integrity as it installs them.
install_verified() {
  local spec="$1" meta ver_r want tarball got
  export npm_config_cache="${stage_dir}/.npm-cache"
  step "could not ask the npm registry for claude-agent-acp"
  meta=$(npm view "${spec}" version dist.integrity --json)
  ver_r=$(jq -r 'if type == "array" then .[-1] else . end | .version // empty' <<<"${meta}")
  want=$(jq -r 'if type == "array" then .[-1] else . end | .["dist.integrity"] // empty' <<<"${meta}" \
    | tr ' ' '\n' | grep -E '^sha512-[A-Za-z0-9+/]+=*$' | head -n1 || true)
  if [ -z "${ver_r}" ] || [ -z "${want}" ]; then
    step "the npm registry publishes no checksum for claude-agent-acp"
    echo "tools-updater[claude-agent-acp]: refusing ${spec}: the registry has no sha512 integrity for it" >&2
    exit 1
  fi
  step "npm could not download claude-agent-acp"
  mkdir -p "${stage_dir}/pack"
  tarball=$(cd "${stage_dir}/pack" && npm pack "${PKG_NAME}@${ver_r}" 2>/dev/null | tail -n1)
  tarball="${stage_dir}/pack/${tarball}"
  if [ ! -f "${tarball}" ]; then
    echo "tools-updater[claude-agent-acp]: npm pack left no tarball" >&2
    exit 1
  fi
  got="sha512-$(node -e 'process.stdout.write(require("crypto").createHash("sha512").update(require("fs").readFileSync(process.argv[1])).digest("base64"))' "${tarball}")"
  if [ "${got}" != "${want}" ]; then
    step "the checksum of the download does not match"
    echo "tools-updater[claude-agent-acp]: refusing ${PKG_NAME}@${ver_r}: the tarball's ${got} is not the registry's ${want}" >&2
    exit 1
  fi
  step "npm could not download or install claude-agent-acp"
  echo "tools-updater[claude-agent-acp]: installing ${PKG_NAME}@${ver_r} (integrity matches the registry)" >&2
  npm install --prefix "${stage_dir}" --no-audit --no-fund --no-save "${tarball}" >/dev/null
}

step "npm could not download or install claude-agent-acp"
if [ -n "${CLAUDE_AGENT_ACP_INSTALL_CMD:-}" ]; then
  echo "tools-updater[claude-agent-acp]: running custom install command into ${stage_dir}" >&2
  CLAUDE_AGENT_ACP_STAGE_DIR="${stage_dir}" bash -c "${CLAUDE_AGENT_ACP_INSTALL_CMD}"
else
  pkg_spec="${PKG_NAME}"
  if [ -n "${PKG_VERSION}" ]; then
    pkg_spec="${PKG_NAME}@${PKG_VERSION}"
  fi
  install_verified "${pkg_spec}"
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

if [ "${stage_only}" -eq 1 ]; then
  if [ -n "${TOOLS_PROTECT_VERSION_FILE:-}" ]; then
    printf '%s\n' "${ver}" > "${TOOLS_PROTECT_VERSION_FILE}" || true
  fi
  claude_ver="${CLAUDE_VERSION:-}"
  if [[ ! "${claude_ver}" =~ ${CLAUDE_VERSION_RE} ]]; then
    claude_ver=$(head -n1 "${CLAUDE_VERSIONS_DIR}/.latest-staged" 2>/dev/null || true)
  fi
  if [[ "${claude_ver}" =~ ${CLAUDE_VERSION_RE} ]] && [ -f "${CLAUDE_VERSIONS_DIR}/${claude_ver}/claude" ]; then
    tmp_pair=$(mktemp "${CLAUDE_VERSIONS_DIR}/${claude_ver}/.claude-agent-acp.XXXXXX")
    ln -sfn "../../claude-agent-acp/versions/${ver}/node_modules/.bin/claude-agent-acp" "${tmp_pair}"
    mv -Tf "${tmp_pair}" "${CLAUDE_VERSIONS_DIR}/${claude_ver}/claude-agent-acp"
    echo "tools-updater[claude-agent-acp]: paired versions/${ver} with Claude Code ${claude_ver} (${CLAUDE_VERSIONS_DIR}/${claude_ver}/claude-agent-acp)" >&2
  else
    echo "tools-updater[claude-agent-acp]: no staged Claude Code version to pair versions/${ver} with" >&2
  fi
  current_target=$(readlink "${PKG_ROOT}/current" 2>/dev/null || true)
  echo "tools-updater[claude-agent-acp]: staged versions/${ver} (CLAUDE_AGENT_ACP_STAGE_ONLY); current unchanged -> ${current_target:-none}" >&2
  exit 0
fi

link_version "${ver}"

echo "tools-updater[claude-agent-acp]: ready at ${BIN_DIR}/claude-agent-acp -> versions/${ver}" >&2
