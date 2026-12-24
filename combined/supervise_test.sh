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

echo "supervise: OK"
