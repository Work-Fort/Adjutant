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
	srv   string // file with the ID and the owner of the running adb server
	conns string // directory with one file per connected endpoint
	fail  string // directory: an endpoint with a file here refuses to connect
	mu    sync.Mutex
	env   map[string]string
	logs  []string
	now   time.Time // zero: real time
	w     *watcher  // made by boot
}

const (
	phoneA = "10.0.0.1:40001"
	phoneB = "10.0.0.1:40002"
	manual = "192.0.2.9:5555"
)

func newLab(t *testing.T, vars map[string]string) *lab {
	t.Helper()
	dir := t.TempDir()
	l := &lab{t: t, calls: filepath.Join(dir, "calls"), srv: filepath.Join(dir, "server"), conns: filepath.Join(dir, "conns"), fail: filepath.Join(dir, "fail"), env: map[string]string{}}
	for k, v := range vars {
		l.env[k] = v
	}
	for _, d := range []string{l.conns, l.fail} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	script := fmt.Sprintf(`#!/bin/sh
echo "$* env=$ADB_SERVER_SOCKET $HOME [$ADB_VENDOR_KEYS$ANDROID_USER_HOME$ANDROID_SDK_HOME]" >> %q
srv=%q
cd %q || exit 1
up() { [ -e "$srv" ] || { echo x >> "$srv.count"; echo "s$(wc -l < "$srv.count") runner" > "$srv"; }; }
case "$1" in
start-server) up ;;
devices) up; echo "List of devices attached"; for d in *; do [ ! -e "$d" ] || printf '%%s\tunauthorized\n' "$d"; done ;;
connect)
  up
  if [ -e %q/"$2" ]; then echo "failed to connect to '$2': Connection refused"; exit 0; fi
  : > "$2"; echo "connected to $2" ;;
disconnect)
  if [ ! -e "$2" ]; then echo "error: no such device '$2'"; exit 1; fi
  rm "$2"; echo "disconnected $2" ;;
kill-server) rm -f ./* "$srv" ;;
esac
`, l.calls, l.srv, l.conns, l.fail)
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
		ADBHome:        filepath.Join(dir, "home"),
		KeyFile:        filepath.Join(dir, "adbkey"),
		Server:         l.server,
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
	// The runner's own environment must not add keys or move adb's directory.
	for _, k := range []string{VendorKeysEnv, "ANDROID_USER_HOME", "ANDROID_SDK_HOME"} {
		t.Setenv(k, "/elsewhere")
	}
	l.addKey()
	return l
}

// addKey puts the persistent key pair in place; removeKey takes it away.
func (l *lab) addKey() {
	l.t.Helper()
	writeKeys(l.t, l.o.KeyFile)
}

func (l *lab) removeKey() {
	l.t.Helper()
	for _, f := range []string{l.o.KeyFile, l.o.KeyFile + ".pub"} {
		if err := os.Remove(f); err != nil {
			l.t.Fatal(err)
		}
	}
}

func (l *lab) server() (Server, error) {
	data, err := os.ReadFile(l.srv)
	if os.IsNotExist(err) {
		return Server{}, nil
	}
	f := strings.Fields(string(data))
	if err != nil || len(f) != 2 {
		return Server{}, fmt.Errorf("server file %q: %v", data, err)
	}
	return Server{ID: f[0], Foreign: f[1] != "runner"}, nil
}

// setServer replaces the adb server without the runner; "" stops it. The
// connections are gone with the old one.
func (l *lab) setServer(state string) {
	l.t.Helper()
	for _, c := range l.connected() {
		if err := os.Remove(filepath.Join(l.conns, c)); err != nil {
			l.t.Fatal(err)
		}
	}
	if err := os.Remove(l.srv); err != nil && !os.IsNotExist(err) {
		l.t.Fatal(err)
	}
	if state != "" {
		if err := os.WriteFile(l.srv, []byte(state), 0o644); err != nil {
			l.t.Fatal(err)
		}
	}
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
	l.w = newWatcher(l.o)
	l.w.boot(context.Background())
	return l.w
}

// steps runs enough steps to connect all phones of a test.
func steps(w *watcher) {
	for range 4 {
		w.step(context.Background())
	}
}

