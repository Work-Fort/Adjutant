// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/flowclient/flowtest"
)

// The same tests as in adjutant-native, against the ACP runner.

const flowReminderMarker = "Scheduled reminder from Flow"

// startFlowDaemon starts a persistent runner whose schedules live in a fake
// Flow.
func startFlowDaemon(t *testing.T) (*daemonHarness, *flowtest.Server) {
	t.Helper()
	f := flowtest.New(t)
	f.Token = "tok-runner"
	f.Keepalive = true
	h := newDaemon(t, f.Env())
	// A legacy local schedule is only warned about; it does not fire.
	if err := os.MkdirAll(h.state, 0o700); err != nil {
		t.Fatal(err)
	}
	legacy := `[{"id":"cron-old","every":60000000000,"prompt":"legacy","created_at":"2026-01-01T00:00:00Z","next":"2026-01-01T00:01:00Z"}]`
	if err := os.WriteFile(filepath.Join(h.state, "cron.json"), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	h.start()
	h.waitFor("wake stream", func() bool { return f.Streams() > 0 })
	return h, f
}

func waitAcks(h *daemonHarness, f *flowtest.Server, ids ...string) {
	h.t.Helper()
	h.waitFor("acks "+strings.Join(ids, ","), func() bool {
		acks := f.Acks()
		for _, id := range ids {
			if !slices.Contains(acks, id) {
				return false
			}
		}
		return true
	})
}

func TestFlowScheduleWakesIdleAgent(t *testing.T) {
	h, f := startFlowDaemon(t)
	// The CLI the agent runs talks to Flow, not to the runner.
	id := h.schedule("--name", "standup", "--every", "1h", "--", "check the board")
	if id != "sch_0001" || len(f.Bodies()) != 1 {
		t.Fatalf("id %q, bodies %v", id, f.Bodies())
	}
	if _, out, _ := cronCLI("list"); !strings.Contains(out, "sch_0001") || !strings.Contains(out, "every 1h") {
		t.Fatalf("list %q", out)
	}

	f.AddWake(t, flowtest.Wake("wk_1", "schedule", "check the board"))
	h.waitFor("reminder turn", func() bool { return h.turnsDone() == 1 })
	waitAcks(h, f, "wk_1")
	got := h.prompts()[0]
	for _, want := range []string{flowReminderMarker, "not a message from a user", "Wake: wk_1", "sch_0001", "standup", "| check the board"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %q", want, got)
		}
	}

	// A mention wake only wakes: Sharkfin delivers the message itself.
	f.AddWake(t, flowtest.Wake("wk_2", "mention", ""))
	waitAcks(h, f, "wk_2")
	time.Sleep(100 * time.Millisecond)
	if n := len(h.prompts()); n != 1 {
		t.Fatalf("%d prompts after a mention wake", n)
	}
	// The legacy cron.json never fired.
	if strings.Contains(strings.Join(h.prompts(), "\n"), "legacy") {
		t.Fatal("a local schedule fired in Flow mode")
	}
	h.waitFor("pending file removal", func() bool { return h.savedJobs() == "" })
	h.sigterm(5 * time.Second)
}

// A wake during a turn is saved and acknowledged at once, but waits for the end
// of the turn and never cancels it.
func TestFlowWakeFollowsBusyTurn(t *testing.T) {
	h, f := startFlowDaemon(t)
	h.hold()
	h.deliver("1.msg", "[#x#1] a (agent): first")
	h.waitPrompts(1)
	f.AddWake(t, flowtest.Wake("wk_1", "schedule", "[#human-needed#1] kazw (user): @tester urgent-now"))
	waitAcks(h, f, "wk_1")
	if !strings.Contains(h.savedJobs(), "wk_1") || strings.Contains(h.saved(), flowReminderMarker) {
		t.Fatalf("notices %q, messages %q", h.savedJobs(), h.saved())
	}
	if n := len(h.prompts()); n != 1 || readFile(t, filepath.Join(h.root, "cancels")) != "" {
		t.Fatalf("%d prompts during the turn, cancels %q", n, readFile(t, filepath.Join(h.root, "cancels")))
	}
	h.release()
	h.waitFor("second turn", func() bool { return h.turnsDone() == 2 })
	if got := h.prompts(); len(got) != 2 || strings.Count(got[1], flowReminderMarker) != 1 {
		t.Fatalf("got %q", got)
	}
	h.sigterm(5 * time.Second)
}

// While drained the runner reads and acknowledges no wakes, so Flow keeps them
// for the replacement; a cancelled drain takes them up again.
func TestFlowWakesPauseWhileDrained(t *testing.T) {
	h, f := startFlowDaemon(t)
	h.requireDrainStarted()
	h.waitStatus("drained")
	streams := f.Streams()
	f.AddWake(t, flowtest.Wake("wk_1", "schedule", "hourly check"))
	time.Sleep(300 * time.Millisecond)
	if len(f.Acks()) != 0 || strings.Contains(h.savedJobs(), "wk_1") || f.Streams() != streams {
		t.Fatalf("while drained: acks %v, jobs %q, streams %d->%d", f.Acks(), h.savedJobs(), streams, f.Streams())
	}
	h.requireDrain("running", "--cancel")
	waitAcks(h, f, "wk_1")
	h.waitFor("reminder turn", func() bool { return h.turnsDone() == 1 })
	if got := h.prompts()[0]; !strings.Contains(got, "hourly check") {
		t.Fatalf("got %q", got)
	}
	h.sigterm(5 * time.Second)
}
