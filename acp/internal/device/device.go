// SPDX-License-Identifier: Apache-2.0

// Package device connects adb to the phones that Nexus lends to the VM or
// container. Nexus lists them in a snapshot file that it keeps current while
// the VM runs (watch.go); without that file, NEXUS_DEVICE_ADB holds the ADB TCP
// address of one phone at startup. Nexus may also share an ADB key at
// /run/workfort-adb/adbkey. Programs the runner starts inherit the variables
// set here. The package is the same in adjutant-native and adjutant-acp.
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
	// KeyFile is the read-only ADB key Nexus shares with the phone's lease.
	KeyFile = "/run/workfort-adb/adbkey"
	// VendorKeysEnv makes adb use KeyFile, so the phone is approved only once.
	VendorKeysEnv = "ADB_VENDOR_KEYS"
	// SerialEnv selects the phone for adb when it is connected.
	SerialEnv = "ANDROID_SERIAL"

	// serverSocket keeps the adb server on the VM's loopback address, whatever
	// the runner's environment says. adb does not accept 127.0.0.1 here.
	serverSocket = "ADB_SERVER_SOCKET=tcp:localhost:5037"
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
	Stat           func(string) (os.FileInfo, error)
	ADB            string // adb binary, "adb" if empty
	KeyFile        string // KeyFile if empty
	File           string // $ADJUTANT_REMOTE_DEVICES_FILE or SnapshotFile if empty
	Poll           time.Duration
	Attempts       int
	AttemptTimeout time.Duration
	RetryDelay     time.Duration
	Logf           func(format string, args ...any)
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
	if o.Stat == nil {
		o.Stat = os.Stat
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

// useKey points adb at the shared key if the file is there, and reports whether
// it is.
func (o *Options) useKey() bool {
	fi, err := o.Stat(o.KeyFile)
	if err != nil || fi.IsDir() {
		return false
	}
	if err := o.Setenv(VendorKeysEnv, o.KeyFile); err != nil {
		o.Logf("device: cannot set %s: %v", VendorKeysEnv, err)
	}
	return true
}

// Connect connects adb to the phone named by NEXUS_DEVICE_ADB, if any. It sets
// ADB_VENDOR_KEYS to the shared key first (adb reads it when its server
// starts), and ANDROID_SERIAL after a successful connect; it never replaces a
// value that is already set. It reports whether adb connected. A failure is
// only logged: the agent runs without the phone.
func Connect(ctx context.Context, o Options) bool {
	o.defaults()
	addr := strings.TrimSpace(o.Getenv(AddrEnv))
	if addr == "" {
		return false
	}
	if o.Getenv(VendorKeysEnv) == "" {
		o.useKey()
	}
	if _, err := exec.LookPath(o.ADB); err != nil {
		o.Logf("device: %s=%s is set but adb is not installed; continuing without the phone", AddrEnv, addr)
		return false
	}
	for attempt := 1; attempt <= o.Attempts; attempt++ {
		out, err := connectOnce(ctx, o, addr)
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
		select {
		case <-ctx.Done():
		case <-time.After(o.RetryDelay):
		}
		if ctx.Err() != nil {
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

// runADB runs one adb command, without a shell, and returns its output as one
// line. The error includes the output.
func runADB(ctx context.Context, o Options, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, o.AttemptTimeout)
	defer cancel()
	cmd, err := spawn.Runner(ctx, o.ADB, args, spawn.Options{Env: []string{serverSocket}})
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
		return text, errors.New("timed out after " + o.AttemptTimeout.String())
	}
	if err != nil && text != "" {
		err = fmt.Errorf("%w: %s", err, text)
	}
	return text, err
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
