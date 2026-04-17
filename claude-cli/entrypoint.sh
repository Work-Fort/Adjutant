#!/bin/sh
# SPDX-License-Identifier: GPL-3.0-or-later
#
# Adjutant entrypoint for the claude-cli variant. Steps:
#
# 1. Validate required runtime config.
# 2. Fetch the agent's record from Hive (/v1/agents/me). Refuse to run if
#    Hive says this agent's runtime is anything other than "claude-cli" —
#    the image does not know how to be a different runtime, and silently
#    running the wrong variant would diverge Hive's source of truth from
#    what is actually deployed.
# 3. Write the MCP server config for the Sharkfin and Hive bridges.
# 4. Hand off to the responder loop with the resolved model passed through.

set -eu

: "${ADJUTANT_TOKEN:?ADJUTANT_TOKEN is required (Passport API key — the agent's identity is resolved from it)}"

SHARKFIN_DAEMON="${ADJUTANT_SHARKFIN_DAEMON:-sharkfin.nexus:16000}"
HIVE_HOST="${ADJUTANT_HIVE_HOST:-hive.nexus}"
HIVE_PORT="${ADJUTANT_HIVE_PORT:-17000}"

# --- 1. Fetch identity from Hive ---

hive_me_url="http://${HIVE_HOST}:${HIVE_PORT}/v1/agents/me"
me_json=$(curl -fsS -H "Authorization: Bearer ${ADJUTANT_TOKEN}" "${hive_me_url}" || true)
if [ -z "${me_json}" ]; then
  echo "adjutant: failed to fetch ${hive_me_url} — aborting" >&2
  exit 1
fi

agent_name=$(printf '%s' "${me_json}" | jq -r '.Name // ""')
agent_runtime=$(printf '%s' "${me_json}" | jq -r '.Runtime // ""')
agent_model=$(printf '%s' "${me_json}" | jq -r '.Model // ""')

# --- 2. Runtime gate ---

expected_runtime="claude-cli"
if [ "${agent_runtime}" != "${expected_runtime}" ]; then
  echo "adjutant: this image is the '${expected_runtime}' variant, but Hive says agent '${agent_name}' is runtime='${agent_runtime}'." >&2
  echo "adjutant: refusing to run the wrong variant. Either deploy the matching adjutant image or update the agent record in Hive." >&2
  exit 2
fi

echo "adjutant: bootstrapped as ${agent_name} (runtime=${agent_runtime}, model=${agent_model:-<unset>})"

# --- 3. MCP server config ---
#
# Tokens go in the per-server env block, never in argv (visible via
# /proc/<pid>/cmdline and `ps`).
cat > /root/.claude.json <<EOF
{
  "mcpServers": {
    "sharkfin": {
      "command": "/usr/local/bin/sharkfin",
      "args": ["mcp-bridge", "--daemon", "${SHARKFIN_DAEMON}", "--log-level", "disabled"],
      "env": {"SHARKFIN_API_KEY": "${ADJUTANT_TOKEN}"}
    },
    "hive": {
      "command": "/usr/local/bin/hive",
      "args": ["mcp-bridge", "--host", "${HIVE_HOST}", "--port", "${HIVE_PORT}", "--log-level", "disabled"],
      "env": {"HIVE_PASSPORT_TOKEN": "${ADJUTANT_TOKEN}"}
    }
  }
}
EOF

# Operator must mount Claude credentials at /root/.claude/.credentials.json.
if [ ! -f /root/.claude/.credentials.json ]; then
  echo "warning: /root/.claude/.credentials.json not found — claude will fail to authenticate" >&2
fi

# --- 4. Hand off to the loop, threading the model through. ---
export ADJUTANT_MODEL="${agent_model}"
exec /usr/local/bin/agent-loop
