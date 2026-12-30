#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
#
# adjutant and websearch in the combined image: run the binary of the runtime
# the supervisor started (ADJUTANT_ACTIVE_RUNTIME), under the name called.
# Commands run with docker or nexus exec do not inherit it from the supervisor
# and fall back to the runtime the supervisor starts first: ADJUTANT_RUNTIME,
# else adjutant-acp if ADJUTANT_ACP_MODE is set, else adjutant-native.
set -euo pipefail
case "${ADJUTANT_ACTIVE_RUNTIME:-${ADJUTANT_RUNTIME:-${ADJUTANT_ACP_MODE:+adjutant-acp}}}" in
  adjutant-acp | acp) bin=/usr/local/bin/adjutant-acp ;;
  *) bin=/usr/local/bin/adjutant-native ;;
esac
exec -a "$(basename "$0")" "$bin" "$@"
