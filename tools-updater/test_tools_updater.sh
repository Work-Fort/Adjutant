#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
set -euo pipefail

SCRIPT_DIR=$(cd "$(dirname "$0")" && pwd)
ENTRYPOINT="${SCRIPT_DIR}/entrypoint.sh"
CLAUDE_SH="${SCRIPT_DIR}/tools/claude.sh"
AGY_SH="${SCRIPT_DIR}/tools/agy.sh"
ALLOT_PUSH_SH="${SCRIPT_DIR}/tools/allot-push.sh"
VOIDABLE_SH="${SCRIPT_DIR}/tools/voidable.sh"
SHARKFIN_SH="${SCRIPT_DIR}/tools/sharkfin.sh"

CLAUDE_ACP_SH="${SCRIPT_DIR}/tools/claude-agent-acp.sh"
COPILOT_SH="${SCRIPT_DIR}/tools/copilot.sh"
GROK_SH="${SCRIPT_DIR}/tools/grok.sh"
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

# --- 6. allot-push.sh source seed + archive/raw download + sha256 + atomic swap ---
tools_ap="${WORK}/tools_ap"
pkg_ap="${WORK}/pkg_ap"
mkdir -p "${tools_ap}" "${pkg_ap}/bundle/allot-push-0.6.0/bin"

write_allot_push() {
  cat > "$1" <<EOF
#!/usr/bin/env bash
if [ "\${1:-}" = "--version" ]; then
  echo "allot-push v$2"
  exit 0
fi
EOF
  chmod 0750 "$1"
}

# Source binary seed (0750 on host must be normalised to 0755)
write_allot_push "${pkg_ap}/host-allot-push" "0.5.0"
ALLOT_PUSH_SOURCE_BIN="${pkg_ap}/host-allot-push" "${ALLOT_PUSH_SH}" "${tools_ap}"
[ "$("${tools_ap}/bin/allot-push" --version)" = "allot-push v0.5.0" ]
[ "$(readlink "${tools_ap}/allot-push/current")" = "versions/0.5.0" ]
[ "$(readlink "${tools_ap}/bin/allot-push")" = "../allot-push/current/allot-push" ]
[ "$(stat -c '%a' "${tools_ap}/allot-push/versions/0.5.0/allot-push")" = "755" ]
[ "$(stat -c '%a' "${tools_ap}/allot-push/versions/0.5.0")" = "755" ]
[ "$(stat -c '%a' "${tools_ap}/allot-push")" = "755" ]

# allot-push downloads must never reach the network from the tests: point the
# release lookup at missing local files (section 7d serves real fixtures).
# Likewise never pick up a real /host-tools seed unless a test asks for one.
export ALLOT_PUSH_RELEASES_URL="file://${WORK}/missing_rel" \
  ALLOT_PUSH_API_URL="file://${WORK}/missing_rel.json" \
  ALLOT_PUSH_SOURCE_BIN="${WORK}/no-host-seed"

# Archive download (.tar.gz) with nested layout
write_allot_push "${pkg_ap}/bundle/allot-push-0.6.0/bin/allot-push" "0.6.0"
tar -czf "${pkg_ap}/allot-push-0.6.0.tar.gz" -C "${pkg_ap}/bundle" .
ap_sha=$(sha256sum "${pkg_ap}/allot-push-0.6.0.tar.gz" | awk '{print $1}')

# Missing or bad checksum rejected; current stays at 0.5.0 and no stage dirs leak
for ap_bad_sha in "" "0000000000000000000000000000000000000000000000000000000000000000"; do
  set +e
  ALLOT_PUSH_DOWNLOAD_URL="file://${pkg_ap}/allot-push-0.6.0.tar.gz" \
    ALLOT_PUSH_DOWNLOAD_SHA256="${ap_bad_sha}" \
    "${ALLOT_PUSH_SH}" "${tools_ap}" 2>/dev/null
  rc=$?
  set -e
  if [ "${rc}" -eq 0 ]; then
    echo "FAIL: expected missing/bad sha256 to reject allot-push tarball" >&2
    exit 1
  fi
  [ "$(readlink "${tools_ap}/allot-push/current")" = "versions/0.5.0" ]
  [ ! -e "${tools_ap}/allot-push/versions/0.6.0" ]
  if compgen -G "${tools_ap}/allot-push/.stage.*" >/dev/null; then
    echo "FAIL: allot-push stage dir leaked" >&2
    exit 1
  fi
done

# A download URL takes precedence over an existing host seed
ALLOT_PUSH_DOWNLOAD_URL="file://${pkg_ap}/allot-push-0.6.0.tar.gz" \
  ALLOT_PUSH_DOWNLOAD_SHA256="${ap_sha}" \
  ALLOT_PUSH_SOURCE_BIN="${pkg_ap}/host-allot-push" \
  "${ALLOT_PUSH_SH}" "${tools_ap}"
[ "$("${tools_ap}/bin/allot-push" --version)" = "allot-push v0.6.0" ]
[ "$(readlink "${tools_ap}/allot-push/current")" = "versions/0.6.0" ]
[ -x "${tools_ap}/allot-push/versions/0.5.0/allot-push" ]
[ "$(stat -c '%a' "${tools_ap}/allot-push/versions/0.6.0/allot-push")" = "755" ]

# Bare .xz download (the release asset format)
write_allot_push "${pkg_ap}/allot-push-0.6.1" "0.6.1"
xz -c "${pkg_ap}/allot-push-0.6.1" > "${pkg_ap}/allot-push-linux-amd64.xz"
ap_xz_sha=$(sha256sum "${pkg_ap}/allot-push-linux-amd64.xz" | awk '{print $1}')
set +e
ALLOT_PUSH_DOWNLOAD_URL="file://${pkg_ap}/allot-push-linux-amd64.xz" \
  "${ALLOT_PUSH_SH}" "${tools_ap}" 2>/dev/null
rc=$?
set -e
if [ "${rc}" -eq 0 ]; then
  echo "FAIL: expected allot-push .xz URL without sha256 to be rejected" >&2
  exit 1
fi
ALLOT_PUSH_DOWNLOAD_URL="file://${pkg_ap}/allot-push-linux-amd64.xz" \
  ALLOT_PUSH_DOWNLOAD_SHA256="${ap_xz_sha}" \
  "${ALLOT_PUSH_SH}" "${tools_ap}"
[ "$("${tools_ap}/bin/allot-push" --version)" = "allot-push v0.6.1" ]
[ "$(readlink "${tools_ap}/allot-push/current")" = "versions/0.6.1" ]
[ "$(stat -c '%a' "${tools_ap}/allot-push/versions/0.6.1/allot-push")" = "755" ]

# Raw binary download without a parseable version -> sha256-<12hex> fallback
printf '#!/usr/bin/env bash\necho unknown\n' > "${pkg_ap}/allot-push-raw"
raw_sha=$(sha256sum "${pkg_ap}/allot-push-raw" | awk '{print $1}')
ALLOT_PUSH_DOWNLOAD_URL="file://${pkg_ap}/allot-push-raw" ALLOT_PUSH_DOWNLOAD_SHA256="${raw_sha}" \
  "${ALLOT_PUSH_SH}" "${tools_ap}"
raw_ver="sha256-${raw_sha:0:12}"
[ "$(readlink "${tools_ap}/allot-push/current")" = "versions/${raw_ver}" ]
[ "$(stat -c '%a' "${tools_ap}/allot-push/versions/${raw_ver}/allot-push")" = "755" ]

# Host seed with no parseable version -> sha256-<12hex> fallback
printf '#!/usr/bin/env bash\necho seeded\n' > "${pkg_ap}/host-allot-push-nover"
seed_ver="sha256-$(sha256sum "${pkg_ap}/host-allot-push-nover" | awk '{print substr($1,1,12)}')"
ALLOT_PUSH_SOURCE_BIN="${pkg_ap}/host-allot-push-nover" "${ALLOT_PUSH_SH}" "${tools_ap}"
[ "$(readlink "${tools_ap}/allot-push/current")" = "versions/${seed_ver}" ]

# No seed: falls through to GitHub releases; an unreachable release lookup
# fails and leaves the existing install untouched
set +e
ALLOT_PUSH_SOURCE_BIN="${pkg_ap}/missing" "${ALLOT_PUSH_SH}" "${tools_ap}" 2>/dev/null
rc=$?
set -e
if [ "${rc}" -eq 0 ]; then
  echo "FAIL: expected allot-push.sh to fail with no seed and no release" >&2
  exit 1
fi
[ "$(readlink "${tools_ap}/allot-push/current")" = "versions/${seed_ver}" ]

# ALLOT_PUSH_VERSION bypasses the host seed (goes to GitHub releases)
set +e
ALLOT_PUSH_VERSION=0.28.1 ALLOT_PUSH_ARCH=amd64 ALLOT_PUSH_SOURCE_BIN="${pkg_ap}/host-allot-push" \
  "${ALLOT_PUSH_SH}" "${tools_ap}" 2>/dev/null
rc=$?
set -e
if [ "${rc}" -eq 0 ]; then
  echo "FAIL: expected ALLOT_PUSH_VERSION to bypass the host seed" >&2
  exit 1
fi
[ "$(readlink "${tools_ap}/allot-push/current")" = "versions/${seed_ver}" ]

# No seed and nothing installed: fail
set +e
ALLOT_PUSH_SOURCE_BIN="${pkg_ap}/missing" "${ALLOT_PUSH_SH}" "${WORK}/tools_ap_empty" 2>/dev/null
rc=$?
set -e
if [ "${rc}" -eq 0 ]; then
  echo "FAIL: expected allot-push.sh to fail with no source" >&2
  exit 1
fi

# entrypoint opt-in via TOOLS_ENABLED
tools_ap2="${WORK}/tools_ap2"
mkdir -p "${tools_ap2}"
ADJUTANT_TOOLS_DIR="${tools_ap2}" \
  TOOLS_HANDLERS_DIR="${SCRIPT_DIR}/tools" \
  TOOLS_ENABLED="allot-push" \
  UPDATE_INTERVAL=0 \
  ALLOT_PUSH_SOURCE_BIN="${pkg_ap}/host-allot-push" \
  "${ENTRYPOINT}"
[ "$("${tools_ap2}/bin/allot-push" --version)" = "allot-push v0.5.0" ]

# --- 7. voidable.sh / sharkfin.sh GitHub-release fixtures (offline) ---
# Fake release trees: <rel>/download/v<ver>/<asset> + checksums file, plus a
# GitHub "releases/latest" API JSON document served over file://.
write_cli() {
  # $1 path, $2 --version output
  cat > "$1" <<EOF
#!/usr/bin/env bash
if [ "\${1:-}" = "--version" ]; then
  echo "$2"
  exit 0
fi
EOF
  chmod 0750 "$1"
}

expect_fail() {
  local what="$1"
  shift
  set +e
  "$@" 2>/dev/null
  local rc=$?
  set -e
  if [ "${rc}" -eq 0 ]; then
    echo "FAIL: expected ${what} to fail" >&2
    exit 1
  fi
}

no_stage_leak() {
  if compgen -G "$1/.stage.*" >/dev/null; then
    echo "FAIL: stage dir leaked under $1" >&2
    exit 1
  fi
}

rel_v="${WORK}/rel_voidable"
rel_s="${WORK}/rel_sharkfin"

make_voidable_release() {
  local ver="$1" arch dir stage
  dir="${rel_v}/download/v${ver}"
  mkdir -p "${dir}"
  : > "${dir}/checksums.txt"
  for arch in amd64 arm64; do
    stage="${WORK}/vstage_${ver}_${arch}/voidable_${ver}_linux_${arch}"
    mkdir -p "${stage}"
    write_cli "${stage}/voidable" "voidable ${ver} (embedded manifest: @voidable/ui ${ver})"
    printf 'license\n' > "${stage}/LICENSE.md"
    tar -czf "${dir}/voidable_linux_${arch}.tar.gz" -C "$(dirname "${stage}")" "$(basename "${stage}")"
    (cd "${dir}" && sha256sum "voidable_linux_${arch}.tar.gz" >> checksums.txt)
  done
  printf '{"tag_name":"v%s"}\n' "${ver}" > "${rel_v}/latest.json"
}

make_sharkfin_release() {
  local ver="$1" arch dir
  dir="${rel_s}/download/v${ver}"
  mkdir -p "${dir}"
  : > "${dir}/SHA256SUMS"
  for arch in amd64 arm64; do
    write_cli "${dir}/sharkfin-linux-${arch}" "sharkfin version v${ver} (${arch})"
    xz -c "${dir}/sharkfin-linux-${arch}" > "${dir}/sharkfin-linux-${arch}.xz"
    rm -f "${dir}/sharkfin-linux-${arch}"
    (cd "${dir}" && sha256sum "sharkfin-linux-${arch}.xz" >> SHA256SUMS)
  done
  printf '{"tag_name":"v%s"}\n' "${ver}" > "${rel_s}/latest.json"
}

