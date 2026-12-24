#!/bin/sh
# SPDX-License-Identifier: Apache-2.0
#
# Runtime supervisor of the combined image (wi_740014f0; design wi_35d4a65b).
# It starts the Adjutant runtime the Hive profile names and starts the other
# one when a saved profile revision changes the runtime, so a runtime switch
# never needs another image or a Hive replacement.
#
#   supervise [default-runtime] [args...]
#
# The first runner is ADJUTANT_RUNTIME, else default-runtime, else adjutant-acp
# if ADJUTANT_ACP_MODE names an ACP agent, else adjutant-native.
# A runner that sees a profile naming the other runtime, at boot or at a turn
# boundary, writes that runtime to ADJUTANT_RUNTIME_SWITCH_FILE and exits 75
# (internal/runtimeswitch); the runner then started boots from the same Hive
# profile and reports its applied_profile_revision. Any other exit ends the
# supervisor with the runner's exit code. The runner gets
# ADJUTANT_ACTIVE_RUNTIME (read by the adjutant and websearch commands) and,
# unless ADJUTANT_BOOTSTRAP_FILE is set, its runtime's bootstrap. One-shot subcommands (adjutant
# skills, jobs, ...) are run by the runtime binaries directly, not by this.
set -eu

bindir=${ADJUTANT_BIN_DIR:-/usr/local/bin}
bootstrap_dir=/etc/adjutant
max_quick=${ADJUTANT_RUNTIME_SWITCH_MAX:-5} # back-to-back switches before giving up
quick_secs=30

canonical() {
  case "$1" in
    adjutant-native | native | adjutant-openai | openai) echo adjutant-native ;;
    adjutant-acp | acp) echo adjutant-acp ;;
    *) return 1 ;;
  esac
}

default=adjutant-native
if [ -n "${ADJUTANT_ACP_MODE:-}" ]; then
  default=adjutant-acp
fi
if [ "$#" -gt 0 ] && canonical "$1" >/dev/null 2>&1; then
  default=$1
  shift
fi
runtime=${ADJUTANT_RUNTIME:-$default}
if ! runtime=$(canonical "$runtime"); then
  echo "adjutant-supervise: unknown runtime ${ADJUTANT_RUNTIME:-$default} (adjutant-native or adjutant-acp)" >&2
  exit 2
fi

# The switch file stays out of world-writable /tmp (wi_b3fc4cb1): the runner's
# own directory, else the state directory, else (unit tests) TMPDIR.
switch_dir() {
  # $1: directory to create with mode 0700 when its parent is writable.
  parent=$(dirname "$1")
  [ -d "$parent" ] && [ -w "$parent" ] || return 1
  (umask 077 && mkdir -p "$1") 2>/dev/null || return 1
  [ -w "$1" ]
}
if [ -z "${ADJUTANT_RUNTIME_SWITCH_FILE:-}" ]; then
  state_dir=${ADJUTANT_STATE_DIR:-/state}
  if switch_dir /var/lib/adjutant/tmp; then
    ADJUTANT_RUNTIME_SWITCH_FILE=/var/lib/adjutant/tmp/runtime-switch.$$
  elif switch_dir "$state_dir/run"; then
    ADJUTANT_RUNTIME_SWITCH_FILE=$state_dir/run/runtime-switch.$$
  else
    ADJUTANT_RUNTIME_SWITCH_FILE=${TMPDIR:-/tmp}/adjutant-runtime-switch.$$
  fi
fi
export ADJUTANT_RUNTIME_SWITCH_FILE
rm -f "$ADJUTANT_RUNTIME_SWITCH_FILE"

# Forward stop signals to the runner, which drains and hands off as usual.
child=
forward() {
  if [ -n "$child" ]; then
    kill -s "$1" "$child" 2>/dev/null || true
  fi
}
trap 'forward TERM' TERM
trap 'forward INT' INT
trap 'forward HUP' HUP

quick=0
while :; do
  started=$(date +%s)
  bootstrap=${ADJUTANT_BOOTSTRAP_FILE:-}
  if [ -z "$bootstrap" ] && [ -f "$bootstrap_dir/bootstrap-$runtime.md" ]; then
    bootstrap="$bootstrap_dir/bootstrap-$runtime.md"
  fi
  ADJUTANT_ACTIVE_RUNTIME=$runtime ADJUTANT_BOOTSTRAP_FILE=${bootstrap:-/etc/adjutant/bootstrap.md} \
    "$bindir/$runtime" "$@" &
  child=$!
  code=0
  # wait returns early (>128) when a trapped signal arrives; wait again.
  while :; do
    code=0
    wait "$child" || code=$?
    if kill -0 "$child" 2>/dev/null; then
      continue
    fi
    break
  done
  child=
  if [ "$code" != 75 ] || [ ! -s "$ADJUTANT_RUNTIME_SWITCH_FILE" ]; then
    rm -f "$ADJUTANT_RUNTIME_SWITCH_FILE"
    exit "$code"
  fi
  next=$(head -n 1 "$ADJUTANT_RUNTIME_SWITCH_FILE")
  rm -f "$ADJUTANT_RUNTIME_SWITCH_FILE"
  if ! next=$(canonical "$next"); then
    echo "adjutant-supervise: $runtime asked for an unknown runtime; exiting" >&2
    exit 1
  fi
  if [ $(($(date +%s) - started)) -lt "$quick_secs" ]; then
    quick=$((quick + 1))
  else
    quick=0
  fi
  if [ "$quick" -ge "$max_quick" ]; then
    echo "adjutant-supervise: $quick runtime switches in a row without settling; exiting" >&2
    exit 1
  fi
  echo "adjutant-supervise: switching from $runtime to $next" >&2
  runtime=$next
  # A pin from the previous image no longer applies: the profile decides.
  unset ADJUTANT_EXPECTED_RUNTIME
done
