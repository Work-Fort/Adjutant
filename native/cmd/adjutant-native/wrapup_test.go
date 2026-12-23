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

	"github.com/Work-Fort/Adjutant/native/internal/wrapup"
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

// The warning comes before the next model call of a long turn, once.
func TestWorkerWarnsBeforeNextModelCall(t *testing.T) {
	limits := fakeWorkerLimits(t)
	w, code, _, logs := runItemWorker(t, map[string]string{"ADJUTANT_WORKER_TIMEOUT": "6s"}, func(n int, setStep func(string), rw http.ResponseWriter, _ *http.Request) {
		switch n {
		case 1:
			limits.warn()
			toolCall(rw)
		case 2:
			setStep("stp_df_local_review")
		}
	})
	if code != 0 || len(w.prompts) != 2 {
		t.Fatalf("exit code %d after %d requests; log:\n%s", code, len(w.prompts), logs)
	}
	if !strings.HasPrefix(w.prompts[1], warningText+" Finish by ") {
		t.Fatalf("second request ends with %q", w.prompts[1])
	}
	if !strings.Contains(logs, "80% of the worker timeout (6s) passed; warning the agent") {
		t.Errorf("log:\n%s", logs)
	}
}

// A prompt after the warning time carries the warning, once.
func TestWorkerWarningWithReminder(t *testing.T) {
	limits := fakeWorkerLimits(t)
	w, _, _, logs := runItemWorker(t, map[string]string{"ADJUTANT_WORKER_TIMEOUT": "6s"}, func(n int, _ func(string), _ http.ResponseWriter, r *http.Request) {
		if n == 1 {
			limits.warn()
		} else {
			limits.end()
			waitCancel(r)
		}
	})
	if len(w.prompts) != 2 || !strings.Contains(w.prompts[1], "reminder 1 of 5") || !strings.Contains(w.prompts[1], warningText+" Finish by ") {
		t.Fatalf("prompts %q; log:\n%s", w.prompts, logs)
	}
}

