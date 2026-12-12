#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
set -euo pipefail

SCRIPT_DIR=$(cd "$(dirname "$0")" && pwd)
ENTRYPOINT="${SCRIPT_DIR}/entrypoint.sh"

TMP_ROOT="${TMPDIR:-${HOME}/.cache/tmp}"
mkdir -p "${TMP_ROOT}"
WORK=$(mktemp -d "${TMP_ROOT}/adjutant-claudetest.XXXXXX")
trap 'rm -rf "${WORK}"' EXIT

mkdir -p "${WORK}/bin" "${WORK}/tools/bin"
export PATH="${WORK}/bin:${PATH}"

cat > "${WORK}/tools/bin/claude" <<'EOF'
#!/usr/bin/env bash
exit 0
EOF
chmod +x "${WORK}/tools/bin/claude"

cat > "${WORK}/bin/agent-loop" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
{
  printf 'model=%s\n' "${ADJUTANT_MODEL:-}"
  printf 'claude=%s\n' "$(command -v claude || true)"
} > "${TEST_LOOP_OUT}"
EOF
chmod +x "${WORK}/bin/agent-loop"

cat > "${WORK}/bin/curl" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$*" >> "${TEST_CURL_ARGS}"
if [ -n "${TEST_CURL_STDIN:-}" ]; then
  cat > "${TEST_CURL_STDIN}"
fi

attempt_file="${TEST_CURL_ATTEMPT}"
count=0
if [ -f "${attempt_file}" ]; then
  count=$(cat "${attempt_file}")
fi
count=$((count + 1))
printf '%s' "${count}" > "${attempt_file}"

if [ "${count}" -lt "${TEST_CURL_SUCCEED_ON:-1}" ]; then
  exit 6
fi

out_file=""
while [ $# -gt 0 ]; do
  case "$1" in
    -o) out_file="$2"; shift 2 ;;
    *) shift ;;
  esac
done

printf '%s' "${TEST_CURL_BODY}" > "${out_file}"
printf '%s' "${TEST_CURL_CODE:-200}"
EOF
chmod +x "${WORK}/bin/curl"

# 1. Bounded DNS retry + file-backed scoped keys (zero secrets in curl argv)
case1="${WORK}/case1"
mkdir -p "${case1}"
printf 'sf-file-secret\n' > "${case1}/sf.cred"
printf 'hv-file-secret\n' > "${case1}/hv.tok"
chmod 600 "${case1}/sf.cred" "${case1}/hv.tok"

env -i PATH="${PATH}" TMPDIR="${TMP_ROOT}" \
  TEST_CURL_ARGS="${case1}/curl.args" \
  TEST_CURL_STDIN="${case1}/curl.stdin" \
  TEST_CURL_ATTEMPT="${case1}/attempt" \
  TEST_CURL_SUCCEED_ON=3 \
  TEST_CURL_BODY='{"Name":"w-1","Runtime":"claude-cli","Model":"sonnet"}' \
  TEST_LOOP_OUT="${case1}/loop.out" \
  HIVE_URL="http://hive.example:17000" \
  HIVE_TOKEN_FILE="${case1}/hv.tok" \
  SHARKFIN_DAEMON="sharkfin.example:16000" \
  SHARKFIN_CREDENTIALS_FILE="${case1}/sf.cred" \
  ADJUTANT_HIVE_RETRY_ATTEMPTS=4 \
  ADJUTANT_HIVE_RETRY_INTERVAL=0 \
  ADJUTANT_CLAUDE_CONFIG="${case1}/claude.json" \
  ADJUTANT_CLAUDE_CREDS="${case1}/missing-creds" \
  ADJUTANT_TOOLS_DIR="${WORK}/tools" \
  ADJUTANT_LOOP_BIN="${WORK}/bin/agent-loop" \
  "${ENTRYPOINT}"

