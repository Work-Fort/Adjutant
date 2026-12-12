#!/bin/sh
# SPDX-License-Identifier: Apache-2.0
#
# Adjutant entrypoint for the claude-cli variant. Steps:
#
# 1. Resolve TLS 1.3 mTLS and/or scoped key/file auth for Hive and Sharkfin
#    (zero secrets in argv).
# 2. Fetch the agent's record from Hive (/v1/agents/me) with bounded retry to
#    survive cold-start DNS races, and enforce runtime == "claude-cli".
# 3. Write /root/.claude.json (mode 0600) with MCP server env blocks.
# 4. Hand off to the responder loop with the resolved model passed through.

set -eu

trim_secret_file() {
  path="$1"
  if [ ! -f "${path}" ]; then
    echo "adjutant: secret file not found: ${path}" >&2
    exit 1
  fi
  val=$(tr -d '\r' < "${path}" | awk 'NF { sub(/^[[:space:]]+/, ""); sub(/[[:space:]]+$/, ""); print; exit }')
  case "${val}" in
    SHARKFIN_TOKEN=*) val="${val#SHARKFIN_TOKEN=}" ;;
    token=*)          val="${val#token=}" ;;
  esac
  if [ -z "${val}" ]; then
    echo "adjutant: secret file is empty: ${path}" >&2
    exit 1
  fi
  printf '%s' "${val}"
}

validate_tls_pair() {
  name="$1"
  cert="$2"
  key="$3"
  if { [ -n "${cert}" ] && [ -z "${key}" ]; } || { [ -z "${cert}" ] && [ -n "${key}" ]; }; then
    echo "adjutant: ${name} TLS cert and key must both be set when using mTLS" >&2
    exit 1
  fi
}

# --- 1. Resolve auth and endpoints ---

TLS_CERT="${ADJUTANT_TLS_CERT:-}"
TLS_KEY="${ADJUTANT_TLS_KEY:-}"
TLS_CA="${ADJUTANT_TLS_CA:-}"

HIVE_CERT="${HIVE_CLIENT_CERT:-${TLS_CERT}}"
HIVE_KEY="${HIVE_CLIENT_KEY:-${TLS_KEY}}"
HIVE_CA="${HIVE_CA_CERT:-${TLS_CA}}"
validate_tls_pair "Hive" "${HIVE_CERT}" "${HIVE_KEY}"

HIVE_TOKEN_FILE_VAL="${HIVE_TOKEN_FILE:-}"
HIVE_TOKEN_DIRECT="${HIVE_TOKEN:-}"
HIVE_BEARER=""
if [ -n "${HIVE_TOKEN_FILE_VAL}" ]; then
  HIVE_BEARER=$(trim_secret_file "${HIVE_TOKEN_FILE_VAL}")
elif [ -n "${HIVE_TOKEN_DIRECT}" ]; then
  HIVE_BEARER="${HIVE_TOKEN_DIRECT}"
fi

if [ -z "${HIVE_CERT}" ] && [ -z "${HIVE_BEARER}" ]; then
  echo "adjutant: Hive auth required (set HIVE_CLIENT_CERT+HIVE_CLIENT_KEY or HIVE_TOKEN_FILE/HIVE_TOKEN)" >&2
  exit 1
fi

HIVE_HOST="${ADJUTANT_HIVE_HOST:-hive.nexus}"
HIVE_PORT="${ADJUTANT_HIVE_PORT:-17000}"
if [ -n "${HIVE_URL:-}" ]; then
  HIVE_BASE_URL="${HIVE_URL%/}"
elif [ -n "${HIVE_CERT}" ] || [ -n "${HIVE_CA}" ]; then
  HIVE_BASE_URL="https://${HIVE_HOST}:${HIVE_PORT}"
else
  HIVE_BASE_URL="http://${HIVE_HOST}:${HIVE_PORT}"
fi

SHARKFIN_DAEMON_ADDR="${SHARKFIN_DAEMON:-${ADJUTANT_SHARKFIN_DAEMON:-sharkfin.nexus:16000}}"
SF_CERT="${SHARKFIN_CLIENT_CERT:-${TLS_CERT}}"
SF_KEY="${SHARKFIN_CLIENT_KEY:-${TLS_KEY}}"
SF_CA="${SHARKFIN_CA_CERT:-${TLS_CA}}"
validate_tls_pair "Sharkfin" "${SF_CERT}" "${SF_KEY}"

