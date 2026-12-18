#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
set -euo pipefail

# Installs or updates Claude Code into <TOOLS_DIR>/claude and exposes an
# atomic symlink at <TOOLS_DIR>/bin/claude.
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
