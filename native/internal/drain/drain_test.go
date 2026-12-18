// SPDX-License-Identifier: Apache-2.0

package drain

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func waitState(t *testing.T, c *Controller, want State) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if s, _ := c.Status(); s == want {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	s, _ := c.Status()
	t.Fatalf("state %q, want %q", s, want)
}

// hold runs c.Hold in the background and returns a channel closed when it returns.
func hold(ctx context.Context, c *Controller, persist func() error) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.Hold(ctx, persist)
	}()
	return done
}

func waitDone(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Hold did not return")
	}
}

func persistOK() error { return nil }

func TestControllerDrainCancelAndHook(t *testing.T) {
	var hooks atomic.Int32
	var c *Controller
	c = NewController(Options{BeforeDrained: func(context.Context) {
		hooks.Add(1)
		if s, _ := c.Status(); s != Draining {
			t.Errorf("BeforeDrained ran in state %q, want draining", s)
		}
	}})
	if c.Active() {
		t.Fatal("new controller must be running")
	}
	c.Hold(context.Background(), persistOK) // returns at once while running

	for round := int32(1); round <= 2; round++ {
		if got := c.Request(); got != Draining {
			t.Fatalf("Request = %q", got)
		}
		if got := c.Request(); got != Draining {
			t.Fatalf("repeated Request = %q", got)
		}
		done := hold(context.Background(), c, persistOK)
		waitState(t, c, Drained)
		if got := c.Request(); got != Drained {
			t.Fatalf("Request while drained = %q", got)
		}
		if hooks.Load() != round {
			t.Fatalf("BeforeDrained ran %d times after drain %d", hooks.Load(), round)
		}
		if got := c.Cancel(); got != Running {
			t.Fatalf("Cancel = %q", got)
		}
		c.Cancel()
		waitDone(t, done)
	}
}

func TestControllerIdleTimeoutResumes(t *testing.T) {
	c := NewController(Options{IdleTimeout: 50 * time.Millisecond})
	c.Request()
	// The timeout counts from drained, not from the request.
	time.Sleep(100 * time.Millisecond)
	if s, _ := c.Status(); s != Draining {
		t.Fatalf("state %q before the turn finished, want draining", s)
	}
	done := hold(context.Background(), c, persistOK)
	waitDone(t, done)
	if c.Active() {
		t.Fatal("expected running after the idle timeout")
	}

	// A timer from a cancelled drain must not end the next one.
	c.Request()
	c.mu.Lock()
	stale := c.gen
	c.mu.Unlock()
	c.Cancel()
	c.opts.IdleTimeout = 0
	c.Request()
	ctx, cancel := context.WithCancel(context.Background())
	done = hold(ctx, c, persistOK)
	waitState(t, c, Drained)
	c.expire(stale)
	if s, _ := c.Status(); s != Drained {
		t.Fatalf("stale timer changed state to %q", s)
	}
	cancel()
	waitDone(t, done)
}

func TestControllerNotDrainedUntilPersisted(t *testing.T) {
	c := NewController(Options{})
	c.persistRetry = 10 * time.Millisecond
	var ok atomic.Bool
	var calls atomic.Int32
	c.Request()
	done := hold(context.Background(), c, func() error {
		calls.Add(1)
		if ok.Load() {
			return nil
		}
		return errors.New("disk full")
	})
	for calls.Load() < 3 {
		time.Sleep(time.Millisecond)
	}
	if s, _ := c.Status(); s != Draining {
		t.Fatalf("state %q with unsaved messages, want draining", s)
	}
	ok.Store(true)
	waitState(t, c, Drained)
	c.Cancel()
	waitDone(t, done)
}

type cli struct {
	env map[string]string
}

func (c cli) run(args ...string) (code int, stdout, stderr string) {
	var out, errBuf bytes.Buffer
	code = RunCLI(args, func(k string) string { return c.env[k] }, &out, &errBuf)
	return code, out.String(), errBuf.String()
}

