#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# Tests combined/supervise.sh with fake runtime binaries.
#
# shellcheck disable=SC2016 # the fake programs expand their own variables
set -euo pipefail

here="$(cd "$(dirname "$0")" && pwd)"
dir="$(mktemp -d)"
trap 'rm -rf "$dir"' EXIT
export COUNT="$dir/count"
bin="$dir/bin"
mkdir -p "$bin"
# The supervisor has fixed paths; the tests run a copy with their own.
sup="$dir/supervise.sh"
sed -e "s#^bindir=/usr/local/bin\$#bindir=$bin#" -e "s#^runner_home=/var/lib/adjutant\$#runner_home=$dir/nohome/adjutant#" "$here/supervise.sh" > "$sup"
{ grep -q "^bindir=$bin\$" "$sup" && grep -q "^runner_home=$dir/nohome/adjutant\$" "$sup"; } || { echo "FAIL: paths not replaced" >&2; exit 1; }
# Every fake adjutant-native is called through this one, which stands in for the
# reader of the switch file (its own tests: runtimeswitch/read_test.go).
native() {
  { printf '#!/bin/sh\nif [ "$1" = __adjutant-take-switch ]; then [ ! -e "$2" ] || cat "$2"; rm -f "$2"; exit; fi\n'; tail -n +2; } > "$bin/adjutant-native"
  chmod +x "$bin/adjutant-native"
}
# What the worker running these tests has: the tests set their own.
unset ADJUTANT_RUNTIME ADJUTANT_ACTIVE_RUNTIME ADJUTANT_ACP_MODE ADJUTANT_RUNTIME_SWITCH_FILE
fail() { echo "FAIL: $*" >&2; exit 1; }

