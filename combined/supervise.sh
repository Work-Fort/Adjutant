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
#
# In the image this starts as root and stays root; the runners it starts drop to
# their own user themselves (wi_fb723ad1).
set -eu

# The image's PATH starts with folders that tools can write. The supervisor uses
# system programs only; the runner gets the image's PATH for its tools.
tool_path=${PATH:-/usr/bin:/bin}
PATH=/usr/bin:/bin

bindir=/usr/local/bin
bootstrap_dir=/etc/adjutant
runner_home=/var/lib/adjutant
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

# The switch file is in a private directory of the runner, never in a
# world-writable one such as /tmp (wi_b3fc4cb1). as_runner runs a command that
# works in there.
if [ "$(/usr/bin/id -u)" = 0 ]; then
  # Root start (the image): always the runner user's own directory, whatever the
  # environment says. That user can write it, so root never works in it: all of
  # it runs as the runner user without capabilities. Root only fixes the owner
  # of the directory above, whose parent only root can write.
  as_runner() {
    /usr/bin/setpriv --reuid=999 --regid=999 --clear-groups \
      --inh-caps=-all --ambient-caps=-all --bounding-set=-all --no-new-privs -- "$@"
  }
  if [ -L "$runner_home" ]; then
    echo "adjutant-supervise: $runner_home is a symlink; exiting" >&2
    exit 1
  fi
  [ -d "$runner_home" ] || mkdir -m 0700 "$runner_home"
  chown -h 999:999 "$runner_home"
  chmod 0700 "$runner_home"
  # shellcheck disable=SC2016 # expanded by the inner shell
  if ! as_runner /bin/sh -c '
    [ ! -L "$1" ] || exit 1
    [ -d "$1" ] || mkdir -m 0700 "$1" || exit 1
    chmod 0700 "$1" && [ -w "$1" ]' sh "$runner_home/tmp"; then
    echo "adjutant-supervise: $runner_home/tmp is not a directory of the runner; exiting" >&2
    exit 1
  fi
  ADJUTANT_RUNTIME_SWITCH_FILE=$runner_home/tmp/runtime-switch
else
  # Started as an ordinary user (docker run --user): the runner is this user.
  as_runner() { "$@"; }
  switch_dir() {
    # $1: directory to create with mode 0700 when its parent is writable.
    parent=$(dirname "$1")
    [ -d "$parent" ] && [ -w "$parent" ] || return 1
    (umask 077 && mkdir -p "$1") 2>/dev/null || return 1
    [ -w "$1" ]
  }
  if [ -z "${ADJUTANT_RUNTIME_SWITCH_FILE:-}" ]; then
    state_dir=${ADJUTANT_STATE_DIR:-/state}
    if switch_dir "$runner_home/tmp"; then
      ADJUTANT_RUNTIME_SWITCH_FILE=$runner_home/tmp/runtime-switch.$$
    elif switch_dir "$state_dir/run"; then
      ADJUTANT_RUNTIME_SWITCH_FILE=$state_dir/run/runtime-switch.$$
    else
      ADJUTANT_RUNTIME_SWITCH_FILE=${TMPDIR:-/tmp}/adjutant-runtime-switch.$$
    fi
  fi
fi
export ADJUTANT_RUNTIME_SWITCH_FILE
as_runner rm -f "$ADJUTANT_RUNTIME_SWITCH_FILE"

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
  PATH=$tool_path ADJUTANT_ACTIVE_RUNTIME=$runtime ADJUTANT_BOOTSTRAP_FILE=${bootstrap:-/etc/adjutant/bootstrap.md} \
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
  # Read by adjutant-native (runtimeswitch.Take), which accepts only a plain file
  # with exactly one runtime name, and deletes it.
  next=
  if [ "$code" = 75 ]; then
    if ! next=$(as_runner "$bindir/adjutant-native" __adjutant-take-switch "$ADJUTANT_RUNTIME_SWITCH_FILE"); then
      echo "adjutant-supervise: $runtime left an unusable switch request; exiting" >&2
      exit 1
    fi
  else
    as_runner rm -f "$ADJUTANT_RUNTIME_SWITCH_FILE" || true
  fi
  if [ -z "$next" ]; then
    exit "$code"
  fi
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