export VOIDABLE_RELEASES_URL="file://${rel_v}"
export VOIDABLE_API_URL="file://${rel_v}/latest.json"
export SHARKFIN_RELEASES_URL="file://${rel_s}"
export SHARKFIN_API_URL="file://${rel_s}/latest.json"

# 7a. voidable: latest install (amd64), relative symlinks, 0755
tools_v="${WORK}/tools_v"
make_voidable_release 0.23.0
VOIDABLE_ARCH=x86_64 "${VOIDABLE_SH}" "${tools_v}"
[ "$("${tools_v}/bin/voidable" --version)" = "voidable 0.23.0 (embedded manifest: @voidable/ui 0.23.0)" ]
[ "$(readlink "${tools_v}/voidable/current")" = "versions/0.23.0" ]
[ "$(readlink "${tools_v}/bin/voidable")" = "../voidable/current/voidable" ]
[ "$(stat -c '%a' "${tools_v}/voidable/versions/0.23.0/voidable")" = "755" ]
[ "$(stat -c '%a' "${tools_v}/voidable/versions/0.23.0")" = "755" ]
no_stage_leak "${tools_v}/voidable"

# Same version again: skip without downloading (asset removed to prove it)
mv "${rel_v}/download/v0.23.0" "${rel_v}/download/v0.23.0.off"
VOIDABLE_ARCH=x86_64 "${VOIDABLE_SH}" "${tools_v}"
mv "${rel_v}/download/v0.23.0.off" "${rel_v}/download/v0.23.0"

# New latest (arm64 asset); old version kept for running processes
make_voidable_release 0.24.0
VOIDABLE_ARCH=aarch64 "${VOIDABLE_SH}" "${tools_v}"
[ "$(readlink "${tools_v}/voidable/current")" = "versions/0.24.0" ]
[ -x "${tools_v}/voidable/versions/0.23.0/voidable" ]
cmp -s "${tools_v}/voidable/versions/0.24.0/voidable" "${WORK}/vstage_0.24.0_arm64/voidable_0.24.0_linux_arm64/voidable"

# Pinned version rolls back to 0.23.0
VOIDABLE_VERSION=v0.23.0 VOIDABLE_ARCH=amd64 "${VOIDABLE_SH}" "${tools_v}"
[ "$(readlink "${tools_v}/voidable/current")" = "versions/0.23.0" ]

# Tampered archive vs checksums.txt is refused; current untouched
make_voidable_release 0.25.0
printf 'tampered' >> "${rel_v}/download/v0.25.0/voidable_linux_amd64.tar.gz"
expect_fail "voidable checksum mismatch" env VOIDABLE_ARCH=amd64 "${VOIDABLE_SH}" "${tools_v}"
[ "$(readlink "${tools_v}/voidable/current")" = "versions/0.23.0" ]
[ ! -e "${tools_v}/voidable/versions/0.25.0" ]
no_stage_leak "${tools_v}/voidable"

# Asset missing from checksums.txt is refused
make_voidable_release 0.25.1
sed -i '/linux_amd64/d' "${rel_v}/download/v0.25.1/checksums.txt"
expect_fail "voidable missing checksum entry" env VOIDABLE_ARCH=amd64 "${VOIDABLE_SH}" "${tools_v}"
[ "$(readlink "${tools_v}/voidable/current")" = "versions/0.23.0" ]

# Unsupported architecture is refused
expect_fail "voidable unsupported arch" env VOIDABLE_ARCH=riscv64 "${VOIDABLE_SH}" "${tools_v}"

# Explicit URL override: SHA-256 required, bad SHA rejected, good SHA installs
ov_url="file://${rel_v}/download/v0.24.0/voidable_linux_amd64.tar.gz"
ov_sha=$(sha256sum "${rel_v}/download/v0.24.0/voidable_linux_amd64.tar.gz" | awk '{print $1}')
expect_fail "voidable URL without SHA" env VOIDABLE_DOWNLOAD_URL="${ov_url}" "${VOIDABLE_SH}" "${tools_v}"
expect_fail "voidable URL bad SHA" env VOIDABLE_DOWNLOAD_URL="${ov_url}" \
  VOIDABLE_DOWNLOAD_SHA256="0000000000000000000000000000000000000000000000000000000000000000" \
  "${VOIDABLE_SH}" "${tools_v}"
[ "$(readlink "${tools_v}/voidable/current")" = "versions/0.23.0" ]
VOIDABLE_DOWNLOAD_URL="${ov_url}" VOIDABLE_DOWNLOAD_SHA256="${ov_sha}" "${VOIDABLE_SH}" "${tools_v}"
[ "$(readlink "${tools_v}/voidable/current")" = "versions/0.24.0" ]
# Pinned version matching the install skips the URL download entirely
VOIDABLE_DOWNLOAD_URL="file://${WORK}/missing.tar.gz" VOIDABLE_DOWNLOAD_SHA256="${ov_sha}" \
  VOIDABLE_VERSION=0.24.0 "${VOIDABLE_SH}" "${tools_v}"

# 7b. sharkfin: latest install from .xz + SHA256SUMS
tools_s="${WORK}/tools_s"
make_sharkfin_release 0.58.0
SHARKFIN_ARCH=amd64 "${SHARKFIN_SH}" "${tools_s}"
[ "$("${tools_s}/bin/sharkfin" --version)" = "sharkfin version v0.58.0 (amd64)" ]
[ "$(readlink "${tools_s}/sharkfin/current")" = "versions/0.58.0" ]
[ "$(readlink "${tools_s}/bin/sharkfin")" = "../sharkfin/current/sharkfin" ]
[ "$(stat -c '%a' "${tools_s}/sharkfin/versions/0.58.0/sharkfin")" = "755" ]
no_stage_leak "${tools_s}/sharkfin"

# Same version: skip without downloading
mv "${rel_s}/download/v0.58.0" "${rel_s}/download/v0.58.0.off"
SHARKFIN_ARCH=amd64 "${SHARKFIN_SH}" "${tools_s}"
mv "${rel_s}/download/v0.58.0.off" "${rel_s}/download/v0.58.0"

# Upgrade picks the arm64 asset by architecture
make_sharkfin_release 0.59.0
SHARKFIN_ARCH=aarch64 "${SHARKFIN_SH}" "${tools_s}"
[ "$("${tools_s}/bin/sharkfin" --version)" = "sharkfin version v0.59.0 (arm64)" ]
[ -x "${tools_s}/sharkfin/versions/0.58.0/sharkfin" ]

# Tampered asset is refused
make_sharkfin_release 0.60.0
printf 'tampered' >> "${rel_s}/download/v0.60.0/sharkfin-linux-amd64.xz"
expect_fail "sharkfin checksum mismatch" env SHARKFIN_ARCH=amd64 "${SHARKFIN_SH}" "${tools_s}"
[ "$(readlink "${tools_s}/sharkfin/current")" = "versions/0.59.0" ]
[ ! -e "${tools_s}/sharkfin/versions/0.60.0" ]
no_stage_leak "${tools_s}/sharkfin"

# Unresolvable latest release fails without touching current
expect_fail "sharkfin unresolvable latest" env SHARKFIN_API_URL="file://${WORK}/missing.json" "${SHARKFIN_SH}" "${tools_s}"
[ "$(readlink "${tools_s}/sharkfin/current")" = "versions/0.59.0" ]

# URL override (.xz) with SHA-256; version taken from `sharkfin --version`
s_url="file://${rel_s}/download/v0.58.0/sharkfin-linux-amd64.xz"
s_sha=$(sha256sum "${rel_s}/download/v0.58.0/sharkfin-linux-amd64.xz" | awk '{print $1}')
SHARKFIN_DOWNLOAD_URL="${s_url}" SHARKFIN_DOWNLOAD_SHA256="${s_sha}" "${SHARKFIN_SH}" "${tools_s}"
[ "$(readlink "${tools_s}/sharkfin/current")" = "versions/0.58.0" ]

# A pinned version that would leave versions/ is refused before any download,
# also with a URL override (which used to skip the version check).
for bad_ver in ../x v../x 1/../../x .hidden; do
  expect_fail "sharkfin pinned ${bad_ver}" env SHARKFIN_VERSION="${bad_ver}" \
    SHARKFIN_DOWNLOAD_URL="${s_url}" SHARKFIN_DOWNLOAD_SHA256="${s_sha}" "${SHARKFIN_SH}" "${tools_s}"
  expect_fail "sharkfin pinned ${bad_ver} (release)" env SHARKFIN_VERSION="${bad_ver}" \
    SHARKFIN_ARCH=amd64 "${SHARKFIN_SH}" "${tools_s}"
done
[ "$(readlink "${tools_s}/sharkfin/current")" = "versions/0.58.0" ]
[ ! -e "${tools_s}/sharkfin/x" ] && [ ! -e "${tools_s}/x" ] && [ ! -e "${WORK}/x" ]
no_stage_leak "${tools_s}/sharkfin"

# A staged binary whose --version hangs does not block the update: the probe
# is bounded and the version falls back to the binary's hash.
hang_dir="${WORK}/hang_sharkfin"
mkdir -p "${hang_dir}"
printf '#!/usr/bin/env bash\nexec sleep 300\n' > "${hang_dir}/sharkfin"
xz -c "${hang_dir}/sharkfin" > "${hang_dir}/sharkfin.xz"
hang_sha=$(sha256sum "${hang_dir}/sharkfin.xz" | awk '{print $1}')
hang_start=$(date +%s)
TU_VERSION_PROBE_TIMEOUT=1s SHARKFIN_DOWNLOAD_URL="file://${hang_dir}/sharkfin.xz" \
  SHARKFIN_DOWNLOAD_SHA256="${hang_sha}" "${SHARKFIN_SH}" "${tools_s}"
if [ $(( $(date +%s) - hang_start )) -gt 30 ]; then
  echo "FAIL: hung --version probe was not bounded" >&2
  exit 1
fi
case "$(readlink "${tools_s}/sharkfin/current")" in
  versions/sha256-*) ;;
  *) echo "FAIL: hung probe should fall back to a sha256 version" >&2; exit 1 ;;
esac
SHARKFIN_DOWNLOAD_URL="${s_url}" SHARKFIN_DOWNLOAD_SHA256="${s_sha}" "${SHARKFIN_SH}" "${tools_s}"
[ "$(readlink "${tools_s}/sharkfin/current")" = "versions/0.58.0" ]

# Release-list API responses (the default /releases?per_page=50): submodule
# tags (client/go/v...), drafts and prereleases are skipped, and the first
# published root v<version> release is installed. The skipped v* entries have
# no assets, so picking one would fail the download.
tools_sl="${WORK}/tools_sl"
make_sharkfin_release 0.61.0
cat > "${rel_s}/releases.json" <<'JSON'
[
  {"tag_name":"client/go/v0.17.0","draft":false,"prerelease":false},
  {"tag_name":"v0.63.0","draft":true,"prerelease":false},
  {"tag_name":"v0.62.0","draft":false,"prerelease":true},
  {"tag_name":"v0.61.0","draft":false,"prerelease":false},
  {"tag_name":"v0.59.0","draft":false,"prerelease":false}
]
JSON
SHARKFIN_API_URL="file://${rel_s}/releases.json" SHARKFIN_ARCH=amd64 "${SHARKFIN_SH}" "${tools_sl}"
[ "$(readlink "${tools_sl}/sharkfin/current")" = "versions/0.61.0" ]
[ "$("${tools_sl}/bin/sharkfin" --version)" = "sharkfin version v0.61.0 (amd64)" ]
no_stage_leak "${tools_sl}/sharkfin"

# A release list without a published root v* release fails cleanly.
cat > "${rel_s}/releases_none.json" <<'JSON'
[
  {"tag_name":"client/go/v0.17.0","draft":false,"prerelease":false},
  {"tag_name":"v0.63.0","draft":true,"prerelease":false},
  {"tag_name":"v0.62.0","draft":false,"prerelease":true}
]
JSON
expect_fail "sharkfin release list without root v* release" env \
  SHARKFIN_API_URL="file://${rel_s}/releases_none.json" SHARKFIN_ARCH=amd64 "${SHARKFIN_SH}" "${tools_sl}"
[ "$(readlink "${tools_sl}/sharkfin/current")" = "versions/0.61.0" ]
no_stage_leak "${tools_sl}/sharkfin"

# A single releases/latest object with a submodule tag is still refused by
# the version check.
printf '{"tag_name":"client/go/v0.17.0"}\n' > "${rel_s}/latest_submodule.json"
expect_fail "sharkfin latest object with submodule tag" env \
  SHARKFIN_API_URL="file://${rel_s}/latest_submodule.json" SHARKFIN_ARCH=amd64 "${SHARKFIN_SH}" "${tools_sl}"
[ "$(readlink "${tools_sl}/sharkfin/current")" = "versions/0.61.0" ]
[ ! -e "${tools_sl}/sharkfin/versions/client" ]
no_stage_leak "${tools_sl}/sharkfin"