SF_API_KEY=""
if [ -n "${SHARKFIN_CREDENTIALS_FILE:-}" ]; then
  SF_API_KEY=$(trim_secret_file "${SHARKFIN_CREDENTIALS_FILE}")
elif [ -n "${SHARKFIN_TOKEN_FILE:-}" ]; then
  SF_API_KEY=$(trim_secret_file "${SHARKFIN_TOKEN_FILE}")
elif [ -n "${SHARKFIN_API_KEY:-}" ]; then
  SF_API_KEY="${SHARKFIN_API_KEY}"
fi

if [ -z "${SF_CERT}" ] && [ -z "${SF_API_KEY}" ]; then
  echo "adjutant: Sharkfin auth required (set SHARKFIN_CLIENT_CERT+SHARKFIN_CLIENT_KEY or SHARKFIN_CREDENTIALS_FILE/SHARKFIN_TOKEN_FILE/SHARKFIN_API_KEY)" >&2
  exit 1
fi

# --- 2. Fetch identity from Hive with bounded boot DNS retry ---

RETRY_ATTEMPTS="${ADJUTANT_HIVE_RETRY_ATTEMPTS:-10}"
RETRY_INTERVAL="${ADJUTANT_HIVE_RETRY_INTERVAL:-2}"

me_tmp=$(mktemp "${TMPDIR:-/tmp}/adjutant-me.XXXXXX")
trap 'rm -f "${me_tmp}"' EXIT

fetch_hive_me() {
  url="$1"
  set -- -sS --connect-timeout 5 --max-time 10 -o "${me_tmp}" -w '%{http_code}'
  case "${url}" in
    https://*) set -- "$@" --tlsv1.3 ;;
  esac
  if [ -n "${HIVE_CERT}" ]; then
    set -- "$@" --cert "${HIVE_CERT}" --key "${HIVE_KEY}"
  fi
  if [ -n "${HIVE_CA}" ]; then
    set -- "$@" --cacert "${HIVE_CA}"
  fi
  if [ -n "${HIVE_BEARER}" ]; then
    printf 'header = "Authorization: Bearer %s"\n' "${HIVE_BEARER}" | curl -K - "$@" "${url}"
  else
    curl "$@" "${url}" </dev/null
  fi
}

hive_me_url="${HIVE_BASE_URL}/v1/agents/me"
attempt=1
me_json=""
while [ "${attempt}" -le "${RETRY_ATTEMPTS}" ]; do
  http_code=$(fetch_hive_me "${hive_me_url}" || printf '000')
  case "${http_code}" in
    2??)
      me_json=$(cat "${me_tmp}")
      break
      ;;
    4??)
      echo "adjutant: ${hive_me_url} rejected request with HTTP ${http_code} — aborting" >&2
      exit 1
      ;;
    *)
      if [ "${attempt}" -lt "${RETRY_ATTEMPTS}" ]; then
        echo "adjutant: waiting for ${hive_me_url} (attempt ${attempt}/${RETRY_ATTEMPTS}, status=${http_code})" >&2
        sleep "${RETRY_INTERVAL}"
      fi
      ;;
  esac
  attempt=$((attempt + 1))
done

if [ -z "${me_json}" ]; then
  echo "adjutant: failed to fetch ${hive_me_url} after ${RETRY_ATTEMPTS} attempt(s) — aborting" >&2
  exit 1
fi

agent_name=$(printf '%s' "${me_json}" | jq -r '.Name // ""')
agent_runtime=$(printf '%s' "${me_json}" | jq -r '.Runtime // ""')
agent_model=$(printf '%s' "${me_json}" | jq -r '.Model // ""')

# --- 3. Runtime gate ---

expected_runtime="claude-cli"
if [ "${agent_runtime}" != "${expected_runtime}" ]; then
  echo "adjutant: this image is the '${expected_runtime}' variant, but Hive says agent '${agent_name}' is runtime='${agent_runtime}'." >&2
  echo "adjutant: refusing to run the wrong variant. Either deploy the matching adjutant image or update the agent record in Hive." >&2
  exit 2
fi

echo "adjutant: bootstrapped as ${agent_name} (runtime=${agent_runtime}, model=${agent_model:-<unset>})"

# --- 4. MCP server config (mode 0600, env blocks only) ---

