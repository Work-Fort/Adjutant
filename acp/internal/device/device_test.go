// SPDX-License-Identifier: Apache-2.0

package device

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type env map[string]string

func (e env) get(k string) string { return e[k] }
func (e env) set(k, v string) error {
	e[k] = v
	return nil
}

// fakeADB writes an adb stand-in that logs its arguments and ADB_VENDOR_KEYS to
// a file and then runs body. start-server only succeeds and is not logged.
func fakeADB(t *testing.T, body string) (bin, calls string) {
	t.Helper()
	dir := t.TempDir()
	bin = filepath.Join(dir, "adb")
	calls = filepath.Join(dir, "calls")
	script := fmt.Sprintf("#!/bin/sh\n[ \"$1\" != start-server ] || exit 0\necho \"$* keys=$ADB_VENDOR_KEYS\" >> %q\n%s\n", calls, body)
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, calls
}

func readCalls(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

func writeKeys(t *testing.T, key string) {
	t.Helper()
	for path, data := range map[string]string{key: "private", key + ".pub": "public"} {
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func options(t *testing.T, e env, bin string, logs *[]string) Options {
	t.Helper()
	dir := t.TempDir()
	key := filepath.Join(dir, "adbkey")
	writeKeys(t, key)
	looks := 0
	return Options{
		Getenv:  e.get,
		Setenv:  e.set,
		ADB:     bin,
		ADBHome: filepath.Join(dir, "home"),
		KeyFile: key,
		Server: func() (Server, error) { // none at first, then always the same
			if looks++; looks == 1 {
				return Server{}, nil
			}
			return Server{ID: "1"}, nil
		},
		AttemptTimeout: 2 * time.Second,
		RetryDelay:     time.Millisecond,
		Logf:           func(f string, a ...any) { *logs = append(*logs, fmt.Sprintf(f, a...)) },
	}
}

func TestConnectUnsetDoesNothing(t *testing.T) {
	bin, calls := fakeADB(t, "echo connected to x")
	e := env{}
	var logs []string
	if Connect(context.Background(), options(t, e, bin, &logs)) {
		t.Fatal("connected without NEXUS_DEVICE_ADB")
	}
	if got := readCalls(t, calls); got != nil {
		t.Fatalf("adb ran: %v", got)
	}
	if len(e) != 0 || len(logs) != 0 {
		t.Fatalf("env %v, logs %v", e, logs)
	}
}

func TestConnectSuccessSetsSerial(t *testing.T) {
	bin, calls := fakeADB(t, `echo "connected to $2"`)
	e := env{AddrEnv: "10.0.0.1:5555"}
	var logs []string
	if !Connect(context.Background(), options(t, e, bin, &logs)) {
		t.Fatalf("not connected; logs %v", logs)
	}
	if got := readCalls(t, calls); len(got) != 1 || got[0] != "connect 10.0.0.1:5555 keys=" {
		t.Fatalf("calls %q", got)
	}
	if e[SerialEnv] != "10.0.0.1:5555" {
		t.Fatalf("ANDROID_SERIAL = %q", e[SerialEnv])
	}
	if _, ok := e[VendorKeysEnv]; ok {
		t.Fatal("ADB_VENDOR_KEYS set for the runner")
	}
}

func TestConnectKeepsSerialAndHidesVendorKeys(t *testing.T) {
	bin, calls := fakeADB(t, `echo "already connected to $2"`)
	t.Setenv(VendorKeysEnv, "/mine")
	e := env{AddrEnv: "10.0.0.1:5555", SerialEnv: "other", VendorKeysEnv: "/mine"}
	var logs []string
	if !Connect(context.Background(), options(t, e, bin, &logs)) {
		t.Fatalf("not connected; logs %v", logs)
	}
	if e[SerialEnv] != "other" {
		t.Fatalf("ANDROID_SERIAL replaced: %q", e[SerialEnv])
	}
	if got := readCalls(t, calls); len(got) != 1 || got[0] != "connect 10.0.0.1:5555 keys=" {
		t.Fatalf("calls %q", got)
	}
}

func TestConnectWithoutKeyDoesNotRunADB(t *testing.T) {
	bin, calls := fakeADB(t, `echo "connected to $2"`)
	e := env{AddrEnv: "10.0.0.1:5555"}
	var logs []string
	o := options(t, e, bin, &logs)
	if err := os.Remove(o.KeyFile + ".pub"); err != nil {
		t.Fatal(err)
	}
	if Connect(context.Background(), o) {
		t.Fatal("reported connected")
	}
	if got := readCalls(t, calls); got != nil {
		t.Fatalf("adb ran: %q", got)
	}
	if _, ok := e[SerialEnv]; ok || len(logs) != 1 || !strings.Contains(logs[0], "deferring managed attach") {
		t.Fatalf("env %v, logs %q", e, logs)
	}
}

func TestConnectFailureRetriesAndIsNonFatal(t *testing.T) {
	// adb exits 0 even when it cannot connect.
	bin, calls := fakeADB(t, `echo "failed to connect to '$2': Connection refused"`)
	e := env{AddrEnv: "a:1"}
	var logs []string
	if Connect(context.Background(), options(t, e, bin, &logs)) {
		t.Fatal("reported connected")
	}
	if got := readCalls(t, calls); len(got) != DefaultAttempts {
		t.Fatalf("%d attempts, want %d: %q", len(got), DefaultAttempts, got)
	}
	if _, ok := e[SerialEnv]; ok {
		t.Fatal("ANDROID_SERIAL set after a failure")
	}
	if last := logs[len(logs)-1]; !strings.Contains(last, "continuing without the phone") {
		t.Fatalf("last log %q", last)
	}
}

func TestConnectRetryThenSuccess(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "tried")
	bin, calls := fakeADB(t, fmt.Sprintf(`if [ -e %q ]; then echo "connected to $2"; else touch %q; exit 1; fi`, marker, marker))
	e := env{AddrEnv: "a:1"}
	var logs []string
	if !Connect(context.Background(), options(t, e, bin, &logs)) {
		t.Fatalf("not connected; logs %v", logs)
	}
	if got := readCalls(t, calls); len(got) != 2 {
		t.Fatalf("calls %q", got)
	}
	if e[SerialEnv] != "a:1" {
		t.Fatalf("ANDROID_SERIAL = %q", e[SerialEnv])
	}
}

func TestConnectTimeout(t *testing.T) {
	bin, _ := fakeADB(t, "exec sleep 30")
	e := env{AddrEnv: "a:1"}
	var logs []string
	o := options(t, e, bin, &logs)
	o.Attempts = 2
	o.AttemptTimeout = 100 * time.Millisecond
	start := time.Now()
	if Connect(context.Background(), o) {
		t.Fatal("reported connected")
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("took %s", d)
	}
	// The fake's own log does not tell: a slow machine may not get to run its
	// first line before the timeout.
	if len(logs) != 3 || !strings.Contains(logs[0], "(attempt 1 of 2) failed: timed out") || !strings.Contains(logs[1], "(attempt 2 of 2) failed: timed out") {
		t.Fatalf("logs %q", logs)
	}
}

func TestConnectServerKeepsOutputOpen(t *testing.T) {
	// A started adb server inherits the output and keeps running.
	bin, _ := fakeADB(t, `(sleep 5 &) ; echo "connected to $2"`)
	e := env{AddrEnv: "a:1"}
	var logs []string
	start := time.Now()
	if !Connect(context.Background(), options(t, e, bin, &logs)) {
		t.Fatalf("not connected; logs %v", logs)
	}
	if d := time.Since(start); d > 4*time.Second {
		t.Fatalf("waited for the server: %s", d)
	}
}

func TestConnectNoADB(t *testing.T) {
	e := env{AddrEnv: "a:1"}
	var logs []string
	if Connect(context.Background(), options(t, e, filepath.Join(t.TempDir(), "adb"), &logs)) {
		t.Fatal("reported connected")
	}
	if !strings.Contains(strings.Join(logs, "\n"), "not installed") {
		t.Fatalf("logs %v", logs)
	}
}

func TestConnected(t *testing.T) {
	for out, want := range map[string]bool{
		"connected to 1.2.3.4:5555":                        true,
		"already connected to 1.2.3.4:5555":                true,
		"failed to connect to '1.2.3.4:5555': refused":     false,
		"cannot connect to 1.2.3.4:5555: No route to host": false,
		"unable to connect to 1.2.3.4:5555":                false,
		"":                                                 false,
	} {
		if got := connected(out); got != want {
			t.Errorf("connected(%q) = %v", out, got)
		}
	}
}