func TestSocketAndCLI(t *testing.T) {
	state := t.TempDir()
	c := cli{env: map[string]string{"ADJUTANT_STATE_DIR": state}}
	path := SocketPath(func(k string) string { return c.env[k] })
	if !strings.HasPrefix(path, state) {
		t.Fatalf("socket %s is outside the state dir", path)
	}

	// Unreachable runner: no socket, then a stale one.
	for _, arg := range []string{"--status", "--cancel", "--json"} {
		code, out, errOut := c.run(arg)
		if code != 1 || out != "" || !strings.Contains(errOut, "runner unreachable") {
			t.Fatalf("%s without a runner: code=%d out=%q err=%q", arg, code, out, errOut)
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	ln.SetUnlinkOnClose(false)
	ln.Close()
	if code, _, errOut := c.run("--status"); code != 1 || !strings.Contains(errOut, "runner unreachable") {
		t.Fatalf("stale socket: code=%d err=%q", code, errOut)
	}

	noRefs := filepath.Join(state, "none")
	ctl := NewController(Options{AuthShareDir: noRefs, SecretsDir: noRefs})
	srv, err := Serve(path, ctl, "", nil)
	if err != nil {
		t.Fatalf("Serve must replace a stale socket: %v", err)
	}
	defer srv.Close()
	if _, err := Serve(path, ctl, "", nil); err == nil {
		t.Fatal("Serve must not take over a live runner's socket")
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("socket mode %v err=%v, want 0600", info.Mode(), err)
	}
	if info, err := os.Stat(filepath.Dir(path)); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("socket dir mode %v err=%v, want 0700", info.Mode(), err)
	}

	for _, step := range []struct{ arg, want string }{
		{"--status", "running\n"},
		{"", "draining\n"},
		{"", "draining\n"},
		{"--status", "draining\n"},
		{"--cancel", "running\n"},
		{"--cancel", "running\n"},
	} {
		var args []string
		if step.arg != "" {
			args = []string{step.arg}
		}
		if code, out, errOut := c.run(args...); code != 0 || out != step.want || errOut != "" {
			t.Fatalf("drain %s: code=%d out=%q err=%q, want %q", step.arg, code, out, errOut, step.want)
		}
	}

	code, out, _ := c.run("--status", "--json")
	var got map[string]any
	if err := json.Unmarshal([]byte(out), &got); code != 0 || err != nil || got["state"] != "running" {
		t.Fatalf("--json: code=%d out=%q err=%v", code, out, err)
	}
	since, _ := got["since"].(string)
	if _, err := time.Parse(time.RFC3339, since); err != nil {
		t.Fatalf("--json since: %v", err)
	}
	// Hive checks that ready and profile_revision are there at all.
	if got["ready"] != false || got["profile_revision"] != 0.0 {
		t.Fatalf("--json before the agent started: %v", got)
	}
	for _, step := range []struct {
		boot Boot
		want string
	}{
		{Boot{ProfileRevision: 7, Ready: true}, `"profile_revision":7,"ready":true,"healthy":true,"auth_refs":[],"secret_refs":[]}`},
	} {
		ctl.SetBoot(step.boot)
		if code, out, _ := c.run("--status", "--json"); code != 0 || !strings.HasSuffix(strings.TrimSpace(out), step.want) {
			t.Fatalf("--json: code=%d out=%q, want ...%s", code, out, step.want)
		}
		if code, out, _ := c.run("--status"); code != 0 || out != "running\n" {
			t.Fatalf("plain status with %+v: code=%d out=%q", step.boot, code, out)
		}
	}

	// A failure is in the health fields only, not in ready or error.
	ctl.PromptFailed(ReasonSignIn, "login expired")
	_, out, _ = c.run("--status", "--json")
	if !strings.Contains(out, `"profile_revision":7,"ready":true,"healthy":false,"unhealthy_reason":"sign_in","unhealthy_since":"2`) ||
		!strings.HasSuffix(out, `Z","unhealthy_detail":"login expired","auth_refs":[],"secret_refs":[]}`+"\n") || strings.Contains(out, `"error"`) {
		t.Fatalf("--json after a sign-in failure: %q", out)
	}
	ctl.SetBoot(Boot{Error: "no folder"})
	_, out, _ = c.run("--status", "--json")
	if !strings.Contains(out, `"profile_revision":0,"ready":false,"error":"no folder","healthy":false,"unhealthy_reason":"start_failed",`) {
		t.Fatalf("--json after a failed start: %q", out)
	}

	for _, args := range [][]string{{"--status", "--cancel"}, {"now"}, {"--wait"}} {
		if code, out, _ := c.run(args...); code != 2 || out != "" {
			t.Fatalf("%v: code=%d out=%q, want usage error", args, code, out)
		}
	}
}

func TestWorkerRefused(t *testing.T) {
	// From the CLI's own environment, without contacting a runner.
	c := cli{env: map[string]string{"ADJUTANT_STATE_DIR": t.TempDir(), "FLOW_WORK_ITEM_ID": "wi_1"}}
	if code, out, errOut := c.run(); code != 1 || out != "" || !strings.Contains(errOut, WorkerRefusal) {
		t.Fatalf("code=%d out=%q err=%q", code, out, errOut)
	}
	// From a worker started with --work-item, which the CLI cannot see.
	delete(c.env, "FLOW_WORK_ITEM_ID")
	srv, err := Serve(SocketPath(func(k string) string { return c.env[k] }), nil, WorkerRefusal, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	for _, args := range [][]string{nil, {"--status"}, {"--cancel"}} {
		if code, out, errOut := c.run(args...); code != 1 || out != "" || !strings.Contains(errOut, WorkerRefusal) {
			t.Fatalf("%v: code=%d out=%q err=%q", args, code, out, errOut)
		}
	}
}

func TestDispatch(t *testing.T) {
	env := func(k string) string {
		if k == "ADJUTANT_STATE_DIR" {
			return t.TempDir()
		}
		return ""
	}
	for _, tc := range []struct {
		argv    []string
		code    int
		handled bool
	}{
		{[]string{"/usr/local/bin/adjutant-acp"}, 0, false},
		{[]string{"/usr/local/bin/adjutant-acp", "--guard-bash"}, 0, false},
		{[]string{"/usr/local/bin/adjutant-acp", "drain", "--status"}, 1, true},
		{[]string{"/usr/local/bin/adjutant", "drain", "--status"}, 1, true},
		{[]string{"adjutant", "drain", "--help"}, 0, true},
		{[]string{"adjutant", "--help"}, 0, true},
		{[]string{"adjutant"}, 2, true},
		{[]string{"adjutant", "drian"}, 2, true},
	} {
		var out, errBuf bytes.Buffer
		code, handled := Dispatch(tc.argv, env, &out, &errBuf)
		if code != tc.code || handled != tc.handled {
			t.Errorf("%v: got (%d, %v), want (%d, %v)", tc.argv, code, handled, tc.code, tc.handled)
		}
	}
}

// BeforeDrained must be told when the drain it belongs to is cancelled.
func TestCancelEndsBeforeDrained(t *testing.T) {
	started := make(chan struct{})
	c := NewController(Options{BeforeDrained: func(ctx context.Context) {
		close(started)
		select {
		case <-ctx.Done():
		case <-time.After(10 * time.Second):
			t.Error("context not cancelled")
		}
	}})
	c.Request()
	done := hold(context.Background(), c, persistOK)
	<-started
	c.Cancel()
	waitDone(t, done)
}
