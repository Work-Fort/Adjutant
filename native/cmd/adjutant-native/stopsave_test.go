// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// stopMidTurn sends SIGTERM during the given turn, after before, and waits like
// a model that does not answer.
func stopMidTurn(turn int, before func(setStep func(string))) onTurnFunc {
	return func(n int, setStep func(string), _ http.ResponseWriter, r *http.Request) {
		if n == turn {
			if before != nil {
				before(setStep)
			}
			_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
		}
		waitCancel(r)
	}
}

// A stop before the hand-in pushes the unpushed commits and the changed files
// to wip/<item>, without another model call.
func TestWorkerSavesWorkOnStop(t *testing.T) {
	work, bare := gitWorkspace(t)
	writeFile(t, work, "a.txt", "committed\n")
	gitRun(t, work, "commit", "-q", "-am", "work in progress")
	writeFile(t, work, "b.txt", "dirty\n")
	w, code, _, logs := runItemWorker(t, map[string]string{"ADJUTANT_WORKSPACE": work}, stopMidTurn(1, nil))
	if code != 0 || len(w.prompts) != 1 {
		t.Fatalf("exit code %d after %d requests; log:\n%s", code, len(w.prompts), logs)
	}
	commit := gitRun(t, bare, "rev-parse", "--short=12", "wip/wi_1")
	record := logs[strings.Index(logs, "worker record: start"):]
	if !strings.Contains(record, "wip pushed: branch wip/wi_1, commit "+commit) {
		t.Fatalf("record:\n%s", record)
	}
	if got := gitRun(t, bare, "log", "-2", "--format=%s", "wip/wi_1"); got != "wip(wi_1): auto-save after worker stop signal\nwork in progress" {
		t.Errorf("pushed commits %q", got)
	}
	if !strings.Contains(lastLine(logs), "stopped by a shutdown signal") {
		t.Errorf("last log line %q", lastLine(logs))
	}
	if gitRun(t, bare, "rev-parse", "feat/widget") != gitRun(t, bare, "rev-parse", "master") {
		t.Error("the item's branch was changed")
	}
}

// A stop after the hand-in saves nothing.
func TestWorkerStopAfterHandInSavesNothing(t *testing.T) {
	work, bare := gitWorkspace(t)
	writeFile(t, work, "b.txt", "dirty\n")
	_, code, _, logs := runItemWorker(t, map[string]string{"ADJUTANT_WORKSPACE": work}, stopMidTurn(1, func(setStep func(string)) {
		setStep("stp_df_local_review")
	}))
	if code != 0 || strings.Contains(logs, "wip ") || !strings.Contains(logs, "stopped after the hand-in; the runner saves nothing") {
		t.Fatalf("exit code %d; log:\n%s", code, logs)
	}
	if out := gitRun(t, bare, "branch", "--list", "wip/*"); out != "" {
		t.Errorf("pushed: %s", out)
	}
}

// Without git (a NoGit template) a stop saves nothing.
func TestWorkerStopWithoutGitSavesNothing(t *testing.T) {
	work, bare := gitWorkspace(t)
	writeFile(t, work, "b.txt", "dirty\n")
	env := writerEnv(atStep("stp_tw_in_progress"))
	env["ADJUTANT_WORKSPACE"] = work
	_, code, _, logs := runItemWorker(t, env, stopMidTurn(1, nil))
	if code != 0 || strings.Contains(logs, "wip ") || strings.Contains(logs, "saving the work") {
		t.Fatalf("exit code %d; log:\n%s", code, logs)
	}
	if out := gitRun(t, bare, "branch", "--list", "wip/*"); out != "" {
		t.Errorf("pushed: %s", out)
	}
}

