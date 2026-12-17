# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash
#
# Shared permission helpers for entrypoint.sh and tools/*.sh (sourced, not run).
#
# The image runs as numeric USER 1000:1000. A tools folder that belongs to
# another UID (a rootless Podman mount, where container UID 1000 maps to a
# subordinate host UID, or a group-writable/ACL mount point) cannot be
# chmod-ed by this user. These helpers only change the mode of directories the
# running user owns, accept directories of other owners that others can
# already read and search, and fail with a hint when a directory cannot be
# written to at all.

# True when the running user owns <path> (symbolic links are followed).
tu_owned() {
  [ "$(stat -L -c '%u' "$1")" = "$(id -u)" ]
}

# The hint shown when the tools folder (or a directory in it) is not writable.
tu_uid_hint() {
  printf '%s\n' \
    "tools-updater: ${1} is not writable by the running user $(id -u):$(id -g)." \
    "tools-updater: this image runs as 1000:1000; on rootless Podman run it with --user 0:0 (or --userns=keep-id)," \
    "tools-updater: or make the folder writable by UID 1000." >&2
}

# Fail with the UID hint unless every directory given is writable.
# Usage: tu_require_writable <dir>...
tu_require_writable() {
  local d
  for d in "$@"; do
    if [ ! -w "${d}" ]; then
      tu_uid_hint "${d}"
      return 1
    fi
  done
}

# Give each directory mode 0755: directories the running user owns are
# chmod-ed as always; directories of another owner are left alone when others
# can already read and search them (0755, 0775, ...), and otherwise only cause
# a warning when chmod is not permitted. A directory that is not writable stops
# with the UID hint (every directory given here is written to).
# Usage: tu_ensure_dirs <dir>...
tu_ensure_dirs() {
  local d mode
  for d in "$@"; do
    if tu_owned "${d}"; then
      chmod 0755 "${d}"
      continue
    fi
    tu_require_writable "${d}" || return 1
    mode=$(stat -c '%a' "${d}")
    if (( (8#${mode} & 8#005) == 8#005 )); then
      continue
    fi
    if ! chmod 0755 "${d}" 2>/dev/null; then
      echo "tools-updater: warning: ${d} (owner UID $(stat -c '%u' "${d}"), mode ${mode}) is not readable and searchable by others and cannot be changed by $(id -u):$(id -g); other containers may not be able to use the tools in it" >&2
    fi
  done
}

# Make everything below <root> that the running user owns world-readable
# (directories and executables also searchable/executable), like chmod -R a+rX
# but without failing on entries that belong to another UID. Symbolic links
# are skipped. Entries of other owners that others cannot read only cause a
# warning.
# Usage: tu_chmod_tree_a_rX <root>
tu_chmod_tree_a_rX() {
  local root="$1" uid other
  uid=$(id -u)
  find "${root}" ! -type l -user "${uid}" -exec chmod a+rX {} +
  other=$(find "${root}" ! -type l ! -user "${uid}" \
    \( \( -type d ! -perm -o+rx \) -o \( ! -type d ! -perm -o+r \) \) -print -quit)
  if [ -n "${other}" ]; then
    echo "tools-updater: warning: ${other} (and maybe more under ${root}) belongs to another UID and is not readable by others; other containers may not be able to use it" >&2
  fi
}

# Give each file mode 0755 when the running user owns it; a file of another
# owner is left alone when others can already read and run it, and otherwise
# only causes a warning when chmod is not permitted.
# Usage: tu_ensure_exec <file>...
tu_ensure_exec() {
  local f mode
  for f in "$@"; do
    if tu_owned "${f}"; then
      chmod 0755 "${f}"
      continue
    fi
    mode=$(stat -L -c '%a' "${f}")
    if (( (8#${mode} & 8#005) == 8#005 )); then
      continue
    fi
    if ! chmod 0755 "${f}" 2>/dev/null; then
      echo "tools-updater: warning: ${f} (owner UID $(stat -L -c '%u' "${f}"), mode ${mode}) is not readable and executable by others and cannot be changed by $(id -u):$(id -g)" >&2
    fi
  done
}