CLAUDE_CONFIG="${ADJUTANT_CLAUDE_CONFIG:-/root/.claude.json}"
CLAUDE_CREDS="${ADJUTANT_CLAUDE_CREDS:-/root/.claude/.credentials.json}"
LOOP_BIN="${ADJUTANT_LOOP_BIN:-/usr/local/bin/agent-loop}"

hive_env_token=""
if [ -z "${HIVE_TOKEN_FILE_VAL}" ]; then
  hive_env_token="${HIVE_TOKEN_DIRECT}"
fi

mkdir -p "$(dirname "${CLAUDE_CONFIG}")"
(
  umask 077
  jq -n \
    --arg sf_daemon "${SHARKFIN_DAEMON_ADDR}" \
    --arg sf_cert "${SF_CERT}" \
    --arg sf_key "${SF_KEY}" \
    --arg sf_ca "${SF_CA}" \
    --arg sf_api_key "${SF_API_KEY}" \
    --arg hive_url "${HIVE_BASE_URL}" \
    --arg hive_cert "${HIVE_CERT}" \
    --arg hive_key "${HIVE_KEY}" \
    --arg hive_ca "${HIVE_CA}" \
    --arg hive_token "${hive_env_token}" \
    --arg hive_token_file "${HIVE_TOKEN_FILE_VAL}" '
    def non_empty: with_entries(select(.value != ""));
    {
      mcpServers: {
        sharkfin: {
          command: "/usr/local/bin/sharkfin",
          args: ["mcp-bridge", "--log-level", "disabled"],
          env: ({
            SHARKFIN_DAEMON: $sf_daemon,
            SHARKFIN_CLIENT_CERT: $sf_cert,
            SHARKFIN_CLIENT_KEY: $sf_key,
            SHARKFIN_CA_CERT: $sf_ca,
            SHARKFIN_API_KEY: $sf_api_key
          } | non_empty)
        },
        hive: {
          command: "/usr/local/bin/hive",
          args: ["mcp-bridge", "--log-level", "disabled"],
          env: ({
            HIVE_URL: $hive_url,
            HIVE_CLIENT_CERT: $hive_cert,
            HIVE_CLIENT_KEY: $hive_key,
            HIVE_CA_CERT: $hive_ca,
            HIVE_TOKEN: $hive_token,
            HIVE_TOKEN_FILE: $hive_token_file
          } | non_empty)
        }
      }
    }' > "${CLAUDE_CONFIG}"
)
chmod 600 "${CLAUDE_CONFIG}"

if [ ! -f "${CLAUDE_CREDS}" ]; then
  echo "warning: ${CLAUDE_CREDS} not found — claude will fail to authenticate" >&2
fi

# --- 5. Ensure claude binary is available (tools mount or opt-in bootstrap) ---

TOOLS_DIR="${ADJUTANT_TOOLS_DIR:-/opt/workfort/tools}"
case ":${PATH}:" in
  *":${TOOLS_DIR}/bin:"*) ;;
  *) PATH="${TOOLS_DIR}/bin:${PATH}" ;;
esac
export PATH

if ! command -v claude >/dev/null 2>&1; then
  if [ "${ADJUTANT_RUNTIME_INSTALL_CLAUDE:-0}" = "1" ]; then
    install_root="${ADJUTANT_STATE_DIR:-/state}/claude"
    claude_install_cmd="${ADJUTANT_CLAUDE_INSTALL_CMD:-curl -fsSL https://claude.ai/install.sh | bash}"
    mkdir -p "${install_root}" "${install_root}/.local/bin"
    echo "adjutant: claude binary not found; ADJUTANT_RUNTIME_INSTALL_CLAUDE=1 — installing into ${install_root}" >&2
    if ! HOME="${install_root}" sh -c "${claude_install_cmd}"; then
      echo "adjutant: runtime install of claude failed" >&2
      exit 1
    fi
    PATH="${install_root}/.local/bin:${install_root}/bin:${PATH}"
    export PATH
    if ! command -v claude >/dev/null 2>&1; then
      echo "adjutant: claude still not found on PATH after runtime install" >&2
      exit 1
    fi
  else
    echo "adjutant: 'claude' binary not found on PATH (checked ${TOOLS_DIR}/bin). Mount shared tools at ${TOOLS_DIR} or set ADJUTANT_RUNTIME_INSTALL_CLAUDE=1." >&2
    exit 1
  fi
fi

# --- 6. Hand off to the loop, threading the model through ---

export ADJUTANT_MODEL="${agent_model}"
rm -f "${me_tmp}"
trap - EXIT
exec "${LOOP_BIN}"
