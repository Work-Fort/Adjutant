// SPDX-License-Identifier: Apache-2.0

package device

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// lab is a VM with a stateful adb stand-in and a snapshot file.
type lab struct {
	t     *testing.T
	o     Options
	calls string // file with one line per adb call
	conns string // directory with one file per connected endpoint
	fail  string // directory: an endpoint with a file here refuses to connect
	mu    sync.Mutex
	env   map[string]string
	logs  []string
	now   time.Time // zero: real time
}

const (
	phoneA = "10.0.0.1:40001"
	phoneB = "10.0.0.1:40002"
	manual = "192.0.2.9:5555"
)

func newLab(t *testing.T, vars map[string]string) *lab {
	t.Helper()
	dir := t.TempDir()
	l := &lab{t: t, calls: filepath.Join(dir, "calls"), conns: filepath.Join(dir, "conns"), fail: filepath.Join(dir, "fail"), env: map[string]string{}}
	for k, v := range vars {
		l.env[k] = v
	}
	for _, d := range []string{l.conns, l.fail} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	script := fmt.Sprintf(`#!/bin/sh
echo "$* socket=$ADB_SERVER_SOCKET" >> %q
cd %q || exit 1
case "$1" in
connect)
  if [ -e %q/"$2" ]; then echo "failed to connect to '$2': Connection refused"; exit 0; fi
  : > "$2"; echo "connected to $2" ;;
disconnect)
  if [ ! -e "$2" ]; then echo "error: no such device '$2'"; exit 1; fi
  rm "$2"; echo "disconnected $2" ;;
kill-server) rm -f ./* ;;
esac
`, l.calls, l.conns, l.fail)
	bin := filepath.Join(dir, "adb")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	l.o = Options{
		Getenv:         func(k string) string { l.mu.Lock(); defer l.mu.Unlock(); return l.env[k] },
		Setenv:         func(k, v string) error { l.mu.Lock(); defer l.mu.Unlock(); l.env[k] = v; return nil },
		Unsetenv:       func(k string) error { l.mu.Lock(); defer l.mu.Unlock(); delete(l.env, k); return nil },
		Now:            l.clock,
		ADB:            bin,
		KeyFile:        filepath.Join(dir, "adbkey"),
		File:           filepath.Join(dir, "endpoints.json"),
		Poll:           20 * time.Millisecond,
		AttemptTimeout: 10 * time.Second,
		RetryDelay:     time.Millisecond,
		Logf: func(f string, a ...any) {
			l.mu.Lock()
			defer l.mu.Unlock()
			l.logs = append(l.logs, fmt.Sprintf(f, a...))
		},
	}
	return l
}

func (l *lab) clock() time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.now.IsZero() {
		return time.Now()
	}
	return l.now
}

func (l *lab) setClock(now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.now = now
}

// write replaces the snapshot the way Nexus does: temporary file and rename.
func (l *lab) write(json string) {
	l.t.Helper()
	tmp := l.o.File + ".tmp"
	if err := os.WriteFile(tmp, []byte(json), 0o644); err != nil {
		l.t.Fatal(err)
	}
	if err := os.Rename(tmp, l.o.File); err != nil {
		l.t.Fatal(err)
	}
}

func (l *lab) touch(path string) {
	l.t.Helper()
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		l.t.Fatal(err)
	}
}

func lent(addr string) string { return lentUntil(addr, "") }

func lentUntil(addr, expiry string) string {
	return fmt.Sprintf(`{"leaseId":"lease-%s","kind":"adb","endpoint":"%s","expiresAt":"%s"}`, addr, addr, expiry)
}

func snap(revision int, endpoints ...string) string {
	return fmt.Sprintf(`{"vmInstanceId":"vm","revision":"%d","endpoints":[%s]}`, revision, strings.Join(endpoints, ","))
}

func (l *lab) boot() *watcher {
	w := newWatcher(l.o)
	w.boot(context.Background())
	return w
}