// A stop with nothing unpushed saves nothing; 0 turns the save off.
func TestWorkerStopCleanOrOff(t *testing.T) {
	for name, env := range map[string]map[string]string{
		"clean": nil,
		"off":   {"ADJUTANT_STOP_SAVE_TIMEOUT": "0"},
	} {
		t.Run(name, func(t *testing.T) {
			work, bare := gitWorkspace(t)
			if env != nil {
				writeFile(t, work, "b.txt", "dirty\n")
			}
			e := map[string]string{"ADJUTANT_WORKSPACE": work}
			for k, v := range env {
				e[k] = v
			}
			_, code, _, logs := runItemWorker(t, e, stopMidTurn(1, nil))
			if code != 0 || strings.Contains(logs, "wip ") {
				t.Fatalf("exit code %d; log:\n%s", code, logs)
			}
			if out := gitRun(t, bare, "branch", "--list", "wip/*"); out != "" {
				t.Errorf("pushed: %s", out)
			}
		})
	}
}

// A save cut off at its time limit records the partial result.
func TestWorkerStopSaveIsBounded(t *testing.T) {
	work, bare := gitWorkspace(t)
	writeFile(t, work, "b.txt", "dirty\n")
	// A push that never ends.
	writeFile(t, work, ".git/hooks/pre-push", "#!/bin/sh\nsleep 30\n")
	if err := os.Chmod(work+"/.git/hooks/pre-push", 0o755); err != nil {
		t.Fatal(err)
	}
	_, code, _, logs := runItemWorker(t, map[string]string{"ADJUTANT_WORKSPACE": work, "ADJUTANT_STOP_SAVE_TIMEOUT": "2s"}, stopMidTurn(1, nil))
	if code != 0 {
		t.Fatalf("exit code %d; log:\n%s", code, logs)
	}
	head := gitRun(t, work, "rev-parse", "--short=12", "HEAD")
	record := logs[strings.Index(logs, "worker record: start"):]
	if !strings.Contains(record, "wip not pushed: git took longer than ") || !strings.Contains(record, "(committed in the workspace as "+head+")") {
		t.Fatalf("record:\n%s", record)
	}
	if out := gitRun(t, bare, "branch", "--list", "wip/*"); out != "" {
		t.Errorf("pushed: %s", out)
	}
}

// readReceipt returns the checkpoint receipt, which must be whole.
func readReceipt(t *testing.T, path string) checkpointReceipt {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var r checkpointReceipt
	if err := json.Unmarshal(data, &r); err != nil {
		t.Fatalf("%v: %s", err, data)
	}
	if at, err := time.Parse(time.RFC3339, r.SavedAt); err != nil || !strings.HasSuffix(r.SavedAt, "Z") || time.Since(at) > time.Minute {
		t.Errorf("saved_at %q", r.SavedAt)
	}
	if r.WorkItemID != "wi_1" || r.Branch != "wip/wi_1" {
		t.Errorf("receipt %s", data)
	}
	return r
}