grep -q '^model=sonnet$' "${case1}/loop.out"
grep -q "^claude=${WORK}/tools/bin/claude\$" "${case1}/loop.out"
if grep -q 'hv-file-secret' "${case1}/curl.args"; then
  echo "FAIL: Hive bearer token leaked into curl argv" >&2
  exit 1
fi
grep -q 'Authorization: Bearer hv-file-secret' "${case1}/curl.stdin"
[ "$(stat -c '%a' "${case1}/claude.json")" = "600" ]
[ "$(jq -r '.mcpServers.sharkfin.env.SHARKFIN_API_KEY' "${case1}/claude.json")" = "sf-file-secret" ]
[ "$(jq -r '.mcpServers.hive.env.HIVE_TOKEN_FILE' "${case1}/claude.json")" = "${case1}/hv.tok" ]
[ "$(jq -r '.mcpServers.hive.env.HIVE_TOKEN // empty' "${case1}/claude.json")" = "" ]

# 2. Runtime mismatch exits 2
case2="${WORK}/case2"
mkdir -p "${case2}"
set +e
env -i PATH="${PATH}" TMPDIR="${TMP_ROOT}" \
  TEST_CURL_ARGS="${case2}/curl.args" \
  TEST_CURL_ATTEMPT="${case2}/attempt" \
  TEST_CURL_BODY='{"Name":"w-2","Runtime":"openai","Model":"qwen"}' \
  TEST_LOOP_OUT="${case2}/loop.out" \
  HIVE_URL="http://hive.example:17000" \
  HIVE_TOKEN="hv-direct" \
  SHARKFIN_API_KEY="sf-direct" \
  ADJUTANT_CLAUDE_CONFIG="${case2}/claude.json" \
  ADJUTANT_LOOP_BIN="${WORK}/bin/agent-loop" \
  "${ENTRYPOINT}" 2>/dev/null
rc=$?
set -e
if [ "${rc}" -ne 2 ]; then
  echo "FAIL: expected exit 2 on runtime mismatch, got ${rc}" >&2
  exit 1
fi

# 3. TLS 1.3 mTLS mode propagates certs into MCP env blocks and passes --tlsv1.3
case3="${WORK}/case3"
mkdir -p "${case3}"
env -i PATH="${PATH}" TMPDIR="${TMP_ROOT}" \
  TEST_CURL_ARGS="${case3}/curl.args" \
  TEST_CURL_ATTEMPT="${case3}/attempt" \
  TEST_CURL_BODY='{"Name":"w-3","Runtime":"claude-cli","Model":""}' \
  TEST_LOOP_OUT="${case3}/loop.out" \
  ADJUTANT_HIVE_HOST="hive.example" \
  ADJUTANT_HIVE_PORT="17443" \
  ADJUTANT_TLS_CERT="/certs/client.pem" \
  ADJUTANT_TLS_KEY="/certs/client.key" \
  ADJUTANT_TLS_CA="/certs/ca.pem" \
  SHARKFIN_DAEMON="https://comms.example:443" \
  ADJUTANT_CLAUDE_CONFIG="${case3}/claude.json" \
  ADJUTANT_CLAUDE_CREDS="${case3}/missing-creds" \
  ADJUTANT_TOOLS_DIR="${WORK}/tools" \
  ADJUTANT_LOOP_BIN="${WORK}/bin/agent-loop" \
  "${ENTRYPOINT}"

grep -q -- '--tlsv1.3' "${case3}/curl.args"
grep -q 'https://hive.example:17443/v1/agents/me' "${case3}/curl.args"
[ "$(jq -r '.mcpServers.sharkfin.env.SHARKFIN_CLIENT_CERT' "${case3}/claude.json")" = "/certs/client.pem" ]
[ "$(jq -r '.mcpServers.hive.env.HIVE_URL' "${case3}/claude.json")" = "https://hive.example:17443" ]
[ "$(jq -r '.mcpServers.hive.env.HIVE_CA_CERT' "${case3}/claude.json")" = "/certs/ca.pem" ]