# 7c. entrypoint with voidable,sharkfin enabled
tools_vs="${WORK}/tools_vs"
make_voidable_release 0.24.0
make_sharkfin_release 0.59.0
ADJUTANT_TOOLS_DIR="${tools_vs}" \
  TOOLS_HANDLERS_DIR="${SCRIPT_DIR}/tools" \
  TOOLS_ENABLED="voidable,sharkfin" \
  UPDATE_INTERVAL=0 \
  VOIDABLE_ARCH=amd64 \
  SHARKFIN_ARCH=amd64 \
  "${ENTRYPOINT}"
[ "$(readlink "${tools_vs}/voidable/current")" = "versions/0.24.0" ]
[ "$("${tools_vs}/bin/sharkfin" --version)" = "sharkfin version v0.59.0 (amd64)" ]

# Replacing a pre-existing plain binary in bin/ with the managed symlink
tools_plain="${WORK}/tools_plain"
mkdir -p "${tools_plain}/bin"
write_cli "${tools_plain}/bin/sharkfin" "sharkfin version v0.1.0"
SHARKFIN_ARCH=amd64 "${SHARKFIN_SH}" "${tools_plain}"
[ -L "${tools_plain}/bin/sharkfin" ]
[ "$("${tools_plain}/bin/sharkfin" --version)" = "sharkfin version v0.59.0 (amd64)" ]

# 7d. hive / flow / combine / starport (.xz), nexus and scope-browser (.tar.xz) from work-fort releases,
# allot and allot-push (.xz) from KazW/allot releases
make_workfort_release() {
  # $1 tool, $2 version
  local tool="$1" ver="$2" rel="${WORK}/rel_$1" arch dir stage
  dir="${rel}/download/v${ver}"
  mkdir -p "${dir}"
  : > "${dir}/SHA256SUMS"
  for arch in amd64 arm64; do
    if [ "${tool}" = nexus ]; then
      stage="${WORK}/nstage_${ver}_${arch}/nexus-linux-${arch}"
      mkdir -p "${stage}"
      write_cli "${stage}/nexus" "nexus ${ver} (${arch})"
      write_cli "${stage}/nexus-dns" "nexus-dns ${ver}"
      printf '[Unit]\n' > "${stage}/nexus.service"
      tar -cJf "${dir}/nexus-linux-${arch}.tar.xz" -C "$(dirname "${stage}")" "$(basename "${stage}")"
      (cd "${dir}" && sha256sum "nexus-linux-${arch}.tar.xz" >> SHA256SUMS)
    elif [ "${tool}" = scope-browser ]; then
      stage="${WORK}/sbstage_${ver}_${arch}/scope-browser-linux-${arch}"
      mkdir -p "${stage}"
      write_cli "${stage}/scope-browser" "scope-browser version v${ver} (${arch})"
      printf 'license\n' > "${stage}/LICENSE.md"
      printf 'notices\n' > "${stage}/THIRD-PARTY-NOTICES.txt"
      tar -cJf "${dir}/scope-browser-linux-${arch}.tar.xz" -C "$(dirname "${stage}")" "$(basename "${stage}")"
      (cd "${dir}" && sha256sum "scope-browser-linux-${arch}.tar.xz" >> SHA256SUMS)
    else
      write_cli "${dir}/${tool}-linux-${arch}" "${tool} version v${ver} (${arch})"
      xz -c "${dir}/${tool}-linux-${arch}" > "${dir}/${tool}-linux-${arch}.xz"
      rm -f "${dir}/${tool}-linux-${arch}"
      (cd "${dir}" && sha256sum "${tool}-linux-${arch}.xz" >> SHA256SUMS)
    fi
  done
  printf '{"tag_name":"v%s"}\n' "${ver}" > "${rel}/latest.json"
}

for wf_tool in hive flow combine starport scope-browser nexus allot allot-push; do
  wf_sh="${SCRIPT_DIR}/tools/${wf_tool}.sh"
  wf_up=$(printf '%s' "${wf_tool}" | tr '[:lower:]-' '[:upper:]_')
  wf_rel="${WORK}/rel_${wf_tool}"
  wf_dir="${WORK}/tools_${wf_tool}"
  case "${wf_tool}" in nexus | scope-browser) wf_ext=tar.xz ;; *) wf_ext=xz ;; esac
  wf_out() {
    if [ "${wf_tool}" = nexus ]; then echo "nexus $1 ($2)"; else echo "${wf_tool} version v$1 ($2)"; fi
  }
  export "${wf_up}_RELEASES_URL=file://${wf_rel}" "${wf_up}_API_URL=file://${wf_rel}/latest.json"

  # Latest install, relative symlinks, 0755
  make_workfort_release "${wf_tool}" 1.0.0
  env "${wf_up}_ARCH=x86_64" "${wf_sh}" "${wf_dir}"
  [ "$("${wf_dir}/bin/${wf_tool}" --version)" = "$(wf_out 1.0.0 amd64)" ]
  [ "$(readlink "${wf_dir}/${wf_tool}/current")" = "versions/1.0.0" ]
  [ "$(readlink "${wf_dir}/bin/${wf_tool}")" = "../${wf_tool}/current/${wf_tool}" ]
  [ "$(stat -c '%a' "${wf_dir}/${wf_tool}/versions/1.0.0/${wf_tool}")" = "755" ]
  no_stage_leak "${wf_dir}/${wf_tool}"
  if [ "${wf_tool}" = nexus ]; then
    # Only the nexus binary is installed, not the helpers in the tarball
    [ "$(ls "${wf_dir}/nexus/versions/1.0.0")" = "nexus" ]
    [ ! -e "${wf_dir}/bin/nexus-dns" ]
  elif [ "${wf_tool}" = scope-browser ]; then
    [ "$(ls "${wf_dir}/scope-browser/versions/1.0.0")" = "scope-browser" ]
  fi

  # Same version again: skip without downloading
  mv "${wf_rel}/download/v1.0.0" "${wf_rel}/download/v1.0.0.off"
  env "${wf_up}_ARCH=amd64" "${wf_sh}" "${wf_dir}"
  mv "${wf_rel}/download/v1.0.0.off" "${wf_rel}/download/v1.0.0"

  # New latest picks the arm64 asset; old version kept
  make_workfort_release "${wf_tool}" 1.1.0
  env "${wf_up}_ARCH=aarch64" "${wf_sh}" "${wf_dir}"
  [ "$("${wf_dir}/bin/${wf_tool}" --version)" = "$(wf_out 1.1.0 arm64)" ]
  [ -x "${wf_dir}/${wf_tool}/versions/1.0.0/${wf_tool}" ]

  # Pinned version, with and without the leading v
  env "${wf_up}_VERSION=v1.0.0" "${wf_up}_ARCH=amd64" "${wf_sh}" "${wf_dir}"
  [ "$(readlink "${wf_dir}/${wf_tool}/current")" = "versions/1.0.0" ]
  env "${wf_up}_VERSION=1.1.0" "${wf_up}_ARCH=amd64" "${wf_sh}" "${wf_dir}"
  [ "$("${wf_dir}/bin/${wf_tool}" --version)" = "$(wf_out 1.1.0 amd64)" ]

  # Tampered asset vs SHA256SUMS is refused; current untouched
  make_workfort_release "${wf_tool}" 1.2.0
  printf 'tampered' >> "${wf_rel}/download/v1.2.0/${wf_tool}-linux-amd64.${wf_ext}"
  expect_fail "${wf_tool} checksum mismatch" env "${wf_up}_ARCH=amd64" "${wf_sh}" "${wf_dir}"
  [ "$(readlink "${wf_dir}/${wf_tool}/current")" = "versions/1.1.0" ]
  [ ! -e "${wf_dir}/${wf_tool}/versions/1.2.0" ]
  no_stage_leak "${wf_dir}/${wf_tool}"

  # Asset missing from SHA256SUMS is refused
  make_workfort_release "${wf_tool}" 1.2.1
  sed -i '/linux-amd64/d' "${wf_rel}/download/v1.2.1/SHA256SUMS"
  expect_fail "${wf_tool} missing checksum entry" env "${wf_up}_ARCH=amd64" "${wf_sh}" "${wf_dir}"
  [ "$(readlink "${wf_dir}/${wf_tool}/current")" = "versions/1.1.0" ]

  # Unsupported architecture and unresolvable latest are refused
  expect_fail "${wf_tool} unsupported arch" env "${wf_up}_ARCH=riscv64" "${wf_sh}" "${wf_dir}"
  expect_fail "${wf_tool} unresolvable latest" env "${wf_up}_API_URL=file://${WORK}/missing.json" \
    "${wf_sh}" "${wf_dir}"
  [ "$(readlink "${wf_dir}/${wf_tool}/current")" = "versions/1.1.0" ]

  # URL override: SHA-256 required, bad SHA rejected, good SHA installs
  # (version taken from `<tool> --version`)
  wf_asset="${wf_rel}/download/v1.0.0/${wf_tool}-linux-amd64.${wf_ext}"
  wf_sha=$(sha256sum "${wf_asset}" | awk '{print $1}')
  expect_fail "${wf_tool} URL without SHA" env "${wf_up}_DOWNLOAD_URL=file://${wf_asset}" "${wf_sh}" "${wf_dir}"
  expect_fail "${wf_tool} URL bad SHA" env "${wf_up}_DOWNLOAD_URL=file://${wf_asset}" \
    "${wf_up}_DOWNLOAD_SHA256=0000000000000000000000000000000000000000000000000000000000000000" \
    "${wf_sh}" "${wf_dir}"
  [ "$(readlink "${wf_dir}/${wf_tool}/current")" = "versions/1.1.0" ]
  env "${wf_up}_DOWNLOAD_URL=file://${wf_asset}" "${wf_up}_DOWNLOAD_SHA256=${wf_sha}" "${wf_sh}" "${wf_dir}"
  [ "$(readlink "${wf_dir}/${wf_tool}/current")" = "versions/1.0.0" ]
done

# 7e. entrypoint with the opt-in work-fort tools (and allot) enabled
tools_wf="${WORK}/tools_wf"
ADJUTANT_TOOLS_DIR="${tools_wf}" \
  TOOLS_HANDLERS_DIR="${SCRIPT_DIR}/tools" \
  TOOLS_ENABLED="hive,flow,combine,starport,scope-browser,nexus,allot" \
  UPDATE_INTERVAL=0 \
  HIVE_ARCH=amd64 FLOW_ARCH=amd64 COMBINE_ARCH=amd64 STARPORT_ARCH=amd64 SCOPE_BROWSER_ARCH=amd64 NEXUS_ARCH=amd64 ALLOT_ARCH=amd64 \
  HIVE_VERSION=1.1.0 FLOW_VERSION=1.1.0 COMBINE_VERSION=v1.1.0 STARPORT_VERSION=1.1.0 SCOPE_BROWSER_VERSION=v1.1.0 NEXUS_VERSION=1.1.0 ALLOT_VERSION=v1.1.0 \
  "${ENTRYPOINT}"
[ "$("${tools_wf}/bin/hive" --version)" = "hive version v1.1.0 (amd64)" ]
[ "$("${tools_wf}/bin/flow" --version)" = "flow version v1.1.0 (amd64)" ]
[ "$("${tools_wf}/bin/combine" --version)" = "combine version v1.1.0 (amd64)" ]
[ "$("${tools_wf}/bin/starport" --version)" = "starport version v1.1.0 (amd64)" ]
[ "$("${tools_wf}/bin/scope-browser" --version)" = "scope-browser version v1.1.0 (amd64)" ]
[ "$("${tools_wf}/bin/nexus" --version)" = "nexus 1.1.0 (amd64)" ]
[ "$("${tools_wf}/bin/allot" --version)" = "allot version v1.1.0 (amd64)" ]
[ ! -e "${tools_wf}/bin/allot-push" ]
wf_states=$(jq -r '[.tools[] | select(.name == ("hive", "flow", "combine", "starport", "scope-browser", "nexus", "allot")) | "\(.name)=\(.state)=\(.version)"] | join(",")' \
  "${tools_wf}/tools-updater-result.json")
if [ "${wf_states}" != "hive=installed=1.1.0,flow=installed=1.1.0,combine=installed=1.1.0,starport=installed=1.1.0,scope-browser=installed=1.1.0,nexus=installed=1.1.0,allot=installed=1.1.0" ]; then
  echo "FAIL: unexpected work-fort tool results: ${wf_states}" >&2
  exit 1
fi

# --- 8. agy.sh first install with Google's installer (fake, offline) ---
# Stands in for https://antigravity.google/cli/install.sh: same --dir flag, and
# like the real one it edits a shell profile in HOME.
fake_google="${WORK}/google-install.sh"
cat > "${fake_google}" <<'EOF'
#!/bin/bash
set -euo pipefail
[ "$1" = "--dir" ] && [ "$#" -eq 2 ]
case "${FAKE_GOOGLE:-ok}" in
  checksum) echo "Security Halt: The downloaded payload checksum does not match the manifest." >&2; exit 1 ;;
  network) echo "Fatal: Failed to download release package from https://user:hunter2@example.invalid/agy" >&2; exit 1 ;;
  broken) echo "Fatal: token=hunter2" >&2; exit 1 ;;
  empty) exit 0 ;;
