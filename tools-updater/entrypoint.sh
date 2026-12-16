#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# shellcheck disable=SC2016 # $names in the single-quoted filters are jq variables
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

# Machine-readable results of the current or last run (see README.md). Problems
# with this file only cause a warning: they never change the exit code.
RESULT_FILE="${TOOLS_DIR}/tools-updater-result.json"
results='{}'

# Handlers write a short reason here before each step that can fail.
TOOLS_REASON_FILE=$(mktemp "${TOOLS_DIR}/.tools-updater-reason.XXXXXX" || true)
export TOOLS_REASON_FILE
trap '[ -z "${TOOLS_REASON_FILE}" ] || rm -f "${TOOLS_REASON_FILE}"' EXIT

stop_requested=0
sleep_pid=""

handle_signal() {
  stop_requested=1
  if [ -n "${sleep_pid}" ]; then
    kill "${sleep_pid}" 2>/dev/null || true
  fi
}

trap handle_signal TERM INT

now() { date -u +%Y-%m-%dT%H:%M:%SZ; }

# Apply a jq filter to the results and replace the result file atomically.
# Usage: update_results [jq options...] <filter>
update_results() {
  local next tmp
  if ! next=$(jq "$@" <<<"${results}"); then
    echo "tools-updater: warning: could not update the results" >&2
    return 0
  fi
  results="${next}"
  if tmp=$(mktemp "${TOOLS_DIR}/.tools-updater-result.XXXXXX"); then
    if printf '%s\n' "${results}" > "${tmp}" && chmod 0644 "${tmp}" && mv -Tf "${tmp}" "${RESULT_FILE}"; then
      return 0
    fi
    rm -f "${tmp}"
  fi
  echo "tools-updater: warning: could not write ${RESULT_FILE}" >&2
}

# Installed version of a tool; empty when it is not installed. The links carry
# the version (<tool>/current -> versions/<ver>, bin/claude -> .../versions/<ver>);
# only tools with another layout are asked with --version.
installed_version() {
  local tool="$1" bin="${TOOLS_DIR}/bin/$1" link
  [ -x "${bin}" ] || return 0
  for link in "${TOOLS_DIR}/${tool}/current" "${bin}"; do
    link=$(readlink "${link}" || true)
    if [[ "${link}" =~ (^|/)versions/([^/]+)$ ]]; then
      printf '%s' "${BASH_REMATCH[2]}"
      return 0
    fi
  done
  link=$(timeout 10 "${bin}" --version 2>/dev/null </dev/null | head -n1 | grep -oE '[0-9][A-Za-z0-9._-]*' | head -n1 || true)
  printf '%s' "${link:-unknown}"
}

failure_reason() {
  local reason=""
  if [ -n "${TOOLS_REASON_FILE}" ]; then
    reason=$(head -n1 "${TOOLS_REASON_FILE}" 2>/dev/null | tr -d '[:cntrl:]' | cut -c1-200 || true)
  fi
  printf '%s' "${reason:-$1}"
}

# finish_tool <index> <state> <version> <reason>
finish_tool() {
  update_results --argjson i "$1" --arg state "$2" --arg version "$3" --arg reason "$4" --arg now "$(now)" \
    '.tools[$i] |= (.state = $state
      | .version = (if $version == "" then null else $version end)
      | .reason = (if $reason == "" then null else $reason end)
      | .finished_at = $now)'
}

# Start a new result file: enabled tools are pending, other tools that have a
# handler are skipped (with the version that is installed, if any).
start_results() {
  local handler tool version
  local -a skipped=()
  for handler in "${HANDLERS_DIR}"/*.sh; do
    [ -x "${handler}" ] || continue
    tool=$(basename "${handler}" .sh)
    [[ " $* " == *" ${tool} "* ]] && continue
    version=$(installed_version "${tool}")
    skipped+=("${tool}=${version}")
  done
  results='{}'
  update_results --arg now "$(now)" --argjson enabled "$#" \
    '{schema: 1, started_at: $now, finished_at: null,
      tools: ([$ARGS.positional[:$enabled][]
          | {name: ., state: "pending", version: null, reason: null, started_at: null, finished_at: null}]
        + [$ARGS.positional[$enabled:][] | split("=")
          | {name: .[0], state: "skipped", version: (if .[1] == "" then null else .[1] end),
             reason: "not selected in TOOLS_ENABLED", started_at: null, finished_at: $now}])}' \
    --args -- "$@" "${skipped[@]}"
}

run_once() {
  local tool handler before after state rc
  local failures=0
  local ran=0
  local i=-1
  local -a tools=()

  read -r -d '' -a tools <<<"${TOOLS_ENABLED//,/ }" || true
  start_results "${tools[@]}"

  for tool in "${tools[@]}"; do
    i=$((i + 1))
    if [[ ! "${tool}" =~ ^[a-z0-9][a-z0-9_-]*$ ]]; then
      echo "tools-updater: invalid tool identifier '${tool}'" >&2
      failures=$((failures + 1))
      finish_tool "${i}" failed "" "not a valid tool name"
      continue
    fi

    handler="${HANDLERS_DIR}/${tool}.sh"
    if [ ! -x "${handler}" ]; then
      echo "tools-updater: missing or non-executable handler ${handler}" >&2
      failures=$((failures + 1))
      finish_tool "${i}" failed "$(installed_version "${tool}")" "this updater has no handler for the tool"
      continue
    fi

    ran=$((ran + 1))
    echo "tools-updater: updating ${tool} -> ${TOOLS_DIR}" >&2
    before=$(installed_version "${tool}")
    update_results --argjson i "${i}" --arg version "${before}" --arg now "$(now)" \
      '.tools[$i] |= (.state = "running" | .started_at = $now
        | .version = (if $version == "" then null else $version end))'
    [ -z "${TOOLS_REASON_FILE}" ] || : > "${TOOLS_REASON_FILE}" || true

    rc=0
    "${handler}" "${TOOLS_DIR}" || rc=$?
    after=$(installed_version "${tool}")
    if [ "${rc}" -ne 0 ]; then
      echo "tools-updater: handler failed for ${tool}" >&2
      failures=$((failures + 1))
      finish_tool "${i}" failed "${after}" "$(failure_reason "the handler stopped with exit code ${rc}")"
      continue
    fi
    if [ -z "${before}" ]; then
      state=installed
    elif [ "${before}" != "${after}" ]; then
      state=updated
    else
      state=unchanged
    fi
    finish_tool "${i}" "${state}" "${after}" ""
  done

  update_results --arg now "$(now)" '.finished_at = $now'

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
