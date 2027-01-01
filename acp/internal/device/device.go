// SPDX-License-Identifier: Apache-2.0

// Package device connects adb to the phones that Nexus lends to the VM or
// container. Nexus lists them in a snapshot file that it keeps current while
// the VM runs (watch.go); without that file, NEXUS_DEVICE_ADB holds the ADB TCP
// address of one phone at startup. Nexus also shares the agent's persistent ADB
// key pair at /run/workfort-adb; without it no phone is attached (key.go).
// The snapshot also lends serial ports (RFC 2217), which the runner only selects
// through NEXUS_DEVICE_SERIAL, and browsers (workfort.scope.v1), which
// scope-browser finds in the snapshot itself. Neither touches adb.
// Programs the runner starts inherit the variables set here. The package is the same in adjutant-native and adjutant-acp.
package device

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/spawn"
)

const (
	// AddrEnv is the ADB address (host:port) of the forwarded phone.
	AddrEnv = "NEXUS_DEVICE_ADB"
	// KeyFile is the agent's persistent ADB private key, shared read-only by
	// Nexus. The public key is next to it, with the suffix ".pub".
	KeyFile = "/run/workfort-adb/adbkey"
	// VendorKeysEnv adds keys to adb's own. The runner's adb never gets it: the
	// persistent key must be the only one it offers to a phone.
	VendorKeysEnv = "ADB_VENDOR_KEYS"
	// SerialEnv selects the phone for adb when it is connected.
	SerialEnv = "ANDROID_SERIAL"

	// DefaultServerPort is the port of the adb server.
	DefaultServerPort = 5037
)

// Defaults for Connect.
const (
	DefaultAttempts       = 3
	DefaultAttemptTimeout = 10 * time.Second
	DefaultRetryDelay     = 2 * time.Second
)

// Options are the parts of the environment this package uses; zero values use the
// real ones.
type Options struct {
	Getenv         func(string) string
	Setenv         func(key, value string) error
	Unsetenv       func(key string) error
	Now            func() time.Time
	ADB            string // adb binary, "adb" if empty
	ADBHome        string // HOME of adb; if empty a private one, see adbHome
	KeyFile        string // KeyFile if empty
	ServerPort     int    // DefaultServerPort if 0; with OnDemand, any free port if negative
	Server         func() (Server, error)
	File           string // $ADJUTANT_REMOTE_DEVICES_FILE or SnapshotFile if empty
	Poll           time.Duration
	Attempts       int
	AttemptTimeout time.Duration
	RetryDelay     time.Duration
	Logf           func(format string, args ...any)

	// OnDemand connects a phone only when a tool uses it. ServerPort is then the
	// port of a proxy, and adb's own server gets another port (see
	// StartController). Server, if set, looks up that internal server.
	OnDemand bool
}