// A worker stopped in the middle of a turn saves its work without the model
// and leaves a receipt that claims a push only if the remote has the commit.
func TestPreemptionCheckpoint(t *testing.T) {
	// stop runs a worker that is stopped in its only model call.
	stop := func(t *testing.T, handIn bool, env map[string]string, setup func(work, bare string)) (work, bare, receipt string) {
		t.Helper()
		receipt = filepath.Join(t.TempDir(), "run", "receipt.json")
		work, bare = gitWorkspace(t)
		setup(work, bare)
		e := map[string]string{"ADJUTANT_WORKSPACE": work, "ADJUTANT_CHECKPOINT_RECEIPT_FILE": receipt}
		maps.Copy(e, env)
		var before func(func(string))
		if handIn {
			before = func(setStep func(string)) { setStep("stp_df_local_review") }
		}
		first := stopMidTurn(1, before)
		started := time.Now()
		w, code, _, logs := runItemWorker(t, e, func(n int, setStep func(string), rw http.ResponseWriter, r *http.Request) {
			if n > 1 { // the quota is used up
				t.Errorf("model call %d after the stop", n)
				rw.WriteHeader(http.StatusTooManyRequests)
				return
			}
			first(n, setStep, rw, r)
		})
		if code != 0 || len(w.prompts) != 1 {
			t.Fatalf("exit code %d after %d model calls; log:\n%s", code, len(w.prompts), logs)
		}
		if took := time.Since(started); took > 45*time.Second {
			t.Errorf("the stop took %s", took)
		}
		return work, bare, receipt
	}
	hook := func(t *testing.T, path, script string) {
		t.Helper()
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("pushed", func(t *testing.T) {
		work, bare, receipt := stop(t, false, nil, func(work, _ string) {
			writeFile(t, work, "a.txt", "changed\n")
			writeFile(t, work, "b.txt", "new\n")
		})
		r := readReceipt(t, receipt)
		if tip := gitRun(t, bare, "rev-parse", "refs/heads/wip/wi_1"); r.Status != "pushed" || len(r.CommitSHA) != 40 || r.CommitSHA != tip || r.Reason != "" {
			t.Fatalf("receipt %+v, remote has %s", r, tip)
		}
		if got := gitRun(t, bare, "show", r.CommitSHA+":a.txt") + " " + gitRun(t, bare, "show", r.CommitSHA+":b.txt"); got != "changed new" {
			t.Errorf("pushed %q", got)
		}
		if got := gitRun(t, work, "status", "--porcelain"); got != "" {
			t.Errorf("left in the workspace: %s", got)
		}
	})

	for name, tc := range map[string]struct {
		env    map[string]string
		setup  func(t *testing.T, work, bare string)
		reason string
	}{
		"rejected push": {nil, func(t *testing.T, _, bare string) {
			hook(t, filepath.Join(bare, "hooks", "pre-receive"), "exit 1")
		}, "git push to origin wip/wi_1 failed: "},
		"broken remote": {nil, func(t *testing.T, work, _ string) {
			gitRun(t, work, "remote", "set-url", "origin", filepath.Join(work, "missing.git"))
		}, "git push to origin wip/wi_1 failed: "},
		"timeout": {map[string]string{"ADJUTANT_STOP_SAVE_TIMEOUT": "2s"}, func(t *testing.T, work, _ string) {
			hook(t, filepath.Join(work, ".git", "hooks", "pre-push"), "sleep 30")
		}, "git took longer than "},
		"secret": {nil, func(t *testing.T, work, _ string) {
			writeFile(t, work, "config.env", "API_KEY=abcdef123456\n")
		}, "contain a secret"},
	} {
		t.Run(name, func(t *testing.T) {
			_, bare, receipt := stop(t, false, tc.env, func(work, bare string) {
				writeFile(t, work, "b.txt", "dirty\n")
				tc.setup(t, work, bare)
			})
			if r := readReceipt(t, receipt); r.Status != "failed" || r.CommitSHA != "" || !strings.Contains(r.Reason, tc.reason) {
				t.Errorf("receipt %+v", r)
			}
			if out := gitRun(t, bare, "branch", "--list", "wip/*"); out != "" {
				t.Errorf("pushed: %s", out)
			}
		})
	}

	t.Run("clean", func(t *testing.T) {
		_, bare, receipt := stop(t, false, nil, func(string, string) {})
		if r := readReceipt(t, receipt); r.Status != "clean" || r.CommitSHA != "" || r.Reason != "" {
			t.Errorf("receipt %+v", r)
		}
		if out := gitRun(t, bare, "branch", "--list", "wip/*"); out != "" {
			t.Errorf("pushed: %s", out)
		}
	})

	t.Run("handed in", func(t *testing.T) {
		_, bare, receipt := stop(t, true, nil, func(work, _ string) {
			writeFile(t, work, "b.txt", "dirty\n")
		})
		if _, err := os.Stat(receipt); !os.IsNotExist(err) {
			t.Errorf("a receipt was written (%v)", err)
		}
		if out := gitRun(t, bare, "branch", "--list", "wip/*"); out != "" {
			t.Errorf("pushed: %s", out)
		}
	})

	t.Run("handed in keeps an older receipt", func(t *testing.T) {
		older := filepath.Join(t.TempDir(), "receipt.json")
		writeFile(t, filepath.Dir(older), "receipt.json", "older\n")
		stop(t, true, map[string]string{"ADJUTANT_CHECKPOINT_RECEIPT_FILE": older}, func(work, _ string) {
			writeFile(t, work, "b.txt", "dirty\n")
		})
		if got, err := os.ReadFile(older); err != nil || string(got) != "older\n" {
			t.Errorf("receipt %q (%v)", got, err)
		}
	})
}
