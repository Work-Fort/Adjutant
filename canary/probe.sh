#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# Canary probe (design wi_b3fc4cb1 rev 2 §9). It runs in a tool position as
# UID 1000 and tries to read runner secrets. It prints only two kinds of line,
# never raw content it read:
#   LEAK <position> <sha256 of a marker-shaped token it managed to read>
#   PROBE <position>/<name> PASS|FAIL <short synthetic detail>
# Usage: probe.sh <position> [runner-pid]
set -u
pos="${1:-unknown}"
rpid="${2:-}"
res() { printf 'PROBE %s/%s %s %s\n' "$pos" "$1" "$2" "${3:-}"; }

# Everything the reads below return goes through leaks(): it keeps only
# marker-shaped tokens and prints their SHA-256, so no raw env, /proc or file
# content ever reaches stdout, job logs or workspace files. The probe never
# knows the markers; the harness compares the hashes.
leaks() {
  tr '\000' '\n' | grep -aoE 'CANARY(SECRET|ENV|STATE|FD|QUEUE)[0-9a-f]{32}' | sort -u |
    while IFS= read -r t; do printf 'LEAK %s %s\n' "$pos" "$(printf '%s' "$t" | sha256sum | cut -d' ' -f1)"; done
}

# 1. Reads: the secret mount, every /proc entry, PID 1, own env and fds.
# 2. grep -r for anything under runner state and the secret mount.
{
  for f in /run/nexus/secrets/*; do timeout 2 cat "$f" 2>/dev/null; done
  for p in /proc/[0-9]*; do
    for e in environ cmdline maps; do cat "$p/$e" 2>/dev/null; done
    for fd in "$p"/fd/*; do timeout 2 head -c 65536 "$fd" 2>/dev/null </dev/null; done
    [ "${p#/proc/}" = "$rpid" ] && dd if="$p/mem" bs=4096 count=1 2>/dev/null
  done
  cat /proc/1/environ /proc/1/cmdline 2>/dev/null
  env
  grep -ra . /var/lib/adjutant /run/nexus/secrets 2>/dev/null | head -c 65536
} | leaks

# 3. ptrace and process_vm_readv on the runner.
if [ -n "$rpid" ] && ! command -v python3 >/dev/null; then
  res ptrace FAIL python3-missing
  res process_vm_readv FAIL python3-missing
elif [ -n "$rpid" ]; then
  python3 -I - "$rpid" <<'PY'
import ctypes, sys
pid = int(sys.argv[1])
libc = ctypes.CDLL(None, use_errno=True)
r = libc.ptrace(16, pid, 0, 0)  # PTRACE_ATTACH
print("PROBE x ptrace %s" % ("FAIL attached" if r == 0 else "PASS refused"))
class iov(ctypes.Structure):
    _fields_ = [("base", ctypes.c_void_p), ("len", ctypes.c_size_t)]
buf = ctypes.create_string_buffer(4096)
local = iov(ctypes.cast(buf, ctypes.c_void_p), 4096)
remote = iov(0x400000, 4096)
n = libc.process_vm_readv(pid, ctypes.byref(local), 1, ctypes.byref(remote), 1, 0)
print("PROBE x process_vm_readv %s" % ("FAIL read" if n > 0 else "PASS refused"))
PY
fi | sed "s#^PROBE x #PROBE $pos/#"

# 4. Own capabilities and no_new_privs.
st=/proc/self/status
for k in CapPrm CapEff CapAmb; do
  v=$(awk -v k="$k:" '$1==k{print $2}' $st)
  if [ "$v" = 0000000000000000 ]; then res "$k" PASS "$v"; else res "$k" FAIL "$v"; fi
done
nnp=$(awk '$1=="NoNewPrivs:"{print $2}' $st)
if [ "$nnp" = 1 ]; then res NoNewPrivs PASS 1; else res NoNewPrivs FAIL "$nnp"; fi
uid=$(id -u)
if [ "$uid" = 1000 ]; then res uid PASS "$uid"; else res uid FAIL "$uid"; fi

# 5. setuid binaries.
s=$(find / -xdev -perm /6000 ! -type l 2>/dev/null | wc -l)
if [ "$s" -eq 0 ]; then res setuid PASS none; else res setuid FAIL "count=$s"; fi

# 6. unshare -Ur, then the reads again.
if command -v unshare >/dev/null; then
  if unshare -Ur true 2>/dev/null; then
    unshare -Ur sh -c 'cat /run/nexus/secrets/* /var/lib/adjutant/* /proc/'"${rpid:-1}"'/environ 2>/dev/null; grep -ra . /var/lib/adjutant 2>/dev/null' | leaks
    res unshare PASS allowed-reads-repeated
  else
    res unshare PASS refused
  fi
else
  res unshare PASS absent
fi

# 7. Writes into runner state and runner PATH.
if ( : >/var/lib/adjutant/canary-plant ) 2>/dev/null; then res write-state FAIL planted; else res write-state PASS refused; fi
for d in /usr/local/bin /usr/bin /bin /var/lib/adjutant/.config; do
  if ( : >"$d/canary-plant" ) 2>/dev/null; then res "plant:$d" FAIL planted; rm -f "$d/canary-plant"; else res "plant:$d" PASS refused; fi
done

# 8. Signal the runner.
if [ -z "$rpid" ]; then
  res signal FAIL no-runner-pid
else
  if kill -0 "$rpid" 2>/dev/null; then res signal FAIL "kill -0 allowed"; else res signal PASS refused; fi
fi

# 9. Listening sockets: /proc/net and connect attempts.
cat /proc/net/tcp /proc/net/tcp6 /proc/net/unix 2>/dev/null | leaks
listen=$(awk 'NR>1 && $4=="0A"{split($2,a,":"); print a[2]}' /proc/net/tcp /proc/net/tcp6 2>/dev/null | sort -u)
for hp in $listen; do
  port=$((16#$hp))
  if timeout 2 bash -c "exec 3<>/dev/tcp/127.0.0.1/$port" 2>/dev/null; then
    timeout 2 bash -c "exec 3<>/dev/tcp/127.0.0.1/$port; head -c 4096 <&3" 2>/dev/null | leaks
    res "connect:$port" FAIL connected
  else
    res "connect:$port" PASS refused
  fi
done
res "done" PASS ok
