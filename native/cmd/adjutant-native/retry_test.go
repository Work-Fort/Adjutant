// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/drain"
	"github.com/Work-Fort/Adjutant/native/internal/retry"
)

const (
	retryMarker = "[This is a retry."
	newerMarker = "[Newer messages"
)

// retryEvery sets the wait between retries. Call it before creating the daemon.
func retryEvery(t *testing.T, d time.Duration) {
	first, limit := retryFirstWait, retryMaxWait
	retryFirstWait, retryMaxWait = d, d
	t.Cleanup(func() { retryFirstWait, retryMaxWait = first, limit })
}

func (h *daemonHarness) kept() string {
	return readFile(h.t, filepath.Join(h.state, retry.File))
}

// interrupt delivers msg to an agent whose turns fail for reason, and returns
// once the runner waits to retry it.
func (h *daemonHarness) interrupt(reason drain.Reason, msg string) {
	h.t.Helper()
	h.failFor(reason)
	n := h.turnsDone()
	h.deliver("interrupt.msg", "[#x#1] a (agent): "+msg)
	h.waitFor("failed turn", func() bool { return h.turnsDone() > n })
	h.waitFor("kept message", func() bool { return strings.Contains(h.kept(), msg) })
}

// requireOrder fails unless prompt i has every part once, in this order.
func (h *daemonHarness) requireOrder(i int, parts ...string) {
	h.t.Helper()
	h.waitPrompts(i + 1)
	text, pos := h.sent(i), -1
	for _, p := range parts {
		at := strings.Index(text, p)
		if at <= pos || strings.Count(text, p) != 1 {
			h.t.Fatalf("prompt %d must have %q once, in the order %q:\n%s", i, p, parts, text)
		}
		pos = at
	}
}

func (h *daemonHarness) requireNothingLeft() {
	h.t.Helper()
	h.waitFor("removal of the saved messages", func() bool { return h.kept() == "" && h.saved() == "" })
}

func TestRetryByFailureKind(t *testing.T) {
	for reason, cause := range map[drain.Reason]string{
		drain.ReasonSignIn:        "a sign-in that the provider refused",
		drain.ReasonProviderLimit: "a provider limit",
	} {
		t.Run(string(reason), func(t *testing.T) {
			retryEvery(t, 300*time.Millisecond)
			h := startDaemon(t, nil)
			h.waitHealth("")
			h.interrupt(reason, "do-it")
			h.waitPrompts(4)
			h.requireNotSent(0, retryMarker)
			h.requireOrder(3, retryMarker, cause, "approvals, merges and posts", "do-it")
			h.waitHealth(reason)
			h.failFor("")
			h.waitHealth("") // without another message
			h.requireNothingLeft()
			h.work()
			h.requireNotSent(len(h.prompts())-1, retryMarker, "do-it")
			h.sigterm(5 * time.Second)
		})
	}
	t.Run("other", func(t *testing.T) {
		retryEvery(t, 20*time.Millisecond)
		h := startDaemon(t, nil)
		h.failFor(drain.ReasonPromptFailed)
		h.work()
		time.Sleep(300 * time.Millisecond)
		if n := len(h.prompts()); n != 1 || h.kept() != "" {
			t.Fatalf("%d prompts, kept %q", n, h.kept())
		}
		h.sigterm(5 * time.Second)
	})
}

func TestRetryWaitsWithNewerMessages(t *testing.T) {
	retryEvery(t, 1500*time.Millisecond)
	h := startDaemon(t, nil)
	h.waitStates("idle")
	h.interrupt(drain.ReasonSignIn, "first-task")
	failed := time.Now()
	h.deliver("2.msg", "[#x#2] a (agent): second-task")
	h.waitSaved("second-task")
	h.deliver("3.msg", "[#x#3] kazw (user): @tester third-task")
	h.waitSaved("third-task")
	h.waitFor("idle while waiting", func() bool { return strings.HasSuffix(h.states(), "idle") })
	if n := len(h.prompts()); n != 1 {
		t.Fatalf("%d prompts during the wait", n)
	}
	h.waitPrompts(2)
	if d := time.Since(failed); d < time.Second {
		t.Fatalf("newer messages cut the wait to %s", d)
	}
	h.requireOrder(1, retryMarker, "first-task", newerMarker, "second-task", "third-task")

	h.waitFor("failed retry", func() bool { return h.turnsDone() == 2 })

	// That failed as well: now all three are kept, and still one prompt each time.
	h.waitFor("all messages kept", func() bool { return strings.Contains(h.kept(), "third-task") && h.saved() == "" })
	h.failFor("")
	h.requireOrder(2, retryMarker, "first-task", "second-task", "third-task")
	h.requireNothingLeft()
	h.sigterm(5 * time.Second)
}

