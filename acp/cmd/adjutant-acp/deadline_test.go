// SPDX-License-Identifier: Apache-2.0

package main

import (
	"strings"
	"testing"
	"time"
)

// The item's time_budget, counted from the start of the worker, caps the
// worker timeout, and the first prompt says when the worker is stopped.
func TestWorkerDeadlineFromTimeBudget(t *testing.T) {
	h := newWorkerHarness(t, "ok", map[string]string{
		"ADJUTANT_WORKER_TIMEOUT": "45m",
		"FAKE_FLOW_ITEM_EXTRA":    `,"fields":{"time_budget":"20m"}`,
	})
	limits := fakeWorkerLimits(t)
	code, prompts, logs := runWorkerE2E(t, h)
	if code != 0 || len(prompts) != 1 {
		t.Fatalf("exit code %d with %d prompts; log:\n%s", code, len(prompts), logs)
	}
	if limits.limit != 20*time.Minute {
		t.Fatalf("worker timeout %s, want the 20 minutes of time_budget", limits.limit)
	}
	if !strings.Contains(logs, "has a time budget until ") || !strings.Contains(logs, ": the worker timeout is 20m0s instead of 45m0s") {
		t.Errorf("log:\n%s", logs)
	}
	finish := "Finish by " + limits.start.Add(20*time.Minute).UTC().Format(time.RFC3339) + "."
	if !strings.Contains(prompts[0], "## Deadline") || !strings.Contains(prompts[0], finish) {
		t.Fatalf("first prompt without %q:\n%s", finish, prompts[0])
	}
}

// due_at is the release date, not a time limit: an overdue item keeps the
// timeout of the environment, and its due_at is shown only for context.
func TestWorkerDueAtIsNotADeadline(t *testing.T) {
	due := "2026-01-01T00:00:00Z"
	h := newWorkerHarness(t, "ok", map[string]string{
		"ADJUTANT_WORKER_TIMEOUT": "45m",
		"FAKE_FLOW_ITEM_EXTRA":    `,"due_at":"` + due + `"`,
	})
	limits := fakeWorkerLimits(t)
	code, prompts, logs := runWorkerE2E(t, h)
	if code != 0 || len(prompts) != 1 {
		t.Fatalf("exit code %d with %d prompts; log:\n%s", code, len(prompts), logs)
	}
	if limits.limit != 45*time.Minute {
		t.Fatalf("worker timeout %s, want the 45 minutes of the environment", limits.limit)
	}
	if strings.Contains(logs, "the worker timeout is ") {
		t.Errorf("log:\n%s", logs)
	}
	finish := "Finish by " + limits.start.Add(45*time.Minute).UTC().Format(time.RFC3339) + "."
	if !strings.Contains(prompts[0], finish) || !strings.Contains(prompts[0], "**Due at:** `"+due+"`") {
		t.Fatalf("first prompt without %q or the due date:\n%s", finish, prompts[0])
	}
}

// The worker has 2 hours by default, also when ADJUTANT_WORKER_TIMEOUT is
// negative or not a duration. With 0, "unlimited" or "none" there is no time
// limit (no deadline in the prompt and no warning), except for the item's
// time_budget.
func TestWorkerTimeoutDefault2hAndUnlimitedZero(t *testing.T) {
	for _, value := range []string{"", "-5m", "soon"} {
		t.Run("default/"+value, func(t *testing.T) {
			h := newWorkerHarness(t, "ok", map[string]string{"ADJUTANT_WORKER_TIMEOUT": value})
			limits := fakeWorkerLimits(t)
			code, prompts, logs := runWorkerE2E(t, h)
			if code != 0 || len(prompts) != 1 || limits.limit != 2*time.Hour {
				t.Fatalf("exit code %d with %d prompts, limit %s; log:\n%s", code, len(prompts), limits.limit, logs)
			}
			if finish := "Finish by " + limits.start.Add(2*time.Hour).UTC().Format(time.RFC3339) + "."; !strings.Contains(prompts[0], finish) {
				t.Errorf("first prompt without %q:\n%s", finish, prompts[0])
			}
			if warned := strings.Contains(logs, "warning: ADJUTANT_WORKER_TIMEOUT="); warned != (value != "") {
				t.Errorf("warned %t; log:\n%s", warned, logs)
			}
		})
	}
	for _, value := range []string{"0", "unlimited", "none"} {
		t.Run("unlimited/"+value, func(t *testing.T) {
			h := newWorkerHarness(t, "never", map[string]string{"ADJUTANT_WORKER_TIMEOUT": value})
			_, prompts, logs := runWorkerE2E(t, h)
			if len(prompts) != 6 || !strings.Contains(logs, "still at step") {
				t.Fatalf("%d prompts, want the first and 5 reminders; log:\n%s", len(prompts), logs)
			}
			all := strings.Join(prompts, "\n")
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
		h := newWorkerHarness(t, "ok", map[string]string{
			"ADJUTANT_WORKER_TIMEOUT": "0",
			"FAKE_FLOW_ITEM_EXTRA":    `,"fields":{"time_budget":"3h"}`,
		})
		limits := fakeWorkerLimits(t)
		code, prompts, logs := runWorkerE2E(t, h)
		if code != 0 || len(prompts) != 1 || limits.limit != 3*time.Hour {
			t.Fatalf("exit code %d with %d prompts, limit %s; log:\n%s", code, len(prompts), limits.limit, logs)
		}
		if !strings.Contains(logs, ": the worker timeout is 3h0m0s instead of unlimited") || !strings.Contains(logs, "timeout=3h0m0s)") {
			t.Errorf("log:\n%s", logs)
		}
		if finish := "Finish by " + limits.start.Add(3*time.Hour).UTC().Format(time.RFC3339) + "."; !strings.Contains(prompts[0], finish) {
			t.Fatalf("first prompt without %q:\n%s", finish, prompts[0])
		}
	})
}

// Without a time_budget the timeout of the environment applies, and
// the first prompt still says when the worker is stopped.
func TestWorkerDeadlineFromEnv(t *testing.T) {
	h := newWorkerHarness(t, "ok", map[string]string{"ADJUTANT_WORKER_TIMEOUT": "45m"})
	limits := fakeWorkerLimits(t)
	code, prompts, logs := runWorkerE2E(t, h)
	if code != 0 || len(prompts) != 1 || limits.limit != 45*time.Minute {
		t.Fatalf("exit code %d with %d prompts, limit %s; log:\n%s", code, len(prompts), limits.limit, logs)
	}
	if finish := "Finish by " + limits.start.Add(45*time.Minute).UTC().Format(time.RFC3339) + "."; !strings.Contains(prompts[0], finish) {
		t.Fatalf("first prompt without %q:\n%s", finish, prompts[0])
	}
}
