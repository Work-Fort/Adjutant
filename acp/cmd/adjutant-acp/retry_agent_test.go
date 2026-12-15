// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/drain"
)

// The parts of retry_test.go that depend on the runtime, and tests for it only.

// failFor makes prompts fail for reason, or work again if it is "".
func (h *daemonHarness) failFor(reason drain.Reason) {
	h.t.Helper()
	h.setFake("fail", map[drain.Reason]string{
		drain.ReasonSignIn:        authError,
		drain.ReasonProviderLimit: quotaError,
		drain.ReasonPromptFailed:  promptError,
	}[reason])
}

func sharedCredentials(t *testing.T) map[string]string {
	t.Helper()
	creds := filepath.Join(t.TempDir(), "creds.json")
	if err := os.WriteFile(creds, []byte(`{"claudeAiOauth":{"accessToken":"x"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return map[string]string{"ADJUTANT_CLAUDE_CREDENTIALS_FILE": creds, "ANTHROPIC_API_KEY": ""}
}

// The retry with refreshed credentials comes first, the wait after it.
func TestRetryWithSharedCredentials(t *testing.T) {
	retryEvery(t, 1500*time.Millisecond)
	h := startDaemon(t, sharedCredentials(t))
	h.failFor(drain.ReasonSignIn)
	h.deliver("1.msg", "[#x#1] a (agent): shared-task")
	h.waitFor("both attempts", func() bool { return h.turnsDone() == 2 })
	h.requireNotSent(1, retryMarker)
	time.Sleep(500 * time.Millisecond)
	if n := len(h.prompts()); n != 2 {
		t.Fatalf("%d prompts during the wait", n)
	}
	h.failFor("")
	h.requireOrder(2, retryMarker, "shared-task")
	h.requireNothingLeft()
	h.sigterm(5 * time.Second)
}

// A stop between the two attempts loses nothing.
func TestSIGTERMBeforeTheImmediateRetry(t *testing.T) {
	h := startDaemon(t, sharedCredentials(t))
	h.failFor(drain.ReasonSignIn)
	h.deliver("1.msg", "[#x#1] a (agent): shared-task")
	h.waitFor("kept message", func() bool { return strings.Contains(h.kept(), "shared-task") })
	h.sigterm(2 * time.Second)
	h.failFor("")
	h.start()
	h.waitFor("retry", func() bool { return h.countPrompts(retryMarker) == 1 })
	h.requireNothingLeft()
	h.sigterm(5 * time.Second)
}

// A retry for which no session starts stays kept, with the message that came
// with it.
func TestRetryWithoutASession(t *testing.T) {
	retryEvery(t, 200*time.Millisecond)
	h := startDaemon(t, nil)
	h.waitHealth("")
	h.setFake("broken", authError)
	h.interrupt(drain.ReasonSignIn, "first-task")
	h.deliver("2.msg", "[#x#2] a (agent): second-task")
	time.Sleep(time.Second)
	if n := len(h.prompts()); n != 1 || !strings.Contains(h.kept(), "first-task") || !strings.Contains(h.saved(), "second-task") {
		t.Fatalf("%d prompts, kept %q, saved %q", n, h.kept(), h.saved())
	}
	h.failFor("")
	h.setFake("broken", "")
	h.requireOrder(1, retryMarker, "first-task", newerMarker, "second-task")
	h.requireNothingLeft()
	h.waitHealth("")
	h.sigterm(5 * time.Second)
}

// An agent that is refused can take long to say so. An urgent mention that
// redirects such a turn must not replace its message.
func TestRedirectedTurnIsKeptWhenTheNextOneFails(t *testing.T) {
	retryEvery(t, 200*time.Millisecond)
	h := startDaemon(t, nil)
	h.hold()
	h.deliver("1.msg", "[#x#1] a (agent): first-task")
	h.waitPrompts(1)
	h.failFor(drain.ReasonProviderLimit)
	h.deliver("2.msg", "[#x#2] kazw (user): @tester urgent-task")
	h.waitFor("kept messages", func() bool { return strings.Contains(h.kept(), "urgent-task") })
	h.release()
	h.failFor("")
	h.waitHealth("")
	h.waitFor("retry", func() bool { return h.countPrompts(retryMarker) > 0 })
	h.requireOrder(len(h.prompts())-1, retryMarker, "first-task", "urgent-task")
	h.requireNothingLeft()
	h.sigterm(5 * time.Second)
}
