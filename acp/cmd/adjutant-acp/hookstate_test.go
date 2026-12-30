// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/config"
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
		if res := runPromptDone(t.Context(), cfg, "a", promptDoneAgent{Slug: "a"}, time.Second, "ok"); !res.Ran || res.Err != nil {
			t.Fatalf("hook: %+v", res)
		}
		if got := readHookEnv(t, dump)["ADJUTANT_STATE_DIR"]; got != want {
			t.Errorf("tool state %q: ADJUTANT_STATE_DIR = %q, want %q", tool, got, want)
		}
	}
}