// steps runs enough steps to connect all phones of a test.
func steps(w *watcher) {
	for range 4 {
		w.step(context.Background())
	}
}

func (l *lab) adbCalls() []string {
	l.t.Helper()
	var out []string
	for _, c := range readCalls(l.t, l.calls) {
		args, socket, _ := strings.Cut(c, " socket=")
		if socket != "tcp:localhost:5037" {
			l.t.Errorf("adb %s ran with server socket %q", args, socket)
		}
		out = append(out, args)
	}
	return out
}

func (l *lab) connected() []string {
	l.t.Helper()
	files, err := os.ReadDir(l.conns)
	if err != nil {
		l.t.Fatal(err)
	}
	var out []string
	for _, f := range files {
		out = append(out, f.Name())
	}
	return out
}

// want checks which endpoints adb is connected to and which one is selected.
func (l *lab) want(selected string, conns ...string) {
	l.t.Helper()
	if got := l.connected(); !slices.Equal(got, conns) {
		l.t.Fatalf("connected %q, want %q; calls %q; logs %q", got, conns, l.adbCalls(), l.logs)
	}
	l.wantEnv(SerialEnv, selected)
	l.wantEnv(AddrEnv, selected)
}

// wantEnv checks a variable; "" means that it is not set at all.
func (l *lab) wantEnv(key, value string) {
	l.t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	if got, set := l.env[key]; got != value || set != (value != "") {
		l.t.Fatalf("%s = %q (set: %v), want %q; logs %q", key, got, set, value, l.logs)
	}
}

func (l *lab) eventually(what string, ok func() bool) {
	l.t.Helper()
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return
		}
	}
	l.t.Fatalf("timed out: %s; calls %q", what, l.adbCalls())
}

func TestHotLendAndRevoke(t *testing.T) {
	for name, empty := range map[string]string{
		"empty endpoints":   snap(1),
		"omitted endpoints": `{"vmInstanceId":"vm","revision":"1"}`,
	} {
		t.Run(name, func(t *testing.T) {
			// A stale startup address must not count once there is a snapshot.
			l := newLab(t, map[string]string{AddrEnv: phoneB, SerialEnv: phoneB})
			l.touch(filepath.Join(l.conns, manual))
			l.write(empty)
			w := l.boot()
			l.want("", manual)
			if got := l.adbCalls(); got != nil {
				t.Fatalf("adb ran for an empty snapshot: %q", got)
			}

			l.write(snap(2, lent(phoneA)))
			steps(w)
			l.want(phoneA, phoneA, manual)

			l.write(snap(3))
			steps(w)
			l.want("", manual)
			if got, want := l.adbCalls(), []string{"connect " + phoneA, "disconnect " + phoneA}; !slices.Equal(got, want) {
				t.Fatalf("calls %q, want %q", got, want)
			}
		})
	}
}

func TestBootConnectsLentPhone(t *testing.T) {
	l := newLab(t, nil)
	l.write(snap(4, lent(phoneA)))
	l.boot()
	l.want(phoneA, phoneA)
}

func TestTwoPhones(t *testing.T) {
	l := newLab(t, nil)
	l.write(snap(2, lent(phoneA)))
	w := l.boot()
	l.want(phoneA, phoneA)

	l.write(snap(3, lent(phoneA), lent(phoneB)))
	steps(w)
	l.want("", phoneA, phoneB)

	l.write(snap(4, lent(phoneB)))
	steps(w)
	l.want(phoneB, phoneB)
}

// With two phones lent, the one that connects must not be selected: commands
// would go to it although another phone may be meant.
func TestTwoPhonesOneUnreachable(t *testing.T) {
	l := newLab(t, nil)
	l.touch(filepath.Join(l.fail, phoneB))
	l.write(snap(2, lent(phoneA), lent(phoneB)))
	l.boot()
	l.want("", phoneA)
}