esac
echo "export PATH=agy" >> "${HOME}/.bashrc"
printf '#!/usr/bin/env bash\n[ "${1:-}" != "--version" ] || echo 1.5.31\n' > "$2/agy"
chmod +x "$2/agy"
EOF
home8="${WORK}/home8"
mkdir -p "${home8}"

# $1 tools folder, then VAR=value settings
run_agy() {
  local dir="$1"
  shift
  env HOME="${home8}" ADJUTANT_TOOLS_DIR="${dir}" TOOLS_HANDLERS_DIR="${SCRIPT_DIR}/tools" \
    TOOLS_ENABLED=agy UPDATE_INTERVAL=0 AGY_SOURCE_BIN="${WORK}/missing" \
    AGY_INSTALLER_URL="file://${fake_google}" "$@" "${ENTRYPOINT}"
}

# result <tools folder> <tool> -> "state|version|reason"
result() {
  jq -r --arg name "$2" '.tools[] | select(.name == $name) | "\(.state)|\(.version)|\(.reason)"' \
    "$1/tools-updater-result.json"
}

check_eq() {
  if [ "$1" != "$2" ]; then
    echo "FAIL: got '$1', expected '$2'" >&2
    exit 1
  fi
}

tools8="${WORK}/tools8"
run_agy "${tools8}"
check_eq "$("${tools8}/bin/agy" --version)" "1.5.31"
check_eq "$(readlink "${tools8}/agy/current")" "versions/1.5.31"
check_eq "$(stat -c '%a' "${tools8}/agy/versions/1.5.31/agy")" "755"
check_eq "$(result "${tools8}" agy)" "installed|1.5.31|null"
check_eq "$(ls -A "${home8}")" ""
no_stage_leak "${tools8}/agy"

# An installed version updates itself; the installer is not used again
run_agy "${tools8}" AGY_INSTALLER_URL="file://${WORK}/missing"
check_eq "$(result "${tools8}" agy)" "unchanged|1.5.31|null"

# AGY_SOURCE_BIN and AGY_DOWNLOAD_URL win over Google's installer
run_agy "${WORK}/tools8_seed" AGY_SOURCE_BIN="${host2}/agy" AGY_INSTALLER_URL="file://${WORK}/missing"
check_eq "$(result "${WORK}/tools8_seed" agy)" "installed|1.5.28|null"
run_agy "${WORK}/tools8_url" AGY_DOWNLOAD_URL="file://${pkg3}/agy-1.6.0.tar.gz" \
  AGY_DOWNLOAD_SHA256="${good_sha}" AGY_INSTALLER_URL="file://${WORK}/missing"
check_eq "$(result "${WORK}/tools8_url" agy)" "installed|1.6.0|null"

# A failed download leaves the installed version untouched
expect_fail "agy download over an installed version" \
  run_agy "${tools8}" AGY_DOWNLOAD_URL="file://${WORK}/missing?token=hunter2"
check_eq "$(result "${tools8}" agy)" "failed|1.5.31|could not download agy"
check_eq "$("${tools8}/bin/agy" --version)" "1.5.31"
no_stage_leak "${tools8}/agy"

# Failed first installs: a clear reason, and nothing from the installer's output
fail8() {
  local dir="${WORK}/tools8_fail"
  rm -rf "${dir}"
  expect_fail "agy first install ($1)" run_agy "${dir}" "$1"
  check_eq "$(result "${dir}" agy)" "failed|null|$2"
  [ ! -e "${dir}/bin/agy" ]
  no_stage_leak "${dir}/agy"
  if grep -q hunter2 "${dir}/tools-updater-result.json"; then
    echo "FAIL: secret in the result file" >&2
    exit 1
  fi
}
fail8 FAKE_GOOGLE=checksum "the checksum of the download does not match"
fail8 FAKE_GOOGLE=network "could not download agy from Google"
fail8 FAKE_GOOGLE=broken "Google's agy installer failed"
fail8 FAKE_GOOGLE=empty "Google's agy installer left no agy program"
fail8 AGY_INSTALLER_URL="file://${WORK}/missing" "could not download Google's agy installer"


# --- 8b. AGY_STAGE_ONLY and AGY_PROMOTE_VERSION ---
# $1 path, $2 version: an agy whose 'update' does nothing
fake_agy() {
  printf '#!/usr/bin/env bash\n[ "$%s" != "--version" ] || echo %s\n' '{1:-}' "$2" > "$1"
  chmod 0755 "$1"
}
src8="${WORK}/src8"
mkdir -p "${src8}"
fake_agy "${src8}/agy-1.6.1" 1.6.1
fake_agy "${src8}/agy-1.6.2" 1.6.2

# Stage over an installed version: current and bin/agy stay as they were
tools8s="${WORK}/tools8_stage"
run_agy "${tools8s}" AGY_SOURCE_BIN="${src8}/agy-1.6.1" AGY_SELF_UPDATE=0
run_agy "${tools8s}" AGY_SOURCE_BIN="${src8}/agy-1.6.2" AGY_SELF_UPDATE=0 AGY_STAGE_ONLY=1
check_eq "$(stat -c '%a' "${tools8s}/agy/versions/1.6.2/agy")" "755"
check_eq "$("${tools8s}/agy/versions/1.6.2/agy" --version)" "1.6.2"
check_eq "$(readlink "${tools8s}/agy/current")" "versions/1.6.1"
check_eq "$(readlink "${tools8s}/bin/agy")" "../agy/current/agy"
check_eq "$("${tools8s}/bin/agy" --version)" "1.6.1"
check_eq "$(result "${tools8s}" agy)" "unchanged|1.6.1|null"
no_stage_leak "${tools8s}/agy"
if compgen -G "${tools8s}/.tools-updater-protect.*" >/dev/null; then
  echo "FAIL: protect file leaked" >&2
  exit 1
fi

# Stage on an empty tools folder: nothing becomes current
tools8e="${WORK}/tools8_stage_empty"
run_agy "${tools8e}" AGY_SOURCE_BIN="${src8}/agy-1.6.2" AGY_SELF_UPDATE=0 AGY_STAGE_ONLY=true
check_eq "$(stat -c '%a' "${tools8e}/agy/versions/1.6.2/agy")" "755"
[ ! -e "${tools8e}/agy/current" ] && [ ! -L "${tools8e}/agy/current" ]
[ ! -e "${tools8e}/bin/agy" ] && [ ! -L "${tools8e}/bin/agy" ]
check_eq "$(result "${tools8e}" agy)" "unchanged|null|null"
no_stage_leak "${tools8e}/agy"

# TOOLS_KEEP_VERSIONS=1 keeps both current and the newly staged version
tools8k="${WORK}/tools8_stage_keep"
run_agy "${tools8k}" AGY_SOURCE_BIN="${src8}/agy-1.6.1" AGY_SELF_UPDATE=0
run_agy "${tools8k}" AGY_SOURCE_BIN="${src8}/agy-1.6.2" AGY_SELF_UPDATE=0 AGY_STAGE_ONLY=yes \
  TOOLS_KEEP_VERSIONS=1
check_eq "$(find "${tools8k}/agy/versions" -mindepth 1 -maxdepth 1 -printf '%f\n' | sort | tr '\n' ' ')" "1.6.1 1.6.2 "
check_eq "$(readlink "${tools8k}/agy/current")" "versions/1.6.1"

# Promote: no download, no seed, no self-update (the installer URL is missing
# and AGY_SELF_UPDATE=1 would fail on an agy without 'update'), even with
# AGY_STAGE_ONLY=1 in the same environment
promote8() {
  run_agy "$1" AGY_STAGE_ONLY=1 AGY_PROMOTE_VERSION="$2" AGY_SOURCE_BIN="${WORK}/missing" \
    AGY_INSTALLER_URL="file://${WORK}/missing" AGY_SELF_UPDATE=1
}
promote8 "${tools8e}" 1.6.2
check_eq "$(readlink "${tools8e}/agy/current")" "versions/1.6.2"
check_eq "$(readlink "${tools8e}/bin/agy")" "../agy/current/agy"
check_eq "$("${tools8e}/bin/agy" --version)" "1.6.2"
check_eq "$(result "${tools8e}" agy)" "installed|1.6.2|null"
promote8 "${tools8s}" 1.6.2
check_eq "$("${tools8s}/bin/agy" --version)" "1.6.2"
check_eq "$(result "${tools8s}" agy)" "updated|1.6.2|null"
# Roll back to the earlier version
promote8 "${tools8s}" 1.6.1
check_eq "$(readlink "${tools8s}/agy/current")" "versions/1.6.1"
check_eq "$("${tools8s}/bin/agy" --version)" "1.6.1"
check_eq "$(result "${tools8s}" agy)" "updated|1.6.1|null"
check_eq "$("${tools8s}/agy/versions/1.6.2/agy" --version)" "1.6.2"
no_stage_leak "${tools8s}/agy"

# Invalid settings: exit code, reason, and current untouched
# $1 expected exit code, $2 expected reason, then VAR=value settings
invalid8() {
  local want_rc="$1" want_reason="$2" rc=0
  shift 2
  run_agy "${tools8s}" AGY_INSTALLER_URL="file://${WORK}/missing" "$@" 2>/dev/null || rc=$?
  check_eq "${rc}" "${want_rc}"
  check_eq "$(result "${tools8s}" agy)" "failed|1.6.1|${want_reason}"
  check_eq "$(readlink "${tools8s}/agy/current")" "versions/1.6.1"
  check_eq "$(readlink "${tools8s}/bin/agy")" "../agy/current/agy"
}
invalid8 1 "AGY_STAGE_ONLY is not valid" AGY_STAGE_ONLY=maybe
for bad in ../1.6.2 1.6.2/../1.6.2 .hidden "1.6 2" "/etc" ".." "-1"; do
  invalid8 1 "AGY_PROMOTE_VERSION is not valid" AGY_PROMOTE_VERSION="${bad}"
done
invalid8 1 "requested agy version is not staged" AGY_PROMOTE_VERSION=9.9.9
mkdir -p "${tools8s}/agy/versions/1.6.3"
printf 'not executable\n' > "${tools8s}/agy/versions/1.6.3/agy"
chmod 0644 "${tools8s}/agy/versions/1.6.3/agy"
invalid8 1 "requested agy version is not staged" AGY_PROMOTE_VERSION=1.6.3
mkdir -p "${tools8s}/agy/versions/1.6.4/agy"
invalid8 1 "requested agy version is not staged" AGY_PROMOTE_VERSION=1.6.4

# The handler's own exit codes (the entrypoint reports failures as 1)
# $1 expected exit code, then VAR=value settings
agy_rc() {
  local want="$1" rc=0
  shift
  env "$@" "${AGY_SH}" "${tools8s}" 2>/dev/null || rc=$?
  check_eq "${rc}" "${want}"
  check_eq "$(readlink "${tools8s}/agy/current")" "versions/1.6.1"
}
rm -rf "${WORK}/tools8_never"
rc=0; env AGY_STAGE_ONLY=2 "${AGY_SH}" "${WORK}/tools8_never" 2>/dev/null || rc=$?
check_eq "${rc}" "2"
[ ! -e "${WORK}/tools8_never" ]
agy_rc 2 AGY_PROMOTE_VERSION=../1.6.2
agy_rc 1 AGY_PROMOTE_VERSION=9.9.9
# --- 9. Result file: progress, every state, exit codes ---
tools9="${WORK}/tools9"
handlers9="${WORK}/handlers9"
mkdir -p "${handlers9}"

write_handler() {
  printf '#!/usr/bin/env bash\nset -eu\n%s\n' "$2" > "${handlers9}/$1.sh"
  chmod 0755 "${handlers9}/$1.sh"
}
# Installs version $VER_<tool> the way the real handlers do
install_body() {
  printf '%s\n' "mkdir -p \"\$1/$1/versions/\$VER\"" \
    "printf '#!/bin/sh\\n' > \"\$1/$1/versions/\$VER/$1\"; chmod 0755 \"\$1/$1/versions/\$VER/$1\"" \
    "ln -sfn \"versions/\$VER\" \"\$1/$1/current\"; ln -sfn \"../$1/current/$1\" \"\$1/bin/$1\""
}
write_handler one "cp \"\$1/tools-updater-result.json\" \"${WORK}/during.json\"; $(install_body one)"
write_handler two "$(install_body two)"
write_handler quiet "exit 7"
write_handler other "exit 0"

run9() {
  local rc=0
  env ADJUTANT_TOOLS_DIR="${tools9}" TOOLS_HANDLERS_DIR="${handlers9}" UPDATE_INTERVAL=0 "$@" \
    "${ENTRYPOINT}" 2>/dev/null || rc=$?
  echo "${rc}"
}

