#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
set -euo pipefail

# Enforce 0755 dirs / 0644 files (plus explicit 0755 on binaries) so shared
# tools volumes exported over NFSv4.2 root_squash remain readable and
# executable by rootless peer-node containers.
umask 0022

TOOLS_DIR="${ADJUTANT_TOOLS_DIR:-/opt/workfort/tools}"
HANDLERS_DIR="${TOOLS_HANDLERS_DIR:-/usr/local/lib/adjutant-tools-updater/tools}"
TOOLS_ENABLED="${TOOLS_ENABLED:-claude,agy,claude-agent-acp,voidable,sharkfin}"
UPDATE_INTERVAL="${UPDATE_INTERVAL:-0}"
TOOLS_FAIL_ON_ERROR="${TOOLS_FAIL_ON_ERROR:-0}"

export ADJUTANT_TOOLS_DIR="${TOOLS_DIR}"

mkdir -p "${TOOLS_DIR}" "${TOOLS_DIR}/bin"
chmod 0755 "${TOOLS_DIR}" "${TOOLS_DIR}/bin"

stop_requested=0
sleep_pid=""

handle_signal() {
  stop_requested=1
  if [ -n "${sleep_pid}" ]; then
    kill "${sleep_pid}" 2>/dev/null || true
  fi
}

trap handle_signal TERM INT

run_once() {
  local raw_list="${TOOLS_ENABLED//,/ }"
  local tool handler
  local failures=0
  local ran=0

  for tool in ${raw_list}; do
    [ -z "${tool}" ] && continue
    if [[ ! "${tool}" =~ ^[a-z0-9][a-z0-9_-]*$ ]]; then
      echo "tools-updater: invalid tool identifier '${tool}'" >&2
      failures=$((failures + 1))
      continue
    fi

    handler="${HANDLERS_DIR}/${tool}.sh"
    if [ ! -x "${handler}" ]; then
      echo "tools-updater: missing or non-executable handler ${handler}" >&2
      failures=$((failures + 1))
      continue
    fi

    ran=$((ran + 1))
    echo "tools-updater: updating ${tool} -> ${TOOLS_DIR}" >&2
    if ! "${handler}" "${TOOLS_DIR}"; then
      echo "tools-updater: handler failed for ${tool}" >&2
      failures=$((failures + 1))
    fi
  done

  if [ "${ran}" -eq 0 ] && [ "${failures}" -eq 0 ]; then
    echo "tools-updater: no tools enabled in TOOLS_ENABLED='${TOOLS_ENABLED}'" >&2
  fi

  return "${failures}"
}

if ! [[ "${UPDATE_INTERVAL}" =~ ^[0-9]+$ ]]; then
  echo "tools-updater: UPDATE_INTERVAL must be a non-negative integer (seconds), got '${UPDATE_INTERVAL}'" >&2
  exit 2
fi

if [ "${UPDATE_INTERVAL}" -eq 0 ]; then
  run_once
  exit $?
fi

while [ "${stop_requested}" -eq 0 ]; do
  if ! run_once; then
    if [ "${TOOLS_FAIL_ON_ERROR}" = "1" ]; then
      exit 1
    fi
    echo "tools-updater: cycle finished with errors; retrying in ${UPDATE_INTERVAL}s" >&2
  fi

  [ "${stop_requested}" -ne 0 ] && break

  sleep "${UPDATE_INTERVAL}" &
  sleep_pid=$!
  wait "${sleep_pid}" 2>/dev/null || true
  sleep_pid=""
done
