// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/acpclient"
	"github.com/Work-Fort/Adjutant/acp/internal/auth"
	"github.com/Work-Fort/Adjutant/acp/internal/config"
)

// TestSyncWorkerCredentialsKeepsLocalRewrite: an agent that rewrites its own
// copy of the shared token (agy refreshes it on every run) keeps it, and no
// change is reported, until the shared token itself changes (#infrastructure#3005).
func TestSyncWorkerCredentialsKeepsLocalRewrite(t *testing.T) {
	cases := []struct {
		name string
		cfg  func(root, shared string) config.Config
		dst  func(root string) string
	}{
		{
			name: "agy",
			cfg: func(root, shared string) config.Config {
				return config.Config{ACPMode: "agy", GeminiDir: filepath.Join(root, "gemini"), GeminiTokenFile: shared}
			},
			dst: func(root string) string {
				return filepath.Join(root, "gemini", "antigravity-cli", "antigravity-oauth-token")
			},
		},
		{
			name: "claude-agent-acp",
			cfg: func(root, shared string) config.Config {
				return config.Config{ACPMode: "claude-agent-acp", ClaudeConfigDir: filepath.Join(root, "claude"), ClaudeCredentialsFile: shared}
			},
			dst: func(root string) string { return filepath.Join(root, "claude", ".credentials.json") },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			shared := filepath.Join(root, "shared", "token")
			if err := os.MkdirAll(filepath.Dir(shared), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(shared, []byte("shared-1"), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, dst := tc.cfg(root, shared), tc.dst(root)
			creds := auth.NewSyncTracker()

			// A missing source must not mark an unrelated login for deletion.
			if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(dst, []byte("own"), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := syncWorkerCredentials(tc.cfg(root, shared+".missing"), creds); err == nil {
				t.Fatal("missing source accepted")
			}
			inactive := cfg
			inactive.ACPMode = config.HarnessCopilot
			dropInactiveCopies(inactive, cfg)
			if got, _ := os.ReadFile(dst); string(got) != "own" {
				t.Fatal("failed sync claimed personal login")
			}

			if changed, err := syncWorkerCredentials(cfg, creds); err != nil || !changed {
				t.Fatalf("first sync: got (%v, %v), want (true, nil)", changed, err)
			}
			// The agent refreshes its own copy.
			if err := os.WriteFile(dst, []byte("locally-refreshed"), 0o600); err != nil {
				t.Fatal(err)
			}
			if changed, err := syncWorkerCredentials(cfg, creds); err != nil || changed {
				t.Fatalf("sync after local rewrite: got (%v, %v), want (false, nil)", changed, err)
			}
			if got, _ := os.ReadFile(dst); string(got) != "locally-refreshed" {
				t.Fatalf("local rewrite was replaced: %q", got)
			}
			// The shared token rotates.
			if err := os.WriteFile(shared, []byte("shared-2"), 0o600); err != nil {
				t.Fatal(err)
			}
			if changed, err := syncWorkerCredentials(cfg, creds); err != nil || !changed {
				t.Fatalf("sync after shared rotation: got (%v, %v), want (true, nil)", changed, err)
			}
			if got, _ := os.ReadFile(dst); string(got) != "shared-2" {
				t.Fatalf("shared rotation not applied: %q", got)
			}
		})
	}
}

// TestSyncWorkerCredentialsForgetsUnsharedProfile: shared -> own sign-in ->
// shared copies the shared token again.
func TestSyncWorkerCredentialsForgetsUnsharedProfile(t *testing.T) {
	root := t.TempDir()
	shared := filepath.Join(root, "shared", "token")
	if err := os.MkdirAll(filepath.Dir(shared), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(shared, []byte("shared-1"), 0o600); err != nil {
		t.Fatal(err)
	}
	sharedCfg := config.Config{ACPMode: "agy", GeminiDir: filepath.Join(root, "gemini"), GeminiTokenFile: shared}
	localCfg := sharedCfg
	localCfg.GeminiTokenFile = ""
	dst := sharedCfg.AgyTokenPath()
	creds := auth.NewSyncTracker()

	if changed, err := syncWorkerCredentials(sharedCfg, creds); err != nil || !changed {
		t.Fatalf("first sync: got (%v, %v), want (true, nil)", changed, err)
	}
	if changed, err := syncWorkerCredentials(localCfg, creds); err != nil || changed {
		t.Fatalf("own sign-in: got (%v, %v), want (false, nil)", changed, err)
	}
	if err := os.WriteFile(dst, []byte("own-login"), 0o600); err != nil {
		t.Fatal(err)
	}
	if changed, err := syncWorkerCredentials(sharedCfg, creds); err != nil || !changed {
		t.Fatalf("back to shared: got (%v, %v), want (true, nil)", changed, err)
	}
	if got, _ := os.ReadFile(dst); string(got) != "shared-1" {
		t.Fatalf("shared token not copied again: %q", got)
	}
}

func TestSyncWorkerCredentialsAtomicClaudeAndGemini(t *testing.T) {
	root := t.TempDir()
	creds := auth.NewSyncTracker()
	sharedClaude := filepath.Join(root, "workfort-auth", "claude", ".credentials.json")
	if err := os.MkdirAll(filepath.Dir(sharedClaude), 0o700); err != nil {
		t.Fatal(err)
	}
	claudePayload1 := `{"claudeAiOauth":{"accessToken":"tok-1"}}`
	if err := os.WriteFile(sharedClaude, []byte(claudePayload1), 0o600); err != nil {
		t.Fatal(err)
	}

	claudeDir := filepath.Join(root, "state", "claude")
	claudeCfg := config.Config{
		ACPMode:               "claude-agent-acp",
		ClaudeConfigDir:       claudeDir,
		ClaudeCredentialsFile: sharedClaude,
	}
	changed, err := syncWorkerCredentials(claudeCfg, creds)
	if err != nil || !changed {
		t.Fatalf("syncWorkerCredentials(claude): got (%v, %v), want (true, nil)", changed, err)
	}
	claudeDst := filepath.Join(claudeDir, ".credentials.json")
	info, err := os.Lstat(claudeDst)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 regular file at %q, got mode=%v err=%v", claudeDst, info.Mode(), err)
	}
	got, err := os.ReadFile(claudeDst)
	if err != nil || string(got) != claudePayload1 {
		t.Fatalf("unexpected claude content %q (err=%v)", got, err)
	}

	// Identical repeat sync is a no-op.
	changed, err = syncWorkerCredentials(claudeCfg, creds)
	if err != nil || changed {
		t.Fatalf("expected no-op repeat sync, got (%v, %v)", changed, err)
	}

	// Token rotation updates atomic copy and returns changed=true.
	claudePayload2 := `{"claudeAiOauth":{"accessToken":"tok-2"}}`
	if err := os.WriteFile(sharedClaude, []byte(claudePayload2), 0o600); err != nil {
		t.Fatal(err)
	}
	changed, err = syncWorkerCredentials(claudeCfg, creds)
	if err != nil || !changed {
		t.Fatalf("expected changed=true on rotation, got (%v, %v)", changed, err)
	}
	got, err = os.ReadFile(claudeDst)
	if err != nil || string(got) != claudePayload2 {
		t.Fatalf("unexpected rotated claude content %q (err=%v)", got, err)
	}

	// Legacy v0.8.2 symlink is atomically replaced by regular file without mutating source.
	if err := os.Remove(claudeDst); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(sharedClaude, claudeDst); err != nil {
		t.Fatal(err)
	}
	changed, err = syncWorkerCredentials(claudeCfg, creds)
	if err != nil || !changed {
		t.Fatalf("expected symlink replacement (true, nil), got (%v, %v)", changed, err)
	}
	info, err = os.Lstat(claudeDst)
	if err != nil || !info.Mode().IsRegular() {
		t.Fatalf("expected regular file replacing symlink, got mode=%v err=%v", info.Mode(), err)
	}

	// Same path as destination is a clean no-op.
	sameCfg := config.Config{
		ACPMode:               "claude-agent-acp",
		ClaudeConfigDir:       filepath.Dir(sharedClaude),
		ClaudeCredentialsFile: sharedClaude,
	}
	changed, err = syncWorkerCredentials(sameCfg, creds)
	if err != nil || changed {
		t.Fatalf("syncWorkerCredentials(same path): got (%v, %v), want (false, nil)", changed, err)
	}

	// Antigravity shared token atomic sync.
	sharedGemini := filepath.Join(root, "workfort-auth", "gemini", "antigravity-oauth-token")
	if err := os.MkdirAll(filepath.Dir(sharedGemini), 0o700); err != nil {
		t.Fatal(err)
	}
	geminiPayload := `{"token":{"access_token":"g-tok-1"}}`
	if err := os.WriteFile(sharedGemini, []byte(geminiPayload), 0o600); err != nil {
		t.Fatal(err)
	}
	geminiDir := filepath.Join(root, "state", "gemini")
	agyCfg := config.Config{
		ACPMode:         "agy",
		GeminiDir:       geminiDir,
		GeminiTokenFile: sharedGemini,
	}
	changed, err = syncWorkerCredentials(agyCfg, creds)
	if err != nil || !changed {
		t.Fatalf("syncWorkerCredentials(agy): got (%v, %v), want (true, nil)", changed, err)
	}
	agyDst := filepath.Join(geminiDir, "antigravity-cli", "antigravity-oauth-token")
	info, err = os.Lstat(agyDst)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 regular file at %q, got mode=%v err=%v", agyDst, info.Mode(), err)
	}
	got, err = os.ReadFile(agyDst)
	if err != nil || string(got) != geminiPayload {
		t.Fatalf("unexpected agy content %q (err=%v)", got, err)
	}

	if !hasSharedCredentials(claudeCfg) || !hasSharedCredentials(agyCfg) {
		t.Fatal("expected hasSharedCredentials true for claude and agy shared configs")
	}
	if hasSharedCredentials(config.Config{ACPMode: "claude-agent-acp", ClaudeCredentialsFile: sharedClaude, AnthropicAPIKey: "sk-ant-api-test"}) {
		t.Fatal("expected hasSharedCredentials false when AnthropicAPIKey is set")
	}
}

func TestRunGuardBashPreToolUseAndSettings(t *testing.T) {
	// Blocked polling loop emits PreToolUse permissionDecision: deny.
	var out, errBuf bytes.Buffer
	badIn := `{"hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":{"command":"until false; do sleep 10; done"}}`
	code := runGuardBash(strings.NewReader(badIn), &out, &errBuf, noEnv)
	if code != 0 {
		t.Fatalf("expected exit 0 with deny JSON, got %d (stderr=%q)", code, errBuf.String())
	}
	if !strings.Contains(out.String(), `"permissionDecision":"deny"`) {
		t.Fatalf("expected deny JSON output, got %q", out.String())
	}

	// Safe command produces empty stdout and exit 0.
	out.Reset()
	errBuf.Reset()
	okIn := `{"hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":{"command":"go test -count=1 ./..."}}`
	code = runGuardBash(strings.NewReader(okIn), &out, &errBuf, noEnv)
	if code != 0 || out.Len() != 0 {
		t.Fatalf("expected empty allow output with exit 0, got code=%d out=%q", code, out.String())
	}

	// Corrupted hook payload fails closed with exit 2.
	out.Reset()
	errBuf.Reset()
	if code := runGuardBash(strings.NewReader("{bad"), &out, &errBuf, noEnv); code != 2 {
		t.Fatalf("expected exit 2 on invalid JSON, got %d", code)
	}

	// ensureClaudeSettings preserves existing keys and stays idempotent across calls.
	claudeDir := t.TempDir()
	settingsPath := filepath.Join(claudeDir, "settings.json")
	if err := os.WriteFile(settingsPath, []byte(`{"model":"sonnet","env":{"CUSTOM_FLAG":"yes"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ensureClaudeSettings(claudeDir, "/usr/local/bin/adjutant-acp", 120000, 300000, nil, 0); err != nil {
		t.Fatalf("ensureClaudeSettings(first): %v", err)
	}
	if err := ensureClaudeSettings(claudeDir, "/usr/local/bin/adjutant-acp", 120000, 300000, nil, 0); err != nil {
		t.Fatalf("ensureClaudeSettings(second): %v", err)
	}

	raw, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("decode settings.json: %v", err)
	}
	if parsed["model"] != "sonnet" {
		t.Fatalf("lost preserved top-level setting model: %v", parsed)
	}
	envMap, _ := parsed["env"].(map[string]any)
	if envMap["CUSTOM_FLAG"] != "yes" || envMap["BASH_DEFAULT_TIMEOUT_MS"] != "120000" || envMap["BASH_MAX_TIMEOUT_MS"] != "300000" {
		t.Fatalf("unexpected env map: %+v", envMap)
	}
	hooksMap, _ := parsed["hooks"].(map[string]any)
	preList, _ := hooksMap["PreToolUse"].([]any)
	if len(preList) != 1 {
		t.Fatalf("expected exactly 1 PreToolUse entry, got %d (%s)", len(preList), raw)
	}
}

func TestACPTurnStatus(t *testing.T) {
	live := context.Background()
	shutdown, cancel := context.WithCancel(context.Background())
	cancel()
	cases := []struct {
		name      string
		ctx       context.Context
		err       error
		preempted bool
		want      string
	}{
		{"ok", live, nil, false, "ok"},
		{"redirect", live, acpclient.ErrPromptCancelled, true, "cancelled"},
		{"preempt fallback", live, errors.New("cancel failed"), true, "cancelled"},
		{"sigterm", shutdown, errors.New("stream closed"), false, "cancelled"},
		{"idle", live, fmt.Errorf("%w: stalled", acpclient.ErrIdleTimeout), false, "timeout"},
		{"prompt deadline", live, context.DeadlineExceeded, false, "timeout"},
		{"error", live, errors.New("boom"), false, "error"},
	}
	for _, tc := range cases {
		if got := acpTurnStatus(tc.ctx, tc.err, tc.preempted); got != tc.want {
			t.Errorf("%s: got %q want %q", tc.name, got, tc.want)
		}
	}
}

func TestRunPromptDoneACPModesAndFailOpen(t *testing.T) {
	dir := t.TempDir()
	dump := filepath.Join(dir, "env.txt")
	hookPath := filepath.Join(dir, "hook.sh")
	if err := os.WriteFile(hookPath, []byte(fmt.Sprintf("#!/usr/bin/env bash\nenv > %q\nexit 9\n", dump)), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ALLOT_ACCOUNT", "acct-1")
	t.Setenv("FLOW_URL", "https://flow.example.invalid")

	base := config.Config{
		StateDir:          "/state",
		Workspace:         dir,
		ClaudeConfigDir:   "/state/claude",
		GeminiDir:         "/state/gemini",
		PromptDoneHook:    hookPath,
		PromptDoneTimeout: 5 * time.Second,
	}

	claude := base
	claude.ACPMode = "claude-agent-acp"
	res := runPromptDone(context.Background(), claude, "agent-x", promptDoneAgent{Slug: "agent-x"}, 2*time.Second, "ok")
	if !res.Ran || res.Err == nil || res.TimedOut {
		t.Fatalf("expected non-zero hook exit to be reported (fail-open), got %+v", res)
	}
	env, err := os.ReadFile(dump)
	if err != nil {
		t.Fatalf("hook did not run: %v", err)
	}
	for _, want := range []string{
		"ADJUTANT_HOOK_EVENT=prompt_done",
		"ADJUTANT_RUNTIME=acp",
		"ADJUTANT_ACP_MODE=claude-agent-acp",
		"ADJUTANT_AGENT_NAME=agent-x",
		"ADJUTANT_STATE_DIR=/state",
		"ADJUTANT_WORKSPACE=" + dir,
		"CLAUDE_CONFIG_DIR=/state/claude",
		"ADJUTANT_TURN_STATUS=ok",
		"ADJUTANT_TURN_DURATION_MS=2000",
		"ALLOT_ACCOUNT=acct-1",
		"FLOW_URL=https://flow.example.invalid",
	} {
		if !strings.Contains(string(env), want+"\n") {
			t.Errorf("claude hook env missing %q", want)
		}
	}
	for _, unwanted := range []string{"ADJUTANT_GEMINI_DIR=", "ADJUTANT_TURN_TOTAL_TOKENS="} {
		if strings.Contains("\n"+string(env), "\n"+unwanted) {
			t.Errorf("claude hook env must not contain %q", unwanted)
		}
	}

	agy := base
	agy.ACPMode = "agy"
	runPromptDone(context.Background(), agy, "agent-y", promptDoneAgent{Slug: "agent-y"}, time.Second, "timeout")
	env, err = os.ReadFile(dump)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(env), "ADJUTANT_GEMINI_DIR=/state/gemini\n") || strings.Contains("\n"+string(env), "\nCLAUDE_CONFIG_DIR=") {
		t.Error("agy hook env should carry ADJUTANT_GEMINI_DIR and not CLAUDE_CONFIG_DIR")
	}
	if !strings.Contains(string(env), "ADJUTANT_TURN_STATUS=timeout\n") {
		t.Error("agy hook env missing timeout status")
	}

	// Disabled hook: zero execs.
	if err := os.Remove(dump); err != nil {
		t.Fatal(err)
	}
	disabled := claude
	disabled.PromptDoneHook = ""
	if res := runPromptDone(context.Background(), disabled, "agent-x", promptDoneAgent{Slug: "agent-x"}, time.Second, "ok"); res.Ran {
		t.Fatal("disabled hook must not run")
	}
	if _, err := os.Stat(dump); err == nil {
		t.Fatal("disabled hook executed")
	}
}

func TestInactiveCopyOwnership(t *testing.T) {
	for _, mode := range []string{config.HarnessClaude, config.HarnessAgy} {
		for _, scenario := range []string{"unmounted", "replacement", "legacy", "same path", "hard link", "parent alias", "marker retry"} {
			t.Run(mode+"/"+scenario, func(t *testing.T) {
				root := t.TempDir()
				cfg := config.Config{ACPMode: mode, ClaudeConfigDir: filepath.Join(root, "claude"), GeminiDir: filepath.Join(root, "gemini"), AuthShareDir: filepath.Join(root, "auth")}
				dst, name, env := cfg.AgyTokenPath(), agyMarker, &cfg.GeminiTokenFile
				if mode == config.HarnessClaude {
					dst, name, env = filepath.Join(cfg.ClaudeConfigDir, ".credentials.json"), claudeMarker, &cfg.ClaudeCredentialsFile
				}
				check := func(err error) {
					t.Helper()
					if err != nil {
						t.Fatal(err)
					}
				}
				marker := filepath.Join(filepath.Dir(dst), name)
				*env = filepath.Join(root, "source")
				check(os.WriteFile(*env, []byte("shared"), 0o600))
				tracker := auth.NewSyncTracker()
				if scenario == "marker retry" {
					check(os.MkdirAll(marker, 0o700))
					if _, err := syncWorkerCredentials(cfg, tracker); err == nil {
						t.Fatal("marker failure ignored")
					}
					check(os.Remove(marker))
				}
				_, err := syncWorkerCredentials(cfg, tracker)
				check(err)
				want := "shared"
				switch scenario {
				case "unmounted", "marker retry":
					check(os.Remove(*env))
					want = ""
				case "replacement":
					want = "personal"
					check(auth.WriteFileAtomic(dst, []byte(want), 0o600))
					_, err = syncWorkerCredentials(cfg, tracker)
					check(err)
				case "legacy":
					check(os.Remove(*env))
					check(os.WriteFile(marker, []byte("Shared credential copy.\n"), 0o600))
				case "same path":
					*env = dst
				case "hard link":
					check(os.Remove(*env))
					check(os.Link(dst, *env))
				case "parent alias":
					check(os.MkdirAll(cfg.AuthShareDir, 0o700))
					check(os.Symlink(filepath.Dir(dst), filepath.Join(cfg.AuthShareDir, "old")))
				}
				inactive := cfg
				inactive.ACPMode = config.HarnessCopilot
				dropInactiveCopies(inactive, cfg)
				got, err := os.ReadFile(dst)
				if want == "" {
					if !os.IsNotExist(err) {
						t.Fatal("owned copy not removed")
					}
					if _, err := os.Stat(marker); !os.IsNotExist(err) {
						t.Fatal("marker not removed")
					}
				} else if err != nil || string(got) != want {
					t.Fatal("unowned login changed")
				}
			})
		}
	}
}

func TestUrgentRedirectNotices(t *testing.T) {
	for name, notice := range map[string]string{"preserved": redirectedNotice, "fresh": interruptedTurnNotice} {
		for _, want := range []string{
			"address it promptly and report current status",
			"The runner, not a person, ended that turn",
			"Background subagents and tasks may have stopped",
			"Check their status",
			"restart only those that stopped and are still needed",
			"unless the new message says otherwise",
		} {
			if !strings.Contains(notice, want) {
				t.Errorf("%s session notice missing %q: %s", name, want, notice)
			}
		}
	}
}
