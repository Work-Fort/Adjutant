// SPDX-License-Identifier: Apache-2.0

package main

import (
	"strings"
	"testing"
	"time"
)

// The item's due_at caps the worker timeout, and the first prompt says when
// the worker is stopped.
func TestWorkerDeadlineFromItem(t *testing.T) {
	due := time.Now().Add(20 * time.Minute).UTC().Truncate(time.Second)
	h := newWorkerHarness(t, "ok", map[string]string{
		"ADJUTANT_WORKER_TIMEOUT": "45m",
		"FAKE_FLOW_ITEM_EXTRA":    `,"due_at":"` + due.Format(time.RFC3339) + `"`,
	})
	limits := fakeWorkerLimits(t)
	code, prompts, logs := runWorkerE2E(t, h)
	if code != 0 || len(prompts) != 1 {
		t.Fatalf("exit code %d with %d prompts; log:\n%s", code, len(prompts), logs)
	}
	if limits.limit <= 19*time.Minute || limits.limit > 20*time.Minute {
		t.Fatalf("worker timeout %s, want the 20 minutes to due_at", limits.limit)
	}
	if !strings.Contains(logs, "is due at "+due.Format(time.RFC3339)+": the worker timeout is ") {
		t.Errorf("log:\n%s", logs)
	}
	finish := "Finish by " + limits.start.Add(limits.limit).UTC().Format(time.RFC3339) + "."
	if !strings.Contains(prompts[0], "## Deadline") || !strings.Contains(prompts[0], finish) {
		t.Fatalf("first prompt without %q:\n%s", finish, prompts[0])
	}
}

// Without due_at or time_budget the timeout of the environment applies, and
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
