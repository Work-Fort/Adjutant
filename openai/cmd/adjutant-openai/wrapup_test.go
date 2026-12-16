// SPDX-License-Identifier: Apache-2.0

package main

import (
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	warningText = "About 1 minute left before this worker is stopped. Commit and push your work to the item's branch now. Hand in only if the work is done."
	wrapupText  = "Time is up. Commit and push what you have to the item's branch now, and say in one or two sentences what is left. Do not hand in."
)

// toolCall answers with a bash call that does nothing.
func toolCall(w http.ResponseWriter) {
	w.Header().Set(answeredHeader, "1")
	_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"bash","arguments":"{\"command\":\"true\"}"}}]}}]}`))
}

// waitCancel blocks like a model that does not answer.
func waitCancel(r *http.Request) {
	select {
	case <-r.Context().Done():
	case <-time.After(20 * time.Second):
	}
}

// warnDelay is just past the warning time (80% of 6s), with 1.1s left before
// the time limit so slow, loaded CI runners do not hit the limit first.
const warnDelay = 4900 * time.Millisecond

// The warning comes before the next model call of a long turn, once.
func TestWorkerWarnsBeforeNextModelCall(t *testing.T) {
	w, code, _, logs := runItemWorker(t, map[string]string{"ADJUTANT_WORKER_TIMEOUT": "6s"}, func(n int, setStep func(string), rw http.ResponseWriter, _ *http.Request) {
		switch n {
		case 1:
			time.Sleep(warnDelay)
			toolCall(rw)
		case 2:
			setStep("stp_df_local_review")
		}
	})
	if code != 0 || len(w.prompts) != 2 {
		t.Fatalf("exit code %d after %d requests; log:\n%s", code, len(w.prompts), logs)
	}
	if w.prompts[1] != warningText {
		t.Fatalf("second request ends with %q", w.prompts[1])
	}
	if !strings.Contains(logs, "80% of the worker timeout (6s) passed; warning the agent") {
		t.Errorf("log:\n%s", logs)
	}
}

// A prompt after the warning time carries the warning, once.
func TestWorkerWarningWithReminder(t *testing.T) {
	w, _, _, logs := runItemWorker(t, map[string]string{"ADJUTANT_WORKER_TIMEOUT": "6s"}, func(n int, _ func(string), _ http.ResponseWriter, r *http.Request) {
		if n == 1 {
			time.Sleep(warnDelay)
		} else {
			waitCancel(r)
		}
	})
	if len(w.prompts) != 2 || !strings.Contains(w.prompts[1], "reminder 1 of 5") || !strings.HasSuffix(w.prompts[1], warningText) {
		t.Fatalf("prompts %q; log:\n%s", w.prompts, logs)
	}
}

func TestWorkerWrapupTurnIsBounded(t *testing.T) {
	start := time.Now()
	w, code, _, logs := runItemWorker(t, map[string]string{"ADJUTANT_WORKER_TIMEOUT": "1s", "ADJUTANT_WORKER_WRAPUP": "300ms"}, func(_ int, _ func(string), _ http.ResponseWriter, r *http.Request) {
		waitCancel(r)
	})
	if code != 1 || len(w.prompts) != 2 || w.prompts[1] != wrapupText {
		t.Fatalf("exit code %d, prompts %q; log:\n%s", code, w.prompts, logs)
	}
	if d := time.Since(start); d > 6*time.Second {
		t.Errorf("took %s", d)
	}
	if !strings.Contains(lastLine(logs), "worker timeout (1s) exceeded; work item wi_1 was NOT handed in") {
		t.Errorf("last line %q", lastLine(logs))
	}
	requireRecord(t, logs)
}

func TestWorkerWrapupOff(t *testing.T) {
	work, bare := gitWorkspace(t)
	writeFile(t, work, "a.txt", "changed\n")
	w, code, _, logs := runItemWorker(t, map[string]string{"ADJUTANT_WORKER_TIMEOUT": "1s", "ADJUTANT_WORKSPACE": work}, func(_ int, _ func(string), _ http.ResponseWriter, r *http.Request) {
		waitCancel(r)
	})
	if code != 1 || len(w.prompts) != 1 || strings.Contains(logs, "wip ") {
		t.Fatalf("exit code %d, prompts %q; log:\n%s", code, w.prompts, logs)
	}
	if out := gitRun(t, bare, "branch", "--list", "wip/*"); out != "" {
		t.Errorf("pushed: %s", out)
	}
}

func TestWorkerSavesWorkAtTheLimit(t *testing.T) {
	work, bare := gitWorkspace(t)
	writeFile(t, work, "a.txt", "changed\n")
	writeFile(t, work, "debug.log", "ignored\n")
	_, code, _, logs := runItemWorker(t, map[string]string{"ADJUTANT_WORKER_TIMEOUT": "1s", "ADJUTANT_WORKER_WRAPUP": "300ms", "ADJUTANT_WORKSPACE": work}, func(_ int, _ func(string), _ http.ResponseWriter, r *http.Request) {
		waitCancel(r)
	})
	if code != 1 {
		t.Fatalf("exit code %d; log:\n%s", code, logs)
	}
	commit := gitRun(t, bare, "rev-parse", "--short=12", "wip/wi_1")
	record := logs[strings.Index(logs, "worker record: start"):]
	if !strings.Contains(record, "wip pushed: branch wip/wi_1, commit "+commit) {
		t.Fatalf("record:\n%s", record)
	}
	if got := gitRun(t, bare, "log", "-1", "--format=%s", "wip/wi_1"); got != "wip(wi_1): auto-save before worker timeout" {
		t.Errorf("commit message %q", got)
	}
	if files := gitRun(t, bare, "ls-tree", "--name-only", "wip/wi_1"); strings.Contains(files, "debug.log") {
		t.Errorf("an ignored file was committed: %s", files)
	}
	if gitRun(t, bare, "rev-parse", "feat/widget") != gitRun(t, bare, "rev-parse", "master") {
		t.Error("the item's branch was changed")
	}
}

func TestWorkerCleanWorkspaceSavesNothing(t *testing.T) {
	work, bare := gitWorkspace(t)
	_, _, _, logs := runItemWorker(t, map[string]string{"ADJUTANT_WORKER_TIMEOUT": "1s", "ADJUTANT_WORKER_WRAPUP": "300ms", "ADJUTANT_WORKSPACE": work}, func(_ int, _ func(string), _ http.ResponseWriter, r *http.Request) {
		waitCancel(r)
	})
	if strings.Contains(logs, "wip ") {
		t.Fatalf("log:\n%s", logs)
	}
	if out := gitRun(t, bare, "branch", "--list", "wip/*"); out != "" {
		t.Errorf("pushed: %s", out)
	}
}

func TestWorkerDoesNotPushSecrets(t *testing.T) {
	work, bare := gitWorkspace(t)
	writeFile(t, work, "config.env", "API_KEY=abcdef123456\n")
	_, _, _, logs := runItemWorker(t, map[string]string{"ADJUTANT_WORKER_TIMEOUT": "1s", "ADJUTANT_WORKER_WRAPUP": "300ms", "ADJUTANT_WORKSPACE": work}, func(_ int, _ func(string), _ http.ResponseWriter, r *http.Request) {
		waitCancel(r)
	})
	if !strings.Contains(logs, "wip not pushed: the changes look like they contain a secret") {
		t.Fatalf("log:\n%s", logs)
	}
	if out := gitRun(t, bare, "branch", "--list", "wip/*"); out != "" {
		t.Errorf("pushed: %s", out)
	}
}

// gitWorkspace returns a clone on the branch feat/widget, and its remote.
func gitWorkspace(t *testing.T) (work, bare string) {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	root := t.TempDir()
	bare = filepath.Join(root, "remote.git")
	work = filepath.Join(root, "work")
	gitRun(t, root, "init", "-q", "--bare", "-b", "master", bare)
	gitRun(t, root, "clone", "-q", bare, work)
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
