#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# Tests combined/supervise.sh with fake runtime binaries.
set -euo pipefail

here="$(cd "$(dirname "$0")" && pwd)"
dir="$(mktemp -d)"
trap 'rm -rf "$dir"' EXIT
export ADJUTANT_BIN_DIR="$dir/bin" COUNT="$dir/count"
mkdir -p "$ADJUTANT_BIN_DIR"
# What the worker running these tests has: the tests set their own.
unset ADJUTANT_RUNTIME ADJUTANT_ACTIVE_RUNTIME ADJUTANT_ACP_MODE ADJUTANT_RUNTIME_SWITCH_FILE
fail() { echo "FAIL: $*" >&2; exit 1; }

# native hands over to acp once, acp hands back, native then exits 3.
cat > "$ADJUTANT_BIN_DIR/adjutant-native" <<'SH'
#!/bin/sh
echo "native $* active=$ADJUTANT_ACTIVE_RUNTIME"
n=$(cat "$COUNT" 2>/dev/null || echo 0); echo $((n + 1)) > "$COUNT"
if [ "$n" -lt 1 ]; then echo adjutant-acp > "$ADJUTANT_RUNTIME_SWITCH_FILE"; exit 75; fi
exit 3
SH
cat > "$ADJUTANT_BIN_DIR/adjutant-acp" <<'SH'
#!/bin/sh
echo "acp $* active=$ADJUTANT_ACTIVE_RUNTIME expected=${ADJUTANT_EXPECTED_RUNTIME:-unset}"
echo native > "$ADJUTANT_RUNTIME_SWITCH_FILE"; exit 75
SH
chmod +x "$ADJUTANT_BIN_DIR"/*

code=0
out="$(ADJUTANT_EXPECTED_RUNTIME=adjutant-native sh "$here/supervise.sh" adjutant-native --flag 2>&1)" || code=$?
[ "$code" = 3 ] || fail "exit $code, want 3: $out"
grep -q '^native --flag active=adjutant-native$' <<<"$out" || fail "native not started: $out"
grep -q '^acp --flag active=adjutant-acp expected=unset$' <<<"$out" || fail "acp not started without the old pin: $out"
grep -q 'switching from adjutant-acp to adjutant-native' <<<"$out" || fail "no switch back: $out"

# ADJUTANT_RUNTIME picks the first runner.
rm -f "$COUNT"
out="$(ADJUTANT_RUNTIME=acp sh "$here/supervise.sh" 2>&1)" || true
[[ "${out%%$'\n'*}" == acp* ]] || fail "ADJUTANT_RUNTIME=acp did not start acp first: $out"

# Without it, ADJUTANT_ACP_MODE starts acp; ADJUTANT_RUNTIME and the runtime
# argument win.
first() { rm -f "$COUNT"; out="$("$@" 2>&1)" || true; out="${out%%$'\n'*}"; }
first env ADJUTANT_ACP_MODE=claude sh "$here/supervise.sh" --flag
[[ "$out" == "acp --flag "* ]] || fail "ADJUTANT_ACP_MODE=claude did not start acp first: $out"
first env ADJUTANT_ACP_MODE=claude ADJUTANT_RUNTIME=native sh "$here/supervise.sh"
[[ "$out" == native* ]] || fail "ADJUTANT_RUNTIME=native did not win over ADJUTANT_ACP_MODE: $out"
first env ADJUTANT_ACP_MODE=claude sh "$here/supervise.sh" adjutant-native
[[ "$out" == native* ]] || fail "the runtime argument did not win over ADJUTANT_ACP_MODE: $out"
first env ADJUTANT_ACP_MODE= sh "$here/supervise.sh"
[[ "$out" == native* ]] || fail "an empty ADJUTANT_ACP_MODE did not start native: $out"

# A check that is handed over prints only the report of the second runtime.
cat > "$ADJUTANT_BIN_DIR/adjutant-native" <<'SH'
#!/bin/sh
echo acp > "$ADJUTANT_RUNTIME_SWITCH_FILE"; exit 75
SH
mv "$ADJUTANT_BIN_DIR/adjutant-acp" "$dir/acp.bak"
printf '#!/bin/sh\necho "report $*"\nexit 77\n' > "$ADJUTANT_BIN_DIR/adjutant-acp"
chmod +x "$ADJUTANT_BIN_DIR/adjutant-acp"
code=0
out="$(sh "$here/supervise.sh" --check 2>/dev/null)" || code=$?
[ "$code" = 77 ] && [ "$out" = "report --check" ] || fail "handed-over check: exit $code, stdout: $out"
mv "$dir/acp.bak" "$ADJUTANT_BIN_DIR/adjutant-acp"

# Endless back-and-forth gives up.
cat > "$ADJUTANT_BIN_DIR/adjutant-native" <<'SH'
#!/bin/sh
echo acp > "$ADJUTANT_RUNTIME_SWITCH_FILE"; exit 75
SH
code=0
out="$(sh "$here/supervise.sh" 2>&1)" || code=$?
[ "$code" = 1 ] || fail "switch loop exit $code, want 1: $out"
grep -q 'without settling' <<<"$out" || fail "no loop message: $out"

# Exit 75 without a request is passed on; unknown runtimes are refused.
printf '#!/bin/sh\nexit 75\n' > "$ADJUTANT_BIN_DIR/adjutant-native"
code=0; sh "$here/supervise.sh" >/dev/null 2>&1 || code=$?
[ "$code" = 75 ] || fail "bare exit 75 gave $code"
code=0; ADJUTANT_RUNTIME=bogus sh "$here/supervise.sh" >/dev/null 2>&1 || code=$?
[ "$code" = 2 ] || fail "unknown runtime gave $code"

# Without ADJUTANT_RUNTIME_SWITCH_FILE the file lives in the state directory
# (/var/lib/adjutant is not writable here), with a 0700 directory, not in /tmp.
cat > "$ADJUTANT_BIN_DIR/adjutant-native" <<'SH'
#!/bin/sh
echo "file=$ADJUTANT_RUNTIME_SWITCH_FILE"
SH
if [ ! -w /var/lib/adjutant ]; then
  mkdir "$dir/state"
  out="$(env -u ADJUTANT_RUNTIME_SWITCH_FILE ADJUTANT_STATE_DIR="$dir/state" sh "$here/supervise.sh" 2>&1)"
  grep -q "^file=$dir/state/run/runtime-switch\.[0-9]*$" <<<"$out" || fail "switch file not in the state dir: $out"
  [ "$(stat -c %a "$dir/state/run")" = 700 ] || fail "state run dir mode $(stat -c %a "$dir/state/run")"
fi
# Neither writable: TMPDIR.
out="$(env -u ADJUTANT_RUNTIME_SWITCH_FILE ADJUTANT_STATE_DIR=/nonexistent/state TMPDIR="$dir" sh "$here/supervise.sh" 2>&1)"
if [ ! -w /var/lib/adjutant ]; then
  grep -q "^file=$dir/adjutant-runtime-switch\.[0-9]*$" <<<"$out" || fail "no TMPDIR fallback: $out"
fi

# runtime-tool: ADJUTANT_ACTIVE_RUNTIME, else ADJUTANT_RUNTIME, else acp with
# ADJUTANT_ACP_MODE, else native.
tool="$dir/tool"
sed "s#/usr/local/bin/#$ADJUTANT_BIN_DIR/#" "$here/runtime-tool.sh" > "$tool"
printf '#!/bin/sh\necho native\n' > "$ADJUTANT_BIN_DIR/adjutant-native"
printf '#!/bin/sh\necho acp\n' > "$ADJUTANT_BIN_DIR/adjutant-acp"
[ "$(env -u ADJUTANT_RUNTIME -u ADJUTANT_ACTIVE_RUNTIME bash "$tool")" = native ] || fail "tool default"
[ "$(env -u ADJUTANT_ACTIVE_RUNTIME ADJUTANT_RUNTIME=acp bash "$tool")" = acp ] || fail "tool ADJUTANT_RUNTIME=acp"
[ "$(env -u ADJUTANT_ACTIVE_RUNTIME ADJUTANT_RUNTIME=adjutant-acp bash "$tool")" = acp ] || fail "tool ADJUTANT_RUNTIME=adjutant-acp"
[ "$(ADJUTANT_ACTIVE_RUNTIME=adjutant-native ADJUTANT_RUNTIME=acp bash "$tool")" = native ] || fail "tool active wins"
[ "$(ADJUTANT_ACP_MODE=claude bash "$tool")" = acp ] || fail "tool ADJUTANT_ACP_MODE"
[ "$(ADJUTANT_ACP_MODE=claude ADJUTANT_RUNTIME=native bash "$tool")" = native ] || fail "tool ADJUTANT_RUNTIME wins over ADJUTANT_ACP_MODE"

echo "supervise: OK"
