// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// stateHarness runs a StateReporter against a fake CLI, which logs a call when
// it ends and takes its behaviour from the file "mode".
type stateHarness struct {
	t   *testing.T
	dir string
	r   *StateReporter

	mu   sync.Mutex
	logs []string
}

const fakeStateCLI = `#!/bin/sh
cd "${0%/*}"
echo "$*" >> started
mode=""
[ -f mode ] && IFS= read -r mode < mode || true
case "$mode" in
  slow) sleep 0.4 ;;
  hang) exec sleep 30 ;;
  fail) echo "$*" >> failed; echo 'Error: request: connection refused' >&2; exit 1 ;;
  oldcli) echo 'Error: unknown command "set-state" for "sharkfin"' >&2; exit 1 ;;
  oldserver) echo 'Error: request failed (404 Not Found): 404 page not found' >&2; exit 1 ;;
  forbidden) echo 'Error: request failed (403 Forbidden): {"error": "forbidden by policy"}' >&2; exit 1 ;;
  expired) echo "$*" >> failed; echo 'Error: request failed (401 Unauthorized): {"error": "invalid or expired api key"}' >&2; exit 1 ;;
esac
echo "$*" >> calls
`

func newStateHarness(t *testing.T, mode string, opts StateOptions) *stateHarness {
	t.Helper()
	h := &stateHarness{t: t, dir: t.TempDir()}
	h.mode(mode)
	opts.SharkfinBin = filepath.Join(h.dir, "sharkfin")
	if err := os.WriteFile(opts.SharkfinBin, []byte(fakeStateCLI), 0o755); err != nil {
		t.Fatal(err)
	}
	if opts.IdleDelay == 0 {
		opts.IdleDelay = 10 * time.Millisecond
	}
	if opts.ResendDelay == 0 {
		opts.ResendDelay = 10 * time.Millisecond
	}
	if opts.RetryDelay == 0 {
		opts.RetryDelay = 20 * time.Millisecond
	}
	opts.Logf = func(format string, args ...any) {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.logs = append(h.logs, fmt.Sprintf(format, args...))
	}
	h.r = StartStateReporter(opts)
	t.Cleanup(h.r.Close)
	return h
}

func (h *stateHarness) mode(mode string) {
	h.t.Helper()
	tmp := filepath.Join(h.dir, "mode.tmp")
	if err := os.WriteFile(tmp, []byte(mode), 0o600); err != nil {
		h.t.Fatal(err)
	}
	if err := os.Rename(tmp, filepath.Join(h.dir, "mode")); err != nil {
		h.t.Fatal(err)
	}
}

// lines returns the calls in a log of the fake CLI, without "set-state".
func (h *stateHarness) lines(file string) string {
	data, _ := os.ReadFile(filepath.Join(h.dir, file))
	return strings.ReplaceAll(strings.Join(strings.Split(strings.TrimSpace(string(data)), "\n"), ","), "set-state ", "")
}