# Exit code = number of failures, as before; commas, spaces and newlines separate
check_eq "$(run9 VER=1.0.0 TOOLS_ENABLED=$'one, quiet\nnope Bad!')" "3"
result9="${tools9}/tools-updater-result.json"
check_eq "$(jq -r '.tools | map(.name) | join(" ")' "${result9}")" "one quiet nope Bad! other two"
check_eq "$(result "${tools9}" one)" "installed|1.0.0|null"
check_eq "$(result "${tools9}" quiet)" "failed|null|the handler stopped with exit code 7"
check_eq "$(result "${tools9}" nope)" "failed|null|this updater has no handler for the tool"
check_eq "$(result "${tools9}" 'Bad!')" "failed|null|not a valid tool name"
check_eq "$(result "${tools9}" two)" "skipped|null|not selected in TOOLS_ENABLED"
check_eq "$(stat -c '%a' "${result9}")" "644"
jq -e '.schema == 1 and (.started_at | fromdate) and (.finished_at | fromdate)' "${result9}" >/dev/null

# While the first tool is being installed
check_eq "$(jq -r '"\(.finished_at) " + ([.tools[] | .state] | join(" "))' "${WORK}/during.json")" \
  "null running pending pending pending skipped skipped"

# A retry with one tool replaces the file and still shows what is installed
check_eq "$(run9 VER=1.0.0 TOOLS_ENABLED=two)" "0"
check_eq "$(result "${tools9}" one)" "skipped|1.0.0|not selected in TOOLS_ENABLED"
check_eq "$(result "${tools9}" two)" "installed|1.0.0|null"
check_eq "$(run9 VER=1.1.0 TOOLS_ENABLED=one,two)" "0"
check_eq "$(result "${tools9}" one)" "updated|1.1.0|null"
check_eq "$(run9 VER=1.1.0 TOOLS_ENABLED=one)" "0"
check_eq "$(result "${tools9}" one)" "unchanged|1.1.0|null"

# No temporary files stay behind
check_eq "$(find "${tools9}" -maxdepth 1 -name '.tools-updater-*')" ""

# A result file that cannot be written does not change the exit code
rm -f "${result9}"
mkdir "${result9}"
check_eq "$(run9 VER=1.1.0 TOOLS_ENABLED=two)" "0"
check_eq "$(find "${tools9}" -maxdepth 1 -name '.tools-updater-*')" ""

# --- 9b. One run per folder: the lock on .updater.lock ---
tools9l="${WORK}/tools9l"
lock9="${WORK}/lock9"
mkdir -p "${lock9}"
# Logs its start and end, and waits (at most 30s) until it may finish
write_handler slow "echo \"start \${TAG}\" >> \"${lock9}/log\"; touch \"${lock9}/started-\${TAG}\"
n=0; while [ ! -e \"${lock9}/release\" ] && [ \"\${n}\" -lt 300 ]; do sleep 0.1; n=\$((n + 1)); done
echo \"end \${TAG}\" >> \"${lock9}/log\""
run9l() {
  env ADJUTANT_TOOLS_DIR="${tools9l}" TOOLS_HANDLERS_DIR="${handlers9}" UPDATE_INTERVAL=0 \
    TOOLS_ENABLED=slow "$@" "${ENTRYPOINT}" 2>/dev/null
}
# wait_for <file>: at most 10s
wait_for() {
  local n=0
  while [ ! -e "$1" ] && [ "${n}" -lt 100 ]; do sleep 0.1; n=$((n + 1)); done
  [ -e "$1" ] || { echo "FAIL: $1 did not appear" >&2; exit 1; }
}

run9l TAG=a & pid_a=$!
wait_for "${lock9}/started-a"
# A second run waits for the lock, then fails with exit code 2 and the reason in
# the log; the result file stays the lock holder's (byte for byte)
cp "${tools9l}/tools-updater-result.json" "${lock9}/result-before"
rc=0
start=$(date +%s)
env ADJUTANT_TOOLS_DIR="${tools9l}" TOOLS_HANDLERS_DIR="${handlers9}" UPDATE_INTERVAL=0 \
  TOOLS_ENABLED=slow TAG=b TOOLS_LOCK_TIMEOUT=1 "${ENTRYPOINT}" 2>"${lock9}/log-b" || rc=$?
check_eq "${rc}" "2"
if [ $(( $(date +%s) - start )) -lt 1 ]; then
  echo "FAIL: the second run did not wait for the lock" >&2
  exit 1
fi
cmp -s "${lock9}/result-before" "${tools9l}/tools-updater-result.json" \
  || { echo "FAIL: a run without the lock changed the result file" >&2; exit 1; }
check_eq "$(result "${tools9l}" slow)" "running|null|null"
grep -qF "another tools-updater run held ${tools9l}/.updater.lock for more than 1s" "${lock9}/log-b" \
  || { echo "FAIL: the lock timeout is not in the log" >&2; exit 1; }
[ ! -e "${lock9}/started-b" ]
# A run with time to spare waits and starts after the first one has finished
run9l TAG=c TOOLS_LOCK_TIMEOUT=30 & pid_c=$!
sleep 1
[ ! -e "${lock9}/started-c" ] || { echo "FAIL: two runs on one folder at once" >&2; exit 1; }
touch "${lock9}/release"
rc=0; wait "${pid_a}" || rc=$?
check_eq "${rc}" "0"
rc=0; wait "${pid_c}" || rc=$?
check_eq "${rc}" "0"
check_eq "$(tr '\n' ' ' < "${lock9}/log")" "start a end a start c end c "
jq -e '.tools[0].reason == null and (.finished_at | fromdate)' "${tools9l}/tools-updater-result.json" >/dev/null
# A run on another folder does not wait; a bad timeout is refused
run9l TAG=d ADJUTANT_TOOLS_DIR="${WORK}/tools9l2" TOOLS_LOCK_TIMEOUT=0
rc=0
run9l TAG=e TOOLS_LOCK_TIMEOUT=soon || rc=$?
check_eq "${rc}" "2"

# --- 9c. TOOLS_KEEP_VERSIONS prunes old versions/ entries ---
tools9k="${WORK}/tools9k"
write_handler kept "$(install_body kept)"
run9k() {
  env ADJUTANT_TOOLS_DIR="${tools9k}" TOOLS_HANDLERS_DIR="${handlers9}" UPDATE_INTERVAL=0 \
    TOOLS_ENABLED=kept "$@" "${ENTRYPOINT}" 2>/dev/null
}
versions9k() { find "${tools9k}/kept/versions" -mindepth 1 -maxdepth 1 -printf '%f\n' | sort -V | tr '\n' ' '; }
# Unset and 0 keep everything (the default)
t=1700000000
for v in 1.0.0 1.1.0 1.2.0 1.3.0; do
  run9k VER="${v}"
  t=$((t + 60)); touch -d "@${t}" "${tools9k}/kept/versions/${v}"
done
run9k VER=1.4.0 TOOLS_KEEP_VERSIONS=0
check_eq "$(versions9k)" "1.0.0 1.1.0 1.2.0 1.3.0 1.4.0 "
# Install order, not version order, decides what is oldest: make 1.0.0 newer
# than 1.1.0 and 1.2.0
touch -d "@$((t + 30))" "${tools9k}/kept/versions/1.0.0"
mkdir "${tools9k}/kept/versions/.partial"
run9k VER=1.5.0 TOOLS_KEEP_VERSIONS=3
check_eq "$(versions9k)" ".partial 1.0.0 1.4.0 1.5.0 "
check_eq "$(readlink "${tools9k}/kept/current")" "versions/1.5.0"
check_eq "$(result "${tools9k}" kept)" "updated|1.5.0|null"
# n >= 2 keeps the previous version even when others were installed later
t=$((t + 600))
touch -d "@${t}" "${tools9k}/kept/versions/1.0.0"
run9k VER=1.6.0 TOOLS_KEEP_VERSIONS=2
check_eq "$(versions9k)" ".partial 1.5.0 1.6.0 "
# The version current points to is never removed, even when it is the oldest
# (here the handler installs nothing and points current back at 1.5.0)
touch -d "@$((t + 900))" "${tools9k}/kept/versions/1.6.0"
write_handler kept "ln -sfn versions/1.5.0 \"\$1/kept/current\""
run9k TOOLS_KEEP_VERSIONS=1
check_eq "$(result "${tools9k}" kept)" "updated|1.5.0|null"
check_eq "$(versions9k)" ".partial 1.5.0 "
"${tools9k}/bin/kept"
# A failed handler prunes nothing
write_handler kept "$(install_body kept); exit 3"
rc=0; run9k VER=1.7.0 TOOLS_KEEP_VERSIONS=1 || rc=$?
check_eq "${rc}" "1"
check_eq "$(versions9k)" ".partial 1.5.0 1.7.0 "
# A bad value is refused before anything runs
rc=0; run9k VER=1.8.0 TOOLS_KEEP_VERSIONS=two || rc=$?
check_eq "${rc}" "2"
[ ! -e "${tools9k}/kept/versions/1.8.0" ]
# A real handler: voidable keeps current and the previous release
tools9v="${WORK}/tools9v"
for v in 0.30.0 0.31.0 0.32.0; do
  make_voidable_release "${v}"
  env ADJUTANT_TOOLS_DIR="${tools9v}" UPDATE_INTERVAL=0 TOOLS_ENABLED=voidable VOIDABLE_ARCH=amd64 \
    TOOLS_HANDLERS_DIR="${SCRIPT_DIR}/tools" TOOLS_KEEP_VERSIONS=2 "${ENTRYPOINT}" 2>/dev/null
done
check_eq "$(find "${tools9v}/voidable/versions" -mindepth 1 -maxdepth 1 -printf '%f\n' | sort -V | tr '\n' ' ')" \
  "0.31.0 0.32.0 "
check_eq "$("${tools9v}/bin/voidable" --version)" "voidable 0.32.0 (embedded manifest: @voidable/ui 0.32.0)"
# claude.sh: the version comes from the versions/ link; a failed installer
# download is a failure even though the installer is piped into bash
tools9c="${WORK}/tools9c"
run_claude() {
  env ADJUTANT_TOOLS_DIR="${tools9c}" TOOLS_HANDLERS_DIR="${SCRIPT_DIR}/tools" \
    TOOLS_ENABLED=claude UPDATE_INTERVAL=0 CLAUDE_INSTALL_CMD="$1" "${ENTRYPOINT}"
}
expect_fail "claude installer download" run_claude "curl -fsSL file://${WORK}/missing | bash"
check_eq "$(result "${tools9c}" claude)" "failed|null|Claude Code's installer could not be downloaded or failed"
run_claude "${WORK}/stubs/install-claude.sh"
check_eq "$(result "${tools9c}" claude)" "installed|2.1.0|null"

# --- 9d. copilot.sh: the vendor's npm package through a fake npm (offline) ---
# copilot is opt-in: not in the default TOOLS_ENABLED, so a run lists it skipped.
# shellcheck disable=SC2016 # the literal line in entrypoint.sh
grep -q '^TOOLS_ENABLED="${TOOLS_ENABLED:-claude,agy,claude-agent-acp,voidable,sharkfin}"$' "${ENTRYPOINT}"
check_eq "$(result "${tools9v}" copilot)" "skipped|null|not selected in TOOLS_ENABLED"
fakenpm="${WORK}/fakenpm"
mkdir -p "${fakenpm}"
cat > "${fakenpm}/npm" <<'NPM_EOF'
#!/usr/bin/env bash
# Fake npm: `npm install --prefix <dir> ... <pkg>@<ver>` stages a copilot bin.
set -euo pipefail
printf '%s\n' "$*" >> "${FAKE_NPM_LOG}"
[ -z "${FAKE_NPM_FAIL:-}" ] || exit 1
prefix="" spec=""
while [ $# -gt 0 ]; do
  case "$1" in
    --prefix) prefix="$2"; shift 2 ;;
    -*|install) shift ;;
    *) spec="$1"; shift ;;
  esac
