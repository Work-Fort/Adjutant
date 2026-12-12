#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
set -euo pipefail

SCRIPT_DIR=$(cd "$(dirname "$0")" && pwd)
ENTRYPOINT="${SCRIPT_DIR}/entrypoint.sh"
CLAUDE_SH="${SCRIPT_DIR}/tools/claude.sh"
AGY_SH="${SCRIPT_DIR}/tools/agy.sh"

CLAUDE_ACP_SH="${SCRIPT_DIR}/tools/claude-agent-acp.sh"
TMP_ROOT="${TMPDIR:-${HOME}/.cache/tmp}"
mkdir -p "${TMP_ROOT}"
WORK=$(mktemp -d "${TMP_ROOT}/adjutant-tools-updater-test.XXXXXX")
trap 'rm -rf "${WORK}"' EXIT

# --- 1. claude.sh bootstrap + update + 0755 permissions + relative symlink ---
tools1="${WORK}/tools1"
mkdir -p "${tools1}" "${WORK}/stubs"

cat > "${WORK}/stubs/install-claude.sh" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
mkdir -p "${HOME}/.local/bin" "${HOME}/.local/share/claude/versions"
cat > "${HOME}/.local/share/claude/versions/2.1.0" <<'BIN'
#!/usr/bin/env bash
if [ "${1:-}" = "--version" ]; then
  echo "2.1.0 (Claude Code)"
  exit 0
fi
if [ "${1:-}" = "update" ]; then
  self=$(readlink -f "$0")
  dir=$(cd "$(dirname "${self}")" && pwd)
  cat > "${dir}/2.1.1" <<'NEWBIN'
#!/usr/bin/env bash
if [ "${1:-}" = "--version" ]; then
  echo "2.1.1 (Claude Code)"
  exit 0
fi
NEWBIN
  chmod 0755 "${dir}/2.1.1"
  ln -sfn "${dir}/2.1.1" "${HOME}/.local/bin/claude"
  exit 0
fi
BIN
chmod 0750 "${HOME}/.local/share/claude/versions/2.1.0"
ln -sfn "${HOME}/.local/share/claude/versions/2.1.0" "${HOME}/.local/bin/claude"
EOF
chmod 0755 "${WORK}/stubs/install-claude.sh"

CLAUDE_INSTALL_CMD="${WORK}/stubs/install-claude.sh" "${CLAUDE_SH}" "${tools1}"

[ -L "${tools1}/bin/claude" ]
[ "$(readlink "${tools1}/bin/claude")" = "../claude/.local/share/claude/versions/2.1.0" ]
[ "$("${tools1}/bin/claude" --version)" = "2.1.0 (Claude Code)" ]
# Verify NFS root_squash world-executable permissions (0755)
[ "$(stat -c '%a' "${tools1}/bin")" = "755" ]
[ "$(stat -c '%a' "${tools1}/claude/.local/share/claude/versions/2.1.0")" = "755" ]

# Second run invokes `<claude> update` instead of re-bootstrapping
CLAUDE_INSTALL_CMD="exit 99" "${CLAUDE_SH}" "${tools1}"
[ "$("${tools1}/bin/claude" --version)" = "2.1.1 (Claude Code)" ]
[ "$(readlink "${tools1}/bin/claude")" = "../claude/.local/share/claude/versions/2.1.1" ]

# --- 2. agy.sh host-seed + staged upgrade (1.5.27 -> 1.5.28) + zero ETXTBSY ---
tools2="${WORK}/tools2"
host2="${WORK}/host2"
mkdir -p "${tools2}" "${host2}"

cat > "${host2}/agy" <<'EOF'
#!/usr/bin/env bash
if [ "${1:-}" = "--version" ]; then
  echo "1.5.27"
  exit 0
fi
if [ "${1:-}" = "update" ]; then
  exit 1
fi
EOF
chmod 0755 "${host2}/agy"

# Offline self-update warning falls back cleanly when seeded via AGY_SOURCE_BIN
AGY_SOURCE_BIN="${host2}/agy" "${AGY_SH}" "${tools2}"
[ "$("${tools2}/bin/agy" --version)" = "1.5.27" ]
[ "$(readlink "${tools2}/agy/current")" = "versions/1.5.27" ]
[ "$(readlink "${tools2}/bin/agy")" = "../agy/current/agy" ]

cat > "${host2}/agy" <<'EOF'
#!/usr/bin/env bash
if [ "${1:-}" = "--version" ]; then
  echo "1.5.28"
  exit 0
fi
if [ "${1:-}" = "update" ]; then
  exit 0
fi
EOF
chmod 0755 "${host2}/agy"

AGY_SOURCE_BIN="${host2}/agy" "${AGY_SH}" "${tools2}"
[ "$("${tools2}/bin/agy" --version)" = "1.5.28" ]
[ "$(readlink "${tools2}/agy/current")" = "versions/1.5.28" ]
[ -x "${tools2}/agy/versions/1.5.27/agy" ]

# --- 3. agy.sh download URL (.tar.gz) + sha256 verification ---
tools3="${WORK}/tools3"
pkg3="${WORK}/pkg3"
mkdir -p "${tools3}" "${pkg3}/bundle/bin"

cat > "${pkg3}/bundle/bin/agy" <<'EOF'
#!/usr/bin/env bash
if [ "${1:-}" = "--version" ]; then
  echo "1.6.0"
  exit 0
