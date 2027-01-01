// SPDX-License-Identifier: Apache-2.0

package main

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/wrapup"
)

// The item's time_budget, counted from the start of the worker, caps the
// worker timeout, and the first prompt says when the worker is stopped.
func TestWorkerDeadlineFromTimeBudget(t *testing.T) {
	limits := fakeWorkerLimits(t)
	w, code, _, logs := runItemWorker(t, map[string]string{
		"ADJUTANT_WORKER_TIMEOUT": "45m",
		"FAKE_FLOW_ITEM_EXTRA":    `,"fields":{"time_budget":"20m"}`,
	}, handInOn(1))
	if code != 0 || len(w.prompts) != 1 {
		t.Fatalf("exit code %d after %d requests; log:\n%s", code, len(w.prompts), logs)
	}
	if limits.limit != 20*time.Minute {
		t.Fatalf("worker timeout %s, want the 20 minutes of time_budget", limits.limit)
	}
	if !strings.Contains(logs, "has a time budget until ") || !strings.Contains(logs, ": the worker timeout is 20m0s instead of 45m0s") {
		t.Errorf("log:\n%s", logs)
	}
	finish := "Finish by " + limits.start.Add(20*time.Minute).UTC().Format(time.RFC3339) + "."
	if !strings.Contains(w.prompts[0], "## Deadline") || !strings.Contains(w.prompts[0], finish) {
		t.Fatalf("first prompt without %q:\n%s", finish, w.prompts[0])
	}
}

// due_at is the release date, not a time limit: an overdue item keeps the
// timeout of the environment, and its due_at is shown only for context.
func TestWorkerDueAtIsNotADeadline(t *testing.T) {
	due := "2026-01-01T00:00:00Z"
	limits := fakeWorkerLimits(t)
	w, code, _, logs := runItemWorker(t, map[string]string{
		"ADJUTANT_WORKER_TIMEOUT": "45m",
		"FAKE_FLOW_ITEM_EXTRA":    `,"due_at":"` + due + `"`,
	}, handInOn(1))
	if code != 0 || len(w.prompts) != 1 {
		t.Fatalf("exit code %d after %d requests; log:\n%s", code, len(w.prompts), logs)
	}
	if limits.limit != 45*time.Minute {
		t.Fatalf("worker timeout %s, want the 45 minutes of the environment", limits.limit)
	}
	if strings.Contains(logs, "the worker timeout is ") {
		t.Errorf("log:\n%s", logs)
	}
	finish := "Finish by " + limits.start.Add(45*time.Minute).UTC().Format(time.RFC3339) + "."
	if !strings.Contains(w.prompts[0], finish) || !strings.Contains(w.prompts[0], "**Due at:** `"+due+"`") {
		t.Fatalf("first prompt without %q or the due date:\n%s", finish, w.prompts[0])
	}
}

