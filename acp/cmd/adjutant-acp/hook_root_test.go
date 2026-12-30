// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/config"
	"github.com/Work-Fort/Adjutant/acp/internal/privdrop"
	"github.com/Work-Fort/Adjutant/acp/internal/spawn"
)

const rootHookChildEnv = "ADJUTANT_ROOT_HOOK_CHILD"

// rootHook is a prompt_done hook that works like allot-push: a private folder
// in ADJUTANT_STATE_DIR, and the usage files there.
const rootHook = `#!/bin/sh
set -eu
umask 077
out="$ADJUTANT_STATE_DIR/allot"
mkdir "$out"
id -u > "$out/uid"
echo "$ADJUTANT_STATE_DIR" > "$out/state-dir"
cat "$ADJUTANT_STATE_DIR/claude/usage.jsonl" > "$out/provider"
if ls /var/lib/adjutant/state > /dev/null 2>&1; then echo open; else echo denied; fi > "$out/runner-state"
`

// TestRootPromptDoneHookState drops to 999:999 for real with a state directory
// that only the tool user can enter: the
// prompt_done hook gets that directory, can work in it and read the provider
// state there, and still cannot enter the runner's own. It changes
// /var/lib/adjutant, so it runs only as root with ADJUTANT_ROOT_TEST=1, on a
// disposable machine.
func TestRootPromptDoneHookState(t *testing.T) {
	if dir := os.Getenv(rootHookChildEnv); dir != "" {
		rootHookChild(t, dir)
		return
	}
	if os.Geteuid() != 0 || os.Getenv("ADJUTANT_ROOT_TEST") != "1" {
		t.Skip("needs root and ADJUTANT_ROOT_TEST=1 on a disposable machine")
	}
	dir, err := os.MkdirTemp("/tmp", "adjutant-root-hook-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "hook"), []byte(rootHook), 0o755); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(dir, "state")
	if err := os.Mkdir(state, 0o700); err != nil {
		t.Fatal(err)
	}
	claude := filepath.Join(state, "claude")
	if err := os.Mkdir(claude, 0o700); err != nil {
		t.Fatal(err)
	}
	usage := filepath.Join(claude, "usage.jsonl")
	if err := os.WriteFile(usage, []byte("provider usage\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{claude, usage} {
		if err := os.Chown(p, spawn.ToolUID, spawn.ToolGID); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chown(state, spawn.ToolUID, spawn.ToolGID); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestRootPromptDoneHookState$", "-test.v")
	cmd.Env = append(os.Environ(), rootHookChildEnv+"="+dir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("child: %v\n%s", err, out)
	}
	t.Logf("%s", out)
}

func rootHookChild(t *testing.T, dir string) {
	state := filepath.Join(dir, "state")
	t.Setenv("ADJUTANT_STATE_DIR", state)
	t.Setenv("ADJUTANT_ACP_MODE", config.HarnessClaude)
	setupIsolation()
	if !isolation.Dropped || isolation.Err != nil || os.Geteuid() != privdrop.RunnerUID {
		t.Fatalf("not dropped: %+v, uid %d", isolation, os.Geteuid())
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if runnerState := filepath.Join(privdrop.Home, "state"); cfg.StateDir != runnerState || agentStateDir(cfg) != state {
		t.Fatalf("runner state %s, tool state %s", cfg.StateDir, agentStateDir(cfg))
	}
	if _, err := os.ReadDir(state); !os.IsPermission(err) {
		t.Errorf("the runner itself can read the tool user's state: %v", err)
	}
	cfg.PromptDoneHook, cfg.PromptDoneTimeout, cfg.Workspace = filepath.Join(dir, "hook"), 10*time.Second, "/"
	res := runPromptDone(t.Context(), cfg, "a", promptDoneAgent{Slug: "a"}, time.Second, "ok")
	if !res.Ran || res.Err != nil {
		t.Fatalf("hook: %+v", res)
	}
	tool := func(script string) string {
		t.Helper()
		out, err := spawn.Tool(t.Context(), "/bin/sh", []string{"-c", script}, spawn.Options{Dir: "/"}).CombinedOutput()
		if err != nil {
			t.Errorf("%s: %s, %v", script, out, err)
		}
		return strings.TrimSpace(string(out))
	}
	for file, want := range map[string]string{
		"uid": "1000", "state-dir": state, "runner-state": "denied",
		"provider": "provider usage",
	} {
		if got := tool("cat " + filepath.Join(state, "allot", file)); got != want {
			t.Errorf("%s = %q, want %q", file, got, want)
		}
	}
	if got := tool("stat -c '%u:%g %a' " + filepath.Join(state, "allot")); got != "1000:1000 700" {
		t.Errorf("allot folder: %s", got)
	}
}
