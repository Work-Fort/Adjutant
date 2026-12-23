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
NETWORK_SCRIPT="${TOOLS_NETWORK_SCRIPT:-/usr/local/lib/adjutant-tools-updater/network.mjs}"
TOOLS_ENABLED="${TOOLS_ENABLED:-claude,agy,claude-agent-acp,voidable,sharkfin}"
UPDATE_INTERVAL="${UPDATE_INTERVAL:-0}"
TOOLS_FAIL_ON_ERROR="${TOOLS_FAIL_ON_ERROR:-0}"
TOOLS_LOCK_TIMEOUT="${TOOLS_LOCK_TIMEOUT:-300}"
TOOLS_KEEP_VERSIONS="${TOOLS_KEEP_VERSIONS:-0}"

export ADJUTANT_TOOLS_DIR="${TOOLS_DIR}"

# Shared permission helpers: next to this script in the source tree
# (lib/perms.sh), in the library folder in the image.
TOOLS_LIB_DIR="${TOOLS_LIB_DIR:-}"
if [ -z "${TOOLS_LIB_DIR}" ]; then
  TOOLS_LIB_DIR="$(dirname "$(readlink -f "${BASH_SOURCE[0]}")")/lib"
  [ -f "${TOOLS_LIB_DIR}/perms.sh" ] || TOOLS_LIB_DIR=/usr/local/lib/adjutant-tools-updater/lib
fi
# shellcheck source-path=SCRIPTDIR source=lib/perms.sh
. "${TOOLS_LIB_DIR}/perms.sh"

# The image runs as 1000:1000. Stop early, with a hint, when that user cannot
# write to the tools folder (e.g. a rootless Podman mount owned by another UID).
if ! mkdir -p "${TOOLS_DIR}" 2>/dev/null || ! tu_require_writable "${TOOLS_DIR}"; then
  [ -d "${TOOLS_DIR}" ] || tu_uid_hint "${TOOLS_DIR}"
  exit 2
fi
mkdir -p "${TOOLS_DIR}/bin"
tu_ensure_dirs "${TOOLS_DIR}" "${TOOLS_DIR}/bin" || exit 2

# Machine-readable results of the current or last run (see README.md). Problems
# with this file only cause a warning: they never change the exit code.
RESULT_FILE="${TOOLS_DIR}/tools-updater-result.json"
results='{}'

# Handlers write a short reason here before each step that can fail.
TOOLS_REASON_FILE=$(mktemp "${TOOLS_DIR}/.tools-updater-reason.XXXXXX" || true)
export TOOLS_REASON_FILE
# A handler may name a version here that pruning must keep in this cycle (a
# version that was staged but not made current, see AGY_STAGE_ONLY).
TOOLS_PROTECT_VERSION_FILE=$(mktemp "${TOOLS_DIR}/.tools-updater-protect.XXXXXX" || true)
export TOOLS_PROTECT_VERSION_FILE
# Output of the current handler and bundles of certificates, for this user only.
WORK_DIR=$(mktemp -d "${TOOLS_DIR}/.tools-updater-work.XXXXXX" 2>/dev/null || mktemp -d)
trap 'rm -rf "${WORK_DIR}"; [ -z "${TOOLS_REASON_FILE}" ] || rm -f "${TOOLS_REASON_FILE}"; [ -z "${TOOLS_PROTECT_VERSION_FILE}" ] || rm -f "${TOOLS_PROTECT_VERSION_FILE}"' EXIT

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
# the version (<tool>/current -> versions/<ver>, bin/claude -> .../versions/<ver>
# or ../versions/<ver>/claude);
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
    if [[ "${link}" =~ ^\.\./versions/([^/]+)/claude$ ]]; then
      printf '%s' "${BASH_REMATCH[1]}"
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

# Text that must not get into the log: the proxy's address and credentials.
hidden=()

# Copy stdin to stdout without the hidden text.
hide_proxy() {
  local line text
  while IFS= read -r line || [ -n "${line}" ]; do
    for text in "${hidden[@]}"; do
      line="${line//"${text}"/[proxy]}"
    done
    printf '%s\n' "${line}"
  done
}

# Use the proxy and the extra certificates of a company network, if there are
# any, for everything that the handlers start. See network.mjs.
setup_network() {
  local record rc=0
  [ -n "${ADJUTANT_PROXY_FILE:-}${ADJUTANT_EXTRA_CA_FILE:-}" ] || return 0
  node "${NETWORK_SCRIPT}" "${WORK_DIR}" > "${WORK_DIR}/network" || rc=$?
  case "${rc}" in
    0) ;;
    3) refuse_to_run "the proxy settings are missing or not valid" ;;
    4) refuse_to_run "the extra certificates are missing or not valid" ;;
    *) refuse_to_run "the network settings could not be read" ;;
  esac
  while IFS= read -r -d '' record; do
    case "${record}" in
      "set "*) export "${record#set }" ;;
      "unset "*) unset "${record#unset }" ;;
      "hide "*) hidden+=("${record#hide }") ;;
    esac
  done < "${WORK_DIR}/network"
  rm -f "${WORK_DIR}/network"
}

