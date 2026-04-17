#!/bin/sh
# SPDX-License-Identifier: GPL-3.0-or-later
#
# Long-running responder loop. Each iteration is a fresh `claude -p`
# invocation; it executes the bootstrap prompt and exits. The loop relaunches
# it. Per-iteration freshness is intentional — sharkfin's wait_for_messages
# is the only blocking primitive we need.
#
# Runs as PID 1 inside the container, so it must handle SIGTERM: without a
# trap, `sh` waits for the foreground child to exit before processing signals,
# which means a `docker stop` (or `nexusctl vm stop`) blocks for the full
# wait_for_messages timeout on every shutdown.

set -u

PROMPT=/etc/adjutant/bootstrap.md
LOG=/var/log/adjutant.log

# Assemble optional --model flag. The entrypoint exports ADJUTANT_MODEL from
# Hive's /v1/agents/me response; if the agent record has no model set, fall
# back to Claude Code's built-in default.
model_args=""
if [ -n "${ADJUTANT_MODEL:-}" ]; then
  model_args="--model ${ADJUTANT_MODEL}"
fi

child=""
shutdown() {
  if [ -n "$child" ] && kill -0 "$child" 2>/dev/null; then
    kill -TERM "$child" 2>/dev/null
    wait "$child" 2>/dev/null
  fi
  exit 143
}
trap shutdown TERM INT

while true; do
  # shellcheck disable=SC2086  # intentional word splitting on model_args
  HOME=/root claude -p "$(cat "$PROMPT")" $model_args \
    --output-format text \
    --allowedTools 'mcp__sharkfin__*' \
    --allowedTools 'mcp__hive__*' \
    --allowedTools 'Read' \
    --allowedTools 'Edit' \
    --allowedTools 'Write' \
    --allowedTools 'Bash' >> "$LOG" 2>&1 &
  child=$!
  wait "$child"
  child=""
  # Brief pause prevents a hot loop if claude exits immediately on a
  # misconfiguration (missing credentials, bad token, etc.).
  sleep 1
done