fi
EOF
chmod 0755 "${pkg3}/bundle/bin/agy"
tar -czf "${pkg3}/agy-1.6.0.tar.gz" -C "${pkg3}/bundle" .
good_sha=$(sha256sum "${pkg3}/agy-1.6.0.tar.gz" | awk '{print $1}')

# Bad sha256 must fail
set +e
AGY_DOWNLOAD_URL="file://${pkg3}/agy-1.6.0.tar.gz" \
  AGY_DOWNLOAD_SHA256="0000000000000000000000000000000000000000000000000000000000000000" \
  AGY_SELF_UPDATE=0 \
  "${AGY_SH}" "${tools3}" 2>/dev/null
rc=$?
set -e
if [ "${rc}" -eq 0 ]; then
  echo "FAIL: expected bad sha256 to reject tarball" >&2
  exit 1
fi

AGY_DOWNLOAD_URL="file://${pkg3}/agy-1.6.0.tar.gz" \
  AGY_DOWNLOAD_SHA256="${good_sha}" \
  AGY_SELF_UPDATE=0 \
  "${AGY_SH}" "${tools3}"
[ "$("${tools3}/bin/agy" --version)" = "1.6.0" ]

# --- 4. claude-agent-acp.sh versioned install + upgrade + 0755 permissions ---
tools_acp="${WORK}/tools_acp"
mkdir -p "${tools_acp}"
cat > "${WORK}/stubs/install-claude-acp.sh" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
ver="${CLAUDE_AGENT_ACP_TEST_VER:-0.117.0}"
pkg_dir="${CLAUDE_AGENT_ACP_STAGE_DIR}/node_modules/@agentclientprotocol/claude-agent-acp"
bin_dir="${CLAUDE_AGENT_ACP_STAGE_DIR}/node_modules/.bin"
mkdir -p "${pkg_dir}/dist" "${bin_dir}"
printf '{"name":"@agentclientprotocol/claude-agent-acp","version":"%s"}\n' "${ver}" > "${pkg_dir}/package.json"
cat > "${pkg_dir}/dist/index.js" <<BIN
#!/usr/bin/env bash
if [ "\${1:-}" = "--version" ]; then
  echo "${ver}"
  exit 0
fi
BIN
chmod 0750 "${pkg_dir}/dist/index.js"
ln -sfn "../@agentclientprotocol/claude-agent-acp/dist/index.js" "${bin_dir}/claude-agent-acp"
EOF
chmod 0755 "${WORK}/stubs/install-claude-acp.sh"

CLAUDE_AGENT_ACP_TEST_VER="0.117.0" \
  CLAUDE_AGENT_ACP_INSTALL_CMD="${WORK}/stubs/install-claude-acp.sh" \
  "${CLAUDE_ACP_SH}" "${tools_acp}"

[ -L "${tools_acp}/bin/claude-agent-acp" ]
[ "$(readlink "${tools_acp}/bin/claude-agent-acp")" = "../claude-agent-acp/current/node_modules/.bin/claude-agent-acp" ]
[ "$(readlink "${tools_acp}/claude-agent-acp/current")" = "versions/0.117.0" ]
[ "$("${tools_acp}/bin/claude-agent-acp" --version)" = "0.117.0" ]
[ "$(stat -c '%a' "$(readlink -f "${tools_acp}/bin/claude-agent-acp")")" = "755" ]

CLAUDE_AGENT_ACP_TEST_VER="0.117.1" \
  CLAUDE_AGENT_ACP_INSTALL_CMD="${WORK}/stubs/install-claude-acp.sh" \
  "${CLAUDE_ACP_SH}" "${tools_acp}"

[ "$("${tools_acp}/bin/claude-agent-acp" --version)" = "0.117.1" ]
[ "$(readlink "${tools_acp}/claude-agent-acp/current")" = "versions/0.117.1" ]
[ -x "${tools_acp}/claude-agent-acp/versions/0.117.0/node_modules/.bin/claude-agent-acp" ]

# --- 5. entrypoint.sh e2e with TOOLS_ENABLED=claude,agy,claude-agent-acp + umask 0022 ---
tools4="${WORK}/tools4"
mkdir -p "${tools4}"

ADJUTANT_TOOLS_DIR="${tools4}" \
  TOOLS_HANDLERS_DIR="${SCRIPT_DIR}/tools" \
  TOOLS_ENABLED="claude,agy,claude-agent-acp" \
  UPDATE_INTERVAL=0 \
  CLAUDE_INSTALL_CMD="${WORK}/stubs/install-claude.sh" \
  CLAUDE_AGENT_ACP_TEST_VER="0.117.1" \
  CLAUDE_AGENT_ACP_INSTALL_CMD="${WORK}/stubs/install-claude-acp.sh" \
  AGY_SOURCE_BIN="${host2}/agy" \
  AGY_SELF_UPDATE=0 \
  "${ENTRYPOINT}"

[ "$("${tools4}/bin/claude" --version)" = "2.1.0 (Claude Code)" ]
[ "$("${tools4}/bin/agy" --version)" = "1.5.28" ]
[ "$("${tools4}/bin/claude-agent-acp" --version)" = "0.117.1" ]
[ "$(stat -c '%a' "${tools4}")" = "755" ]
[ "$(stat -c '%a' "${tools4}/bin")" = "755" ]

echo "PASS: tools-updater tests"