// adbCalls lists the adb commands so far, without the "devices" checks.
func (l *lab) adbCalls() []string {
	l.t.Helper()
	var out []string
	for _, c := range readCalls(l.t, l.calls) {
		args, env, _ := strings.Cut(c, " env=")
		if want := "tcp:localhost:5037 " + l.o.ADBHome + " []"; env != want {
			l.t.Errorf("adb %s ran with %q, want %q", args, env, want)
		}
		if args != "devices" {
			out = append(out, args)
		}
	}
	return out
}

// wantCalls checks the adb commands since the first skip ones.
func (l *lab) wantCalls(skip int, want ...string) {
	l.t.Helper()
	if got := l.adbCalls(); len(got) < skip || !slices.Equal(got[skip:], want) {
		l.t.Fatalf("calls %q, want %q after the first %d; logs %q", got, want, skip, l.logs)
	}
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
			if got, want := l.adbCalls(), []string{"start-server", "connect " + phoneA, "disconnect " + phoneA}; !slices.Equal(got, want) {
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
			if got, want := l.adbCalls(), []string{"start-server", "connect " + phoneA, "disconnect " + phoneA}; !slices.Equal(got, want) {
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
	if got := l.adbCalls(); len(got) != 2 {
		t.Fatalf("calls %q, want start-server and one connect", got)
	}

	l.write(snap(1, lent(phoneA))) // the same phone stays connected
	steps(w)
	l.want(phoneA, phoneA)
	if got := l.adbCalls(); len(got) != 2 {
		t.Fatalf("calls %q, want start-server and one connect", got)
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
	if got, want := l.adbCalls(), []string{"start-server", "connect " + phoneA, "disconnect " + phoneA, "connect " + phoneA}; !slices.Equal(got, want) {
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
	if got := l.adbCalls(); len(got) != 2 {
		t.Fatalf("calls %q, want start-server and one connect until the retry is due", got)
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
	p := &retry{tries: 1000}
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

const (
	serialA  = "10.0.0.1:41001"
	serialB  = "10.0.0.1:41002"
	browserA = "10.0.0.1:42001"
	browserB = "10.0.0.1:42002"
)

// guest is an entry of another kind than adb, with until_revoked and
// expires_at as given ("" leaves the field out).
func guest(kind, addr, lease string, untilRevoked bool, expiry string) string {
	e := fmt.Sprintf(`{"leaseId":%q,"kind":%q,"endpoint":%q`, lease, kind, addr)
	if untilRevoked {
		e += `,"untilRevoked":true`
	}
	if expiry != "" {
		e += fmt.Sprintf(`,"expiresAt":%q`, expiry)
	}
	return e + "}"
}

func serial(addr string) string  { return guest(kindSerial, addr, "lease-"+addr, true, "") }
func browser(addr string) string { return guest(kindBrowser, addr, "lease-"+addr, true, "") }

// wantGuests checks the selected serial port and the one browser that the runner
// sees. No variable ever names a browser.
func (l *lab) wantGuests(serial, browser string) {
	l.t.Helper()
	l.wantEnv(SerialAddrEnv, serial)
	l.wantEnv(BrowserAddrEnv, "")
	if got, _, _ := strings.Cut(l.w.guests[kindBrowser], " "); got != browser {
		l.t.Fatalf("the browser is %q, want %q; logs %q", got, browser, l.logs)
	}
}

// ADB, serial and browser come and go on their own: lending or revoking a
// serial port or a browser never touches adb.
func TestCoexistingKinds(t *testing.T) {
	l := newLab(t, nil)
	l.write(snap(1, lent(phoneA), serial(serialA), browser(browserA)))
	w := l.boot()
	l.want(phoneA, phoneA)
	l.wantGuests(serialA, browserA)

	l.write(snap(2, lent(phoneA), browser(browserA)))
	steps(w)
	l.want(phoneA, phoneA)
	l.wantGuests("", browserA)

	l.write(snap(3, lent(phoneA), serial(serialB)))
	steps(w)
	l.want(phoneA, phoneA)
	l.wantGuests(serialB, "")

	l.write(snap(4, serial(serialB), browser(browserB)))
	steps(w)
	l.want("")
	l.wantGuests(serialB, browserB)
	l.wantCalls(0, "start-server", "connect "+phoneA, "disconnect "+phoneA)
}

// A serial port alone needs no adb, and replaces a stale inherited value.
func TestGuestWithoutAnyPhone(t *testing.T) {
	l := newLab(t, map[string]string{SerialAddrEnv: serialB, BrowserAddrEnv: browserB})
	l.write(snap(1, serial(serialA)))
	l.boot()
	l.want("")
	l.wantGuests(serialA, "")
	if got := l.adbCalls(); got != nil {
		t.Fatalf("adb ran for a serial port: %q", got)
	}
}

func TestSeveralGuestsOfAKindSelectNone(t *testing.T) {
	l := newLab(t, nil)
	l.write(snap(1, serial(serialA), serial(serialB), browser(browserA), browser(browserB)))
	w := l.boot()
	l.wantGuests("", "")

	l.write(snap(2, serial(serialA), browser(browserA), browser(browserB)))
	steps(w)
	l.wantGuests(serialA, "")
}

func TestUntilRevokedHasNoExpiry(t *testing.T) {
	start := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	l := newLab(t, nil)
	l.setClock(start)
	l.o.Poll = time.Hour
	l.write(snap(1, serial(serialA), browser(browserA), guest(kindADB, phoneA, "p", true, "")))
	w := l.boot()
	steps(w)
	l.want(phoneA, phoneA)
	l.wantGuests(serialA, browserA)
	if d := w.step(context.Background()); d != time.Hour {
		t.Fatalf("next step in %s, want the poll (1h): until_revoked has no expiry", d)
	}
	l.setClock(start.Add(100 * 365 * 24 * time.Hour))
	steps(w)
	l.want(phoneA, phoneA)
	l.wantGuests(serialA, browserA)
}

// Expiries of all kinds wake the watcher, and an expired one is unselected.
func TestGuestExpiry(t *testing.T) {
	start := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	at := func(d time.Duration) string { return start.Add(d).Format(time.RFC3339) }
	l := newLab(t, nil)
	l.setClock(start)
	l.o.Poll = time.Hour
	l.write(snap(2,
		lent(phoneA),
		guest(kindSerial, serialA, "s", false, at(time.Minute)),
		guest(kindBrowser, browserA, "b", false, at(5*time.Minute)),
		guest(kindBrowser, browserB, "old", false, at(0)))) // expired already
	w := l.boot()
	steps(w)
	l.want(phoneA, phoneA)
	l.wantGuests(serialA, browserA)
	if d := w.step(context.Background()); d != time.Minute {
		t.Fatalf("next step in %s, want 1m (the serial expiry)", d)
	}
	l.setClock(start.Add(time.Minute))
	if d := w.step(context.Background()); d != 4*time.Minute {
		t.Fatalf("next step in %s, want 4m (the browser expiry)", d)
	}
	l.want(phoneA, phoneA)
	l.wantGuests("", browserA)
	l.setClock(start.Add(5 * time.Minute))
	if d := w.step(context.Background()); d != time.Hour {
		t.Fatalf("next step in %s, want the poll", d)
	}
	l.want(phoneA, phoneA)
	l.wantGuests("", "")
}

// logged reports whether a log line has the text.
func (l *lab) logged(text string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.ContainsFunc(l.logs, func(s string) bool { return strings.Contains(s, text) })
}

// A tool that the runner starts while one browser is lent must not inherit its
// address: it would keep it when the browser comes back on another port.
func TestBrowserAddressIsNeverInherited(t *testing.T) {
	for name, onDemand := range map[string]bool{"connect at once": false, "on demand": true} {
		t.Run(name, func(t *testing.T) {
			l := newLab(t, map[string]string{BrowserAddrEnv: browserB})
			if onDemand {
				l.o.OnDemand, l.o.ServerPort = true, -1
			}
			l.write(snap(1, browser(browserA)))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			c := StartController(ctx, l.o)
			defer c.Close()
			l.wantEnv(BrowserAddrEnv, "")
			if !l.logged("browser " + browserA + " is lent") {
				t.Fatalf("the lent browser is not logged: %q", l.logs)
			}
			l.write(snap(2, browser(browserB)))
			l.eventually("the new browser is seen", func() bool { return l.logged("browser " + browserB + " is lent") })
			l.wantEnv(BrowserAddrEnv, "")
		})
	}
}

// Tools don't get ADJUTANT_REMOTE_DEVICES_FILE, so a custom path reaches them as
// NEXUS_REMOTE_DEVICES_FILE, over an inherited one that names another file.
func TestCustomSnapshotPathReachesTools(t *testing.T) {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct{ custom, inherited, want string }{
		"default":           {"", "", ""},
		"default inherited": {"", "/other.json", "/other.json"},
		"custom":            {"/custom/endpoints.json", "", "/custom/endpoints.json"},
		"custom wins":       {"/custom/endpoints.json", "/other.json", "/custom/endpoints.json"},
		"relative":          {"endpoints.json", "", filepath.Join(wd, "endpoints.json")},
	} {
		t.Run(name, func(t *testing.T) {
			vars := map[string]string{}
			if tc.custom != "" {
				vars[SnapshotFileEnv] = tc.custom
			}
			if tc.inherited != "" {
				vars[ToolSnapshotFileEnv] = tc.inherited
			}
			l := newLab(t, vars)
			l.boot()
			l.wantEnv(ToolSnapshotFileEnv, tc.want)
		})
	}
}

// The expiry of a browser alone wakes the background loop.
func TestGuestExpiryWakesTheLoop(t *testing.T) {
	l := newLab(t, nil)
	l.o.Poll = time.Hour
	l.write(snap(2, guest(kindBrowser, browserA, "b", false, time.Now().Add(2*time.Second).Format(time.RFC3339Nano))))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	Start(ctx, l.o)
	if !l.logged("browser " + browserA + " is lent") {
		t.Fatalf("the lent browser is not logged: %q", l.logs)
	}
	l.eventually("the expired browser is gone", func() bool { return l.logged("browser " + browserA + " is no longer selected") })
}

// A bad serial or browser entry drops its kind only; the phones stay.
func TestBadGuestEntryDropsItsKind(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "shell-ran")
	conflict := time.Now().Add(time.Hour).Format(time.RFC3339)
	for name, bad := range map[string]string{
		"until_revoked and expires_at": guest(kindSerial, serialB, "x", true, conflict),
		"host name":                    guest(kindSerial, "localhost:5555", "x", true, ""),
		"url":                          guest(kindSerial, "rfc2217://10.0.0.1:41001", "x", true, ""),
		"flag":                         guest(kindSerial, "--help", "x", true, ""),
		"shell":                        guest(kindSerial, "10.0.0.1:1;touch "+marker, "x", true, ""),
		"bad expiry":                   guest(kindSerial, serialB, "x", false, "tomorrow"),
		"listed twice":                 serial(serialA),
	} {
		t.Run(name, func(t *testing.T) {
			l := newLab(t, nil)
			l.write(snap(1, lent(phoneA), serial(serialA), browser(browserA)))
			w := l.boot()
			l.wantGuests(serialA, browserA)

			l.write(snap(2, lent(phoneA), serial(serialA), bad, browser(browserA)))
			steps(w)
			l.want(phoneA, phoneA)
			l.wantGuests("", browserA)
			l.wantCalls(0, "start-server", "connect "+phoneA)
			if _, err := os.Stat(marker); err == nil {
				t.Fatal("a shell ran the endpoint")
			}

			// The same rule for browsers.
			l.write(snap(3, lent(phoneA), serial(serialA), browser(browserA),
				strings.Replace(bad, `"kind":"serial"`, `"kind":"browser"`, 1)))
			steps(w)
			l.want(phoneA, phoneA)
			l.wantGuests(serialA, "")
		})
	}
}

// until_revoked with expires_at on a phone is a bad adb entry: nothing is lent.
func TestConflictingADBEntryInvalidatesSnapshot(t *testing.T) {
	l := newLab(t, nil)
	l.write(snap(1, lent(phoneA), serial(serialA)))
	w := l.boot()
	l.want(phoneA, phoneA)
	l.write(snap(2, guest(kindADB, phoneA, "lease-"+phoneA, true, time.Now().Add(time.Hour).Format(time.RFC3339)), serial(serialA)))
	steps(w)
	l.want("")
	l.wantGuests("", "")
}

// Detach, an unreadable or missing snapshot, and a new lease on the endpoint.
func TestGuestRemoval(t *testing.T) {
	for name, change := range map[string]func(l *lab){
		"detach":     func(l *lab) { l.write(snap(2, lent(phoneA))) },
		"corrupt":    func(l *lab) { l.write("{") },
		"revision 0": func(l *lab) { l.write(snap(0, serial(serialA), browser(browserA))) },
		"missing": func(l *lab) {
			if err := os.Remove(l.o.File); err != nil {
				l.t.Fatal(err)
			}
		},
		"unreadable": func(l *lab) {
			if err := os.Remove(l.o.File); err != nil {
				l.t.Fatal(err)
			}
			if err := os.Mkdir(l.o.File, 0o755); err != nil {
				l.t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLab(t, nil)
			l.write(snap(1, lent(phoneA), serial(serialA), browser(browserA)))
			w := l.boot()
			l.wantGuests(serialA, browserA)
			change(l)
			w.step(context.Background()) // at once, in a single step
			l.wantGuests("", "")
		})
	}
}

// Inherited serial and browser selections are cleared at once when there is
// no snapshot, while the legacy phone of NEXUS_DEVICE_ADB stays.
func TestNoSnapshotClearsInheritedGuests(t *testing.T) {
	l := newLab(t, map[string]string{AddrEnv: phoneA, SerialAddrEnv: serialB, BrowserAddrEnv: browserB})
	w := l.boot()
	l.want(phoneA, phoneA)
	l.wantGuests("", "")
	w.step(context.Background()) // still absent on the next poll
	l.want(phoneA, phoneA)
	l.wantGuests("", "")

	l.write(snap(1, lent(phoneA), serial(serialA), browser(browserA)))
	steps(w)
	l.want(phoneA, phoneA)
	l.wantGuests(serialA, browserA)
}

// A rotated lease comes with a new endpoint (Nexus never reuses one within a
// VM run): the selection moves to it in one step.
func TestGuestLeaseRotation(t *testing.T) {
	l := newLab(t, nil)
	l.write(snap(1, guest(kindSerial, serialA, "one", true, ""), guest(kindBrowser, browserA, "one-b", true, "")))
	w := l.boot()
	l.wantGuests(serialA, browserA)
	l.write(snap(2, guest(kindSerial, serialB, "two", true, ""), guest(kindBrowser, browserB, "two-b", true, "")))
	w.step(context.Background())
	l.wantGuests(serialB, browserB)
	if got := w.guests[kindSerial]; got != serialB+" two" {
		t.Fatalf("tracked %q, want the new lease", got)
	}
}

func TestParseEndpointDurations(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name      string
		entry     string
		active    bool
		hasExpiry bool
		bad       bool
	}{
		{"until_revoked", guest(kindSerial, serialA, "l", true, ""), true, false, false},
		{"neither (older Nexus)", guest(kindSerial, serialA, "l", false, ""), true, false, false},
		{"future expiry", guest(kindSerial, serialA, "l", false, now.Add(time.Second).Format(time.RFC3339)), true, true, false},
		{"past expiry", guest(kindSerial, serialA, "l", false, now.Format(time.RFC3339)), false, true, false},
		{"both", guest(kindSerial, serialA, "l", true, now.Add(time.Hour).Format(time.RFC3339)), false, false, true},
	} {
		s, err := parseSnapshot([]byte(snap(1, c.entry)), now)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		_, active := s.guests[kindSerial][serialA]
		if active != c.active || !s.nextExpiry.IsZero() != (c.hasExpiry && c.active) || (s.guestErr[kindSerial] != nil) != c.bad {
			t.Errorf("%s: active %v, expiry %v, err %v", c.name, active, s.nextExpiry, s.guestErr[kindSerial])
		}
	}
}
