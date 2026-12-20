// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"log"
	"os"
	"strings"
	"testing"
)

// runWorkerE2E runs the worker and returns its exit code, prompts and log.
func runWorkerE2E(t *testing.T, h workerHarness) (code int, prompts []string, logs string) {
	t.Helper()
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)
	code = runWithArgs(t, "--work-item", "wi_e2e")
	if out := strings.TrimSpace(readLog(t, h.promptLog)); out != "" {
		prompts = strings.Split(out, "\n")
	}
	return code, prompts, buf.String()
}

func requireWorker(t *testing.T, h workerHarness, wantCode, wantPrompts int, wantHooks, wantLog string) []string {
	t.Helper()
	code, prompts, logs := runWorkerE2E(t, h)
	lines := strings.Split(strings.TrimSpace(logs), "\n")
	if code != wantCode || len(prompts) != wantPrompts {
		t.Fatalf("exit code %d with %d prompts, want %d with %d; log:\n%s", code, len(prompts), wantCode, wantPrompts, logs)
	}
	if last := lines[len(lines)-1]; !strings.Contains(last, wantLog) || wantCode == 77 && strings.Contains(last, "auth expired") {
		t.Fatalf("last log line %q, want %q", last, wantLog)
	}
	if wantCode == 80 && strings.Contains(logs, "sk-ant-api-LEAK") {
		t.Fatalf("the provider's key was logged:\n%s", logs)
	}
	if wantPrompts > 0 || wantCode == 77 { // otherwise the agent may not have been started
		requireRecord(t, logs)
	}
	if got := strings.Join(strings.Fields(strings.NewReplacer("prompt_done", "", "agent-worker-test", "").Replace(readLog(t, h.hookLog))), " "); got != wantHooks {
		t.Fatalf("hooks %q, want %q", got, wantHooks)
	}
	return prompts
}

const handedInLog = "handed in (step stp_df_in_progress -> stp_df_local_review); exiting"

func TestWorkerHandedInFirstTime(t *testing.T) {
	requireWorker(t, newWorkerHarness(t, "ok", nil), 0, 1, "ok", handedInLog)
}

func TestWorkerHandedInAfterReprompt(t *testing.T) {
	h := newWorkerHarness(t, "second", nil)
	prompts := requireWorker(t, h, 0, 2, "ok ok", handedInLog)
	for _, want := range []string{"sess_w", "reminder 1 of 5", "wi_e2e", "still in progress", "shuts this worker down", "trn_df_review", "Sharkfin channel"} {
		if !strings.Contains(prompts[1], want) {
			t.Errorf("reminder lacks %q: %s", want, prompts[1])
		}
	}
	// Same session: the assignment is not sent again.
	if strings.Contains(prompts[1], "Build the widget.") {
		t.Error("the reminder repeats the assignment")
	}
}

func TestWorkerNeverHandedInExitsOne(t *testing.T) {
	requireWorker(t, newWorkerHarness(t, "never", nil), 1, 6, "ok ok ok ok ok ok", "NOT handed in: still at step stp_df_in_progress after 5 reminders")
}

func TestWorkerRepromptsShareOneTimeout(t *testing.T) {
	h := newWorkerHarness(t, "slow", map[string]string{"ADJUTANT_WORKER_TIMEOUT": "1s"})
	limits := fakeWorkerLimits(t)
	limits.onPrompt(t, h, map[int]func(){3: limits.end})
	code, prompts, logs := runWorkerE2E(t, h)
	if n := limits.started.Load(); n != 1 {
		t.Errorf("%d time limits were started, want 1 for all turns", n)
	}
	if code != 1 || len(prompts) != 3 || !strings.Contains(logs, "worker timeout (1s) exceeded") {
		t.Fatalf("exit code %d with %d prompts; log:\n%s", code, len(prompts), logs)
	}
}

// The end of the task makes the agent go on by itself, so no reminder is due.
func TestWorkerWaitsForBackgroundTask(t *testing.T) {
	requireWorker(t, newWorkerHarness(t, "bgtask", nil), 0, 1, "ok ok", handedInLog)
}

func TestWorkerRemindsAboutEndlessBackgroundTask(t *testing.T) {
	h := newWorkerHarness(t, "bghang", map[string]string{"ADJUTANT_WORKER_TASK_WAIT": "300ms"})
	prompts := requireWorker(t, h, 0, 2, "ok ok", handedInLog)
	if !strings.Contains(prompts[1], "dev server (shell)") {
		t.Errorf("reminder does not name the task: %s", prompts[1])
	}
}

func TestWorkerShutdownMidTurnIsLoggedApart(t *testing.T) {
	requireWorker(t, newWorkerHarness(t, "sigterm", nil), 0, 1, "cancelled", "stopped by a shutdown signal (normal after a hand-in); work item wi_e2e")
}

func TestWorkerFailedStepReadIsNotAHandIn(t *testing.T) {
	h := newWorkerHarness(t, "flowdown", map[string]string{"ADJUTANT_FLOW_RETRY_ATTEMPTS": "3"})
	requireWorker(t, h, 1, 1, "ok", "cannot tell whether work item wi_e2e was handed in")
	if n := strings.Count(readLog(t, h.flowLog), "items get"); n != 4 {
		t.Fatalf("%d item reads, want 1 at the start and 3 attempts", n)
	}
}

func TestWorkerStepReadRecovers(t *testing.T) {
	h := newWorkerHarness(t, "flowdown", map[string]string{"ADJUTANT_FLOW_RETRY_ATTEMPTS": "3", "FAKE_FLOW_RECOVERS_AFTER": "2"})
	requireWorker(t, h, 0, 1, "ok", handedInLog)
}

// A turn that fails after the hand-in must not be run again.
func TestWorkerTurnFailingAfterHandIn(t *testing.T) {
	requireWorker(t, newWorkerHarness(t, "errlate", nil), 0, 1, "error", handedInLog)
}