func (o *Options) defaults() {
	if o.Getenv == nil {
		o.Getenv = os.Getenv
	}
	if o.Setenv == nil {
		o.Setenv = os.Setenv
	}
	if o.Unsetenv == nil {
		o.Unsetenv = os.Unsetenv
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.File == "" {
		o.File = o.Getenv(SnapshotFileEnv)
	}
	if o.File == "" {
		o.File = SnapshotFile
	}
	if o.Poll <= 0 {
		o.Poll = DefaultPoll
	}
	if o.ServerPort == 0 {
		o.ServerPort = DefaultServerPort
	}
	if o.Server == nil {
		port := o.ServerPort
		o.Server = func() (Server, error) { return findServer(port) }
	}
	if o.ADB == "" {
		o.ADB = "adb"
	}
	if o.KeyFile == "" {
		o.KeyFile = KeyFile
	}
	if o.Attempts <= 0 {
		o.Attempts = DefaultAttempts
	}
	if o.AttemptTimeout <= 0 {
		o.AttemptTimeout = DefaultAttemptTimeout
	}
	if o.RetryDelay < 0 {
		o.RetryDelay = 0
	}
	if o.Logf == nil {
		o.Logf = func(string, ...any) {}
	}
}

// Connect connects adb to the phone named by NEXUS_DEVICE_ADB, if any, and sets
// ANDROID_SERIAL after a successful connect unless it is already set. It reports
// whether adb connected. A failure is only logged: the agent runs without the
// phone. Without the persistent key it does not run adb at all.
func Connect(ctx context.Context, o Options) bool {
	return newWatcher(o).connectEnv(ctx)
}

func (w *watcher) connectEnv(ctx context.Context) bool {
	o := &w.o
	addr := strings.TrimSpace(o.Getenv(AddrEnv))
	if addr == "" {
		return false
	}
	if _, err := exec.LookPath(o.ADB); err != nil {
		o.Logf("device: %s=%s is set but adb is not installed; continuing without the phone", AddrEnv, addr)
		return false
	}
	if !w.keyReady() {
		return false
	}
	for attempt := 1; attempt <= o.Attempts; attempt++ {
		var out string
		err := w.ensureServer(ctx)
		if err == nil {
			out, err = connectOnce(ctx, *o, addr)
		}
		if err == nil {
			o.Logf("device: adb connected to %s: %s", addr, out)
			if o.Getenv(SerialEnv) == "" {
				if err := o.Setenv(SerialEnv, addr); err != nil {
					o.Logf("device: cannot set %s: %v", SerialEnv, err)
				}
			}
			return true
		}
		o.Logf("device: adb connect %s (attempt %d of %d) failed: %v", addr, attempt, o.Attempts, err)
		if attempt == o.Attempts || ctx.Err() != nil {
			break
		}
		if !sleep(ctx, o.RetryDelay) {
			break
		}
	}
	o.Logf("device: continuing without the phone at %s", addr)
	return false
}

// connectOnce runs `adb connect addr`. adb exits 0 on some failures, so its
// output must also say it connected.
func connectOnce(ctx context.Context, o Options, addr string) (string, error) {
	text, err := runADB(ctx, o, "connect", addr)
	if err == nil && !connected(text) {
		if text == "" {
			text = "no output"
		}
		err = errors.New(text)
	}
	return text, err
}

// runADB runs one adb command and returns its output as one short line.
func runADB(ctx context.Context, o Options, args ...string) (string, error) {
	out, err := adbOutput(ctx, o, args...)
	return oneLine(out), err
}

// adbOutput runs one adb command, without a shell, and returns its output. The
// error includes the output. adb starts its server when none is listening, so
// the default key must be in place (keyReady) unless a server is known to run.
func adbOutput(ctx context.Context, o Options, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, o.AttemptTimeout)
	defer cancel()
	cmd, err := spawn.Runner(ctx, o.ADB, args, spawn.Options{
		Env:  o.adbEnv(),
		Drop: []string{VendorKeysEnv, "ANDROID_USER_HOME", "ANDROID_SDK_HOME"},
	})
	if err != nil {
		return "", err
	}
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	// adb may start its server, which keeps running; do not wait for it to
	// close inherited output.
	cmd.WaitDelay = time.Second
	err = cmd.Run()
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil // adb itself exited; a started server still holds the output
	}
	text := oneLine(out.String())
	if ctx.Err() == context.DeadlineExceeded {
		return out.String(), errors.New("timed out after " + o.AttemptTimeout.String())
	}
	if err != nil && text != "" {
		err = fmt.Errorf("%w: %s", err, text)
	}
	return out.String(), err
}

// adbEnv are the variables every adb command gets. The server stays on the VM's
// loopback address, whatever the runner's environment says; adb does not accept
// 127.0.0.1 here.
func (o *Options) adbEnv() []string {
	env := []string{fmt.Sprintf("ADB_SERVER_SOCKET=tcp:localhost:%d", o.ServerPort)}
	if o.OnDemand {
		env = append(env, fmt.Sprintf("ANDROID_ADB_SERVER_PORT=%d", o.ServerPort))
	}
	if o.ADBHome != "" {
		env = append(env, "HOME="+o.ADBHome)
	}
	return env
}

// connected reports whether adb's output says it is connected.
func connected(out string) bool {
	low := strings.ToLower(out)
	if strings.Contains(low, "failed") || strings.Contains(low, "cannot") || strings.Contains(low, "unable") {
		return false
	}
	return strings.Contains(low, "connected to")
}

func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	return s
}
