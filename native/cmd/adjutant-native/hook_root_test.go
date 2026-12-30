// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/llm"
	"github.com/Work-Fort/Adjutant/native/internal/privdrop"
	"github.com/Work-Fort/Adjutant/native/internal/spawn"
	"github.com/Work-Fort/Adjutant/native/internal/usagelog"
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
cat "$ADJUTANT_STATE_DIR"/usage/*.jsonl > "$out/usage"
cat "$ADJUTANT_STATE_DIR"/limits/*.jsonl > "$out/limits"
if ls /var/lib/adjutant/state > /dev/null 2>&1; then echo open; else echo denied; fi > "$out/runner-state"
`

// TestRootPromptDoneHookState drops to 999:999 for real with a state directory
// that only the tool user can enter: the
// usage and limit logs are written there as the tool user, and the prompt_done
// hook gets that directory, can work in it and read both logs, and still cannot
// enter the runner's own. It changes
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

	// The helper itself does not run as root.
	cmd = exec.Command(os.Args[0], usagelog.AppendArg, state, usagelog.Dir, "2027-01.jsonl")
	cmd.Env = append(os.Environ(), runMainEnv+"=adjutant-native")
	cmd.Stdin = strings.NewReader("{}\n")
	if out, _ := cmd.CombinedOutput(); cmd.ProcessState.ExitCode() != 2 {
		t.Errorf("helper as root: exit %d\n%s", cmd.ProcessState.ExitCode(), out)
	}
}

func rootHookChild(t *testing.T, dir string) {
	state := filepath.Join(dir, "state")
	t.Setenv("ADJUTANT_STATE_DIR", state)
	t.Setenv("ADJUTANT_OPENAI_BASE_URL", "http://127.0.0.1:1")
	t.Setenv("ADJUTANT_OPENAI_MODEL", "m")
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
	usage := newUsageLog(cfg, "m", t.Errorf)
	usage.Append(llm.ChatResponse{ID: "r1", Usage: llm.Usage{Reported: true, PromptTokens: 4, CompletionTokens: 1}})
	usage.Append(llm.ChatResponse{PlanLimit: &llm.PlanLimit{ErrorCode: "limit"}})
	res := runPromptDone(t.Context(), cfg, "a", promptDoneAgent{Slug: "a"}, "m", "", llm.Usage{}, time.Second, nil)
	if !res.Ran || res.Err != nil {
		t.Fatalf("hook: %+v", res)
	}
	tool := func(script string) string {
		t.Helper()
		out, err := spawn.Tool(t.Context(), "/", spawn.ToolEnv(), "/bin/sh", "-c", script).CombinedOutput()
		if err != nil {
			t.Errorf("%s: %s, %v", script, out, err)
		}
		return strings.TrimSpace(string(out))
	}
	for file, want := range map[string]string{
		"uid": "1000", "state-dir": state, "runner-state": "denied",
	} {
		if got := tool("cat " + filepath.Join(state, "allot", file)); got != want {
			t.Errorf("%s = %q, want %q", file, got, want)
		}
	}
	if got := tool("stat -c '%u:%g %a' " + filepath.Join(state, "allot")); got != "1000:1000 700" {
		t.Errorf("allot folder: %s", got)
	}
	for sub, want := range map[string]string{usagelog.Dir: `"response_id":"r1"`, usagelog.LimitsDir: `"error_code":"limit"`} {
		if got := tool("cat " + filepath.Join(state, "allot", sub)); strings.Count(got, "\n") != 0 || !strings.Contains(got, want) {
			t.Errorf("the hook read %s: %q, want one line with %s", sub, got, want)
		}
		if got := tool("stat -c '%u:%g %a' " + filepath.Join(state, sub) + " " + filepath.Join(state, sub, "*.jsonl")); got != "1000:1000 700\n1000:1000 600" {
			t.Errorf("%s: %s", sub, got)
		}
		if _, err := os.Lstat(filepath.Join(cfg.StateDir, sub)); !os.IsNotExist(err) {
			t.Errorf("%s in the runner's state: %v", sub, err)
		}
	}
}
