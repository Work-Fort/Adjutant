# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash
#
# Shared installer for tools shipped as GitHub release assets (sourced by
# tools/{voidable,sharkfin,hive,flow,combine,starport,scope-browser,nexus,allot,allot-push}.sh, not run).
#
# Installs or updates <TOOL> from the latest (or pinned) release into
# <TOOLS_DIR>/<TOOL>/versions/<ver>/<TOOL> and atomically swaps
# <TOOLS_DIR>/<TOOL>/current and <TOOLS_DIR>/bin/<TOOL>, so running containers
# never hit ETXTBSY or broken symlinks. The download is verified against the
# release's checksums file (or <PREFIX>_DOWNLOAD_SHA256); installation is
# refused when verification fails.
#
# The calling script sets, before calling tu_github_release_install "$@":
#   TOOL            binary and folder name (e.g. sharkfin)
#   TU_PREFIX       env variable prefix (e.g. SHARKFIN): reads <PREFIX>_VERSION,
#                   _ARCH, _RELEASES_URL, _API_URL, _DOWNLOAD_URL, _DOWNLOAD_SHA256
#   TU_REPO         GitHub owner/repo (e.g. work-fort/sharkfin)
#   TU_CHECKSUMS    checksums file name in the release (e.g. SHA256SUMS)
# and defines tu_asset_name <arch> printing the release asset for amd64/arm64.

# shellcheck source-path=SCRIPTDIR source=perms.sh
. "$(dirname "$(readlink -f "${BASH_SOURCE[0]}")")/perms.sh"

# How long a staged binary may take to print its --version.
TU_VERSION_PROBE_TIMEOUT="${TU_VERSION_PROBE_TIMEOUT:-10s}"

log() { echo "tools-updater[${TOOL}]: $*" >&2; }

# The result file shows this text as the reason when the next step fails. Keep
# it fixed text: no URLs, paths from the environment or program output.
step() {
  [ -z "${TOOLS_REASON_FILE:-}" ] || printf '%s\n' "$1" > "${TOOLS_REASON_FILE}" || true
}

# Value of <TU_PREFIX>_<name>, or empty.
tu_env() {
  local var="${TU_PREFIX}_$1"
  printf '%s' "${!var:-}"
}

# True when $1 is a version that is safe as a folder name under versions/.
tu_valid_version() {
  [[ "$1" =~ ^[0-9][A-Za-z0-9._-]*$ ]]
}

