// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/acp/internal/acpclient"
	"github.com/Work-Fort/Adjutant/acp/internal/config"
	"github.com/Work-Fort/Adjutant/acp/internal/drain"
	"github.com/Work-Fort/Adjutant/acp/internal/watch"
)

func copilotGuardInput(tool string, args any) string {
	data, _ := json.Marshal(map[string]any{"timestamp": 1, "cwd": "/workspace", "toolName": tool, "toolArgs": args})
	return string(data)
}

func copilotDecision(t *testing.T, out string) (decision, reason string) {
	t.Helper()
	var resp struct {
		PermissionDecision       string          `json:"permissionDecision"`
		PermissionDecisionReason string          `json:"permissionDecisionReason"`
		HookSpecificOutput       json.RawMessage `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal([]byte(out), &resp); err != nil {
		t.Fatalf("output %q: %v", out, err)
	}
	if resp.HookSpecificOutput != nil {
		t.Fatalf("Claude Code output for the Copilot CLI: %q", out)
	}
	return resp.PermissionDecision, resp.PermissionDecisionReason
}

func TestRunGuardBashCopilotPreToolUse(t *testing.T) {
	const loop = "until false; do sleep 10; done"
	for _, tc := range []struct {
		name, input string
		deny        bool
	}{
		{"string args", copilotGuardInput("bash", `{"command":"`+loop+`","description":"x"}`), true},
		{"object args", copilotGuardInput("shell", map[string]string{"command": loop}), true},
		{"powershell", copilotGuardInput("powershell", map[string]string{"command": loop}), true},
		{"run_shell_command", copilotGuardInput("run_shell_command", map[string]string{"command": loop}), true},
		{"unreadable args", copilotGuardInput("bash", "not json"), true},
		{"no command", copilotGuardInput("bash", map[string]string{"cmd": "ls"}), true},
		{"allowed", copilotGuardInput("bash", `{"command":"go test ./..."}`), false},
		{"other tool", copilotGuardInput("edit", map[string]string{"command": loop}), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out, errBuf bytes.Buffer
			if code := runGuardBash(strings.NewReader(tc.input), &out, &errBuf, noEnv); code != 0 {
				t.Fatalf("exit %d (stderr %q)", code, errBuf.String())
			}
			if !tc.deny {
				if out.Len() != 0 {
					t.Fatalf("output %q for an allowed tool", out.String())
				}
				return
			}
			if decision, reason := copilotDecision(t, out.String()); decision != "deny" || !strings.Contains(reason, "Adjutant bash guardrail") {
				t.Fatalf("decision %q, reason %q", decision, reason)
			}
		})
	}
}

func TestRunGuardBashCopilotHoldsHandIn(t *testing.T) {
	const handIn = "flow items transition wi_1 --transition trn_df_review"
	path, asked := fakeHandInRunner(t, "The runner held this hand-in: Message #adjutant#7 from lead")
	env := func(k string) string {
		if k == watch.HandInSocketEnv {
			return path
		}
		return ""
	}
	var out, errBuf bytes.Buffer
	if code := runGuardBash(strings.NewReader(copilotGuardInput("bash", map[string]string{"command": handIn})), &out, &errBuf, env); code != 0 {
		t.Fatalf("exit %d (stderr %q)", code, errBuf.String())
	}
	if decision, reason := copilotDecision(t, out.String()); decision != "deny" || !strings.Contains(reason, "#adjutant#7") {
		t.Fatalf("decision %q, reason %q", decision, reason)
	}
	if asked.Load() != 1 {
		t.Errorf("runner asked %d times, want 1", asked.Load())
	}
}

func TestEnsureCopilotHooks(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "hooks", copilotHookFile)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	other := `{"version":1,"hooks":{"sessionStart":[{"type":"command","bash":"echo hi"}],"preToolUse":[{"type":"command","bash":"/opt/other-check"},{"type":"command","bash":"/old/adjutant-acp --guard-bash"}]}}`
	if err := os.WriteFile(path, []byte(other), 0o644); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := ensureCopilotHooks(dir, "/usr/local/bin/adjutant-acp"); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", info.Mode().Perm())
	}
	var parsed struct {
		Version int `json:"version"`
		Hooks   map[string][]struct {
			Type       string `json:"type"`
			Bash       string `json:"bash"`
			TimeoutSec int    `json:"timeoutSec"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("%s: %v", raw, err)
	}
	pre := parsed.Hooks["preToolUse"]
	if parsed.Version != 1 || len(parsed.Hooks["sessionStart"]) != 1 || len(pre) != 2 {
		t.Fatalf("hooks %s", raw)
	}
	if pre[0].Bash != "/opt/other-check" || pre[1].Bash != "/usr/local/bin/adjutant-acp --guard-bash" || pre[1].Type != "command" || pre[1].TimeoutSec <= 0 {
		t.Fatalf("preToolUse %+v", pre)
	}

	// A new folder gets the hook alone.
	fresh := filepath.Join(t.TempDir(), "copilot")
	if err := ensureCopilotHooks(fresh, "/bin/adjutant-acp"); err != nil {
		t.Fatal(err)
	}
	if got := readLog(t, filepath.Join(fresh, "hooks", copilotHookFile)); !strings.Contains(got, `"bash": "/bin/adjutant-acp --guard-bash"`) {
		t.Fatalf("hook file %q", got)
	}
}