func (h *stateHarness) wait(file, want string) {
	h.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for h.lines(file) != want {
		if time.Now().After(deadline) {
			h.t.Fatalf("%s: %q, want %q", file, h.lines(file), want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (h *stateHarness) logged() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.logs...)
}

func TestStateFollowsTurns(t *testing.T) {
	h := newStateHarness(t, "", StateOptions{WorkItem: "wi_1"})
	h.wait("calls", "idle") // at boot
	h.r.Begin()
	h.wait("calls", "idle,working --work-item wi_1")
	h.r.End()
	h.wait("calls", "idle,working --work-item wi_1,idle")
	time.Sleep(500 * time.Millisecond) // the fake logs the call before it exits
	h.r.Close()
	h.wait("calls", "idle,working --work-item wi_1,idle") // already idle
	if logs := h.logged(); len(logs) != 0 {
		t.Fatalf("logs %q", logs)
	}
}

func TestStateBackToBackTurnsDoNotFlap(t *testing.T) {
	h := newStateHarness(t, "", StateOptions{IdleDelay: 300 * time.Millisecond})
	h.wait("calls", "idle")
	for range 5 {
		h.r.Begin()
		time.Sleep(20 * time.Millisecond)
		h.r.End()
		time.Sleep(20 * time.Millisecond)
	}
	h.wait("calls", "idle,working,idle")
}

// Turns do not wait for a slow CLI. What changed meanwhile is skipped, and the
// last report is the latest state.
func TestStateSlowCLIKeepsOrder(t *testing.T) {
	h := newStateHarness(t, "", StateOptions{})
	h.wait("calls", "idle")
	h.mode("slow")
	h.r.Begin()
	h.wait("started", "idle,working")
	start := time.Now()
	for range 10 {
		h.r.End()
		h.r.Begin()
	}
	h.r.End()
	if d := time.Since(start); d > 100*time.Millisecond {
		t.Fatalf("turns waited %s for the CLI", d)
	}
	h.wait("calls", "idle,working,idle")
	time.Sleep(50 * time.Millisecond)
	h.wait("started", "idle,working,idle")
}

func TestStateFailureIsRetriedAndLoggedOnce(t *testing.T) {
	for mode, text := range map[string]string{"fail": "connection refused", "expired": "401 Unauthorized"} {
		t.Run(mode, func(t *testing.T) {
			h := newStateHarness(t, "", StateOptions{})
			h.wait("calls", "idle")
			h.r.Begin()
			h.wait("calls", "idle,working")
			h.mode(mode)
			h.r.End()
			h.wait("failed", "idle,idle,idle")
			if logs := h.logged(); len(logs) != 1 || !strings.Contains(logs[0], text) || !strings.Contains(logs[0], "will retry") {
				t.Fatalf("logs %q", logs)
			}
			h.mode("")
			h.wait("calls", "idle,working,idle") // no stale working
		})
	}
}

func TestStateHangingCLIIsBounded(t *testing.T) {
	h := newStateHarness(t, "hang", StateOptions{Timeout: 500 * time.Millisecond, CloseTimeout: 500 * time.Millisecond, RetryDelay: time.Hour})
	h.wait("started", "idle")
	h.r.Begin()
	h.wait("started", "idle,working") // the first call was given up
	start := time.Now()
	h.r.Close()
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("Close took %s", d)
	}
	h.wait("started", "idle,working,idle") // one attempt
}

func TestStateUnsupportedStopsTrying(t *testing.T) {
	for _, mode := range []string{"oldcli", "oldserver", "forbidden"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("SHARKFIN_IDENTITY", "probe-id")
			h := newStateHarness(t, mode, StateOptions{})
			h.wait("started", "idle")
			<-h.r.done
			h.r.Begin()
			h.r.End()
			h.r.Close()
			h.wait("started", "idle")
			if logs := h.logged(); len(logs) != 1 || !strings.Contains(logs[0], "not reported until the next start") {
				t.Fatalf("logs %q", logs)
			}
			hint := `most likely used identity "probe-id" (SHARKFIN_IDENTITY)`
			if logs := h.logged(); strings.Contains(logs[0], hint) != (mode == "forbidden") {
				t.Fatalf("logs %q: identity hint only for a policy refusal", logs)
			}
		})
	}
}

func TestStateCloseDuringTurnReportsIdle(t *testing.T) {
	h := newStateHarness(t, "", StateOptions{})
	h.wait("calls", "idle")
	h.r.Begin()
	h.wait("calls", "idle,working")
	h.r.Close()
	h.wait("calls", "idle,working,idle")
}

func TestStateIsRepeatedAfterWatchRestartOnlyWhileWorking(t *testing.T) {
	h := newStateHarness(t, "", StateOptions{})
	h.wait("calls", "idle")
	h.r.WatchRestarted()
	time.Sleep(50 * time.Millisecond)
	h.wait("calls", "idle")
	h.r.Begin()
	h.wait("calls", "idle,working")
	h.r.WatchRestarted()
	h.wait("calls", "idle,working,working")
	h.r.End()
	h.wait("calls", "idle,working,working,idle")
}

// Workers share an identity, so none may report idle for the others.
func TestStateWorkingOnlyNeverReportsIdle(t *testing.T) {
	h := newStateHarness(t, "", StateOptions{WorkingOnly: true, WorkItem: "wi_1"})
	for range 2 {
		h.r.Begin()
		h.wait("calls", "working --work-item wi_1")
		h.r.End()
		time.Sleep(50 * time.Millisecond)
	}
	h.r.Close()
	h.wait("started", "working --work-item wi_1")
}

func TestStateNilReporter(t *testing.T) {
	var r *StateReporter
	r.Begin()
	r.End()
	r.WatchRestarted()
	r.Close()
}
