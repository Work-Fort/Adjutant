#!/bin/sh
# SPDX-License-Identifier: Apache-2.0
#
# Start step (design wi_b3fc4cb1). The image starts as root.
#
# adjutant-native gets root unchanged (wi_65ffa00d): the runner drops itself to
# adjutant 999:999 and runs every tool as agent 1000:1000 (no groups, no
# capabilities, no_new_privs).
#
# Everything else (adjutant-acp, the combined image's supervisor) keeps the
# interim switch of wi_67154c95: a root start runs it as the agent user
# 1000:1000 with no groups, no capabilities and no_new_privs. adjutant-acp
# cannot take root yet: its provider CLI runs as 1000 and shares its config
# folders (CLAUDE_CONFIG_DIR, the Gemini and Copilot folders) with the runner,
# which would put them under the runner's private /var/lib/adjutant/state.
#
# A start as any other user (docker run --user 1000:1000) runs the command
# unchanged. Keep this file the same in acp/ and native/.
set -eu
if [ "$(id -u)" = 0 ] && [ "${1:-}" != /usr/local/bin/adjutant-native ]; then
  exec /usr/bin/setpriv --reuid=1000 --regid=1000 --clear-groups \
    --inh-caps=-all --ambient-caps=-all --bounding-set=-all --no-new-privs \
    -- "$@"
fi
exec "$@"