# 4. Missing claude without ADJUTANT_RUNTIME_INSTALL_CLAUDE fails cleanly
mkdir -p "${WORK}/sysbin"
for tool in bash cat chmod dirname env grep jq mkdir mktemp printf rm sh sleep stat; do
  p=$(PATH="/usr/bin:/bin:${PATH}" type -P "${tool}" || true)
  if [ -n "${p}" ]; then
    ln -sf "${p}" "${WORK}/sysbin/${tool}"
  fi
done

case4="${WORK}/case4"
mkdir -p "${case4}/empty-tools/bin"
set +e
env -i PATH="${WORK}/bin:${WORK}/sysbin" TMPDIR="${TMP_ROOT}" \
  TEST_CURL_ARGS="${case4}/curl.args" \
  TEST_CURL_ATTEMPT="${case4}/attempt" \
  TEST_CURL_BODY='{"Name":"w-4","Runtime":"claude-cli","Model":"sonnet"}' \
  TEST_LOOP_OUT="${case4}/loop.out" \
  HIVE_URL="http://hive.example:17000" \
  HIVE_TOKEN="hv-direct" \
  SHARKFIN_API_KEY="sf-direct" \
  ADJUTANT_CLAUDE_CONFIG="${case4}/claude.json" \
  ADJUTANT_CLAUDE_CREDS="${case4}/missing-creds" \
  ADJUTANT_TOOLS_DIR="${case4}/empty-tools" \
  ADJUTANT_LOOP_BIN="${WORK}/bin/agent-loop" \
  "${ENTRYPOINT}" 2>"${case4}/err.log"
rc=$?
set -e
if [ "${rc}" -eq 0 ]; then
  echo "FAIL: expected non-zero exit when claude is missing and runtime install is off" >&2
  exit 1
fi
if ! grep -q "ADJUTANT_RUNTIME_INSTALL_CLAUDE=1" "${case4}/err.log"; then
  echo "FAIL: unexpected case4 stderr:" >&2
  cat "${case4}/err.log" >&2
  exit 1
fi

# 5. ADJUTANT_RUNTIME_INSTALL_CLAUDE=1 bootstraps claude into state dir and launches loop
case5="${WORK}/case5"
mkdir -p "${case5}/empty-tools/bin" "${case5}/state"
cat > "${case5}/install-stub.sh" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
mkdir -p "${HOME}/.local/bin"
printf '#!/bin/sh\nexit 0\n' > "${HOME}/.local/bin/claude"
chmod +x "${HOME}/.local/bin/claude"
EOF
chmod +x "${case5}/install-stub.sh"

env -i PATH="${WORK}/bin:${WORK}/sysbin" TMPDIR="${TMP_ROOT}" \
  TEST_CURL_ARGS="${case5}/curl.args" \
  TEST_CURL_ATTEMPT="${case5}/attempt" \
  TEST_CURL_BODY='{"Name":"w-5","Runtime":"claude-cli","Model":"opus"}' \
  TEST_LOOP_OUT="${case5}/loop.out" \
  HIVE_URL="http://hive.example:17000" \
  HIVE_TOKEN="hv-direct" \
  SHARKFIN_API_KEY="sf-direct" \
  ADJUTANT_CLAUDE_CONFIG="${case5}/claude.json" \
  ADJUTANT_CLAUDE_CREDS="${case5}/missing-creds" \
  ADJUTANT_TOOLS_DIR="${case5}/empty-tools" \
  ADJUTANT_STATE_DIR="${case5}/state" \
  ADJUTANT_RUNTIME_INSTALL_CLAUDE=1 \
  ADJUTANT_CLAUDE_INSTALL_CMD="${case5}/install-stub.sh" \
  ADJUTANT_LOOP_BIN="${WORK}/bin/agent-loop" \
  "${ENTRYPOINT}"

grep -q '^model=opus$' "${case5}/loop.out"
grep -q "^claude=${case5}/state/claude/.local/bin/claude\$" "${case5}/loop.out"

echo "PASS: claude-cli entrypoint tests"
