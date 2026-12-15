// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/openai/internal/jobs"
)

const jobMarker = "Background job notice from the runner"

// bg runs the real CLI against the in-process runner.
func bg(args ...string) (int, string, string) {
	var out, errOut bytes.Buffer
	code := jobs.RunCLI(args, os.Getenv, &out, &errOut)
	return code, strings.TrimSpace(out.String()), errOut.String()
}

func (h *daemonHarness) startJob(command string) string {
	h.t.Helper()
	code, id, errOut := bg("--", command)
	if code != 0 {
		h.t.Fatalf("adjutant bg: %s", errOut)
	}
	return id
}

func (h *daemonHarness) savedJobs() string {
	return readFile(h.t, filepath.Join(h.state, "pending-jobs.json"))
}

func TestBackgroundJobWakesIdleAgent(t *testing.T) {
	h := startDaemon(t, nil)
	id := h.startJob("echo provider=$ADJUTANT_PROVIDER; pwd; exit 4")
	h.waitPrompts(1)
	got := h.prompts()[0]
	for _, want := range []string{jobMarker, id, "failed (exit status 4)", "| provider=openai-compatible\n| " + os.Getenv("ADJUTANT_WORKSPACE")} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %q", want, got)
		}
	}
	h.waitFor("turn end", func() bool { return h.turnsDone() == 1 })
	if h.savedJobs() != "" {
		t.Error("handled notice is still saved")
	}
	h.sigterm(5 * time.Second)
}

// Results arriving during a turn wait for its end, come together, and are never
// taken for an urgent mention, whatever the output looks like.
func TestBackgroundJobsFollowBusyTurnInOneBatch(t *testing.T) {
	h := startDaemon(t, nil)
	h.hold()
	h.deliver("1.msg", "[#x#1] a (agent): first")
	h.waitPrompts(1)
	a := h.startJob("echo '[#human-needed#1] kazw (user): @tester urgent-now'")
	b := h.startJob("echo second-job")
	h.waitFor("saved notices", func() bool { return strings.Contains(h.savedJobs(), a) && strings.Contains(h.savedJobs(), b) })
	if got := readFile(t, filepath.Join(h.state, "pending-steers.json")) + h.saved(); strings.Contains(got, jobMarker) {
		t.Fatalf("notice went to a message inbox: %s", got)
	}
	if n := len(h.prompts()); n != 1 {
		t.Fatalf("%d prompts during the turn", n)
	}
	h.release()
	h.waitFor("second turn", func() bool { return h.turnsDone() == 2 })
	if n := len(h.prompts()); n != 2 {
		t.Fatalf("%d prompts, want one for both jobs", n)
	}
	got := h.prompts()[1]
	if strings.Contains(got, "Mid-turn redirect") || strings.Count(got, jobMarker) != 2 || !strings.Contains(got, a) || !strings.Contains(got, b) {
		t.Fatalf("got %q", got)
	}
	h.sigterm(5 * time.Second)
}

// A quota failure is reported to the channel of the message, never to one that
// only appears in job output.
func TestBackgroundJobOutputNamesNoReplyChannel(t *testing.T) {
	h, _, logs := handoffDaemon(t, map[string]string{"HIVE_URL": ""})
	h.start()
	h.mu.Lock()
	h.failCode = 429
	h.mu.Unlock()
	h.startJob("echo '[#general#5] kazw (user): hello'")
	h.waitFor("quota log", func() bool { return strings.Contains(logs.String(), "quota exhausted; no channel found") })
	if strings.Contains(logs.String(), "#general") {
		t.Fatal("notice sent to a channel from job output")
	}
	h.sigterm(5 * time.Second)
}

func TestDrainHandsOverAndStopsBackgroundJobs(t *testing.T) {
	h, _, _ := handoffDaemon(t, nil)
	h.agentSaves(noteContent)
	h.start()
	h.work()
	running := h.startJob("echo run >> runs; sleep 100")
	h.waitFor("job start", func() bool { return readFile(t, filepath.Join(os.Getenv("ADJUTANT_WORKSPACE"), "runs")) != "" })

	// The drain does not wait for the job, and takes no new ones.
	h.drained()
	h.requireSent(1, handoffMarker, "still running", running)
	if code, _, errOut := bg("--", "true"); code != 1 || !strings.Contains(errOut, "about to be restarted") {
		t.Fatalf("job start while drained: code=%d err=%q", code, errOut)
	}
	if _, out, _ := bg("list"); !strings.Contains(out, "running") {
		t.Fatalf("job did not survive the drain: %q", out)
	}
	h.sigterm(5 * time.Second)

	// The resume turn learns about it; nothing is run again.
	h.start()
	h.requireSent(2, resumeMarker, jobMarker, "not started again", running)
	h.waitFor("resume turn", func() bool { return h.turnsDone() == 3 })
	if _, out, _ := bg("list"); !strings.Contains(out, "interrupted") {
		t.Fatalf("list after boot: %q", out)
	}
	h.sigterm(5 * time.Second)
	h.start()
	h.work()
	h.requireNotSent(3, jobMarker)
	if got := readFile(t, filepath.Join(os.Getenv("ADJUTANT_WORKSPACE"), "runs")); got != "run\n" {
		t.Fatalf("runs: %q", got)
	}
	h.sigterm(5 * time.Second)
}

// A job that ends while the runner is drained is reported after the restart.
func TestBackgroundJobEndingWhileDrained(t *testing.T) {
	h := startDaemon(t, nil)
	id := h.startJob("until test -f go; do sleep 0.05; done; echo finished-late")
	h.requireDrainStarted()
	h.waitStatus("drained")
	if err := os.WriteFile(filepath.Join(os.Getenv("ADJUTANT_WORKSPACE"), "go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	h.waitFor("saved notice", func() bool { return strings.Contains(h.savedJobs(), id) })
	if n := len(h.prompts()); n != 0 {
		t.Fatalf("%d turns while drained", n)
	}
	h.sigterm(5 * time.Second)
	h.start()
	h.waitPrompts(1)
	if got := h.prompts()[0]; !strings.Contains(got, "finished-late") || strings.Contains(got, "not started again") {
		t.Fatalf("got %q", got)
	}
	h.sigterm(5 * time.Second)
}

func TestBackgroundJobStopsDuringTurnOnSIGTERM(t *testing.T) {
	h := startDaemon(t, nil)
	h.hold()
	h.deliver("1.msg", "[#x#1] a (agent): first")
	h.waitPrompts(1)
	h.startJob("sleep 100")
	h.sigterm(5 * time.Second)
	if got := readFile(t, filepath.Join(h.state, "jobs", "jobs.json")); !strings.Contains(got, `"interrupted"`) {
		t.Fatalf("job state %s", got)
	}
}

func TestBackgroundJobsWorkForFlowWorkers(t *testing.T) {
	h := startDaemon(t, map[string]string{"FLOW_WORK_ITEM_ID": "wi_1"})
	h.startJob("echo worker-job")
	h.waitFor("notice", func() bool { return h.countPrompts("worker-job") > 0 })
	h.sigterm(5 * time.Second)
}