func TestInvalidSnapshotDisconnects(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "shell-ran")
	bad := map[string]string{
		"revision 0":      snap(0, lent(phoneA)),
		"no revision":     `{"endpoints":[` + lent(phoneA) + `]}`,
		"corrupt":         `{"revision":"2","endpoints":[`,
		"empty file":      "",
		"wrong type":      `{"revision":"2","endpoints":"` + phoneA + `"}`,
		"too large":       snap(2, lent(phoneA)) + strings.Repeat(" ", maxSnapshotSize),
		"flag":            snap(2, lent("--help")),
		"flag with port":  snap(2, lent("-a:5555")),
		"host name":       snap(2, lent("localhost:5555")),
		"shell":           snap(2, lent("10.0.0.1:5555;touch "+marker)),
		"shell expansion": snap(2, lent("$(touch "+marker+"):5555")),
		"one bad of two":  snap(2, lent(phoneA), lent("nope")),
		"bad expiry":      snap(2, lentUntil(phoneA, "tomorrow")),
		"listed twice":    snap(2, lent(phoneA), lent(phoneA)),
		"missing":         "",
	}
	for name, content := range bad {
		t.Run(name, func(t *testing.T) {
			l := newLab(t, map[string]string{AddrEnv: phoneA})
			l.touch(filepath.Join(l.conns, manual))
			l.write(snap(1, lent(phoneA)))
			w := l.boot()
			l.want(phoneA, phoneA, manual)

			if strings.HasPrefix(name, "missing") {
				if err := os.Remove(l.o.File); err != nil {
					t.Fatal(err)
				}
			} else {
				l.write(content)
			}
			steps(w)
			l.want("", manual)
			if got, want := l.adbCalls(), []string{"connect " + phoneA, "disconnect " + phoneA}; !slices.Equal(got, want) {
				t.Fatalf("calls %q, want %q", got, want)
			}
			if _, err := os.Stat(marker); err == nil {
				t.Fatal("a shell ran the endpoint")
			}

			l.write(snap(3, lent(phoneA))) // and it recovers
			steps(w)
			l.want(phoneA, phoneA, manual)
		})
	}
}

func TestInvalidSnapshotAtBootHasNoFallback(t *testing.T) {
	l := newLab(t, map[string]string{AddrEnv: phoneA})
	l.write("{")
	steps(l.boot())
	l.want("")
	if got := l.adbCalls(); got != nil {
		t.Fatalf("adb ran: %q", got)
	}
}

func TestUnknownKindIsIgnored(t *testing.T) {
	l := newLab(t, nil)
	l.write(snap(1, `{"leaseId":"x","kind":"usbip","endpoint":"anything"}`, lent(phoneA)))
	l.boot()
	l.want(phoneA, phoneA)
}

// A newer Nexus may add fields, at the top or in an entry.
func TestUnknownFieldsAreIgnored(t *testing.T) {
	l := newLab(t, nil)
	l.write(snap(1, lent(phoneA)))
	w := l.boot()
	l.want(phoneA, phoneA)

	l.write(`{"revision":"2","extra":{"a":[1]},"endpoints":[` +
		`{"leaseId":"new","kind":"adb","endpoint":"` + phoneB + `","extra":"x"}]}`)
	steps(w)
	l.want(phoneB, phoneB)
}

func TestExpiry(t *testing.T) {
	start := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	l := newLab(t, nil)
	l.setClock(start)
	l.o.Poll = time.Hour
	l.write(snap(2,
		lentUntil(phoneA, start.Add(time.Minute).Format(time.RFC3339)),
		lentUntil(phoneB, start.Add(10*time.Minute).Format(time.RFC3339)),
		lentUntil("10.0.0.1:40003", start.Format(time.RFC3339)))) // expired already
	w := l.boot()
	steps(w)
	l.want("", phoneA, phoneB)
	if d := w.step(context.Background()); d != time.Minute {
		t.Fatalf("next step in %s, want 1m (the first expiry)", d)
	}
	l.setClock(start.Add(time.Minute))
	if d := w.step(context.Background()); d != 9*time.Minute {
		t.Fatalf("next step in %s, want 9m", d)
	}
	l.want(phoneB, phoneB)
	l.setClock(start.Add(10 * time.Minute))
	w.step(context.Background())
	l.want("")
}