// The worker has 2 hours by default, also when ADJUTANT_WORKER_TIMEOUT is
// negative or not a duration. With 0, "unlimited" or "none" there is no time
// limit (no deadline in the prompt and no warning), except for the item's
// time_budget.
func TestWorkerTimeoutDefault2hAndUnlimitedZero(t *testing.T) {
	for _, value := range []string{"", "-5m", "soon"} {
		t.Run("default/"+value, func(t *testing.T) {
			limits := fakeWorkerLimits(t)
			w, code, _, logs := runItemWorker(t, map[string]string{"ADJUTANT_WORKER_TIMEOUT": value}, handInOn(1))
			if code != 0 || len(w.prompts) != 1 || limits.limit != 2*time.Hour {
				t.Fatalf("exit code %d with %d prompts, limit %s; log:\n%s", code, len(w.prompts), limits.limit, logs)
			}
			if finish := "Finish by " + limits.start.Add(2*time.Hour).UTC().Format(time.RFC3339) + "."; !strings.Contains(w.prompts[0], finish) {
				t.Errorf("first prompt without %q:\n%s", finish, w.prompts[0])
			}
			if warned := strings.Contains(logs, "warning: ADJUTANT_WORKER_TIMEOUT="); warned != (value != "") {
				t.Errorf("warned %t; log:\n%s", warned, logs)
			}
		})
	}
	for _, value := range []string{"0", "unlimited", "none"} {
		t.Run("unlimited/"+value, func(t *testing.T) {
			w, code, _, logs := runItemWorker(t, map[string]string{"ADJUTANT_WORKER_TIMEOUT": value}, func(n int, setStep func(string), rw http.ResponseWriter, _ *http.Request) {
				switch n {
				case 1:
					toolCall(rw)
				case 3:
					setStep("stp_df_local_review")
				}
			})
			if code != 0 || len(w.prompts) != 3 || !strings.Contains(w.prompts[2], "reminder 1 of 5") {
				t.Fatalf("exit code %d, prompts %q; log:\n%s", code, w.prompts, logs)
			}
			all := strings.Join(w.prompts, "\n")
			for _, bad := range []string{"## Deadline", "Finish by ", "before this worker is stopped", "Time is up"} {
				if strings.Contains(all, bad) {
					t.Errorf("a prompt has %q:\n%s", bad, all)
				}
			}
			if !strings.Contains(logs, "timeout=unlimited)") || strings.Contains(logs, "of the worker timeout") || strings.Contains(logs, "worker timeout (") {
				t.Errorf("log:\n%s", logs)
			}
		})
	}
	t.Run("unlimited with time_budget", func(t *testing.T) {
		limits := fakeWorkerLimits(t)
		w, code, _, logs := runItemWorker(t, map[string]string{
			"ADJUTANT_WORKER_TIMEOUT": "0",
			"FAKE_FLOW_ITEM_EXTRA":    `,"fields":{"time_budget":"3h"}`,
		}, handInOn(1))
		if code != 0 || len(w.prompts) != 1 || limits.limit != 3*time.Hour {
			t.Fatalf("exit code %d after %d requests, limit %s; log:\n%s", code, len(w.prompts), limits.limit, logs)
		}
		if !strings.Contains(logs, ": the worker timeout is 3h0m0s instead of unlimited") || !strings.Contains(logs, "timeout=3h0m0s)") {
			t.Errorf("log:\n%s", logs)
		}
		if finish := "Finish by " + limits.start.Add(3*time.Hour).UTC().Format(time.RFC3339) + "."; !strings.Contains(w.prompts[0], finish) {
			t.Fatalf("first prompt without %q:\n%s", finish, w.prompts[0])
		}
	})
}

// Without a time_budget the timeout of the environment applies.
func TestWorkerDeadlineFromEnv(t *testing.T) {
	limits := fakeWorkerLimits(t)
	w, code, _, logs := runItemWorker(t, map[string]string{"ADJUTANT_WORKER_TIMEOUT": "45m"}, handInOn(1))
	if code != 0 || len(w.prompts) != 1 || limits.limit != 45*time.Minute {
		t.Fatalf("exit code %d after %d requests, limit %s; log:\n%s", code, len(w.prompts), limits.limit, logs)
	}
	if finish := "Finish by " + limits.start.Add(45*time.Minute).UTC().Format(time.RFC3339) + "."; !strings.Contains(w.prompts[0], finish) {
		t.Fatalf("first prompt without %q:\n%s", finish, w.prompts[0])
	}
}

// A turn of a persistent agent that runs past its budget is warned before its
// next model call, stopped at the budget, and gets a last turn. Its messages
// are not kept for a retry. ADJUTANT_MAX_TURNS is set out of reach so the
// turn ends on its budget however fast the fake model loop runs.
func TestTurnBudgetWarnsThenWrapsUp(t *testing.T) {
	h := startDaemon(t, map[string]string{
		"ADJUTANT_TURN_BUDGET": "10s",
		"ADJUTANT_TURN_WRAPUP": "1s",
		"ADJUTANT_MAX_TURNS":   "100000",
	})
	h.mu.Lock()
	h.toolLoop = true
	h.mu.Unlock()
	h.deliver("1.msg", "long-task")
	h.waitFor("the last turn", func() bool {
		return slices.ContainsFunc(h.prompts(), func(p string) bool { return strings.Contains(p, wrapup.TurnWrapupPrompt) })
	})
	h.mu.Lock()
	h.toolLoop = false
	h.mu.Unlock()
	h.waitFor("the end of the turn", func() bool { return h.turnsDone() == 1 })
	prompts := h.prompts()
	warnings := 0
	for _, p := range prompts {
		if strings.Contains(p, "left of this turn's budget; the turn is stopped at ") {
			warnings++
		}
	}
	if warnings != 1 {
		t.Fatalf("%d warnings in %q", warnings, prompts)
	}
	if got := readFile(t, h.hookLog); !strings.Contains(got, "prompt_done ok") {
		t.Errorf("hook log %q", got)
	}
	h.requireNothingLeft()
	n := len(h.prompts())
	time.Sleep(300 * time.Millisecond)
	if len(h.prompts()) != n {
		t.Fatal("the stopped turn was retried")
	}
	h.sigterm(5 * time.Second)
}