func TestWorkerWrapupTurnIsBounded(t *testing.T) {
	start := time.Now()
	limits := fakeWorkerLimits(t)
	w, code, _, logs := runItemWorker(t, map[string]string{"ADJUTANT_WORKER_TIMEOUT": "1s", "ADJUTANT_WORKER_WRAPUP": "2s"}, func(n int, _ func(string), _ http.ResponseWriter, r *http.Request) {
		if n == 1 {
			limits.end()
		}
		waitCancel(r)
	})
	if code != 1 || len(w.prompts) != 2 || w.prompts[1] != wrapupText {
		t.Fatalf("exit code %d, prompts %q; log:\n%s", code, w.prompts, logs)
	}
	if d := time.Since(start); d > 15*time.Second { // waitCancel gives up after 20s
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
	if code != 1 || len(w.prompts) != 1 || strings.Contains(logs, "wip ") || !strings.Contains(logs, wrapup.SaveOff) {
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
	if strings.Contains(logs, "wip ") || !strings.Contains(logs, wrapup.NothingToSave) {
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

func TestWorkerTurnLimitWarningResetsAndLastCallCanFinish(t *testing.T) {
	w, code, _, logs := runItemWorker(t, map[string]string{"ADJUTANT_MAX_TURNS": "6", "ADJUTANT_WORKER_WRAPUP": "2s"}, func(n int, setStep func(string), rw http.ResponseWriter, _ *http.Request) {
		if n%6 != 0 {
			toolCall(rw)
		} else if n == 12 {
			setStep("stp_df_local_review")
		}
	})
	if code != 0 || len(w.prompts) != 12 {
		t.Fatalf("code %d: %s", code, logs)
	}
	for i, p := range w.prompts {
		if strings.Contains(p, "Model calls remaining in this burst: 2") != (i%6 == 4) {
			t.Errorf("call %d: %q", i+1, p)
		}
	}
}

func TestWorkerTurnLimitSavesAfterFailedWrapup(t *testing.T) {
	work, bare := gitWorkspace(t)
	writeFile(t, work, "a.txt", "changed\n")
	w, code, _, logs := runItemWorker(t, map[string]string{"ADJUTANT_MAX_TURNS": "1", "ADJUTANT_WORKER_WRAPUP": "2s", "ADJUTANT_WORKSPACE": work}, func(_ int, _ func(string), rw http.ResponseWriter, _ *http.Request) { toolCall(rw) })
	if code != 1 || len(w.prompts) != 2 || !strings.Contains(w.prompts[0], "Model calls remaining in this burst: 1") || !strings.HasPrefix(w.prompts[1], "Turn limit reached.") || !strings.Contains(w.prompts[1], "Do not hand in.") {
		t.Fatalf("code %d prompts %q: %s", code, w.prompts, logs)
	}
	_, record, _ := strings.Cut(logs, "worker record: start")
	record, _, _ = strings.Cut(record, "worker record: end")
	if !strings.Contains(record, "worker turn limit (1) exceeded") || strings.Count(record, "wip pushed: branch wip/wi_1") != 1 || !strings.Contains(lastLine(logs), "worker turn limit (1) exceeded; work item wi_1 was NOT handed in") {
		t.Fatal(logs)
	}
	if got := gitRun(t, bare, "show", "wip/wi_1:a.txt"); got != "changed" {
		t.Fatal(got)
	}
}

func TestWorkerTurnLimitWithoutSave(t *testing.T) {
	for _, tc := range []string{"disabled", "no git"} {
		t.Run(tc, func(t *testing.T) {
			work, bare := gitWorkspace(t)
			writeFile(t, work, "a.txt", "changed\n")
			env := map[string]string{}
			want := 2
			if tc == "no git" {
				env = writerEnv(atStep("stp_tw_in_progress"))
				env["ADJUTANT_WORKER_WRAPUP"] = "2s"
				want++
			}
			env["ADJUTANT_MAX_TURNS"], env["ADJUTANT_WORKSPACE"] = "2", work
			w, code, _, logs := runItemWorker(t, env, func(n int, _ func(string), rw http.ResponseWriter, _ *http.Request) {
				if n <= 2 {
					toolCall(rw)
				}
			})
			if code != 1 || len(w.prompts) != want || strings.Contains(logs, "wip ") || gitRun(t, bare, "branch", "--list", "wip/*") != "" {
				t.Fatalf("code %d: %s", code, logs)
			}
			if tc == "no git" && (!strings.Contains(w.prompts[1], "Save your progress") || !strings.Contains(w.prompts[2], "Deliver what you have") || strings.Contains(strings.Join(w.prompts[1:], " "), "push")) {
				t.Fatal(w.prompts)
			}
		})
	}
}

func TestWorkerTurnLimitConcurrentTimeout(t *testing.T) {
	limits := fakeWorkerLimits(t)
	w, code, _, logs := runItemWorker(t, map[string]string{"ADJUTANT_MAX_TURNS": "1", "ADJUTANT_WORKER_WRAPUP": "2s"}, func(n int, _ func(string), rw http.ResponseWriter, _ *http.Request) {
		if n == 1 {
			limits.end()
			toolCall(rw)
		}
	})
	if code != 1 || len(w.prompts) != 2 || w.prompts[1] != wrapupText || !strings.Contains(lastLine(logs), "worker timeout") {
		t.Fatalf("code %d: %s", code, logs)
	}
}

func TestWorkerTurnLimitHandInOnLastToolWins(t *testing.T) {
	w, code, _, logs := runItemWorker(t, map[string]string{"ADJUTANT_MAX_TURNS": "1", "ADJUTANT_WORKER_WRAPUP": "2s"}, func(_ int, setStep func(string), rw http.ResponseWriter, _ *http.Request) {
		setStep("stp_df_local_review")
		toolCall(rw)
	})
	if code != 0 || len(w.prompts) != 1 || !strings.Contains(lastLine(logs), handedIn) {
		t.Fatalf("code %d: %s", code, logs)
	}
}
