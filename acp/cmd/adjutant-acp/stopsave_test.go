// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A stop before the hand-in pushes the unpushed commits and the changed files
// to wip/<item>, without another prompt.
func TestWorkerSavesWorkOnStop(t *testing.T) {
	h := newWorkerHarness(t, "sigterm", nil)
	work, bare := gitWorkspace(t, h)
	writeFile(t, work, "a.txt", "committed\n")
	gitRun(t, work, "commit", "-q", "-am", "work in progress")
	writeFile(t, work, "b.txt", "dirty\n")
	code, prompts, logs := runWorkerE2E(t, h)
	if code != 0 || len(prompts) != 1 {
		t.Fatalf("exit code %d after %d prompts; log:\n%s", code, len(prompts), logs)
	}
	commit := gitRun(t, bare, "rev-parse", "--short=12", "wip/wi_e2e")
	record := logs[strings.Index(logs, "worker record: start"):]
	if !strings.Contains(record, "wip pushed: branch wip/wi_e2e, commit "+commit) {
		t.Fatalf("record:\n%s", record)
	}
	if got := gitRun(t, bare, "log", "-2", "--format=%s", "wip/wi_e2e"); got != "wip(wi_e2e): auto-save after worker stop signal\nwork in progress" {
		t.Errorf("pushed commits %q", got)
	}
	lines := strings.Split(strings.TrimSpace(logs), "\n")
	if !strings.Contains(lines[len(lines)-1], "stopped by a shutdown signal") {
		t.Errorf("last line %q", lines[len(lines)-1])
	}
	if gitRun(t, bare, "rev-parse", "feat/widget") != gitRun(t, bare, "rev-parse", "master") {
		t.Error("the item's branch was changed")
	}
}

// A stop after the hand-in saves nothing.
func TestWorkerStopAfterHandInSavesNothing(t *testing.T) {
	h := newWorkerHarness(t, "handinsigterm", nil)
	work, bare := gitWorkspace(t, h)
	writeFile(t, work, "b.txt", "dirty\n")
	code, _, logs := runWorkerE2E(t, h)
	if code != 0 || strings.Contains(logs, "wip ") || !strings.Contains(logs, "stopped after the hand-in; the runner saves nothing") {
		t.Fatalf("exit code %d; log:\n%s", code, logs)
	}
	if out := gitRun(t, bare, "branch", "--list", "wip/*"); out != "" {
		t.Errorf("pushed: %s", out)
	}
}

// Without git (a NoGit template) a stop saves nothing.
func TestWorkerStopWithoutGitSavesNothing(t *testing.T) {
	h := newWorkerHarness(t, "sigterm", writerEnv(nil))
	work, bare := gitWorkspace(t, h)
	writeFile(t, work, "b.txt", "dirty\n")
	code, _, logs := runWorkerE2E(t, h)
	if code != 0 || strings.Contains(logs, "wip ") || strings.Contains(logs, "saving the work") {
		t.Fatalf("exit code %d; log:\n%s", code, logs)
	}
	if out := gitRun(t, bare, "branch", "--list", "wip/*"); out != "" {
		t.Errorf("pushed: %s", out)
	}
}

// A stop with nothing unpushed saves nothing, and ADJUTANT_STOP_SAVE_TIMEOUT=0
// turns the save off.
func TestWorkerStopCleanOrOff(t *testing.T) {
	for name, env := range map[string]map[string]string{
		"clean": nil,
		"off":   {"ADJUTANT_STOP_SAVE_TIMEOUT": "0"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newWorkerHarness(t, "sigterm", env)
			work, bare := gitWorkspace(t, h)
			if env != nil {
				writeFile(t, work, "b.txt", "dirty\n")
			}
			code, _, logs := runWorkerE2E(t, h)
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
	h := newWorkerHarness(t, "sigterm", map[string]string{"ADJUTANT_STOP_SAVE_TIMEOUT": "2s"})
	work, bare := gitWorkspace(t, h)
	writeFile(t, work, "b.txt", "dirty\n")
	// A push that never ends.
	if err := os.WriteFile(filepath.Join(work, ".git", "hooks", "pre-push"), []byte("#!/bin/sh\nsleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	code, _, logs := runWorkerE2E(t, h)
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
	if r.WorkItemID != "wi_e2e" || r.Branch != "wip/wi_e2e" {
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
		mode := "sigterm"
		if handIn {
			mode = "handinsigterm"
		}
		e := map[string]string{"ADJUTANT_CHECKPOINT_RECEIPT_FILE": receipt}
		maps.Copy(e, env)
		h := newWorkerHarness(t, mode, e)
		work, bare = gitWorkspace(t, h)
		setup(work, bare)
		started := time.Now()
		code, prompts, logs := runWorkerE2E(t, h)
		if code != 0 || len(prompts) != 1 { // there is no quota for a second one
			t.Fatalf("exit code %d after %d prompts; log:\n%s", code, len(prompts), logs)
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
		if tip := gitRun(t, bare, "rev-parse", "refs/heads/wip/wi_e2e"); r.Status != "pushed" || len(r.CommitSHA) != 40 || r.CommitSHA != tip || r.Reason != "" {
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
		}, "git push to origin wip/wi_e2e failed: "},
		"broken remote": {nil, func(t *testing.T, work, _ string) {
			gitRun(t, work, "remote", "set-url", "origin", filepath.Join(work, "missing.git"))
		}, "git push to origin wip/wi_e2e failed: "},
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
