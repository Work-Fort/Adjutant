// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/wrapup"
)

const (
	warningText = "About 1 minute left before this worker is stopped. Commit and push your work to the item's branch now. Hand in only if the work is done."
	wrapupText  = "Time is up. Commit and push what you have to the item's branch now, and say in one or two sentences what is left. Do not hand in."
)

// The warning stops a long turn and comes once, in the same session, without
// counting as a reminder.
func TestWorkerWarnsOnceBeforeTheLimit(t *testing.T) {
	h := newWorkerHarness(t, "idle", map[string]string{"ADJUTANT_WORKER_TIMEOUT": "1s"})
	limits := fakeWorkerLimits(t)
	limits.onPrompt(t, h, map[int]func(){1: limits.warn, 2: limits.end})
	prompts := requireWorker(t, h, 1, 2, "cancelled timeout", "worker timeout (1s) exceeded; work item wi_e2e was NOT handed in")
	if strings.Contains(prompts[0], "minute left") || !strings.Contains(prompts[1], warningText) {
		t.Fatalf("prompts:\n%s", strings.Join(prompts, "\n"))
	}
	if strings.Contains(prompts[1], "Build the widget.") || strings.Contains(prompts[1], "reminder") {
		t.Errorf("the warning is not a reminder in the same session: %s", prompts[1])
	}
	if n := strings.Count(readLog(t, h.promptLog+".sessions"), "x"); n != 1 {
		t.Errorf("%d sessions, want 1", n)
	}
}

// A reminder after the warning time carries the warning.
func TestWorkerWarningWithReminder(t *testing.T) {
	h := newWorkerHarness(t, "never", nil)
	limits := fakeWorkerLimits(t)
	limits.onNow = func() { // the first turn ended before the warning time
		if readLog(t, h.hookLog) != "" {
			limits.warn()
		}
	}
	limits.onPrompt(t, h, map[int]func(){3: limits.end})
	_, prompts, logs := runWorkerE2E(t, h)
	if n := strings.Count(strings.Join(prompts, "\n"), "minute left before this worker is stopped"); n != 1 || len(prompts) < 3 {
		t.Fatalf("%d warnings in %d prompts, want 1 in at least 3; log:\n%s", n, len(prompts), logs)
	}
	if !strings.Contains(prompts[1], "reminder 1 of 5") || !strings.Contains(prompts[1], warningText) {
		t.Errorf("second prompt: %s", prompts[1])
	}
}

func TestWorkerWrapupTurnIsBounded(t *testing.T) {
	// Nothing but the agent reading its prompt has to fit in the last turn, and
	// only its limit ends it: the idle timeout is far longer.
	h := newWorkerHarness(t, "idle", map[string]string{"ADJUTANT_WORKER_TIMEOUT": "1s", "ADJUTANT_WORKER_WRAPUP": "2s", "ADJUTANT_IDLE_TURN_TIMEOUT": "5m"})
	limits := fakeWorkerLimits(t)
	limits.onPrompt(t, h, map[int]func(){1: limits.warn, 2: limits.end})
	start := time.Now()
	prompts := requireWorker(t, h, 1, 3, "cancelled timeout timeout", "worker timeout (1s) exceeded; work item wi_e2e was NOT handed in")
	if d := time.Since(start); d > time.Minute {
		t.Errorf("took %s", d)
	}
	if !strings.Contains(prompts[2], wrapupText) || strings.Contains(prompts[2], "Build the widget.") {
		t.Errorf("wrap-up prompt: %s", prompts[2])
	}
}

func TestWorkerWrapupOff(t *testing.T) {
	h := newWorkerHarness(t, "idle", map[string]string{"ADJUTANT_WORKER_TIMEOUT": "1s"})
	work, bare := gitWorkspace(t, h)
	writeFile(t, work, "a.txt", "changed\n")
	_, prompts, logs := runWorkerE2E(t, h)
	if strings.Contains(strings.Join(prompts, "\n"), "Time is up") || strings.Contains(logs, "wip ") || !strings.Contains(logs, wrapup.SaveOff) {
		t.Fatalf("wrap-up with ADJUTANT_WORKER_WRAPUP=0; log:\n%s", logs)
	}
	if out := gitRun(t, bare, "branch", "--list", "wip/*"); out != "" {
		t.Errorf("pushed: %s", out)
	}
}

