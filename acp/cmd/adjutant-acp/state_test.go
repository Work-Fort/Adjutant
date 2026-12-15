// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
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

func TestStateAroundPromptedTurns(t *testing.T) {
	h := startDaemon(t, map[string]string{"ADJUTANT_IDLE_TURN_TIMEOUT": "2500ms"})
	h.waitStates("idle") // at boot
	h.hold()
	h.deliver("1.msg", "[#x#1] a (agent): first")
	h.waitStates("idle", "working")
	// Sharkfin forgets the state when the watch restarts, so it is repeated.
	h.waitFor("repeated working", func() bool { return strings.Count(readFile(t, h.stateLog), "working") == 2 })
	h.waitFor("stalled turn", func() bool { return readFile(t, h.hookLog) == "prompt_done timeout\n" })
	h.waitStates("idle", "working", "idle")

	h.deliver("2.msg", "[#x#2] a (agent): second")
	h.waitStates("idle", "working", "idle", "working")
	h.sigterm(5 * time.Second)
	h.waitStates("idle", "working", "idle", "working", "idle")
}

// A redirected turn and the one that follows it are one working period.
func TestStateAcrossRedirectedTurn(t *testing.T) {
	h := startDaemon(t, nil)
	h.hold()
	h.deliver("1.msg", "[#x#1] a (agent): first")
	h.waitStates("idle", "working")
	h.deliver("2.msg", "[#x#2] kazw (user): @tester urgent-now")
	h.waitPrompts(2)
	h.release()
	h.requireHooks("cancelled", "ok")
	h.waitStates("idle", "working", "idle")
	h.sigterm(5 * time.Second)
	h.waitStates("idle", "working", "idle")
}

func TestStateAroundSelfStartedAndHandoffTurns(t *testing.T) {
	h, _, _ := handoffDaemon(t, nil)
	h.agentSaves(noteContent)
	h.start()
	h.waitStates("idle")
	h.work()
	time.Sleep(1200 * time.Millisecond) // the short turn may have been reported
	if err := os.Truncate(h.stateLog, 0); err != nil {
		t.Fatal(err)
	}
	h.selfTurn()
	h.waitStates("working")
	h.emitRaw(fmt.Sprintf(turnEndFmt, "failed"))
	h.requireHooks("ok", "error")
	h.waitStates("working", "idle")

	h.hold()
	h.requireDrain("draining")
	h.waitStates("working", "idle", "working")
	h.release()
	h.waitStatus("drained")
	h.waitStates("working", "idle", "working", "idle")
	h.sigterm(5 * time.Second)
}

func TestStateIsIdleWithUnusableProfile(t *testing.T) {
	d := newProfileDaemon(t, claudeProfile("m", "nope", 5), nil)
	d.start()
	d.waitError("is not mounted")
	d.waitStates("idle")
	d.sigterm(5 * time.Second)
	d.waitStates("idle")
}

// Workers of a project share one Sharkfin identity. None may report idle,
// because another one may be working.
func TestStateOfWorker(t *testing.T) {
	h := newWorkerHarness(t, "slow", nil)
	requireWorker(t, h, 1, 6, "ok ok ok ok ok ok", "NOT handed in")
	if got := readLog(t, h.sharkfinLog); got != "set-state working --work-item wi_e2e\n" {
		t.Fatalf("sharkfin calls %q", got)
	}
}

// A Sharkfin that does not answer must not delay turns or the shutdown.
func TestStateHangingSharkfinDoesNotDelayTurns(t *testing.T) {
	h := newDaemon(t, nil)
	script := strings.Replace(fakeSharkfin, `shift; echo "$*" >> "$FAKE_STATE_LOG"; exit 0`, `exec sleep 60`, 1)
	if err := os.WriteFile(filepath.Join(h.root, "sharkfin"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	h.start()
	start := time.Now()
	h.work()
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("turn took %s", d)
	}
	h.sigterm(5 * time.Second)
}