func TestPrepareCopilotAgent(t *testing.T) {
	root := t.TempDir()
	token := filepath.Join(root, "token")
	if err := os.WriteFile(token, []byte("ghp-one\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{ACPMode: config.HarnessCopilot, CopilotConfigDir: filepath.Join(root, "copilot"), CopilotGitHubTokenFile: token}
	env, err := prepareAgent(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(env, []string{"COPILOT_HOME=" + cfg.CopilotConfigDir}) {
		t.Errorf("env %q", env)
	}
	if info, err := os.Stat(cfg.CopilotConfigDir); err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("config dir %v, %v", info, err)
	}
	if _, err := os.Stat(filepath.Join(cfg.CopilotConfigDir, "hooks", copilotHookFile)); err != nil {
		t.Errorf("no guard hook: %v", err)
	}

	secret, err := agentSecretEnv(cfg)
	if err != nil || !slices.Equal(secret, []string{"COPILOT_GITHUB_TOKEN=ghp-one"}) {
		t.Errorf("secret env %v, %v", len(secret), err)
	}
	// A rotated token is used by the next session.
	if err := os.WriteFile(token, []byte("ghp-two"), 0o600); err != nil {
		t.Fatal(err)
	}
	if secret, _ := agentSecretEnv(cfg); !slices.Equal(secret, []string{"COPILOT_GITHUB_TOKEN=ghp-two"}) {
		t.Error("the rotated token was not read")
	}
	cfg.CopilotGitHubTokenFile, cfg.CopilotGitHubToken = "", "ghp-direct"
	if secret, _ := agentSecretEnv(cfg); !slices.Equal(secret, []string{"COPILOT_GITHUB_TOKEN=ghp-direct"}) {
		t.Error("the direct token was not passed")
	}
	cfg.CopilotGitHubToken = ""
	if secret, err := agentSecretEnv(cfg); secret != nil || err != nil {
		t.Errorf("own sign-in: %d, %v", len(secret), err)
	}
	if secret, _ := agentSecretEnv(config.Config{ACPMode: "agy", CopilotGitHubToken: "ghp-x"}); secret != nil {
		t.Error("token for another agent")
	}

	meta := promptDoneMeta(cfg, promptDoneAgent{Slug: "a"}, 0, "ok")
	if meta.CopilotHome != cfg.CopilotConfigDir || meta.ACPMode != "copilot" {
		t.Errorf("meta %+v", meta)
	}
}

func copilotProfile(ref string, revision int) string {
	return fmt.Sprintf(`{"account":"gh-work","account_kind":"copilot-acp","runtime":"adjutant-acp","harness":"copilot","provider":"github-copilot","model":"Gemini X","credential_ref":%q,"settings":{},"profile_revision":%d}`, ref, revision)
}

// The env config is Claude; the profile switches to the Copilot CLI with a
// shared token, which it gets only in its environment.
func TestCopilotProfileDaemon(t *testing.T) {
	d := newProfileDaemon(t, copilotProfile("copilot-token", 2), map[string]string{"GH_TOKEN": "SHARED-TOKEN-env", "COPILOT_MODEL": "env-model"})
	t.Setenv("ADJUTANT_SECRETS_DIR", filepath.Join(d.root, "secrets"))
	d.write("secrets/copilot-token", "SHARED-TOKEN-fallback\n")
	d.write("auth/copilot-token/github-token", "SHARED-TOKEN-gh\n")
	d.script("tools/bin/copilot", fakeProfileACP)
	d.start()
	d.waitReady(2)
	if !strings.Contains(d.logs.String(), "Copilot sign-in from account folder") {
		t.Error("missing account source log")
	}
	if got := d.file("copilot.args"); got != "--acp --stdio\n" {
		t.Errorf("copilot args %q", got)
	}
	env := d.file("copilot.env")
	home := filepath.Join(d.state, "copilot")
	for _, want := range []string{"COPILOT_GITHUB_TOKEN=SHARED-TOKEN-gh\n", "COPILOT_HOME=" + home + "\n"} {
		if !strings.Contains(env, want) {
			t.Errorf("agent env lacks %q", want)
		}
	}
	d.requireNoEnv("copilot", "GH_TOKEN", "GITHUB_TOKEN", "COPILOT_MODEL")
	if got := d.file("state/copilot/hooks/" + copilotHookFile); !strings.Contains(got, "--guard-bash") {
		t.Errorf("guard hook %q", got)
	}
	if got := d.file("copilot.models"); got != "gemini-x\n" {
		t.Errorf("models %q", got)
	}
	if d.file("fake-acp.args") != "" {
		t.Error("the env-configured agent was started")
	}
}

// Without a credential_ref, the Copilot CLI needs its own sign-in.
func TestCopilotProfileWithoutRefNeedsOwnSignIn(t *testing.T) {
	d := newProfileDaemon(t, copilotProfile("", 3), nil)
	d.script("tools/bin/copilot", fakeProfileACP)
	d.start()
	d.waitError("no login of its own")
	d.write("state/copilot/config.json", `{"logged_in_users":[{"login":"x"}]}`)
	d.waitReady(3)
	d.requireNoEnv("copilot", "COPILOT_GITHUB_TOKEN")
}

// --check gives the Copilot CLI no tools, and its token only in the environment.
func TestCheckCopilot(t *testing.T) {
	root := t.TempDir()
	wrapper := filepath.Join(root, "copilot")
	argsLog := filepath.Join(root, "args")
	if err := os.WriteFile(wrapper, []byte(`#!/usr/bin/env bash
printf '%s|' "$@" > `+shellQuote(argsLog)+`
printf '%s' "$COPILOT_GITHUB_TOKEN" > `+shellQuote(argsLog)+`.token
exec "$FAKE_ACP" "$@"
`), 0o755); err != nil {
		t.Fatal(err)
	}
	h := newCheckHarness(t, map[string]string{
		"ADJUTANT_ACP_MODE":                "copilot",
		"ADJUTANT_COPILOT_AVAILABLE_TOOLS": "shell",
		"COPILOT_GITHUB_TOKEN":             "ghp-check",
		"COPILOT_MODEL":                    "gpt-check",
	})
	t.Setenv("FAKE_ACP", os.Getenv("ADJUTANT_ACP_BIN"))
	t.Setenv("ADJUTANT_ACP_BIN", wrapper)
	report := h.require(t, 0, "ok")
	if report["harness"] != "copilot" || report["provider"] != "github-copilot" || report["model"] != "gpt-check" {
		t.Errorf("report %v", report)
	}
	if got := readLog(t, argsLog); got != "--acp|--stdio|--available-tools||" {
		t.Errorf("args %q", got)
	}
	if got := readLog(t, argsLog+".token"); got != "ghp-check" {
		t.Errorf("token not passed in the environment")
	}
	if !strings.Contains(readLog(t, h.log), `"outcome":"cancelled"`) {
		t.Errorf("the permission was not refused: %s", readLog(t, h.log))
	}
}

func TestFailureReasonCopilotSignIn(t *testing.T) {
	for _, message := range []string{
		"Bad credentials",
		"No authentication information found. Run copilot login to sign in",
		"You are not authorized to use GitHub Copilot",
		"GitHub token expired",
	} {
		err := &acpclient.CallError{Method: "session/prompt", Code: -32603, Message: message}
		if got := failureReason(err, ""); got != drain.ReasonSignIn {
			t.Errorf("failureReason(%q) = %q, want %q", message, got, drain.ReasonSignIn)
		}
	}
}

func TestGuardBashAgy(t *testing.T) {
	run := func(in string) string {
		var out, errb bytes.Buffer
		if code := runGuardBash(strings.NewReader(in), &out, &errb, func(string) string { return "" }); code != 0 {
			t.Fatalf("code %d", code)
		}
		return out.String()
	}
	if got := run(`{"toolCall":{"name":"run_command","args":{"CommandLine":"ls"}}}`); !strings.Contains(got, `"allow"`) {
		t.Fatalf("allow: %q", got)
	}
	if got := run(`{"toolCall":{"args":{"CommandLine":"while true; do sleep 1; done"}}}`); !strings.Contains(got, `"deny"`) {
		t.Fatalf("deny: %q", got)
	}
	if got := run(`{"toolCall":{"args":{}}}`); !strings.Contains(got, `"deny"`) {
		t.Fatalf("unreadable: %q", got)
	}
	if got := run(`{"toolCall":{"name":"view_file","args":{}}}`); !strings.Contains(got, `"allow"`) {
		t.Fatalf("other tool: %q", got)
	}
}

func TestEnsureAgyHooks(t *testing.T) {
	dir := t.TempDir()
	cfgDir := filepath.Join(dir, "config")
	_ = os.MkdirAll(cfgDir, 0o700)
	path := filepath.Join(cfgDir, "hooks.json")
	_ = os.WriteFile(path, []byte(`{"workfort-no-local-subagents":{"PreToolUse":[]}}`), 0o600)
	if err := ensureAgyHooks(dir, "/bin/adjutant-acp"); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	if !strings.Contains(string(b), "workfort-no-local-subagents") || !strings.Contains(string(b), "/bin/adjutant-acp --guard-bash") {
		t.Fatalf("got %s", b)
	}
	if err := ensureAgyHooks(dir, "/bin/adjutant-acp"); err != nil {
		t.Fatal(err)
	}
	b2, _ := os.ReadFile(path)
	if !bytes.Equal(b, b2) {
		t.Fatal("not idempotent")
	}
	_ = os.WriteFile(path, []byte(`not json`), 0o600)
	if err := ensureAgyHooks(dir, ""); err == nil {
		t.Fatal("want error")
	}
	if b, _ := os.ReadFile(path); string(b) != "not json" {
		t.Fatal("overwrote invalid file")
	}
}
