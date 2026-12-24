#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# Privilege checks for a worker image root filesystem (wi_67154c95, design
# wi_b3fc4cb1 rev 2 section 8 with amendment 3). Run it as root inside the
# image (check/image does that), or against an unpacked root for tests:
#
#   check-image-privileges.sh [root]     # root defaults to /
#
# It fails when:
#   - any file is setuid or setgid (find -perm /6000);
#   - any file has file capabilities (getcap -r, on this filesystem);
#   - sudo, su, newuidmap or newgidmap is present;
#   - the runner user adjutant is not 999:999 with HOME /var/lib/adjutant, or
#     the tool user agent (1000) is in group 999 or shares any group with 999;
#   - something on the runner PATH, a runner binary, or a runner config or
#     library directory is writable by UID 1000 or one of its groups.
set -euo pipefail
export LC_ALL=C

root="${1:-/}"
# Tests unpack a root as an unprivileged user, so the owner of its files is
# that user; they point the UID check at an unused UID instead.
agent_uid="${CHECK_AGENT_UID:-1000}"
root="${root%/}"
fail=0

indent() {
  printf '%s\n' "$1" | while IFS= read -r line; do printf '  %s\n' "$line"; done >&2
}

bad() {
  echo "FAIL: $*" >&2
  fail=1
}

# 1. setuid / setgid binaries.
suid="$(find "${root:-/}" -xdev -perm /6000 ! -type l 2>/dev/null || true)"
if [ -n "$suid" ]; then
  bad "setuid or setgid files:"
  indent "$suid"
fi

# 2. File capabilities.
if ! command -v getcap >/dev/null 2>&1; then
  bad "getcap not found, cannot check file capabilities"
else
  # getcap -r would walk /proc and /sys too; list this filesystem only.
  caps="$(find "${root:-/}" -xdev -type f -print0 2>/dev/null | xargs -0 -r getcap 2>/dev/null | grep -v '^$' || true)"
  if [ -n "$caps" ]; then
    bad "files with capabilities:"
    indent "$caps"
  fi
fi

# 3. Privilege helpers must be absent: any executable or symlink of that name.
for name in sudo su newuidmap newgidmap; do
  found="$(find "${root:-/}" -xdev -name "$name" \( -type l -o \( -type f -perm /111 \) \) 2>/dev/null | tr "\n" " " || true)"
  if [ -n "$found" ]; then
    bad "$name present: $found"
  fi
done

# 4. Users and groups.
passwd="$root/etc/passwd"
group="$root/etc/group"
runner="$(awk -F: '$1 == "adjutant" { print $3 ":" $4 ":" $6 }' "$passwd" 2>/dev/null || true)"
if [ "$runner" != "999:999:/var/lib/adjutant" ]; then
  bad "user adjutant is '${runner}', expected 999:999 with HOME /var/lib/adjutant"
fi
agent="$(awk -F: '$1 == "agent" { print $3 ":" $4 }' "$passwd" 2>/dev/null || true)"
if [ "$agent" != "1000:1000" ]; then
  bad "user agent is '${agent}', expected 1000:1000"
fi
# GIDs a user is in: its primary GID plus every group that lists it.
gids_of() {
  local user="$1" primary="$2"
  {
    echo "$primary"
    awk -F: -v u="$user" '{ n = split($4, m, ","); for (i = 1; i <= n; i++) if (m[i] == u) print $3 }' "$group"
  } | sort -u
}
agent_gids="$(gids_of agent 1000)"
runner_gids="$(gids_of adjutant 999)"
if grep -qx 999 <<<"$agent_gids"; then
  bad "agent (1000) is in group 999"
fi
shared="$(comm -12 <(echo "$agent_gids") <(echo "$runner_gids"))"
if [ -n "$shared" ]; then
  bad "agent and adjutant share groups: $(echo "$shared" | tr '\n' ' ')"
fi

# 5. Nothing the runner executes, reads as config or loads as a library may be
# writable by UID 1000. The runner PATH is fixed (spawn.Runner):
# /usr/local/bin:/usr/bin:/bin. The parents of each directory count too,
# because write access there allows renaming the directory away.
gid_expr=()
for g in $agent_gids; do
  gid_expr+=(-o \( -gid "$g" -perm -0020 \))
done
writable() {
  # Prints paths under $@ (not following symlinks) writable by 1000.
  find "$@" -xdev ! -type l \( -perm -0002 -o \( -uid "$agent_uid" -perm -0200 \) "${gid_expr[@]}" \) -print 2>/dev/null || true
}
writable_one() {
  find "$@" -maxdepth 0 ! -type l \( -perm -0002 -o \( -uid "$agent_uid" -perm -0200 \) "${gid_expr[@]}" \) -print 2>/dev/null || true
}

trees=()
for d in usr/local/bin usr/bin bin usr/local/sbin usr/sbin sbin \
  etc/adjutant var/lib/adjutant usr/libexec/adjutant \
  usr/lib usr/lib64 lib lib64 usr/local/lib usr/local/lib64 \
  etc/ld.so.conf.d; do
  # Skip symlinked top-level dirs (bin -> usr/bin): their target is checked.
  [ -d "$root/$d" ] && [ ! -L "$root/$d" ] && trees+=("$root/$d")
done
w="$(writable "${trees[@]}")"
parents=("${root:-/}" "$root/usr" "$root/usr/local" "$root/etc" "$root/var" "$root/var/lib")
for f in etc/ld.so.preload etc/ld.so.conf etc/ld.so.cache etc/passwd etc/group etc/nsswitch.conf; do
  [ -e "$root/$f" ] && parents+=("$root/$f")
done
for p in "${parents[@]}"; do
  [ -e "$p" ] && w+=$'\n'"$(writable_one "$p")"
done
w="$(grep -v '^$' <<<"$w" || true)"
if [ -n "$w" ]; then
  bad "runner paths writable by UID 1000:"
  indent "$w"
fi

if [ "$fail" -ne 0 ]; then
  exit 1
fi
echo "image privileges OK (no setuid/setgid, no file caps, users split, runner paths not writable by 1000)"