# Report every selected tool as failed and stop.
refuse_to_run() {
  local i
  local -a tools=()
  read -r -d '' -a tools <<<"${TOOLS_ENABLED//,/ }" || true
  start_results "${tools[@]}"
  for i in "${!tools[@]}"; do
    finish_tool "${i}" failed "$(installed_version "${tools[i]}")" "$1"
  done
  update_results --arg now "$(now)" '.finished_at = $now'
  echo "tools-updater: $1; nothing was installed or updated" >&2
  exit 2
}

# The reason for a failure that the output of a handler puts down to a
# certificate or the proxy, or nothing. The patterns are those of curl, npm,
# Node.js, Bun, OpenSSL and Go.
network_reason() {
  local certificate='curl: \((60|77)\)|certificate (problem|verify failed|signed by unknown authority|has expired)|self[- ]signed certificate|unable to (get (local )?issuer|verify the first) certificate|SELF_SIGNED_CERT|UNABLE_TO_(GET_ISSUER_CERT|VERIFY_LEAF_SIGNATURE)|x509: '
  local proxy='curl: \((5|97)\)|proxyconnect|from proxy|CONNECT tunnel failed|Proxy Authentication Required|returned error: 407|\bE407\b|ERR_PROXY'
  if [ -n "${HTTPS_PROXY:-}${https_proxy:-}${HTTP_PROXY:-}${http_proxy:-}" ]; then
    # Behind a proxy, these are about the connection to the proxy. The first is
    # curl -f when the proxy refuses; an error from the server reads differently.
    proxy+='|curl: \(22\) HTTP response code said error|curl: \((7|28|56)\)|ECONNREFUSED|ECONNRESET|ENOTFOUND|EAI_AGAIN|ETIMEDOUT|ConnectionRefused'
  fi
  if grep -qiE "${certificate}" "$1"; then
    echo "a certificate is not trusted; the company's certificates may be missing"
  elif grep -qiE "${proxy}" "$1"; then
    echo "the proxy could not be reached or refused the connection"
  fi
}

# Only one updater works on a tools folder at a time: each cycle holds an
# exclusive lock on LOCK_FILE (file descriptor 9), and waits at most
# TOOLS_LOCK_TIMEOUT seconds for another run to release it.
LOCK_FILE="${TOOLS_DIR}/.updater.lock"
lock_timed_out=0

open_lock() {
  if ! { exec 9>>"${LOCK_FILE}"; } 2>/dev/null && ! { exec 9<"${LOCK_FILE}"; } 2>/dev/null; then
    echo "tools-updater: cannot open the lock file ${LOCK_FILE}" >&2
    exit 2
  fi
}

# The lock was not free in time. The result file belongs to the run that holds
# the lock, so it is left alone: only the log says what happened.
lock_failed() {
  echo "tools-updater: another tools-updater run held ${LOCK_FILE} for more than ${TOOLS_LOCK_TIMEOUT}s; nothing was installed or updated" >&2
}

run_once() {
  local rc=0
  lock_timed_out=0
  if ! flock -x -w "${TOOLS_LOCK_TIMEOUT}" 9; then
    lock_timed_out=1
    lock_failed
    return 1
  fi
  run_cycle || rc=$?
  flock -u 9 || true
  return "${rc}"
}

