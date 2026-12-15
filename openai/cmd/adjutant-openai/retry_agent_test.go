// SPDX-License-Identifier: Apache-2.0

package main

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/openai/internal/drain"
)

// The parts of retry_test.go that depend on the runtime, and tests for it only.

// failFor makes requests fail for reason, or work again if it is "".
func (h *daemonHarness) failFor(reason drain.Reason) {
	h.failWith(map[drain.Reason]int{
		drain.ReasonSignIn:        http.StatusUnauthorized,
		drain.ReasonProviderLimit: http.StatusTooManyRequests,
		drain.ReasonPromptFailed:  http.StatusInternalServerError,
	}[reason])
}

// conversation returns all messages of request i.
func (h *daemonHarness) conversation(i int) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.convs[i]
}

func (h *daemonHarness) failAfterTool(on bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.failTool = on
}

func (h *daemonHarness) requireInConversation(want map[string]int) {
	h.t.Helper()
	conv := h.conversation(len(h.prompts()) - 1)
	for text, n := range want {
		if got := strings.Count(conv, text); got != n {
			h.t.Fatalf("%q is %d times in the conversation, want %d:\n%s", text, got, n, conv)
		}
	}
}

// However many tries fail, the conversation gets each message and the retry
// text once.
func TestRetriesDoNotGrowTheConversation(t *testing.T) {
	retryEvery(t, 20*time.Millisecond)
	h := startDaemon(t, nil)
	h.interrupt(drain.ReasonProviderLimit, "first-task")
	h.deliver("2.msg", "[#x#2] a (agent): second-task")
	id := h.startJob("echo job-output")
	h.waitFor("retries with everything", func() bool { return h.countPrompts("job-output") > 2 })
	h.failFor("")
	h.waitHealth("")
	h.requireInConversation(map[string]int{retryMarker: 1, "first-task": 1, "second-task": 1, "| job-output": 1, "Job: " + id: 1})
	h.requireNothingLeft()
	if h.savedJobs() != "" {
		t.Fatal("job notice still saved")
	}
	h.sigterm(5 * time.Second)
}

// A turn that got somewhere stays in the conversation; the retry only refers to
// it. After a restart there is no conversation, so the message is sent again.
func TestRetryOfAPartlyDoneTurn(t *testing.T) {
	retryEvery(t, 600*time.Millisecond)
	h := startDaemon(t, nil)
	h.failAfterTool(true)
	h.deliver("1.msg", "[#x#1] a (agent): USE-TOOL first-task")
	h.waitFor("kept message", func() bool { return strings.Contains(h.kept(), "first-task") })
	h.failFor(drain.ReasonProviderLimit)
	h.deliver("2.msg", "[#x#2] a (agent): second-task")
	h.waitPrompts(4) // the retry failed as well
	h.requireNotSent(3, "first-task")
	h.requireOrder(3, retryMarker, "messages above", newerMarker, "second-task")
	h.requireInConversation(map[string]int{retryMarker: 1, "first-task": 1, "second-task": 1, "exit_code:": 1})

	h.sigterm(2 * time.Second)
	h.failFor("")
	h.failAfterTool(false)
	n := len(h.prompts())
	h.start()
	h.requireOrder(n, retryMarker, "first-task", "second-task")
	h.requireNothingLeft()
	h.sigterm(5 * time.Second)
}

// An urgent message injected into the turn is kept like the one that started it.
func TestSteerIsKeptWithTheInterruptedTurn(t *testing.T) {
	h := startDaemon(t, nil)
	h.hold()
	h.deliver("1.msg", "[#x#1] a (agent): first-task")
	h.waitPrompts(1)
	h.failAfterTool(true)
	h.deliver("2.msg", "[#x#2] kazw (user): @tester USE-TOOL steer-task")
	h.waitFor("saved steer", func() bool { return strings.Contains(readFile(t, h.state+"/pending-steers.json"), "steer-task") })
	h.release()
	h.waitFor("kept messages", func() bool { return strings.Contains(h.kept(), "steer-task") })
	if strings.Count(h.kept(), "first-task") != 1 || strings.Count(h.kept(), "steer-task") != 1 || h.saved() != "" {
		t.Fatalf("kept %q, saved %q", h.kept(), h.saved())
	}
	h.sigterm(5 * time.Second)
}

func TestOneQuotaNoticePerOutage(t *testing.T) {
	retryEvery(t, 20*time.Millisecond)
	h := startDaemon(t, nil)
	sent := func() string { return readFile(t, h.stateLog+".sent") }
	h.interrupt(drain.ReasonProviderLimit, "first-task")
	h.deliver("2.msg", "[#y#1] a (agent): from-another-channel")
	h.waitFor("retries", func() bool { return h.countPrompts("from-another-channel") > 2 })
	// A restart does not end the outage.
	h.sigterm(5 * time.Second)
	n := h.turnsDone()
	h.start()
	h.waitFor("retries after the restart", func() bool { return h.turnsDone() > n+2 })
	if got := sent(); strings.Count(got, "⚠️") != 1 || !strings.HasPrefix(got, "x: ") || strings.Contains(got, "Please resend") || !strings.Contains(got, "no need to resend") {
		t.Fatalf("notices: %s", got)
	}
	h.failFor("")
	h.requireNothingLeft()
	h.failFor(drain.ReasonProviderLimit)
	h.deliver("3.msg", "[#z#1] a (agent): next-outage")
	h.waitFor("notice of the next outage", func() bool { return strings.Contains(sent(), "\nz: ") })
	h.sigterm(5 * time.Second)
}

func TestFlowWorkerKeepsNothing(t *testing.T) {
	retryEvery(t, 20*time.Millisecond)
	h := startDaemon(t, map[string]string{"FLOW_WORK_ITEM_ID": "wi_1"})
	h.failFor(drain.ReasonSignIn)
	h.work()
	time.Sleep(300 * time.Millisecond)
	if n := len(h.prompts()); n != 1 || h.kept() != "" {
		t.Fatalf("%d prompts, kept %q", n, h.kept())
	}
	h.sigterm(5 * time.Second)
}