done
ver="${spec##*@}"
[ "${ver}" != latest ] || ver="${FAKE_NPM_LATEST:-1.0.0}"
pkg="${prefix}/node_modules/@github/copilot"
mkdir -p "${pkg}" "${prefix}/node_modules/.bin"
printf '{"name":"@github/copilot","version":"%s","bin":{"copilot":"index.js"}}\n' "${ver}" > "${pkg}/package.json"
printf '#!/usr/bin/env bash\necho "GitHub Copilot CLI %s"\n' "${ver}" > "${pkg}/index.js"
chmod 0700 "${pkg}/index.js"
[ -n "${FAKE_NPM_NO_BIN:-}" ] || ln -sfn ../@github/copilot/index.js "${prefix}/node_modules/.bin/copilot"
NPM_EOF
chmod 0755 "${fakenpm}/npm"
export FAKE_NPM_LOG="${WORK}/fakenpm.log"
tools9p="${WORK}/tools9p"
PATH="${fakenpm}:${PATH}" FAKE_NPM_LATEST=1.0.3 "${COPILOT_SH}" "${tools9p}" 2>/dev/null
grep -q -- '--no-save @github/copilot@latest$' "${FAKE_NPM_LOG}"
check_eq "$(readlink "${tools9p}/bin/copilot")" "../copilot/current/node_modules/.bin/copilot"
check_eq "$(readlink "${tools9p}/copilot/current")" "versions/1.0.3"
check_eq "$("${tools9p}/bin/copilot")" "GitHub Copilot CLI 1.0.3"
check_eq "$(stat -c '%a' "$(readlink -f "${tools9p}/bin/copilot")")" "755"
run9p() {
  env PATH="${fakenpm}:${PATH}" ADJUTANT_TOOLS_DIR="${tools9p}" TOOLS_HANDLERS_DIR="${SCRIPT_DIR}/tools" \
    UPDATE_INTERVAL=0 TOOLS_ENABLED=copilot "$@" "${ENTRYPOINT}" 2>/dev/null
}
# COPILOT_VERSION pins a version; TOOLS_KEEP_VERSIONS prunes old ones
run9p COPILOT_VERSION=1.0.4 TOOLS_KEEP_VERSIONS=1
grep -q -- '--no-save @github/copilot@1.0.4$' "${FAKE_NPM_LOG}"
check_eq "$(result "${tools9p}" copilot)" "updated|1.0.4|null"
check_eq "$("${tools9p}/bin/copilot")" "GitHub Copilot CLI 1.0.4"
check_eq "$(find "${tools9p}/copilot/versions" -mindepth 1 -maxdepth 1 -printf '%f\n' | tr '\n' ' ')" "1.0.4 "
# A failed npm or a package without the program keeps the installed version
expect_fail "copilot npm failure" run9p FAKE_NPM_FAIL=1
check_eq "$(result "${tools9p}" copilot)" "failed|1.0.4|npm could not download or install the Copilot CLI"
expect_fail "copilot without its program" run9p FAKE_NPM_NO_BIN=1 COPILOT_VERSION=1.0.5
check_eq "$(result "${tools9p}" copilot)" "failed|1.0.4|the installed package has no copilot program"
check_eq "$("${tools9p}/bin/copilot")" "GitHub Copilot CLI 1.0.4"
unset FAKE_NPM_LOG

# --- 9e. grok.sh: pinned version and checksum, both architectures (offline) ---
check_eq "$(result "${tools9v}" grok)" "skipped|null|not selected in TOOLS_ENABLED"
reg9g="${WORK}/reg9g"
tools9g="${WORK}/tools9g"
# make_grok <npm arch> <version> [reported version]: a package like xAI's in
# the fake registry; prints its SHA-256
make_grok() {
  local name="grok-linux-$1" dir="${WORK}/pkg9g/$1-$2"
  mkdir -p "${dir}/package/bin" "${reg9g}/@xai-official/${name}/-"
  printf '#!/usr/bin/env bash\necho "grok %s %s"\n' "${3:-$2}" "$1" > "${dir}/grok"
  node -e 'const fs = require("node:fs"); fs.writeFileSync(process.argv[2], require("node:zlib").brotliCompressSync(fs.readFileSync(process.argv[1])))' \
    "${dir}/grok" "${dir}/package/bin/grok.br"
  tar -czf "${reg9g}/@xai-official/${name}/-/${name}-$2.tgz" -C "${dir}" package
  sha256sum "${reg9g}/@xai-official/${name}/-/${name}-$2.tgz" | awk '{print $1}'
}
run9g() {
  env ADJUTANT_TOOLS_DIR="${tools9g}" TOOLS_HANDLERS_DIR="${SCRIPT_DIR}/tools" \
    UPDATE_INTERVAL=0 TOOLS_ENABLED=grok GROK_REGISTRY_URL="file://${reg9g}" "$@" "${ENTRYPOINT}" 2>/dev/null
}
# uname says which processor this is: each architecture gets its own package,
# and the program for this one is started before it is installed
mkdir -p "${WORK}/uname9g"
# shellcheck disable=SC2016 # for the fake uname
printf '#!/usr/bin/env bash\n[ "${1:-}" = -m ] && echo "${FAKE_MACHINE}" && exit\nexec /usr/bin/uname "$@"\n' > "${WORK}/uname9g/uname"
chmod 0755 "${WORK}/uname9g/uname"
for pair in x86_64:x64 aarch64:arm64; do
  rm -rf "${tools9g}"
  sha9g=$(make_grok "${pair#*:}" 1.2.3)
  run9g PATH="${WORK}/uname9g:${PATH}" FAKE_MACHINE="${pair%%:*}" GROK_VERSION=1.2.3 GROK_SHA256="${sha9g}"
  check_eq "$(result "${tools9g}" grok)" "installed|1.2.3|null"
  check_eq "$("${tools9g}/bin/grok")" "grok 1.2.3 ${pair#*:}"
  check_eq "$(readlink "${tools9g}/bin/grok")" "../grok/current/grok"
  check_eq "$(readlink "${tools9g}/grok/current")" "versions/1.2.3"
  check_eq "$(stat -c '%a' "$(readlink -f "${tools9g}/bin/grok")")" "755"
done
run9g_arm() { run9g PATH="${WORK}/uname9g:${PATH}" FAKE_MACHINE=aarch64 "$@"; }
# The installed version is not downloaded again
mv "${reg9g}" "${reg9g}.away"
run9g_arm GROK_VERSION=1.2.3 GROK_SHA256="${sha9g}"
mv "${reg9g}.away" "${reg9g}"
# The built-in pins are refused for other content, for both architectures
pin9g=$(sed -n 's/^PINNED_VERSION=//p' "${GROK_SH}")
for a in x64:amd64 arm64:arm64; do
  make_grok "${a%%:*}" "${pin9g}" > /dev/null
  expect_fail "grok ${a#*:} checksum mismatch" run9g_arm GROK_ARCH="${a#*:}"
  check_eq "$(result "${tools9g}" grok)" "failed|1.2.3|the download does not match its checksum"
done
check_eq "$(grep -cE '^PINNED_SHA256_(AMD64|ARM64)=[0-9a-f]{64}$' "${GROK_SH}")" "2"
# No version without its checksum, and nothing that is not an exact version
expect_fail "grok version without checksum" run9g_arm GROK_VERSION=1.2.4
for v9g in latest ../1.2.3 1.2; do
  expect_fail "grok version ${v9g}" run9g_arm GROK_VERSION="${v9g}" GROK_SHA256="${sha9g}"
  check_eq "$(result "${tools9g}" grok)" "failed|1.2.3|the version number is not valid"
done
expect_fail "grok on another processor" run9g GROK_ARCH=riscv64
# A program that does not report its version, or a failed swap, keeps the old one
bad9g=$(make_grok arm64 1.2.5 0.0.1)
expect_fail "grok with another version inside" run9g_arm GROK_VERSION=1.2.5 GROK_SHA256="${bad9g}"
check_eq "$(result "${tools9g}" grok)" "failed|1.2.3|the package has no usable grok program"
new9g=$(make_grok arm64 1.2.6)
mkdir -p "${WORK}/mv9g"
# shellcheck disable=SC2016 # for the fake mv
printf '#!/usr/bin/env bash\ncase "$*" in */versions/1.2.6) exit 1 ;; esac\nexec /usr/bin/mv "$@"\n' > "${WORK}/mv9g/mv"
chmod 0755 "${WORK}/mv9g/mv"
expect_fail "grok failed promotion" run9g PATH="${WORK}/mv9g:${WORK}/uname9g:${PATH}" FAKE_MACHINE=aarch64 \
  GROK_VERSION=1.2.6 GROK_SHA256="${new9g}"
check_eq "$(result "${tools9g}" grok)" "failed|1.2.3|could not write the new version to the tools folder"
check_eq "$("${tools9g}/bin/grok")" "grok 1.2.3 arm64"
check_eq "$(find "${tools9g}/grok" -mindepth 1 -maxdepth 2 -printf '%P\n' | sort | tr '\n' ' ')" "current versions versions/1.2.3 "
run9g_arm GROK_VERSION=1.2.6 GROK_SHA256="${new9g}" TOOLS_KEEP_VERSIONS=1
check_eq "$(result "${tools9g}" grok)" "updated|1.2.6|null"
check_eq "$(ls "${tools9g}/grok/versions")" "1.2.6"

# --- 10. Company network: a proxy with a password and a private CA ---
net="${WORK}/net"
mkdir -p "${net}/www/tgz" "${net}/www/@agentclientprotocol" "${net}/pkg/package"
cp "${WORK}/stubs/install-claude.sh" "${net}/www/install.sh"
printf '#!/usr/bin/env node\n' > "${net}/pkg/package/cli.js"
printf '{"name":"@agentclientprotocol/claude-agent-acp","version":"0.1.0","bin":{"claude-agent-acp":"cli.js"}}\n' \
  > "${net}/pkg/package/package.json"
tar -czf "${net}/www/tgz/acp.tgz" -C "${net}/pkg" package
# The registry publishes the tarball's integrity; the handler checks it.
acp_integrity="sha512-$(node -e 'process.stdout.write(require("crypto").createHash("sha512").update(require("fs").readFileSync(process.argv[1])).digest("base64"))' "${net}/www/tgz/acp.tgz")"
jq --arg integrity "${acp_integrity}" \
  '{name, "dist-tags": {latest: .version}, versions: {(.version): (. + {dist: {tarball: "https://vendor.example/tgz/acp.tgz", integrity: $integrity}})}}' \
  "${net}/pkg/package/package.json" > "${net}/www/@agentclientprotocol/claude-agent-acp"

proxy_pid=""
trap '[ -z "${proxy_pid}" ] || kill "${proxy_pid}" 2>/dev/null; rm -rf "${WORK}"' EXIT
start_proxy() {
  rm -f "${net}/port" "${net}/requests.log"
  node "${SCRIPT_DIR}/test_proxy.mjs" "${net}/www" "$1" &
  proxy_pid=$!
  for _ in $(seq 100); do
    [ -e "${net}/port" ] && break
    sleep 0.1
  done
  proxy_addr="127.0.0.1:$(cat "${net}/port")"
  printf 'HTTPS_PROXY=http://proxy-user:s3cret%%40word@%s\n' "${proxy_addr}" > "${net}/proxy.env"
}
stop_proxy() {
  kill "${proxy_pid}"
  wait "${proxy_pid}" 2>/dev/null || true
  proxy_pid=""
}

# run10 <tools dir> [NAME=value...]: prints the exit code; the log must never
# show where the proxy is or its password
run10() {
  local rc=0 dir="$1"
  shift
  env -u NO_PROXY -u no_proxy -u CURL_CA_BUNDLE -u NODE_EXTRA_CA_CERTS ADJUTANT_TOOLS_DIR="${dir}" \
    TOOLS_HANDLERS_DIR="${SCRIPT_DIR}/tools" TOOLS_NETWORK_SCRIPT="${SCRIPT_DIR}/network.mjs" UPDATE_INTERVAL=0 \
    TOOLS_ENABLED=claude,claude-agent-acp CLAUDE_INSTALL_CMD="curl -fsSL https://vendor.example/install.sh | bash" \
    npm_config_registry=https://vendor.example/ npm_config_fetch_retries=0 \
    ADJUTANT_PROXY_FILE="${net}/proxy.env" ADJUTANT_EXTRA_CA_FILE="${net}/ca.pem" "$@" \
    "${ENTRYPOINT}" 2>"${net}/log" || rc=$?
  if grep -E "s3cret|${proxy_addr}" "${net}/log" "${dir}/tools-updater-result.json" >&2; then
    echo "FAIL: the proxy is in the log or result file" >&2
    return 1
  fi
  check_eq "$(find "${dir}" -maxdepth 1 -name '.tools-updater-*')" ""
  echo "${rc}"
}
# both10 <tools dir> <result>: the result of both tools
both10() {
  check_eq "$(result "$1" claude)" "$2"
  check_eq "$(result "$1" claude-agent-acp)" "$2"
}

proxy_reason="the proxy could not be reached or refused the connection"
ca_reason="a certificate is not trusted; the company's certificates may be missing"
for version in TLSv1.2 TLSv1.3; do
  start_proxy "${version}"
  tools10="${WORK}/tools10-${version}"
  check_eq "$(run10 "${tools10}")" "0"
  check_eq "$(result "${tools10}" claude)" "installed|2.1.0|null"
  check_eq "$(result "${tools10}" claude-agent-acp)" "installed|0.1.0|null"
  grep -qx "${version} vendor.example/install.sh" "${net}/requests.log"
  grep -qx "${version} vendor.example/tgz/acp.tgz" "${net}/requests.log"

  # Without the certificates
  check_eq "$(run10 "${tools10}-ca" ADJUTANT_EXTRA_CA_FILE=)" "2"
  both10 "${tools10}-ca" "failed|null|${ca_reason}"

  # With a wrong password
  printf 'HTTPS_PROXY=http://proxy-user:s3cret@%s\n' "${proxy_addr}" > "${net}/wrong.env"
  check_eq "$(run10 "${tools10}-407" ADJUTANT_PROXY_FILE="${net}/wrong.env")" "2"
  both10 "${tools10}-407" "failed|null|${proxy_reason}"

  # Without the proxy
  stop_proxy
  check_eq "$(run10 "${tools10}-down")" "2"
  both10 "${tools10}-down" "failed|null|${proxy_reason}"
done

