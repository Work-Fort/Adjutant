#!/usr/bin/env bash
# SPDX-License-Identifier: GPL-3.0-or-later
set -euo pipefail

SCRIPT_DIR=$(cd "$(dirname "$0")" && pwd)
ENTRYPOINT="${SCRIPT_DIR}/entrypoint.sh"

TMP_ROOT="${TMPDIR:-${HOME}/.cache/tmp}"
mkdir -p "${TMP_ROOT}"
WORK=$(mktemp -d "${TMP_ROOT}/adjutant-claudetest.XXXXXX")
trap 'rm -rf "${WORK}"' EXIT

mkdir -p "${WORK}/bin"
export PATH="${WORK}/bin:${PATH}"

cat > "${WORK}/bin/agent-loop" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
printf 'model=%s\n' "${ADJUTANT_MODEL:-}" > "${TEST_LOOP_OUT}"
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
  ADJUTANT_LOOP_BIN="${WORK}/bin/agent-loop" \
  "${ENTRYPOINT}"

grep -q '^model=sonnet$' "${case1}/loop.out"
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
  ADJUTANT_LOOP_BIN="${WORK}/bin/agent-loop" \
  "${ENTRYPOINT}"

grep -q -- '--tlsv1.3' "${case3}/curl.args"
grep -q 'https://hive.example:17443/v1/agents/me' "${case3}/curl.args"
[ "$(jq -r '.mcpServers.sharkfin.env.SHARKFIN_CLIENT_CERT' "${case3}/claude.json")" = "/certs/client.pem" ]
[ "$(jq -r '.mcpServers.hive.env.HIVE_URL' "${case3}/claude.json")" = "https://hive.example:17443" ]
[ "$(jq -r '.mcpServers.hive.env.HIVE_CA_CERT' "${case3}/claude.json")" = "/certs/ca.pem" ]

echo "PASS: claude-cli entrypoint tests"