// The expiry alone wakes the background loop: no write, and no poll in reach.
func TestExpiryWakesTheLoop(t *testing.T) {
	l := newLab(t, nil)
	l.o.Poll = time.Hour
	l.write(snap(2, lentUntil(phoneA, time.Now().Add(3*time.Second).Format(time.RFC3339Nano))))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	Start(ctx, l.o)
	l.eventually("the expired phone is disconnected", func() bool {
		return slices.Contains(l.adbCalls(), "disconnect "+phoneA) && l.o.Getenv(SerialEnv) == ""
	})
}

// Changes are found by polling, without any notification.
func TestStartPolls(t *testing.T) {
	l := newLab(t, nil)
	l.write(snap(1))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	Start(ctx, l.o)
	l.write(snap(2, lent(phoneA)))
	l.eventually("phone selected", func() bool { return l.o.Getenv(SerialEnv) == phoneA })
	l.write(snap(3))
	l.eventually("phone disconnected", func() bool {
		return l.o.Getenv(SerialEnv) == "" && len(l.connected()) == 0
	})
}

func TestLegacyUntilSnapshotAppears(t *testing.T) {
	l := newLab(t, map[string]string{AddrEnv: phoneA})
	w := l.boot()
	steps(w)
	l.want(phoneA, phoneA)
	if got := l.adbCalls(); len(got) != 1 {
		t.Fatalf("calls %q, want one connect", got)
	}

	l.write(snap(1, lent(phoneA))) // the same phone stays connected
	steps(w)
	l.want(phoneA, phoneA)
	if got := l.adbCalls(); len(got) != 1 {
		t.Fatalf("calls %q, want one connect", got)
	}

	l.write(snap(2))
	steps(w)
	l.want("")
}

func TestLegacyPhoneNotInSnapshot(t *testing.T) {
	l := newLab(t, map[string]string{AddrEnv: phoneA})
	w := l.boot()
	l.write(snap(1, lent(phoneB)))
	steps(w)
	l.want(phoneB, phoneB)
}

func TestNewLeaseOnSameEndpointReconnects(t *testing.T) {
	l := newLab(t, nil)
	l.write(snap(1, lent(phoneA)))
	w := l.boot()
	l.write(snap(2, strings.Replace(lent(phoneA), "lease-", "other-", 1)))
	steps(w)
	l.want(phoneA, phoneA)
	if got, want := l.adbCalls(), []string{"connect " + phoneA, "disconnect " + phoneA, "connect " + phoneA}; !slices.Equal(got, want) {
		t.Fatalf("calls %q, want %q", got, want)
	}
}

func TestFailedConnectIsRetriedLater(t *testing.T) {
	start := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	l := newLab(t, nil)
	l.setClock(start)
	l.o.RetryDelay = 4 * time.Second
	l.touch(filepath.Join(l.fail, phoneA))
	l.write(snap(1, lent(phoneA)))
	w := newWatcher(l.o)
	steps(w)
	if got := l.adbCalls(); len(got) != 1 {
		t.Fatalf("calls %q, want one until the retry is due", got)
	}
	if err := os.Remove(filepath.Join(l.fail, phoneA)); err != nil {
		t.Fatal(err)
	}
	l.setClock(start.Add(4 * time.Second))
	steps(w)
	l.want(phoneA, phoneA)
}

func TestRetryDelayIsBounded(t *testing.T) {
	now := time.Now()
	p := &phone{tries: 1000}
	p.failed(fmt.Errorf("x"), now, time.Second)
	if d := p.retryAt.Sub(now); d != maxRetryDelay {
		t.Fatalf("retry in %s, want %s", d, maxRetryDelay)
	}
}