# The variables that handlers get
cat > "${handlers9}/env.sh" <<'EOF'
#!/usr/bin/env bash
env > "${ENV_OUT}"
cat "${CURL_CA_BUNDLE}" > "${ENV_OUT}.pem"
EOF
chmod 0755 "${handlers9}/env.sh"
literal_url="http://u:a\$HOME%25@a.example"
printf 'HTTP_PROXY=%s\nNO_PROXY=b.example, FLOW.example\n' "${literal_url}" > "${net}/env.env"
check_eq "$(run10 "${WORK}/tools10-env" TOOLS_HANDLERS_DIR="${handlers9}" TOOLS_ENABLED=env ENV_OUT="${net}/env" \
  ADJUTANT_PROXY_FILE="${net}/env.env" https_proxy=http://old.example ALL_PROXY=http://old.example \
  HIVE_URL=https://hive.example:1 FLOW_URL=https://flow.example COMBINE_URL='' COMBINE_SERVER_URL='' \
  SHARKFIN_DAEMON=sharkfin.example:2 SHARKFIN_URL='' NEXUS_URL='')" "0"
direct="b.example,FLOW.example,localhost,127.0.0.1,::1,host.docker.internal,host.containers.internal,hive.example,sharkfin.example"
check_eq "$(grep -iE '^(https?|all|no)_proxy=' "${net}/env" | LC_ALL=C sort)" \
  "$(printf '%s\n' "HTTP_PROXY=${literal_url}" "NO_PROXY=${direct}" "http_proxy=${literal_url}" "no_proxy=${direct}")"
check_eq "$(sed -n 's/^NODE_EXTRA_CA_CERTS=//p' "${net}/env")" "${net}/ca.pem"
# The normal certificates stay
[ "$(grep -c BEGIN "${net}/env.pem")" -gt 1 ]

# A user name without a password can be an access token
cat > "${handlers9}/print.sh" <<'EOF'
#!/usr/bin/env bash
printf 'printed %s.\n' "${HTTPS_PROXY}" tok%40en tok@en dG9rQGVuOg== >&2
EOF
chmod 0755 "${handlers9}/print.sh"
for userinfo in tok%40en tok%40en:; do
  printf 'HTTPS_PROXY=http://%s@a.example:3128\n' "${userinfo}" > "${net}/token.env"
  check_eq "$(run10 "${WORK}/tools10-token" TOOLS_HANDLERS_DIR="${handlers9}" TOOLS_ENABLED=print \
    ADJUTANT_PROXY_FILE="${net}/token.env")" "0"
  check_eq "$(grep -c 'printed \[proxy\]\.$' "${net}/log")" "4"
done

# Files that cannot be used: nothing runs, also when the other file is good
refuse10() {
  local dir="${WORK}/tools10-refused"
  rm -rf "${dir}" "${net}/env"
  check_eq "$(run10 "${dir}" TOOLS_HANDLERS_DIR="${handlers9}" TOOLS_ENABLED=env ENV_OUT="${net}/env" "$1=$2" UPDATE_INTERVAL="$4")" "2"
  check_eq "$(result "${dir}" env)" "failed|null|$3"
  jq -e '.finished_at | fromdate' "${dir}/tools-updater-result.json" >/dev/null
  [ ! -e "${net}/env" ]
}
bad="${net}/bad"
for content in '' 'NO_PROXY=s3cret' 'HTTPS_PROXY=s3cret.example:3128' 'HTTPS_PROXY="http://s3cret.example"' \
  'HTTPS_PROXY=http://u:s3cret/@a.example' 'HTTPS_PROXY=http://u:s3cret%@a.example' 'https_proxy=http://s3cret.example' \
  'HTTPS_PROXY=socks5://s3cret.example' $'HTTPS_PROXY=http://s3cret.example\r' $'HTTP_PROXY=http://a.example\ns3cret' \
  $'HTTP_PROXY=http://a.example\nHTTP_PROXY=http://s3cret.example'; do
  printf '%s\n' "${content}" > "${bad}"
  refuse10 ADJUTANT_PROXY_FILE "${bad}" "the proxy settings are missing or not valid" 0
done
refuse10 ADJUTANT_PROXY_FILE "${net}/missing" "the proxy settings are missing or not valid" 5
refuse10 ADJUTANT_EXTRA_CA_FILE "${net}/missing" "the extra certificates are missing or not valid" 5
half=$(head -n 4 "${net}/ca.pem")
for content in '' s3cret "${half}" "$(cat "${net}/ca.pem")"$'\n'"${half}" \
  $'-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----' $'-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----'; do
  printf '%s\n' "${content}" > "${bad}"
  refuse10 ADJUTANT_EXTRA_CA_FILE "${bad}" "the extra certificates are missing or not valid" 0
done

# --- 11. check/no-vendor-tools over all layers of a docker save archive ---
check_image="${SCRIPT_DIR}/../.mise/tasks/check/no-vendor-tools"

# fake_image <name> <file in layer 1> <file in layer 2>
fake_image() {
  local dir="${WORK}/image_$1" n=0 file
  shift
  rm -rf "${dir}"
  mkdir -p "${dir}/out"
  for file in "$@"; do
    n=$((n + 1))
    mkdir -p "${dir}/l${n}/state/claude" "$(dirname "${dir}/l${n}/${file}")"
    : > "${dir}/l${n}/${file}"
    tar -czf "${dir}/out/l${n}.tar" -C "${dir}/l${n}" .
  done
  printf '[{"Layers":["l1.tar","l2.tar"]}]\n' > "${dir}/out/manifest.json"
  tar -cf "${dir}.tar" -C "${dir}/out" .
}

fake_image good usr/local/lib/adjutant-tools-updater/tools/grok.sh usr/lib64/python3.14/antigravity.py
"${check_image}" "${WORK}/image_good.tar"
for bad in usr/bin/claude opt/agy usr/lib/node_modules/@anthropic-ai/sdk/index.js \
  home/agent/.local/share/claude/versions/2.1.0 usr/share/antigravity/app usr/bin/copilot \
  usr/bin/grok usr/lib/node_modules/@xai-official/grok/package.json tmp/agy.tar.gz; do
  # In the first layer: a later layer does not hide it
  fake_image bad "${bad}" usr/bin/ok
  expect_fail "image check with ${bad}" "${check_image}" "${WORK}/image_bad.tar"
done
# A missing layer or an empty layer list fails instead of passing
fake_image torn usr/bin/ok usr/bin/ok
rm "${WORK}/image_torn/out/l2.tar"
tar -cf "${WORK}/image_torn.tar" -C "${WORK}/image_torn/out" .
expect_fail "image check with a missing layer" "${check_image}" "${WORK}/image_torn.tar"
printf '[{"Layers":[]}]\n' > "${WORK}/image_torn/out/manifest.json"
tar -cf "${WORK}/image_torn.tar" -C "${WORK}/image_torn/out" .
expect_fail "image check without layers" "${check_image}" "${WORK}/image_torn.tar"

# --- 12. Tools folder owned by another UID (rootless Podman, ACL mounts) ---
# 12a. A tools folder the running user cannot write to stops at once with a
# hint about the UID and --user 0:0 (root can write anywhere: skipped).
if [ "$(id -u)" -ne 0 ]; then
  ro12="${WORK}/tools12-ro"
  mkdir -p "${ro12}"
  chmod 0555 "${ro12}"
  for dir12 in "${ro12}" "${ro12}/missing"; do
    set +e
    env ADJUTANT_TOOLS_DIR="${dir12}" TOOLS_HANDLERS_DIR="${SCRIPT_DIR}/tools" TOOLS_ENABLED=sharkfin \
      UPDATE_INTERVAL=0 "${ENTRYPOINT}" 2> "${WORK}/ro12.err"
    rc=$?
    set -e
    if [ "${rc}" -ne 2 ]; then
      echo "FAIL: unwritable ${dir12}: expected exit code 2, got ${rc}" >&2
      cat "${WORK}/ro12.err" >&2
      exit 1
    fi
    for text in "${dir12} is not writable by the running user $(id -u):$(id -g)" "runs as 1000:1000" \
      "--user 0:0" "--userns=keep-id"; do
      if ! grep -qF -- "${text}" "${WORK}/ro12.err"; then
        echo "FAIL: unwritable ${dir12}: missing '${text}' in:" >&2
        cat "${WORK}/ro12.err" >&2
        exit 1
      fi
    done
    if grep -q 'chmod:' "${WORK}/ro12.err"; then
      echo "FAIL: unwritable ${dir12}: raw chmod error in the log" >&2
      exit 1
    fi
  done
  [ ! -e "${ro12}/missing" ]
  chmod 0755 "${ro12}"
  [ -z "$(ls -A "${ro12}")" ]
fi

# 12b. Pre-existing writable folders of another owner: `id` reports another
# UID, and chmod is refused (EPERM, like coreutils) on those folders. Folders
# that others can read and search are left alone; one that they cannot only
# causes a warning. Files the updater creates still get 0755.
stubs12="${WORK}/stubs12"
tools12="${WORK}/tools12"
mkdir -p "${stubs12}" "${tools12}/bin" "${tools12}/sharkfin/versions" "${tools12}/claude/.local/bin"
real_id=$(command -v id)
real_chmod=$(command -v chmod)
cat > "${stubs12}/id" <<EOF
#!/usr/bin/env bash
case "\${1:-}" in
  -u|-g) echo 4242 ;;
  *) exec "${real_id}" "\$@" ;;
esac
EOF
cat > "${stubs12}/chmod" <<EOF
#!/usr/bin/env bash
for arg in "\$@"; do
  case ":\${FAKE_EPERM_PATHS}:" in
    *":\${arg}:"*)
      echo "chmod: changing permissions of '\${arg}': Operation not permitted" >&2
      exit 1
      ;;
  esac
done
exec "${real_chmod}" "\$@"
EOF
chmod 0755 "${stubs12}/id" "${stubs12}/chmod"
chmod 0775 "${tools12}" "${tools12}/sharkfin"
chmod 0755 "${tools12}/bin" "${tools12}/sharkfin/versions" "${tools12}/claude" "${tools12}/claude/.local/bin"
chmod 0750 "${tools12}/claude/.local"
eperm12=""
for dir12 in "${tools12}" "${tools12}/bin" "${tools12}/sharkfin" "${tools12}/sharkfin/versions" \
  "${tools12}/claude" "${tools12}/claude/.local" "${tools12}/claude/.local/bin"; do
  eperm12+="${dir12}:"
done
make_sharkfin_release 0.61.0
set +e
env PATH="${stubs12}:${PATH}" FAKE_EPERM_PATHS="${eperm12}" \
  ADJUTANT_TOOLS_DIR="${tools12}" TOOLS_HANDLERS_DIR="${SCRIPT_DIR}/tools" TOOLS_ENABLED=sharkfin,claude \
  UPDATE_INTERVAL=0 SHARKFIN_ARCH=amd64 CLAUDE_INSTALL_CMD="${WORK}/stubs/install-claude.sh" \
  "${ENTRYPOINT}" 2> "${WORK}/tools12.err"
rc=$?
set -e
if [ "${rc}" -ne 0 ] || grep -qE 'chmod:|Operation not permitted' "${WORK}/tools12.err"; then
  echo "FAIL: folders of another owner: exit code ${rc}, log:" >&2
  cat "${WORK}/tools12.err" >&2
  exit 1
fi
grep -qF "warning: ${tools12}/claude/.local (owner UID" "${WORK}/tools12.err"
[ "$(jq -r '[.tools[:2][] | .state] | join(",")' "${tools12}/tools-updater-result.json")" = "installed,installed" ]
[ "$("${tools12}/bin/sharkfin" --version)" = "sharkfin version v0.61.0 (amd64)" ]
[ "$("${tools12}/bin/claude" --version)" = "2.1.0 (Claude Code)" ]
[ "$(stat -c '%a' "${tools12}")" = "775" ]
[ "$(stat -c '%a' "${tools12}/sharkfin")" = "775" ]
[ "$(stat -c '%a' "${tools12}/sharkfin/versions/0.61.0")" = "755" ]
[ "$(stat -c '%a' "${tools12}/sharkfin/versions/0.61.0/sharkfin")" = "755" ]
[ "$(stat -c '%a' "${tools12}/claude/.local/share/claude/versions/2.1.0")" = "755" ]
[ "$(stat -c '%a' "${tools12}/tools-updater-result.json")" = "644" ]

# Without the helpers (the old unconditional chmod) the same folder fails.
set +e
env PATH="${stubs12}:${PATH}" FAKE_EPERM_PATHS="${eperm12}" chmod 0755 "${tools12}" 2>/dev/null
rc=$?
set -e
[ "${rc}" -ne 0 ]