func TestWorkerSavesWorkAtTheLimit(t *testing.T) {
	h := newWorkerHarness(t, "idle", map[string]string{"ADJUTANT_WORKER_TIMEOUT": "1s", "ADJUTANT_WORKER_WRAPUP": "300ms"})
	work, bare := gitWorkspace(t, h)
	writeFile(t, work, "a.txt", "changed\n")
	writeFile(t, work, "debug.log", "ignored\n")
	code, _, logs := runWorkerE2E(t, h)
	if code != 1 {
		t.Fatalf("exit code %d; log:\n%s", code, logs)
	}
	commit := gitRun(t, bare, "rev-parse", "--short=12", "wip/wi_e2e")
	record := logs[strings.Index(logs, "worker record: start"):]
	if !strings.Contains(record, "wip pushed: branch wip/wi_e2e, commit "+commit) {
		t.Fatalf("record:\n%s", record)
	}
	if files := gitRun(t, bare, "ls-tree", "--name-only", "wip/wi_e2e"); strings.Contains(files, "debug.log") {
		t.Errorf("an ignored file was committed: %s", files)
	}
	if gitRun(t, bare, "rev-parse", "feat/widget") != gitRun(t, bare, "rev-parse", "master") {
		t.Error("the item's branch was changed")
	}
	lines := strings.Split(strings.TrimSpace(logs), "\n")
	if !strings.Contains(lines[len(lines)-1], "NOT handed in") {
		t.Errorf("last line %q", lines[len(lines)-1])
	}
}

func TestWorkerCleanWorkspaceSavesNothing(t *testing.T) {
	h := newWorkerHarness(t, "idle", map[string]string{"ADJUTANT_WORKER_TIMEOUT": "1s", "ADJUTANT_WORKER_WRAPUP": "300ms"})
	_, bare := gitWorkspace(t, h)
	_, _, logs := runWorkerE2E(t, h)
	if strings.Contains(logs, "wip ") || !strings.Contains(logs, wrapup.NothingToSave) {
		t.Fatalf("log:\n%s", logs)
	}
	if out := gitRun(t, bare, "branch", "--list", "wip/*"); out != "" {
		t.Errorf("pushed: %s", out)
	}
}

func TestWorkerDoesNotPushSecrets(t *testing.T) {
	h := newWorkerHarness(t, "idle", map[string]string{"ADJUTANT_WORKER_TIMEOUT": "1s", "ADJUTANT_WORKER_WRAPUP": "300ms"})
	work, bare := gitWorkspace(t, h)
	writeFile(t, work, "a.txt", "key = sk-ant-api-test\n")
	_, _, logs := runWorkerE2E(t, h)
	if !strings.Contains(logs, "wip not pushed: the changes look like they contain a secret") {
		t.Fatalf("log:\n%s", logs)
	}
	if out := gitRun(t, bare, "branch", "--list", "wip/*"); out != "" {
		t.Errorf("pushed: %s", out)
	}
}

// gitWorkspace makes the worker's workspace a clone on the item's branch, and
// returns it and its remote.
func gitWorkspace(t *testing.T, h workerHarness) (work, bare string) {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	bare = filepath.Join(h.root, "remote.git")
	work = os.Getenv("ADJUTANT_WORKSPACE")
	gitRun(t, h.root, "init", "-q", "--bare", "-b", "master", bare)
	gitRun(t, h.root, "clone", "-q", bare, work)
	gitRun(t, work, "config", "user.name", "Test")
	gitRun(t, work, "config", "user.email", "test@example.com")
	writeFile(t, work, ".gitignore", "*.log\n")
	writeFile(t, work, "a.txt", "one\n")
	gitRun(t, work, "add", "-A")
	gitRun(t, work, "commit", "-q", "-m", "init")
	gitRun(t, work, "push", "-q", "origin", "HEAD:master")
	gitRun(t, work, "checkout", "-q", "-b", "feat/widget")
	gitRun(t, work, "push", "-q", "-u", "origin", "feat/widget")
	return work, bare
}

func gitRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func writeFile(t *testing.T, dir, name, text string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}
