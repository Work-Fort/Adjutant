// SPDX-License-Identifier: Apache-2.0

package main

import (
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// states returns the states reported to Sharkfin, without repetitions.
func (h *daemonHarness) states() string {
	return strings.Join(slices.Compact(strings.Split(strings.TrimSpace(readFile(h.t, h.stateLog)), "\n")), ",")
}

func (h *daemonHarness) waitStates(want ...string) {
	h.t.Helper()
	h.waitFor("states "+strings.Join(want, ","), func() bool { return h.states() == strings.Join(want, ",") })
}

func TestStateAroundTurns(t *testing.T) {
	h := startDaemon(t, nil)
	h.waitStates("idle") // at boot
	h.hold()
	h.deliver("1.msg", "first")
	h.waitStates("idle", "working")
	// Sharkfin forgets the state when the watch restarts, so it is repeated.
	h.waitFor("repeated working", func() bool { return strings.Count(readFile(t, h.stateLog), "working") == 2 })
	h.release()
	h.waitStates("idle", "working", "idle")

	h.hold()
	h.startJob("true") // its notice starts a turn
	h.waitStates("idle", "working", "idle", "working")
	h.sigterm(5 * time.Second)
	h.waitStates("idle", "working", "idle", "working", "idle")
}

func TestStateAfterQuotaStop(t *testing.T) {
	h := startDaemon(t, map[string]string{"ADJUTANT_LLM_MAX_RETRIES": "1"}) // the retry delay keeps the turn open
	h.waitStates("idle")
	h.mu.Lock()
	h.failCode = http.StatusTooManyRequests
	h.mu.Unlock()
	h.deliverFrom("1.msg", "", 1, "a", "agent", "no channel to notify")
	h.waitFor("failed turn", func() bool { return readFile(t, h.hookLog) == "prompt_done error\n" })
	h.waitStates("idle", "working", "idle")
	h.sigterm(5 * time.Second)
	if sent := readFile(t, h.stateLog+".sent"); sent != "" {
		t.Errorf("unexpected notification: %s", sent)
	}
}

func TestStateAroundHandoffTurn(t *testing.T) {
	h, _, _ := handoffDaemon(t, nil)
	h.agentSaves(noteContent)
	h.start()
	h.waitStates("idle")
	h.work()
	time.Sleep(1200 * time.Millisecond) // the short turn may have been reported
	if err := os.Truncate(h.stateLog, 0); err != nil {
		t.Fatal(err)
	}
	h.hold()
	h.requireDrain("draining")
	h.waitStates("working")
	h.release()
	h.waitStatus("drained")
	h.waitStates("working", "idle")
	h.sigterm(5 * time.Second)
}

// Workers of a project share one Sharkfin identity. None may report idle,
// because another one may be working.
func TestStateOfWorker(t *testing.T) {
	log := filepath.Join(t.TempDir(), "calls")
	bin := filepath.Join(filepath.Dir(log), "sharkfin")
	if err := os.WriteFile(bin, []byte("#!/usr/bin/env bash\necho \"$*\" >> '"+log+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, code, _, logs := runOneShotWorker(t, map[string]string{"ADJUTANT_SHARKFIN_BIN": bin}, func(n int, setStep func(string), _ http.ResponseWriter, _ *http.Request) {
		time.Sleep(500 * time.Millisecond)
		if n == 2 {
			setStep("stp_df_local_review")
		}
	})
	if got := readFile(t, log); code != 0 || got != "set-state working --work-item wi_1\n" {
		t.Fatalf("exit code %d, sharkfin calls %q; log:\n%s", code, got, logs)
	}
}

// Other one-shot runs may have no Sharkfin at all.
func TestNoStateForPlainOneShotRun(t *testing.T) {
	h := newDaemon(t, nil)
	if code := run([]string{"--prompt-file", "-"}, strings.NewReader("hi"), &strings.Builder{}); code != 0 {
		t.Fatalf("exit code %d", code)
	}
	if got := readFile(t, h.stateLog); got != "" {
		t.Fatalf("sharkfin calls %q", got)
	}
}
