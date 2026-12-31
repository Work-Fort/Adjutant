// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/hold"
)

// The parts of hivepause_test.go that depend on the runtime.

// stoppedStatus is the status of a turn that an emergency stop cancelled.
const stoppedStatus = "cancelled"

// workerUntilHandIn makes the next launch a Flow worker, whose item stays at its
// step until handIn is called.
func (h *daemonHarness) workerUntilHandIn() (handIn func()) {
	h.t.Helper()
	h.t.Setenv("FLOW_WORK_ITEM_ID", "wi_e2e")
	return func() {
		if err := os.WriteFile(os.Getenv("FAKE_STEP_FILE"), []byte("stp_df_local_review\n"), 0o600); err != nil {
			h.t.Fatal(err)
		}
	}
}

// An after-turn pause leaves the agent running, but a turn that it starts by
// itself is stopped.
func TestSelfStartedTurnStoppedWhilePaused(t *testing.T) {
	h, hive, _ := handoffDaemon(t, nil)
	hive.setPause("")
	h.start()
	h.work()
	hive.setPause(afterTurn)
	h.waitRevision(hive)
	h.selfTurn()
	h.waitTurns(2, "cancelled")
	hive.setPause("")
	h.work()
	h.requireNew(1, "was stopped because all work was paused", "\x00")
	h.sigterm(5 * time.Second)
}

// An emergency stop ends the handoff turn of a drain, also one that the runner
// sees only after the resume: no note is saved and the drain still completes.
func TestEmergencyStopDuringDrain(t *testing.T) {
	for name, modes := range map[string][]string{"stop": {immediate}, "missed stop": {immediate, ""}} {
		t.Run(name, func(t *testing.T) {
			h, hive, logs := handoffDaemon(t, nil)
			hive.setPause("")
			h.agentSaves(noteContent)
			h.start()
			h.work()
			h.hold()
			h.requireDrainStarted()
			h.waitPrompts(2)
			hive.setPause(modes...)
			h.waitTurns(2, stoppedStatus)
			h.waitStatus("drained")
			if hive.note() != "" || !strings.Contains(logs.String(), "handoff turn failed: "+hold.ErrInterrupted.Error()) {
				t.Fatalf("note %q; the gate has to interrupt the handoff turn", hive.note())
			}
			h.release()
			h.requireDrain("running", "--cancel")
			h.deliver("after.msg", "burst-after")
			if len(modes) == 1 {
				h.requireQuiet(2)
				hive.setPause("")
			}
			h.requireNew(2, "burst-after", handoffMarker)
			h.waitTurns(3, "ok")
			h.sigterm(5 * time.Second)
		})
	}
}

// With a Hive profile the session starts during the boot: a pause makes it wait,
// and does not count against the profile.
func TestBootWithProfileWaitsForPause(t *testing.T) {
	for _, mode := range []string{afterTurn, immediate} {
		for _, worker := range []bool{false, true} {
			t.Run(map[bool]string{false: "agent", true: "worker"}[worker]+mode[len(mode)-5:], func(t *testing.T) {
				hive := newHandoffHive(t, "acp")
				hive.profile = claudeProfile("m", "claude", 5)
				hive.setPause(mode)
				d := newProfileDaemon(t, "", map[string]string{"HIVE_URL": hive.URL, "ADJUTANT_NOTICE_CHANNEL": "notices"})
				if worker {
					t.Setenv("FLOW_WORK_ITEM_ID", "wi_e2e")
					t.Setenv("FAKE_FLOW_HANDS_IN", "1")
				}
				d.launch()
				d.waitRevision(hive)
				d.requireQuiet(0)
				if _, err := os.Stat(d.root + "/fake-acp.args"); err == nil {
					t.Error("the agent was started while paused")
				}
				hive.setPause("")
				if worker {
					code := <-d.exit
					d.exit = nil
					if code != 0 || len(d.prompts()) != 1 {
						t.Fatalf("exit code %d after %d prompts", code, len(d.prompts()))
					}
				} else {
					d.deliver("a.msg", "burst-a")
					d.requireNew(0, "burst-a", "\x00")
					d.sigterm(5 * time.Second)
				}
				if data, err := os.ReadFile(d.notices); err == nil {
					t.Errorf("a notice was sent: %s", data)
				}
			})
		}
	}
}