func TestForeignSerialIsKept(t *testing.T) {
	l := newLab(t, map[string]string{SerialEnv: "mine"})
	l.write(snap(1, lent(phoneA)))
	w := l.boot()
	l.wantEnv(SerialEnv, "mine")
	l.wantEnv(AddrEnv, phoneA)
	l.write(snap(2))
	steps(w)
	l.wantEnv(SerialEnv, "mine")
	l.wantEnv(AddrEnv, "")
}

func TestVendorKeysSetWithoutAPhone(t *testing.T) {
	for _, withSnapshot := range []bool{true, false} {
		t.Run(fmt.Sprintf("snapshot=%v", withSnapshot), func(t *testing.T) {
			l := newLab(t, nil)
			l.touch(l.o.KeyFile)
			if withSnapshot {
				l.write(snap(1))
			}
			w := l.boot()
			l.wantEnv(VendorKeysEnv, l.o.KeyFile)
			l.write(snap(2, lent(phoneA)))
			steps(w)
			if got, want := l.adbCalls(), []string{"connect " + phoneA}; !slices.Equal(got, want) {
				t.Fatalf("calls %q, want %q (no server restart)", got, want)
			}
		})
	}
}

func TestLateKeyRestartsServerOnce(t *testing.T) {
	l := newLab(t, nil)
	l.write(snap(1, lent(phoneA)))
	w := l.boot()
	l.wantEnv(VendorKeysEnv, "")

	l.touch(l.o.KeyFile)
	l.write(snap(2, lent(phoneA), lent(phoneB)))
	steps(w)
	l.wantEnv(VendorKeysEnv, l.o.KeyFile)
	l.want("", phoneA, phoneB)

	if err := os.Remove(l.o.KeyFile); err != nil {
		t.Fatal(err)
	}
	steps(w)
	l.touch(l.o.KeyFile)
	steps(w)
	if got, want := l.adbCalls(), []string{"connect " + phoneA, "kill-server", "connect " + phoneA, "connect " + phoneB}; !slices.Equal(got, want) {
		t.Fatalf("calls %q, want %q", got, want)
	}
}

func TestSnapshotFileFromEnv(t *testing.T) {
	o := Options{Getenv: func(k string) string { return map[string]string{SnapshotFileEnv: "/x"}[k] }}
	o.defaults()
	if o.File != "/x" {
		t.Fatalf("file %q", o.File)
	}
	o = Options{Getenv: func(string) string { return "" }}
	o.defaults()
	if o.File != "/run/nexus/remote-devices/endpoints.json" || o.Poll != 2*time.Second {
		t.Fatalf("file %q, poll %s", o.File, o.Poll)
	}
}

func TestValidEndpoint(t *testing.T) {
	for s, want := range map[string]bool{
		"10.0.0.1:5555":       true,
		"[fd00::1]:5555":      true,
		"10.0.0.1:1":          true,
		"10.0.0.1:65535":      true,
		"10.0.0.1:0":          false,
		"10.0.0.1:65536":      false,
		"10.0.0.1:05555":      false,
		"10.0.0.1:+5555":      false,
		"10.0.0.1:adb":        false,
		"10.0.0.1:":           false,
		"10.0.0.1":            false,
		" 10.0.0.1:5555":      false,
		"10.0.0.1:5555\n":     false,
		"10.0.0.1:5555 -a":    false,
		"[fe80::1%eth0]:5555": false,
		"[fe80::1%-a b]:5555": false,
		"fd00::1:5555":        false,
		"phone.example:5555":  false,
		"-H:5555":             false,
		":5555":               false,
		"":                    false,
	} {
		if err := validEndpoint(s); (err == nil) != want {
			t.Errorf("validEndpoint(%q) = %v, want valid %v", s, err, want)
		}
	}
}