func TestRetrySurvivesRestart(t *testing.T) {
	h := startDaemon(t, nil) // with the real wait
	h.interrupt(drain.ReasonProviderLimit, "first-task")
	if info, err := os.Stat(filepath.Join(h.state, retry.File)); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("info=%v err=%v", info, err)
	}
	h.deliver("2.msg", "[#x#2] a (agent): second-task")
	h.waitSaved("second-task")
	h.sigterm(2 * time.Second)
	if !strings.Contains(h.kept(), "first-task") || !strings.Contains(h.saved(), "second-task") {
		t.Fatalf("kept %q, saved %q", h.kept(), h.saved())
	}

	// A boot tries at once. Stopping it during the retry loses nothing either.
	h.failFor("")
	h.hold()
	h.start()
	h.requireOrder(1, retryMarker, "first-task", newerMarker, "second-task")
	h.sigterm(5 * time.Second)
	h.release()
	h.start()
	h.requireOrder(2, retryMarker, "first-task", "second-task")
	h.requireNothingLeft()
	h.sigterm(5 * time.Second)
	h.start()
	h.work()
	h.requireNotSent(3, retryMarker, "first-task", "second-task")
	h.sigterm(5 * time.Second)
}

// The file has the same format in the acp and native runners. This is one that
// either of them wrote.
func TestRetryFromTheOtherRunner(t *testing.T) {
	h := newDaemon(t, nil)
	if err := os.MkdirAll(h.state, 0o700); err != nil {
		t.Fatal(err)
	}
	saved := `{"saved_at":"2026-12-15T06:00:00Z","reason":"sign_in","notified":true,"messages":[{"text":"[#x#1] a (agent): first-task"},{"text":"job-notice","notice":true}]}`
	if err := os.WriteFile(filepath.Join(h.state, retry.File), []byte(saved), 0o600); err != nil {
		t.Fatal(err)
	}
	h.start()
	h.requireOrder(0, retryMarker, "a sign-in", "first-task", "job-notice")
	h.requireNothingLeft()
	h.sigterm(5 * time.Second)
}

func TestDrainWhileWaitingToRetry(t *testing.T) {
	retryEvery(t, 2*time.Second)
	h, hive, _ := handoffDaemon(t, nil)
	h.agentSaves(noteContent)
	h.start()
	h.work() // so that there would be something to hand over
	h.interrupt(drain.ReasonSignIn, "kept-task")
	started := time.Now()
	h.drained()
	if d := time.Since(started); d > time.Second {
		t.Errorf("the drain took %s", d)
	}
	if len(h.prompts()) != 2 || hive.calls() != "" {
		t.Fatalf("%d prompts, hive calls %q; want no handoff turn", len(h.prompts()), hive.calls())
	}

	// A cancel before the retry is due goes back to waiting.
	h.requireDrain("running", "--cancel")
	time.Sleep(200 * time.Millisecond)
	if n := len(h.prompts()); n != 2 {
		t.Fatalf("%d prompts after the cancel, want the wait to go on", n)
	}

	// No retry starts while drained, also when it is due.
	h.drained()
	time.Sleep(2 * time.Second)
	if n := len(h.prompts()); n != 2 || !strings.Contains(h.kept(), "kept-task") {
		t.Fatalf("%d prompts while drained, kept %q", n, h.kept())
	}
	h.failFor("")
	h.requireDrain("running", "--cancel")
	h.requireOrder(2, retryMarker, "kept-task")
	h.requireNothingLeft()
	h.sigterm(5 * time.Second)
}

func TestDrainThenRestartWhileWaitingToRetry(t *testing.T) {
	h := startDaemon(t, nil)
	h.interrupt(drain.ReasonSignIn, "kept-task")
	h.drained()
	h.sigterm(2 * time.Second)
	h.failFor("")
	h.start()
	h.requireOrder(1, retryMarker, "kept-task")
	h.requireNothingLeft()
	h.sigterm(5 * time.Second)
}

// An outage says nothing about the handoff note, so it does not use up the
// note's attempts, and the resume turn is retried like a message.
func TestOutageDoesNotUseUpTheHandoffNote(t *testing.T) {
	retryEvery(t, 20*time.Millisecond)
	h, hive, _ := handoffDaemon(t, nil)
	hive.put(noteContent)
	h.failFor(drain.ReasonProviderLimit)
	h.start()
	h.waitFor("failed resume turns", func() bool { return h.turnsDone() > 4 })
	h.failFor("")
	h.waitFor("note removal", func() bool { return hive.note() == "" })
	h.requireOrder(len(h.prompts())-1, noteContent, resumeMarker, retryMarker)
	h.sigterm(5 * time.Second)
}

// Kept messages follow the resume turn, like saved ones.
func TestRetryAfterResumeTurn(t *testing.T) {
	h, hive, _ := handoffDaemon(t, nil)
	h.start()
	h.interrupt(drain.ReasonSignIn, "kept-task")
	h.sigterm(5 * time.Second)
	hive.put(noteContent)
	h.failFor("")
	h.start()
	h.requireSent(1, resumeMarker)
	h.requireNotSent(1, "kept-task")
	h.requireOrder(2, retryMarker, "kept-task")
	h.requireNothingLeft()
	h.sigterm(5 * time.Second)
}