# --- 13. Claude Code canary: verified stage, pin, promote, roll back ---
dist13="${WORK}/dist13"
# $1 version, $2 manifest checksum override ("" = the real one), $3 platform in
# the manifest
make_claude_release() {
  local ver="$1" dir="${dist13}/$1" sum
  mkdir -p "${dir}/linux-x64"
  # shellcheck disable=SC2016 # $1 belongs to the fake claude
  printf '#!/usr/bin/env bash\n[ "${1:-}" != "--version" ] || echo "%s (Claude Code)"\n' "${ver}" > "${dir}/linux-x64/claude"
  sum=$(sha256sum "${dir}/linux-x64/claude" | awk '{print $1}')
  jq -n --arg v "${ver}" --arg s "${2:-${sum}}" --arg p "${3:-linux-x64}" \
    '{version: $v, platforms: {($p): {binary: "claude", checksum: $s, size: 1}}}' > "${dir}/manifest.json"
}
make_claude_release 2.1.400
make_claude_release 2.1.401
make_claude_release 2.1.402 "$(printf '0%.0s' {1..64})"
make_claude_release 2.1.403 "" darwin-arm64
echo 2.1.400 > "${dist13}/latest"

# $1 tools folder, then VAR=value settings
run_claude13() {
  local dir="$1"
  shift
  env ADJUTANT_TOOLS_DIR="${dir}" TOOLS_HANDLERS_DIR="${SCRIPT_DIR}/tools" TOOLS_ENABLED=claude \
    UPDATE_INTERVAL=0 CLAUDE_INSTALL_CMD="${WORK}/stubs/install-claude.sh" CLAUDE_PLATFORM=linux-x64 \
    CLAUDE_DOWNLOAD_BASE_URL="file://${dist13}" "$@" "${ENTRYPOINT}"
}

tools13="${WORK}/tools13"
run_claude13 "${tools13}" # the default, self-updating install
check_eq "$(result "${tools13}" claude)" "installed|2.1.0|null"

# Stage the vendor's latest: bin/claude stays on the default
run_claude13 "${tools13}" CLAUDE_STAGE_ONLY=1
check_eq "$("${tools13}/versions/2.1.400/claude" --version)" "2.1.400 (Claude Code)"
check_eq "$(stat -c '%a' "${tools13}/versions/2.1.400/claude")" "755"
check_eq "$(stat -c '%a' "${tools13}/versions/2.1.400")" "755"
check_eq "$(readlink "${tools13}/bin/claude")" "../claude/.local/share/claude/versions/2.1.0"
check_eq "$(result "${tools13}" claude)" "unchanged|2.1.0|null"
check_eq "$(cat "${tools13}/versions/.latest-staged")" "2.1.400"
no_stage_leak "${tools13}/versions"

# Staging the same version again downloads nothing once the checksum matches
mv "${dist13}/2.1.400/linux-x64/claude" "${dist13}/claude-2.1.400"
run_claude13 "${tools13}" CLAUDE_STAGE_ONLY=1
check_eq "$(result "${tools13}" claude)" "unchanged|2.1.0|null"
mv "${dist13}/claude-2.1.400" "${dist13}/2.1.400/linux-x64/claude"

# A download whose checksum is not the manifest's is refused and reported
expect_fail "claude with a bad checksum" run_claude13 "${tools13}" CLAUDE_STAGE_ONLY=1 CLAUDE_VERSION=2.1.402
check_eq "$(result "${tools13}" claude)" "failed|2.1.0|the checksum of the download does not match"
[ ! -e "${tools13}/versions/2.1.402/claude" ]
no_stage_leak "${tools13}/versions"
# So is a manifest without this platform, and a missing release
expect_fail "claude without the platform" run_claude13 "${tools13}" CLAUDE_STAGE_ONLY=1 CLAUDE_VERSION=2.1.403
check_eq "$(result "${tools13}" claude)" "failed|2.1.0|the vendor's manifest has no checksum for this platform"
expect_fail "claude without a release" run_claude13 "${tools13}" CLAUDE_STAGE_ONLY=1 CLAUDE_VERSION=2.1.499
check_eq "$(result "${tools13}" claude)" "failed|2.1.0|could not download the vendor's manifest for this Claude Code version"
[ ! -e "${tools13}/versions/2.1.403" ] && [ ! -e "${tools13}/versions/2.1.499" ]
check_eq "$(readlink "${tools13}/bin/claude")" "../claude/.local/share/claude/versions/2.1.0"

# claude-agent-acp staged with it: a fake npm whose registry publishes $FAKE_NPM_INTEGRITY
# (default: the tarball's real one)
npm13="${WORK}/npm13"
mkdir -p "${npm13}/bin" "${npm13}/pkg"
make_acp_tarball() {
  local ver="$1" d="${npm13}/build-$1"
  mkdir -p "${d}/package/dist"
  printf '{"name":"@agentclientprotocol/claude-agent-acp","version":"%s"}\n' "${ver}" > "${d}/package/package.json"
  printf '#!/usr/bin/env bash\necho acp-%s\n' "${ver}" > "${d}/package/dist/index.js"
  chmod 0755 "${d}/package/dist/index.js"
  tar -czf "${npm13}/pkg/agentclientprotocol-claude-agent-acp-${ver}.tgz" -C "${d}" package
}
make_acp_tarball 0.150.0
make_acp_tarball 0.200.0
cat > "${npm13}/bin/npm" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
ver="${FAKE_NPM_VER}"
tgz="${FAKE_NPM_PKG}/agentclientprotocol-claude-agent-acp-${ver}.tgz"
case "$1" in
  view)
    real="sha512-$(node -e 'process.stdout.write(require("crypto").createHash("sha512").update(require("fs").readFileSync(process.argv[1])).digest("base64"))' "${tgz}")"
    printf '{"version":"%s","dist.integrity":"%s"}\n' "${ver}" "${FAKE_NPM_INTEGRITY:-${real}}" ;;
  pack)
    cp "${tgz}" . && basename "${tgz}" ;;
  install)
    prefix="$3"; tarball="${!#}"
    dir="${prefix}/node_modules/@agentclientprotocol/claude-agent-acp"
    mkdir -p "${dir}" "${prefix}/node_modules/.bin"
    tar -xzf "${tarball}" -C "${dir}" --strip-components=1
    ln -sfn "../@agentclientprotocol/claude-agent-acp/dist/index.js" "${prefix}/node_modules/.bin/claude-agent-acp" ;;
  *) exit 64 ;;
esac
EOF
chmod 0755 "${npm13}/bin/npm"
run_acp13() {
  local dir="$1"
  shift
  env PATH="${npm13}/bin:${PATH}" FAKE_NPM_PKG="${npm13}/pkg" ADJUTANT_TOOLS_DIR="${dir}" \
    TOOLS_HANDLERS_DIR="${SCRIPT_DIR}/tools" TOOLS_ENABLED=claude-agent-acp UPDATE_INTERVAL=0 "$@" "${ENTRYPOINT}"
}
CLAUDE_AGENT_ACP_TEST_VER="0.117.0" CLAUDE_AGENT_ACP_INSTALL_CMD="${WORK}/stubs/install-claude-acp.sh" \
  "${CLAUDE_ACP_SH}" "${tools13}"

# The registry's integrity must match the tarball
expect_fail "claude-agent-acp with a bad integrity" run_acp13 "${tools13}" FAKE_NPM_VER=0.200.0 \
  CLAUDE_AGENT_ACP_STAGE_ONLY=1 FAKE_NPM_INTEGRITY="sha512-AAAA"
check_eq "$(result "${tools13}" claude-agent-acp)" "failed|0.117.0|the checksum of the download does not match"
[ ! -e "${tools13}/claude-agent-acp/versions/0.200.0" ]
[ ! -e "${tools13}/versions/2.1.400/claude-agent-acp" ]
no_stage_leak "${tools13}/claude-agent-acp"

run_acp13 "${tools13}" FAKE_NPM_VER=0.200.0 CLAUDE_AGENT_ACP_STAGE_ONLY=1
check_eq "$(result "${tools13}" claude-agent-acp)" "unchanged|0.117.0|null"
check_eq "$("${tools13}/bin/claude-agent-acp" --version)" "0.117.0"
check_eq "$(readlink "${tools13}/versions/2.1.400/claude-agent-acp")" \
  "../../claude-agent-acp/versions/0.200.0/node_modules/.bin/claude-agent-acp"
check_eq "$("${tools13}/versions/2.1.400/claude-agent-acp")" "acp-0.200.0"

# Pruning keeps current, the staged version and every paired one
run_claude13 "${tools13}" CLAUDE_STAGE_ONLY=1 CLAUDE_VERSION=2.1.401
run_acp13 "${tools13}" FAKE_NPM_VER=0.150.0 CLAUDE_AGENT_ACP_STAGE_ONLY=1 CLAUDE_VERSION=2.1.401
check_eq "$("${tools13}/versions/2.1.401/claude-agent-acp")" "acp-0.150.0"
mkdir -p "${tools13}/claude-agent-acp/versions/0.100.0"
touch -d '2026-01-01' "${tools13}/claude-agent-acp/versions/0.100.0"
run_acp13 "${tools13}" FAKE_NPM_VER=0.200.0 CLAUDE_AGENT_ACP_STAGE_ONLY=1 CLAUDE_VERSION=2.1.400 TOOLS_KEEP_VERSIONS=1
check_eq "$(find "${tools13}/claude-agent-acp/versions" -mindepth 1 -maxdepth 1 -printf '%f\n' | sort | tr '\n' ' ')" \
  "0.117.0 0.150.0 0.200.0 "

# Promote 2.1.400: bin/claude and the connector staged with it; no download
run_claude13 "${tools13}" CLAUDE_PROMOTE_VERSION=2.1.400 CLAUDE_STAGE_ONLY=1 CLAUDE_DOWNLOAD_BASE_URL="file://${WORK}/missing"
check_eq "$(readlink "${tools13}/bin/claude")" "../versions/2.1.400/claude"
check_eq "$("${tools13}/bin/claude" --version)" "2.1.400 (Claude Code)"
check_eq "$(result "${tools13}" claude)" "updated|2.1.400|null"
check_eq "$(readlink "${tools13}/claude-agent-acp/current")" "versions/0.200.0"
check_eq "$("${tools13}/bin/claude-agent-acp")" "acp-0.200.0"
# Roll back by promoting the earlier version (2.1.401 is the older pairing here)
run_claude13 "${tools13}" CLAUDE_PROMOTE_VERSION=2.1.401
check_eq "$("${tools13}/bin/claude" --version)" "2.1.401 (Claude Code)"
check_eq "$("${tools13}/bin/claude-agent-acp")" "acp-0.150.0"
check_eq "$(result "${tools13}" claude)" "updated|2.1.401|null"
check_eq "$("${tools13}/versions/2.1.400/claude" --version)" "2.1.400 (Claude Code)"
# claude-agent-acp promotes on its own too
run_acp13 "${tools13}" CLAUDE_AGENT_ACP_PROMOTE_VERSION=0.117.0
check_eq "$("${tools13}/bin/claude-agent-acp" --version)" "0.117.0"
expect_fail "claude-agent-acp promote of a missing version" run_acp13 "${tools13}" CLAUDE_AGENT_ACP_PROMOTE_VERSION=9.9.9
check_eq "$(result "${tools13}" claude-agent-acp)" "failed|0.117.0|requested claude-agent-acp version is not staged"

# Pruning Claude Code keeps bin/claude's version and the staged one
mkdir -p "${tools13}/versions/2.1.300"
touch -d '2026-01-01' "${tools13}/versions/2.1.300"
run_claude13 "${tools13}" CLAUDE_STAGE_ONLY=1 TOOLS_KEEP_VERSIONS=1
check_eq "$(find "${tools13}/versions" -mindepth 1 -maxdepth 1 ! -name '.*' -printf '%f\n' | sort | tr '\n' ' ')" \
  "2.1.400 2.1.401 "

# A pin without CLAUDE_STAGE_ONLY installs and becomes the default
tools13p="${WORK}/tools13_pin"
run_claude13 "${tools13p}" CLAUDE_VERSION=2.1.401
check_eq "$(readlink "${tools13p}/bin/claude")" "../versions/2.1.401/claude"
check_eq "$(result "${tools13p}" claude)" "installed|2.1.401|null"
[ ! -e "${tools13p}/claude/.local" ]

# Invalid settings: a reason, and bin/claude untouched
invalid13() {
  local want="$1"
  shift
  expect_fail "claude with $*" run_claude13 "${tools13}" "$@"
  check_eq "$(result "${tools13}" claude)" "failed|2.1.401|${want}"
  check_eq "$(readlink "${tools13}/bin/claude")" "../versions/2.1.401/claude"
}
invalid13 "CLAUDE_STAGE_ONLY is not valid" CLAUDE_STAGE_ONLY=maybe
for bad in ../2.1.400 2.1.400/claude .hidden "2.1 400" nightly; do
  invalid13 "CLAUDE_VERSION is not valid" CLAUDE_VERSION="${bad}"
done
for bad in ../2.1.400 latest .. "2.1.400/x"; do
  invalid13 "CLAUDE_PROMOTE_VERSION is not valid" CLAUDE_PROMOTE_VERSION="${bad}"
done
invalid13 "requested Claude Code version is not staged" CLAUDE_PROMOTE_VERSION=2.1.402

echo "PASS: tools-updater tests"
