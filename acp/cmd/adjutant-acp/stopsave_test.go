// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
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
