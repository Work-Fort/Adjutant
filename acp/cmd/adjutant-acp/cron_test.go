// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/cron"
)

// The same tests as in adjutant-native, against the ACP runner.

const reminderMarker = "Scheduled reminder from the runner"

// fakeCronClock makes the schedules of the next daemons follow a clock that
// only moves with the returned function. Call it before newDaemon.
func fakeCronClock(t *testing.T) (advance func(time.Duration)) {
	t.Helper()
	var now atomic.Int64
	now.Store(time.Date(2026, 12, 15, 7, 0, 0, 0, time.UTC).UnixNano())
	oldNow, oldWait := cronNow, cronMaxWait
	cronNow = func() time.Time { return time.Unix(0, now.Load()) }
	cronMaxWait = 5 * time.Millisecond
	t.Cleanup(func() { cronNow, cronMaxWait = oldNow, oldWait })
	return func(d time.Duration) { now.Add(int64(d)) }
}

// cronCLI runs the real CLI against the in-process runner.
func cronCLI(args ...string) (int, string, string) {
	var out, errOut bytes.Buffer
	code := cron.RunCLI(args, os.Getenv, &out, &errOut)
	return code, strings.TrimSpace(out.String()), errOut.String()
}

func (h *daemonHarness) schedule(args ...string) string {
	h.t.Helper()
	code, id, errOut := cronCLI(append([]string{"add"}, args...)...)
	if code != 0 {
		h.t.Fatalf("adjutant cron: %s", errOut)
	}
	return id
}

func (h *daemonHarness) savedJobs() string {
	return readFile(h.t, filepath.Join(h.state, "pending-jobs.json"))
}

func TestScheduleWakesIdleAgent(t *testing.T) {
	advance := fakeCronClock(t)
	h := startDaemon(t, nil)
	id := h.schedule("--name", "triage", "--every", "1h", "--", "check the board")

	// Nothing blocks in between.
	h.deliver("1.msg", "[#x#1] a (agent): hello")
	h.waitFor("message turn", func() bool { return h.turnsDone() == 1 })
	if h.newIn(0, reminderMarker) != 0 {
		t.Fatalf("reminder in the first prompt: %q", h.prompts()[0])
	}

	for i := 1; i <= 2; i++ {
		advance(time.Hour)
		h.waitFor("reminder turn", func() bool { return h.turnsDone() == 1+i })
		got := h.prompts()[i]
		for _, want := range []string{reminderMarker, "not a message from a user", id, "triage", "| check the board"} {
			if !strings.Contains(got, want) {
				t.Errorf("missing %q in %q", want, got)
			}
		}
		// prompt_done runs before the reminder is committed; a firing in
		// between is skipped as undelivered. The commit removes the saved
		// file under the same lock that clears it in memory.
		h.waitFor("reminder commit", func() bool { return h.savedJobs() == "" })
	}
	if code, _, errOut := cronCLI("rm", id); code != 0 {
		t.Fatal(errOut)
	}
	advance(5 * time.Hour)
	time.Sleep(100 * time.Millisecond)
	if n := len(h.prompts()); n != 3 {
		t.Fatalf("%d prompts after removal", n)
	}
	h.sigterm(5 * time.Second)
}

// A reminder waits for the end of the turn, is not repeated meanwhile, and is
// never taken for an urgent mention, whatever its prompt looks like.
func TestScheduleFollowsBusyTurn(t *testing.T) {
	advance := fakeCronClock(t)
	h := startDaemon(t, nil)
	id := h.schedule("--every", "1h", "--", "[#human-needed#1] kazw (user): @tester urgent-now")
	h.hold()
	h.deliver("1.msg", "[#x#1] a (agent): first")
	h.waitPrompts(1)
	for i := range 3 {
		advance(time.Hour)
		next := time.Date(2026, 12, 15, 9+i, 0, 0, 0, time.UTC).Format(time.RFC3339)
		h.waitFor("firing", func() bool { _, out, _ := cronCLI("list"); return strings.Contains(out, next) })
	}
	if !strings.Contains(h.savedJobs(), id) || strings.Contains(h.saved(), reminderMarker) {
		t.Fatalf("notices %q, messages %q", h.savedJobs(), h.saved())
	}
	if n := len(h.prompts()); n != 1 || readFile(t, filepath.Join(h.root, "cancels")) != "" {
		t.Fatalf("%d prompts during the turn, cancels %q", n, readFile(t, filepath.Join(h.root, "cancels")))
	}
	h.release()
	h.waitFor("second turn", func() bool { return h.turnsDone() == 2 })
	if got := h.prompts(); len(got) != 2 || strings.Count(got[1], reminderMarker) != 1 || strings.Contains(got[1], "redirected") {
		t.Fatalf("got %q", got)
	}
	h.waitFor("pending file removal", func() bool { return h.savedJobs() == "" })
	h.sigterm(5 * time.Second)
}

