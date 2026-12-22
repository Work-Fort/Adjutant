// SPDX-License-Identifier: Apache-2.0

package main

import (
	"net/http"
	"os"
	"strings"
	"syscall"
	"testing"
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