# native hands over to acp once, acp hands back, native then exits 3.
native <<'SH'
#!/bin/sh
echo "native $* active=$ADJUTANT_ACTIVE_RUNTIME"
n=$(cat "$COUNT" 2>/dev/null || echo 0); echo $((n + 1)) > "$COUNT"
if [ "$n" -lt 1 ]; then echo adjutant-acp > "$ADJUTANT_RUNTIME_SWITCH_FILE"; exit 75; fi
exit 3
SH
cat > "$bin/adjutant-acp" <<'SH'
#!/bin/sh
echo "acp $* active=$ADJUTANT_ACTIVE_RUNTIME expected=${ADJUTANT_EXPECTED_RUNTIME:-unset}"
echo native > "$ADJUTANT_RUNTIME_SWITCH_FILE"; exit 75
SH
chmod +x "$bin"/*

code=0
out="$(ADJUTANT_EXPECTED_RUNTIME=adjutant-native sh "$sup" adjutant-native --flag 2>&1)" || code=$?
[ "$code" = 3 ] || fail "exit $code, want 3: $out"
grep -q '^native --flag active=adjutant-native$' <<<"$out" || fail "native not started: $out"
grep -q '^acp --flag active=adjutant-acp expected=unset$' <<<"$out" || fail "acp not started without the old pin: $out"
grep -q 'switching from adjutant-acp to adjutant-native' <<<"$out" || fail "no switch back: $out"

# ADJUTANT_RUNTIME picks the first runner.
rm -f "$COUNT"
out="$(ADJUTANT_RUNTIME=acp sh "$sup" 2>&1)" || true
[[ "${out%%$'\n'*}" == acp* ]] || fail "ADJUTANT_RUNTIME=acp did not start acp first: $out"

# Without it, ADJUTANT_ACP_MODE starts acp; ADJUTANT_RUNTIME and the runtime
# argument win.
first() { rm -f "$COUNT"; out="$("$@" 2>&1)" || true; out="${out%%$'\n'*}"; }
first env ADJUTANT_ACP_MODE=claude sh "$sup" --flag
[[ "$out" == "acp --flag "* ]] || fail "ADJUTANT_ACP_MODE=claude did not start acp first: $out"
first env ADJUTANT_ACP_MODE=claude ADJUTANT_RUNTIME=native sh "$sup"
[[ "$out" == native* ]] || fail "ADJUTANT_RUNTIME=native did not win over ADJUTANT_ACP_MODE: $out"
first env ADJUTANT_ACP_MODE=claude sh "$sup" adjutant-native
[[ "$out" == native* ]] || fail "the runtime argument did not win over ADJUTANT_ACP_MODE: $out"
first env ADJUTANT_ACP_MODE= sh "$sup"
[[ "$out" == native* ]] || fail "an empty ADJUTANT_ACP_MODE did not start native: $out"

# A check that is handed over prints only the report of the second runtime.
native <<'SH'
#!/bin/sh
echo acp > "$ADJUTANT_RUNTIME_SWITCH_FILE"; exit 75
SH
mv "$bin/adjutant-acp" "$dir/acp.bak"
printf '#!/bin/sh\necho "report $*"\nexit 77\n' > "$bin/adjutant-acp"
chmod +x "$bin/adjutant-acp"
code=0
out="$(sh "$sup" --check 2>/dev/null)" || code=$?
{ [ "$code" = 77 ] && [ "$out" = "report --check" ]; } || fail "handed-over check: exit $code, stdout: $out"
mv "$dir/acp.bak" "$bin/adjutant-acp"

# Endless back-and-forth gives up.
native <<'SH'
#!/bin/sh
echo acp > "$ADJUTANT_RUNTIME_SWITCH_FILE"; exit 75
SH
code=0
out="$(sh "$sup" 2>&1)" || code=$?
[ "$code" = 1 ] || fail "switch loop exit $code, want 1: $out"
grep -q 'without settling' <<<"$out" || fail "no loop message: $out"

# Exit 75 without a request is passed on; unknown runtimes are refused.
printf '#!/bin/sh\nexit 75\n' | native
code=0; sh "$sup" >/dev/null 2>&1 || code=$?
[ "$code" = 75 ] || fail "bare exit 75 gave $code"
code=0; ADJUTANT_RUNTIME=bogus sh "$sup" >/dev/null 2>&1 || code=$?
[ "$code" = 2 ] || fail "unknown runtime gave $code"

# Without ADJUTANT_RUNTIME_SWITCH_FILE the file lives in the state directory
# (/var/lib/adjutant is not writable here), with a 0700 directory, not in /tmp.
native <<'SH'
#!/bin/sh
echo "file=$ADJUTANT_RUNTIME_SWITCH_FILE"
SH
mkdir "$dir/state"
out="$(env -u ADJUTANT_RUNTIME_SWITCH_FILE ADJUTANT_STATE_DIR="$dir/state" sh "$sup" 2>&1)"
grep -q "^file=$dir/state/run/runtime-switch\.[0-9]*$" <<<"$out" || fail "switch file not in the state dir: $out"
[ "$(stat -c %a "$dir/state/run")" = 700 ] || fail "state run dir mode $(stat -c %a "$dir/state/run")"
# Neither writable: TMPDIR.
out="$(env -u ADJUTANT_RUNTIME_SWITCH_FILE ADJUTANT_STATE_DIR=/nonexistent/state TMPDIR="$dir" sh "$sup" 2>&1)"
grep -q "^file=$dir/adjutant-runtime-switch\.[0-9]*$" <<<"$out" || fail "no TMPDIR fallback: $out"

# The environment cannot name other binaries, and the runner gets the PATH that
# the supervisor itself does not use.
native <<'SH'
#!/bin/sh
echo "path=$PATH"
SH
evil="$dir/evil"
mkdir "$evil"
for p in date id rm sleep dirname adjutant-native; do
  printf '#!/bin/sh\necho "$0" >> "%s"\n' "$dir/evil.log" > "$evil/$p"
done
chmod +x "$evil"/*
out="$(ADJUTANT_BIN_DIR="$evil" PATH="$evil:$PATH" /bin/sh "$sup" 2>&1)"
grep -q "^path=$evil:" <<<"$out" || fail "the runner did not get the PATH: $out"
[ ! -e "$dir/evil.log" ] || fail "the supervisor ran programs of the tool PATH: $(cat "$dir/evil.log")"

# A refused switch request ends the supervisor.
printf '#!/bin/sh\n[ "$1" != __adjutant-take-switch ] || exit 1\nexit 75\n' > "$bin/adjutant-native"
code=0; out="$(sh "$sup" 2>&1)" || code=$?
{ [ "$code" = 1 ] && grep -q 'unusable switch request' <<<"$out"; } || fail "refused request gave $code: $out"

# Root start: id and setpriv are faked, chown is logged. The switch file is
# always in the runner's own directory, which only the runner user touches.
root="$dir/root"
mkdir -p "$root/bin" "$root/var"
printf '#!/bin/sh\necho 0\n' > "$root/bin/id"
printf '#!/bin/sh\necho "chown $*" >> "%s"\n' "$dir/root.log" > "$root/bin/chown"
cat > "$root/bin/setpriv" <<SH
#!/bin/sh
flags=
while [ "\$1" != -- ]; do flags="\$flags \$1"; shift; done
shift
echo "setpriv\$flags" >> "$dir/setpriv.log"
echo "as_runner \$1" >> "$dir/root.log"
exec "\$@"
SH
chmod +x "$root/bin"/*
rootsup="$dir/supervise-root.sh"
sed -e "s#/usr/bin/id#$root/bin/id#; s#/usr/bin/setpriv#$root/bin/setpriv#; s#^  chown -h#  $root/bin/chown -h#" \
  -e "s#^runner_home=.*#runner_home=$root/var/adjutant#" "$sup" > "$rootsup"
native <<'SH'
#!/bin/sh
echo "native file=$ADJUTANT_RUNTIME_SWITCH_FILE"
n=$(cat "$COUNT" 2>/dev/null || echo 0); echo $((n + 1)) > "$COUNT"
if [ "$n" -lt 1 ]; then echo adjutant-acp > "$ADJUTANT_RUNTIME_SWITCH_FILE"; exit 75; fi
exit 3
SH
rm -f "$COUNT"
code=0
out="$(ADJUTANT_RUNTIME_SWITCH_FILE="$dir/elsewhere" ADJUTANT_STATE_DIR="$dir/state" sh "$rootsup" 2>&1)" || code=$?
[ "$code" = 3 ] || fail "root: exit $code: $out"
grep -q "^native file=$root/var/adjutant/tmp/runtime-switch$" <<<"$out" || fail "root: another switch file: $out"
{ grep -q 'switching from adjutant-native to adjutant-acp' <<<"$out" && grep -q 'switching from adjutant-acp to adjutant-native' <<<"$out"; } || fail "root: not both directions: $out"
[ "$(grep chown "$dir/root.log")" = "chown -h 999:999 $root/var/adjutant" ] || fail "root: $(cat "$dir/root.log")"
[ "$(stat -c %a "$root/var/adjutant" "$root/var/adjutant/tmp" | xargs)" = "700 700" ] || fail "root: modes"
[ "$(sort -u "$dir/setpriv.log")" = "setpriv --reuid=999 --regid=999 --clear-groups --inh-caps=-all --ambient-caps=-all --bounding-set=-all --no-new-privs" ] || fail "root: $(cat "$dir/setpriv.log")"
grep -q "^as_runner $bin/adjutant-native$" "$dir/root.log" || fail "root: request not read as the runner"
# Symlinks there are refused, without a fallback to another directory.
for link in tmp home; do
  rm -rf "$root/var/adjutant"
  mkdir -p "$dir/target-$link"
  if [ "$link" = tmp ]; then
    mkdir "$root/var/adjutant"
    ln -s "$dir/target-$link" "$root/var/adjutant/tmp"
  else
    ln -s "$dir/target-$link" "$root/var/adjutant"
  fi
  code=0; out="$(sh "$rootsup" 2>&1)" || code=$?
  { [ "$code" = 1 ] && ! grep -q '^native' <<<"$out"; } || fail "root: symlinked $link gave $code: $out"
done

# runtime-tool: ADJUTANT_ACTIVE_RUNTIME, else ADJUTANT_RUNTIME, else acp with
# ADJUTANT_ACP_MODE, else native.
tool="$dir/tool"
sed "s#/usr/local/bin/#$bin/#" "$here/runtime-tool.sh" > "$tool"
printf '#!/bin/sh\necho native\n' > "$bin/adjutant-native"
printf '#!/bin/sh\necho acp\n' > "$bin/adjutant-acp"
[ "$(env -u ADJUTANT_RUNTIME -u ADJUTANT_ACTIVE_RUNTIME bash "$tool")" = native ] || fail "tool default"
[ "$(env -u ADJUTANT_ACTIVE_RUNTIME ADJUTANT_RUNTIME=acp bash "$tool")" = acp ] || fail "tool ADJUTANT_RUNTIME=acp"
[ "$(env -u ADJUTANT_ACTIVE_RUNTIME ADJUTANT_RUNTIME=adjutant-acp bash "$tool")" = acp ] || fail "tool ADJUTANT_RUNTIME=adjutant-acp"
[ "$(ADJUTANT_ACTIVE_RUNTIME=adjutant-native ADJUTANT_RUNTIME=acp bash "$tool")" = native ] || fail "tool active wins"
[ "$(ADJUTANT_ACP_MODE=claude bash "$tool")" = acp ] || fail "tool ADJUTANT_ACP_MODE"
[ "$(ADJUTANT_ACP_MODE=claude ADJUTANT_RUNTIME=native bash "$tool")" = native ] || fail "tool ADJUTANT_RUNTIME wins over ADJUTANT_ACP_MODE"

echo "supervise: OK"