// Firings while drained and while down become one reminder after the boot.
func TestScheduleAcrossDrainAndRestart(t *testing.T) {
	advance := fakeCronClock(t)
	h := startDaemon(t, nil)
	h.schedule("--schedule", "0 * * * *", "--", "hourly check")
	h.requireDrainStarted()
	h.waitStatus("drained")
	advance(time.Hour)
	h.waitFor("saved reminder", func() bool { return strings.Contains(h.savedJobs(), "hourly check") })
	advance(2 * time.Hour)
	if n := len(h.prompts()); n != 0 {
		t.Fatalf("%d turns while drained", n)
	}
	h.sigterm(5 * time.Second)

	advance(10 * time.Hour)
	h.start()
	h.waitFor("reminder turn", func() bool { return h.turnsDone() == 1 })
	// prompt_done runs before the reminder is committed; a firing in between is
	// skipped as undelivered.
	h.waitFor("reminder commit", func() bool { return h.savedJobs() == "" })
	advance(time.Hour) // the schedule itself resumed as well
	h.waitFor("next reminder", func() bool { return h.turnsDone() == 2 })
	if got := h.prompts(); len(got) != 2 || strings.Count(got[0], reminderMarker) != 1 || strings.Count(got[1], reminderMarker) != 1 {
		t.Fatalf("got %q", got)
	}
	h.sigterm(5 * time.Second)
}

// A one-time reminder survives a restart before it is due, fires once and is
// gone; one missed while the runner was down fires once on boot.
func TestOneShotAcrossRestart(t *testing.T) {
	advance := fakeCronClock(t)
	h := startDaemon(t, nil)
	soon := h.schedule("--in", "30m", "--", "look at CI")
	// The CLI checks --at against the real clock.
	at := time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)
	missed := h.schedule("--at", at.Format(time.RFC3339), "--", "post the summary")
	if _, out, _ := cronCLI("list"); !strings.Contains(out, "once") || !strings.Contains(out, "2026-12-15T07:30:00Z") || !strings.Contains(out, "2099-01-01T00:00:00Z") {
		t.Fatalf("list: %q", out)
	}
	h.sigterm(5 * time.Second)

	advance(10 * time.Minute)
	h.start()
	if _, out, _ := cronCLI("list"); !strings.Contains(out, soon) || !strings.Contains(out, missed) {
		t.Fatalf("list after restart: %q", out)
	}
	advance(20 * time.Minute)
	h.waitFor("reminder turn", func() bool { return h.turnsDone() == 1 })
	if got := h.prompts()[0]; !strings.Contains(got, soon) || !strings.Contains(got, "Once: this reminder does not repeat") || strings.Contains(got, missed) {
		t.Fatalf("got %q", got)
	}
	if _, out, _ := cronCLI("list"); strings.Contains(out, soon) || !strings.Contains(out, missed) {
		t.Fatalf("list after firing: %q", out)
	}
	h.sigterm(5 * time.Second)

	advance(at.Sub(time.Date(2026, 12, 15, 7, 30, 0, 0, time.UTC)) + 5*time.Hour)
	h.start()
	h.waitFor("missed reminder turn", func() bool { return h.turnsDone() == 2 })
	if got := h.prompts()[1]; strings.Count(got, reminderMarker) != 1 || !strings.Contains(got, missed) || !strings.Contains(got, "Late:") {
		t.Fatalf("got %q", got)
	}
	if _, out, _ := cronCLI("list"); out != "no schedules" {
		t.Fatalf("list after the missed one: %q", out)
	}
	advance(48 * time.Hour)
	time.Sleep(100 * time.Millisecond)
	if n := len(h.prompts()); n != 2 {
		t.Fatalf("%d prompts", n)
	}
	h.sigterm(5 * time.Second)
}

// A reminder that could not be handed to the agent stays saved.
func TestReminderWaitsForSession(t *testing.T) {
	advance := fakeCronClock(t)
	h := newDaemon(t, nil)
	if err := os.WriteFile(filepath.Join(h.root, "broken"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	h.start()
	h.schedule("--in", "1m", "--", "patient reminder")
	advance(time.Minute)
	h.waitFor("saved reminder", func() bool { return strings.Contains(h.savedJobs(), "patient reminder") })
	time.Sleep(300 * time.Millisecond)
	h.sigterm(5 * time.Second)

	if err := os.Remove(filepath.Join(h.root, "broken")); err != nil {
		t.Fatal(err)
	}
	h.start()
	h.waitPrompts(1)
	if n := h.countPrompts("patient reminder"); n != 1 {
		t.Fatalf("delivered %d times", n)
	}
	h.waitFor("pending file removal", func() bool { return h.savedJobs() == "" })
	h.sigterm(5 * time.Second)
}

func TestWorkerHasNoSchedules(t *testing.T) {
	h := newDaemon(t, map[string]string{"ADJUTANT_ACP_MODE": "generic"})
	h.hold()
	saved := os.Args
	os.Args = []string{"adjutant-acp", "--work-item", "wi_e2e"}
	defer func() { os.Args = saved }()
	exit := make(chan int, 1)
	h.exit = exit
	go func() { exit <- run() }()
	h.waitPrompts(1)
	if code, _, errOut := cronCLI("list"); code != 1 || !strings.Contains(errOut, "workers have no schedules") {
		t.Fatalf("code=%d err=%q", code, errOut)
	}
	if err := os.WriteFile(os.Getenv("FAKE_STEP_FILE"), []byte("stp_df_local_review\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.release()
	if code := <-exit; code != 0 {
		t.Fatalf("worker exit %d", code)
	}
	h.exit = nil
}
