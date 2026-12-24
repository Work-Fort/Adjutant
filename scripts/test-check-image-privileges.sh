#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# Tests for check-image-privileges.sh against small fake roots: a clean root
# passes, and each planted problem (setuid binary, setgid binary, file
# capability, su, agent in group 999, runner PATH writable by 1000) fails.
set -euo pipefail
umask 022

here="$(cd "$(dirname "$0")" && pwd)"
check="$here/check-image-privileges.sh"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
# Files here belong to the user running the test; point the UID check at an
# unused UID so ownership alone does not count as "writable by agent".
export CHECK_AGENT_UID=4242

failures=0

make_root() {
  local r="$1"
  mkdir -p "$r"/usr/local/bin "$r"/usr/bin "$r"/usr/lib64 "$r"/etc/adjutant "$r"/var/lib/adjutant
  ln -s usr/bin "$r/bin"
  printf '#!/bin/sh\n' >"$r/usr/local/bin/adjutant-acp"
  printf '#!/bin/sh\n' >"$r/usr/bin/git"
  chmod 0755 "$r/usr/local/bin/adjutant-acp" "$r/usr/bin/git"
  chmod 0700 "$r/var/lib/adjutant"
  cat >"$r/etc/passwd" <<'P'
root:x:0:0:root:/root:/bin/bash
adjutant:x:999:999:Adjutant runner:/var/lib/adjutant:/sbin/nologin
agent:x:1000:1000:Adjutant agent:/home/agent:/bin/bash
P
  cat >"$r/etc/group" <<'G'
root:x:0:
adjutant:x:999:
agent:x:1000:
G
}

expect() {
  local want="$1" name="$2" root="$3" out
  if out="$("$check" "$root" 2>&1)"; then got=pass; else got=fail; fi
  if [ "$got" = "$want" ]; then
    echo "ok   $name ($got)"
  else
    echo "FAIL $name: expected $want, got $got" >&2
    printf '%s\n' "$out" | while IFS= read -r line; do printf '     %s\n' "$line"; done >&2
    failures=$((failures + 1))
  fi
}

case_root() {
  local r="$work/$1"
  make_root "$r"
  echo "$r"
}

r="$(case_root clean)"
expect pass "clean root" "$r"

r="$(case_root setuid)"
cp "$r/usr/bin/git" "$r/usr/bin/planted"
chmod 4755 "$r/usr/bin/planted"
expect fail "planted setuid binary" "$r"

r="$(case_root setgid)"
cp "$r/usr/bin/git" "$r/usr/bin/planted"
chmod 2755 "$r/usr/bin/planted"
expect fail "planted setgid binary" "$r"

r="$(case_root su)"
cp "$r/usr/bin/git" "$r/usr/bin/su"
expect fail "su present without setuid bit" "$r"

r="$(case_root newuidmap)"
cp "$r/usr/bin/git" "$r/usr/bin/newuidmap"
expect fail "newuidmap present" "$r"

r="$(case_root group999)"
sed -i 's/^adjutant:x:999:$/adjutant:x:999:agent/' "$r/etc/group"
expect fail "agent in group 999" "$r"

r="$(case_root sharedgroup)"
echo 'shared:x:500:agent,adjutant' >>"$r/etc/group"
expect fail "agent and adjutant share a group" "$r"

r="$(case_root nouser)"
sed -i '/^adjutant:/d' "$r/etc/passwd"
expect fail "adjutant user missing" "$r"

r="$(case_root pathwritable)"
chmod 0777 "$r/usr/local/bin"
expect fail "runner PATH directory world-writable" "$r"

r="$(case_root binwritable)"
chmod 0757 "$r/usr/local/bin/adjutant-acp"
expect fail "runner binary world-writable" "$r"

r="$(case_root configwritable)"
chmod 0777 "$r/etc/adjutant"
expect fail "runner config directory world-writable" "$r"

r="$(case_root libwritable)"
chmod 0777 "$r/usr/lib64"
expect fail "library directory world-writable" "$r"

r="$(case_root agentowned)"
CHECK_AGENT_UID="$(id -u)" expect fail "runner paths owned by the agent UID" "$r"

# File capabilities need setcap and CAP_SETFCAP; skip when not available.
r="$(case_root filecap)"
cp "$r/usr/bin/git" "$r/usr/bin/capped"
if command -v setcap >/dev/null 2>&1 && setcap cap_net_raw+ep "$r/usr/bin/capped" 2>/dev/null; then
  expect fail "planted file capability" "$r"
else
  echo "skip planted file capability (setcap not permitted here)"
fi

if [ "$failures" -ne 0 ]; then
  echo "$failures check-image-privileges test(s) failed" >&2
  exit 1
fi
echo "check-image-privileges tests passed"
