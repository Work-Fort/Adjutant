// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/config"
)

// ALLOT_SINGLE_RUN=1 reaches the prompt_done hook only when Flow's proof, the
// run ID and the runner's own check of both transcript folders all hold.
func TestSingleRunHookSignal(t *testing.T) {
	const (
		projects = "state/claude/projects"
		brain    = "state/gemini/antigravity-cli/brain"
	)
	mkdir := func(t *testing.T, path string) {
		t.Helper()
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	write := func(t *testing.T, path string) {
		t.Helper()
		mkdir(t, filepath.Dir(path))
		if err := os.WriteFile(path, []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	link := func(t *testing.T, target, path string) {
		t.Helper()
		mkdir(t, filepath.Dir(path))
		if err := os.Symlink(target, path); err != nil {
			t.Fatal(err)
		}
	}
	file := func(rel string) func(*testing.T, string, map[string]string) {
		return func(t *testing.T, dir string, _ map[string]string) { write(t, filepath.Join(dir, rel)) }
	}
	symlink := func(rel string) func(*testing.T, string, map[string]string) {
		return func(t *testing.T, dir string, _ map[string]string) {
			mkdir(t, filepath.Join(dir, "elsewhere"))
			link(t, filepath.Join(dir, "elsewhere"), filepath.Join(dir, rel))
		}
	}
	// mount makes rel, and what is below it, look like another filesystem.
	mount := func(rel string) func(*testing.T, string, map[string]string) {
		return func(t *testing.T, dir string, _ map[string]string) {
			mkdir(t, filepath.Join(dir, projects))
			mkdir(t, filepath.Join(dir, brain))
			old := deviceOf
			t.Cleanup(func() { deviceOf = old })
			deviceOf = func(path string, info fs.FileInfo) (uint64, error) {
				if within(path, filepath.Join(dir, rel)) {
					return 2, nil
				}
				return 1, nil
			}
		}
	}

	cases := []struct {
		name  string
		setup func(t *testing.T, dir string, env map[string]string)
		want  bool
	}{
		{"missing folders", nil, true},
		{"empty folders", func(t *testing.T, dir string, _ map[string]string) {
			mkdir(t, filepath.Join(dir, projects))
			mkdir(t, filepath.Join(dir, brain))
		}, true},
		{"settings and credentials only", func(t *testing.T, dir string, _ map[string]string) {
			write(t, filepath.Join(dir, "state/claude/settings.json"))
			write(t, filepath.Join(dir, "state/gemini/antigravity-cli/antigravity-oauth-token"))
		}, true},
		{"state drive is a mount", mount("state"), true},

		{"no proof from Flow, empty folders", func(t *testing.T, dir string, env map[string]string) {
			mkdir(t, filepath.Join(dir, projects))
			mkdir(t, filepath.Join(dir, brain))
			delete(env, isolatedTranscriptEnv)
		}, false},
		{"other proof value", func(_ *testing.T, _ string, env map[string]string) { env[isolatedTranscriptEnv] = "true" }, false},
		{"no run ID", func(_ *testing.T, _ string, env map[string]string) { delete(env, "FLOW_WORKER_RUN_ID") }, false},
		{"blank run ID", func(_ *testing.T, _ string, env map[string]string) { env["FLOW_WORKER_RUN_ID"] = " " }, false},
		{"old Claude transcript", file(projects + "/p/old.jsonl"), false},
		{"old agy transcript", file(brain + "/old/transcript.jsonl"), false},
		{"empty old project", func(t *testing.T, dir string, _ map[string]string) { mkdir(t, filepath.Join(dir, projects, "p")) }, false},
		{"projects is a file", file(projects), false},
		{"unreadable folder", func(t *testing.T, dir string, _ map[string]string) {
			if os.Geteuid() == 0 {
				t.Skip("root reads every folder")
			}
			mkdir(t, filepath.Join(dir, projects))
			if err := os.Chmod(filepath.Join(dir, projects), 0); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"symlinked state", symlink("state"), false},
		{"symlinked Claude folder", symlink("state/claude"), false},
		{"symlinked projects", symlink(projects), false},
		{"symlinked Gemini folder", symlink("state/gemini"), false},
		{"symlinked antigravity-cli", symlink("state/gemini/antigravity-cli"), false},
		{"symlinked brain", symlink(brain), false},
		{"dangling symlink", func(t *testing.T, dir string, _ map[string]string) {
			link(t, filepath.Join(dir, "missing"), filepath.Join(dir, projects))
		}, false},
		{"in the shared credentials folder", func(_ *testing.T, dir string, env map[string]string) {
			env["ADJUTANT_CLAUDE_CONFIG_DIR"] = filepath.Join(dir, "auth", "claude")
		}, false},
		{"in the target of a symlinked shared credentials folder", func(t *testing.T, dir string, env map[string]string) {
			mkdir(t, filepath.Join(dir, "real-auth"))
			link(t, filepath.Join(dir, "real-auth"), filepath.Join(dir, "auth"))
			env["ADJUTANT_GEMINI_DIR"] = filepath.Join(dir, "real-auth", "gemini")
		}, false},
		{"relative folder", func(_ *testing.T, _ string, env map[string]string) { env["ADJUTANT_CLAUDE_CONFIG_DIR"] = "claude" }, false},
		{"parent reference", func(_ *testing.T, dir string, env map[string]string) {
			env["ADJUTANT_CLAUDE_CONFIG_DIR"] = dir + "/state/x/../claude"
		}, false},
		{"mounted Claude folder", mount("state/claude"), false},
		{"mounted projects", mount(projects), false},
		{"mounted Gemini folder", mount("state/gemini"), false},
		{"mounted antigravity-cli", mount("state/gemini/antigravity-cli"), false},
		{"mounted brain", mount(brain), false},
		{"mount between the state and Claude folders", func(t *testing.T, dir string, env map[string]string) {
			mount("state/shared")(t, dir, env)
			mkdir(t, filepath.Join(dir, "state/shared/claude"))
			env["ADJUTANT_CLAUDE_CONFIG_DIR"] = filepath.Join(dir, "state/shared/claude")
		}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			env := map[string]string{
				"ADJUTANT_STATE_DIR":      filepath.Join(dir, "state"),
				"ADJUTANT_AUTH_SHARE_DIR": filepath.Join(dir, "auth"),
				"ADJUTANT_WORKSPACE":      dir,
				"FLOW_WORKER_RUN_ID":      "run_1",
				isolatedTranscriptEnv:     "1",
			}
			if tc.setup != nil {
				tc.setup(t, dir, env)
			}
			cfg, err := config.LoadFromEnv(func(k string) string { return env[k] })
			if err != nil {
				t.Fatal(err)
			}
			cfg.SingleRun = singleRun(cfg, func(k string) string { return env[k] }, t.Logf)
			if cfg.SingleRun != tc.want {
				t.Errorf("singleRun = %v, want %v", cfg.SingleRun, tc.want)
			}

			// The hook inherits a spoofed flag and Flow's proof.
			t.Setenv("ALLOT_SINGLE_RUN", "1")
			t.Setenv(isolatedTranscriptEnv, "1")
			dump, hookPath := filepath.Join(dir, "env.txt"), filepath.Join(dir, "hook.sh")
			if err := os.WriteFile(hookPath, []byte("#!/usr/bin/env bash\nenv > '"+dump+"'\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			cfg.PromptDoneHook, cfg.PromptDoneTimeout = hookPath, 5*time.Second
			if res := runPromptDone(context.Background(), cfg, "a", promptDoneAgent{Slug: "a"}, time.Second, "ok"); !res.Ran || res.Err != nil {
				t.Fatalf("unexpected result: %+v", res)
			}
			got := readHookEnv(t, dump)
			if v, ok := got["ALLOT_SINGLE_RUN"]; ok != tc.want || (ok && v != "1") {
				t.Errorf("ALLOT_SINGLE_RUN = %q (set: %v), want set: %v", v, ok, tc.want)
			}
			if v, ok := got[isolatedTranscriptEnv]; ok {
				t.Errorf("%s = %q reached the hook", isolatedTranscriptEnv, v)
			}
		})
	}
}

// The runner checks before the agent writes its first transcript and keeps the
// answer for its later turns; a runner started again on that state says no.
func TestRunnerDecidesSingleRunAtBoot(t *testing.T) {
	h, _, _ := handoffDaemon(t, map[string]string{
		"FLOW_WORKER_RUN_ID":  "run_1",
		isolatedTranscriptEnv: "1",
		"ALLOT_SINGLE_RUN":    "spoofed",
	})
	dir := t.TempDir()
	seen, hook := filepath.Join(dir, "seen"), filepath.Join(dir, "hook")
	script := "#!/usr/bin/env bash\necho \"${ALLOT_SINGLE_RUN-unset} ${FLOW_ISOLATED_TRANSCRIPT_STATE-unset}\" >> '" + seen + "'\n" +
		"mkdir -p \"$ADJUTANT_STATE_DIR/claude/projects/p\"\n" + // as the agent does
		"echo \"$ADJUTANT_HOOK_EVENT $ADJUTANT_TURN_STATUS\" >> '" + h.hookLog + "'\n" // the harness counts turns there
	if err := os.WriteFile(hook, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ADJUTANT_PROMPT_DONE_HOOK", hook)
	run := func() []string {
		t.Helper()
		_ = os.Remove(seen)
		h.start()
		h.work()
		h.work()
		h.sigterm(10 * time.Second)
		return strings.Split(strings.TrimSpace(readFile(t, seen)), "\n")
	}
	for i, want := range []string{"1 unset", "unset unset"} {
		got := run()
		if len(got) < 2 {
			t.Fatalf("start %d: %d turns, want at least 2", i+1, len(got))
		}
		for _, g := range got {
			if g != want {
				t.Errorf("start %d: hook got %q, want %q", i+1, got, want)
				break
			}
		}
	}
}