# With TOOLS_KEEP_VERSIONS=<n> (n > 0), delete all but n entries of
# <tool>/versions/. Kept first: the version that <tool>/current points to, then
# (n >= 2) the previous version <before>, and always the version a handler
# named in TOOLS_PROTECT_VERSION_FILE (staged, not current), then the most
# recently installed ones. Claude Code keeps its versions in <TOOLS_DIR>/versions/
# (current: where bin/claude points; left alone while bin/claude is a
# self-updating install), and claude-agent-acp also keeps every version that a
# staged Claude Code version is paired with. Pins in Hive profiles are not
# known here: keep enough versions for them. Runs under the lock; problems only
# cause a warning.
# Usage: prune_versions <tool> <version before the handler ran>
prune_versions() {
  local tool="$1" before="$2" tool_dir="${TOOLS_DIR}/$1" link current name protect="" extra pair
  local -a keep=() others=()
  [ "${TOOLS_KEEP_VERSIONS}" -gt 0 ] || return 0
  if [ "${tool}" = claude ]; then
    tool_dir="${TOOLS_DIR}"
    link=$(readlink "${TOOLS_DIR}/bin/claude" 2>/dev/null || true)
    [[ "${link}" =~ ^\.\./versions/([^/]+)/claude$ ]] || return 0
  else
    link=$(readlink "${tool_dir}/current" 2>/dev/null || true)
    [[ "${link}" =~ ^versions/([^/]+)$ ]] || return 0
  fi
  [ -d "${tool_dir}/versions" ] || return 0
  current="${BASH_REMATCH[1]}"
  [ -d "${tool_dir}/versions/${current}" ] || return 0

  keep=("${current}")
  if [ "${tool}" = claude-agent-acp ]; then
    # Connectors paired with a staged Claude Code version stay.
    for pair in "${TOOLS_DIR}"/versions/*/claude-agent-acp; do
      link=$(readlink "${pair}" 2>/dev/null || true)
      if [[ "${link}" =~ ^\.\./\.\./claude-agent-acp/versions/([^/]+)/ ]] \
          && [[ " ${keep[*]} " != *" ${BASH_REMATCH[1]} "* ]]; then
        keep+=("${BASH_REMATCH[1]}")
      fi
    done
  fi
  if [ "${TOOLS_KEEP_VERSIONS}" -ge 2 ] && [ -n "${before}" ] && [ "${before}" != "${current}" ] \
      && [ -d "${tool_dir}/versions/${before}" ]; then
    keep+=("${before}")
  fi
  if [ -n "${TOOLS_PROTECT_VERSION_FILE}" ]; then
    protect=$(head -n1 "${TOOLS_PROTECT_VERSION_FILE}" 2>/dev/null || true)
  fi
  if [[ "${protect}" =~ ^[A-Za-z0-9][A-Za-z0-9._-]*$ ]] && [ -d "${tool_dir}/versions/${protect}" ] \
      && [[ " ${keep[*]} " != *" ${protect} "* ]]; then
    keep+=("${protect}")
  fi
  # Newest first by modification time (installing a version writes into its
  # directory); hidden entries are never touched.
  while IFS= read -r -d '' name; do
    name="${name#* }"
    [[ " ${keep[*]} " == *" ${name} "* ]] && continue
    others+=("${name}")
  done < <(find "${tool_dir}/versions" -mindepth 1 -maxdepth 1 ! -name '.*' -printf '%T@ %f\0' 2>/dev/null \
    | sort -z -t ' ' -k1,1nr -k2,2Vr)

  extra=$((TOOLS_KEEP_VERSIONS - ${#keep[@]}))
  [ "${extra}" -ge 0 ] || extra=0
  for name in "${others[@]:${extra}}"; do
    [ "${name}" = "${current}" ] && continue
    if rm -rf -- "${tool_dir}/versions/${name}"; then
      echo "tools-updater: removed ${tool} ${name} (TOOLS_KEEP_VERSIONS=${TOOLS_KEEP_VERSIONS})" >&2
    else
      echo "tools-updater: warning: could not remove ${tool_dir}/versions/${name}" >&2
    fi
  done
}

run_cycle() {
  local tool handler before after state rc reason
  local log="${WORK_DIR}/output"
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
    [ -z "${TOOLS_PROTECT_VERSION_FILE}" ] || : > "${TOOLS_PROTECT_VERSION_FILE}" || true

    rc=0
    "${handler}" "${TOOLS_DIR}" 9>&- 2>&1 | hide_proxy | tee "${log}" >&2 || rc=${PIPESTATUS[0]}
    after=$(installed_version "${tool}")
    if [ "${rc}" -ne 0 ]; then
      echo "tools-updater: handler failed for ${tool}" >&2
      failures=$((failures + 1))
      reason=$(network_reason "${log}")
      finish_tool "${i}" failed "${after}" "${reason:-$(failure_reason "the handler stopped with exit code ${rc}")}"
      continue
    fi
    if [ -z "${after}" ]; then
      # Nothing is installed after all (e.g. AGY_STAGE_ONLY on an empty folder).
      state=unchanged
    elif [ -z "${before}" ]; then
      state=installed
    elif [ "${before}" != "${after}" ]; then
      state=updated
    else
      state=unchanged
    fi
    prune_versions "${tool}" "${before}"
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

if ! [[ "${TOOLS_LOCK_TIMEOUT}" =~ ^[0-9]+$ ]]; then
  echo "tools-updater: TOOLS_LOCK_TIMEOUT must be a non-negative integer (seconds), got '${TOOLS_LOCK_TIMEOUT}'" >&2
  exit 2
fi

if ! [[ "${TOOLS_KEEP_VERSIONS}" =~ ^[0-9]+$ ]]; then
  echo "tools-updater: TOOLS_KEEP_VERSIONS must be a non-negative integer, got '${TOOLS_KEEP_VERSIONS}'" >&2
  exit 2
fi
TOOLS_KEEP_VERSIONS=$((10#${TOOLS_KEEP_VERSIONS}))

open_lock
setup_network

if [ "${UPDATE_INTERVAL}" -eq 0 ]; then
  rc=0
  run_once || rc=$?
  if [ "${lock_timed_out}" -eq 1 ]; then
    exit 2
  fi
  exit "${rc}"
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
