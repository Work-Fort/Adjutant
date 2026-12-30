// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/llm"
	"github.com/Work-Fort/Adjutant/native/internal/privdrop"
)

// The hook runs as the tool user: after the drop it gets that user's state
// directory, not the runner's private one.
func TestPromptDoneStateDir(t *testing.T) {
	saved := toolStateDir
	t.Cleanup(func() { toolStateDir = saved })
	dir := t.TempDir()
	dump, hookPath := filepath.Join(dir, "env.txt"), filepath.Join(dir, "hook.sh")
	if err := os.WriteFile(hookPath, []byte(fmt.Sprintf("#!/bin/sh\nenv > %q\n", dump)), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{StateDir: "/var/lib/adjutant/state", Workspace: dir, PromptDoneHook: hookPath, PromptDoneTimeout: 5 * time.Second}
	for tool, want := range map[string]string{"": cfg.StateDir, "/state": "/state"} {
		toolStateDir = tool
		if res := runPromptDone(t.Context(), cfg, "a", promptDoneAgent{Slug: "a"}, "m", "", llm.Usage{}, time.Second, nil); !res.Ran || res.Err != nil {
			t.Fatalf("hook: %+v", res)
		}
		if got := readHookEnv(t, dump)["ADJUTANT_STATE_DIR"]; got != want {
			t.Errorf("tool state %q: ADJUTANT_STATE_DIR = %q, want %q", tool, got, want)
		}
	}
}

func TestToolStateDirFrom(t *testing.T) {
	for old, want := range map[string]string{
		"/state": "/state", "/data/state/": "/data/state", privdrop.Home: "/state",
		privdrop.Home + "/state": "/state", privdrop.Home + "-other": privdrop.Home + "-other",
	} {
		if got := toolStateDirFrom(old); got != want {
			t.Errorf("%s: %s, want %s", old, got, want)
		}
	}
}

// Only after a drop does the log go through the helper, whose binary is selfExe.
func TestNewUsageLogHelper(t *testing.T) {
	savedIso, savedExe, savedState := isolation, selfExe, toolStateDir
	t.Cleanup(func() { isolation, selfExe, toolStateDir = savedIso, savedExe, savedState })
	toolStateDir, selfExe = t.TempDir(), "/nonexistent"
	for _, dropped := range []bool{false, true} {
		isolation = privdrop.Result{Dropped: dropped}
		failed := false
		newUsageLog(config.Config{StateDir: "/unused"}, "m", func(string, ...any) { failed = true }).Append(llm.ChatResponse{})
		if failed != dropped {
			t.Errorf("dropped %v: failed %v", dropped, failed)
		}
	}
	if files, _ := filepath.Glob(filepath.Join(toolStateDir, "usage", "*.jsonl")); len(files) != 1 {
		t.Errorf("log files %v", files)
	}
}