# Picks the release tag from a GitHub API response. A release list (the
# default /releases?per_page=50) yields the first published, non-prerelease
# release whose tag is a root v<version> tag, so submodule releases such as
# client/go/v0.17.0 marked "latest" are skipped. A single release object (a
# releases/latest override) yields its .tag_name. Anything else yields nothing.
TU_RELEASE_TAG_JQ='
  if type == "array" then
    (map(select(
      ((.draft // false) | not)
      and ((.prerelease // false) | not)
      and ((.tag_name // "") | type == "string" and test("^v[0-9][A-Za-z0-9._-]*$"))
    )) | first | .tag_name) // empty
  elif type == "object" then
    .tag_name // empty
  else
    empty
  end'

tu_detect_arch() {
  local arch
  arch="$(tu_env ARCH)"
  arch="${arch:-$(uname -m)}"
  case "${arch}" in
    x86_64|amd64) echo amd64 ;;
    aarch64|arm64) echo arm64 ;;
    *) log "unsupported architecture '${arch}' (expected amd64 or arm64)"; return 1 ;;
  esac
}

tu_installed_version() {
  local link
  [ -x "${TOOL_DIR}/current/${TOOL}" ] || return 0
  link=$(readlink "${TOOL_DIR}/current" 2>/dev/null || true)
  printf '%s' "${link#versions/}"
}

tu_github_release_install() {
  TOOLS_DIR="${1:-${ADJUTANT_TOOLS_DIR:-/opt/workfort/tools}}"
  BIN_DIR="${TOOLS_DIR}/bin"
  TOOL_DIR="${TOOLS_DIR}/${TOOL}"
  VERSIONS_DIR="${TOOL_DIR}/versions"
  local releases_url api_url pin_version download_url download_sha
  releases_url="$(tu_env RELEASES_URL)"
  releases_url="${releases_url:-https://github.com/${TU_REPO}/releases}"
  api_url="$(tu_env API_URL)"
  api_url="${api_url:-https://api.github.com/repos/${TU_REPO}/releases?per_page=50}"
  pin_version="$(tu_env VERSION)"
  download_url="$(tu_env DOWNLOAD_URL)"
  download_sha="$(tu_env DOWNLOAD_SHA256)"

  local ver="${pin_version#v}"
  # A pinned version becomes a folder name: refuse anything that could leave
  # versions/ (../x, a/b) before any download branch uses it.
  step "the version number is not valid"
  if [ -n "${ver}" ] && ! tu_valid_version "${ver}"; then
    log "invalid version '${ver}'"
    return 1
  fi

  step "could not write to the tools folder"
  mkdir -p "${TOOLS_DIR}" "${BIN_DIR}" "${TOOL_DIR}" "${VERSIONS_DIR}"
  tu_ensure_dirs "${TOOLS_DIR}" "${BIN_DIR}" "${TOOL_DIR}" "${VERSIONS_DIR}"

  stage_dir=$(mktemp -d "${TOOL_DIR}/.stage.XXXXXX")
  # stage_dir is global so the EXIT trap still sees it.
  trap 'rm -rf "${stage_dir}"' EXIT

  local staged_bin="${stage_dir}/${TOOL}"
  local dl_file="${stage_dir}/artifact"
  local current_ver url expected_sha arch tag asset base
  current_ver=$(tu_installed_version)

  if [ -n "${download_url}" ]; then
    step "${TU_PREFIX}_DOWNLOAD_URL is set without ${TU_PREFIX}_DOWNLOAD_SHA256"
    if [ -z "${download_sha}" ]; then
      log "${TU_PREFIX}_DOWNLOAD_URL requires ${TU_PREFIX}_DOWNLOAD_SHA256; refusing unverified install"
      return 1
    fi
    if [ -n "${ver}" ] && [ "${ver}" = "${current_ver}" ]; then
      log "${ver} already installed; skipping"
      return 0
    fi
    url="${download_url}"
    expected_sha="${download_sha}"
    log "downloading ${url}"
    step "could not download ${TOOL}"
    curl -fsSL "${url}" -o "${dl_file}"
  else
    step "this processor architecture is not supported"
    arch=$(tu_detect_arch)
    step "could not find the latest ${TOOL} release"
    if [ -z "${ver}" ]; then
      tag=$(curl -fsSL -H 'Accept: application/vnd.github+json' "${api_url}" | jq -r "${TU_RELEASE_TAG_JQ}")
      if [ -z "${tag}" ]; then
        log "could not resolve latest release from ${api_url}"
        return 1
      fi
      ver="${tag#v}"
    fi
    step "the version number is not valid"
    if ! tu_valid_version "${ver}"; then
      log "invalid version '${ver}'"
      return 1
    fi
    if [ "${ver}" = "${current_ver}" ]; then
      log "${ver} already installed; skipping"
      return 0
    fi

    asset=$(tu_asset_name "${arch}")
    base="${releases_url}/download/v${ver}"
    url="${base}/${asset}"
    log "downloading ${url}"
    step "could not download the ${TOOL} checksums"
    curl -fsSL "${base}/${TU_CHECKSUMS}" -o "${stage_dir}/${TU_CHECKSUMS}"
    expected_sha=$(awk -v a="${asset}" '$2 == a || $2 == "*" a {print $1; exit}' "${stage_dir}/${TU_CHECKSUMS}")
    step "the ${TOOL} release has no checksum for this download"
    if [ -z "${expected_sha}" ]; then
      log "no ${asset} entry in ${TU_CHECKSUMS}; refusing to install"
      return 1
    fi
    step "could not download ${TOOL}"
    curl -fsSL "${url}" -o "${dl_file}"
  fi

  step "the checksum of the download does not match"
  if ! printf '%s  %s\n' "${expected_sha}" "${dl_file}" | sha256sum -c - >/dev/null 2>&1; then
    log "SHA-256 mismatch for ${url}; refusing to install"
    return 1
  fi

  step "could not unpack the ${TOOL} download"
  local extracted
  case "${url}" in
    *.tar.gz|*.tgz|*.tar.xz)
      mkdir -p "${stage_dir}/extract"
      case "${url}" in
        *.tar.xz) tar -xJf "${dl_file}" -C "${stage_dir}/extract" ;;
        *)        tar -xzf "${dl_file}" -C "${stage_dir}/extract" ;;
      esac
      extracted=$(find "${stage_dir}/extract" -type f -name "${TOOL}" | head -n1 || true)
      if [ -z "${extracted}" ]; then
        log "no '${TOOL}' binary found in archive"
        return 1
      fi
      cp -f "${extracted}" "${staged_bin}"
      ;;
    *.xz)
      xz -dc "${dl_file}" > "${staged_bin}"
      ;;
    *)
      cp -f "${dl_file}" "${staged_bin}"
      ;;
  esac

  chmod 0755 "${staged_bin}"

  if [ -z "${ver}" ]; then
    local raw_ver
    # Bounded: a hung binary must not block the update cycle.
    raw_ver=$(timeout "${TU_VERSION_PROBE_TIMEOUT}" "${staged_bin}" --version 2>/dev/null </dev/null | head -n1 | awk '{for(i=1;i<=NF;i++){v=$i; sub(/^v/,"",v); if(v ~ /^[0-9]/){print v; exit}}}' || true)
    ver=$(printf '%s' "${raw_ver}" | tr -cd 'A-Za-z0-9._-')
    if ! tu_valid_version "${ver}"; then
      ver="sha256-$(sha256sum "${staged_bin}" | awk '{print substr($1,1,12)}')"
    fi
  fi

  step "could not write the new version to the tools folder"
  local dest_dir="${VERSIONS_DIR}/${ver}" tmp_dest tmp_current tmp_bin
  mkdir -p "${dest_dir}"
  tu_ensure_dirs "${dest_dir}"

  tmp_dest=$(mktemp "${dest_dir}/.${TOOL}.XXXXXX")
  cp -f "${staged_bin}" "${tmp_dest}"
  chmod 0755 "${tmp_dest}"
  mv -Tf "${tmp_dest}" "${dest_dir}/${TOOL}"

  tmp_current=$(mktemp "${TOOL_DIR}/.current.XXXXXX")
  ln -sfn "versions/${ver}" "${tmp_current}"
  mv -Tf "${tmp_current}" "${TOOL_DIR}/current"

  tmp_bin=$(mktemp "${BIN_DIR}/.${TOOL}.XXXXXX")
  ln -sfn "../${TOOL}/current/${TOOL}" "${tmp_bin}"
  mv -Tf "${tmp_bin}" "${BIN_DIR}/${TOOL}"

  log "ready at ${BIN_DIR}/${TOOL} -> versions/${ver}/${TOOL}"
}
