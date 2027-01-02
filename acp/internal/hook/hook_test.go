// SPDX-License-Identifier: Apache-2.0

package hook

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

type logRecorder struct {
	mu    sync.Mutex
	lines []string
}

func (l *logRecorder) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

func (l *logRecorder) joined() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

func writeScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/usr/bin/env bash\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func readEnvDump(t *testing.T, path string) map[string]string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("hook did not write env dump: %v", err)
	}
	env := map[string]string{}
	for _, line := range strings.Split(string(data), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			env[k] = v
		}
	}
	return env
}

func TestRunPromptDoneDisabledByDefault(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "ran")
	_ = writeScript(t, dir, "hook", "touch "+marker+"\n")
	var rec logRecorder
	res := RunPromptDone(context.Background(), Config{Workspace: dir}, Meta{}, rec.logf)
	if res.Ran || res.Err != nil {
		t.Fatalf("expected no-op, got %+v", res)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("hook executed while disabled")
	}
	if rec.joined() != "" {
		t.Fatalf("unexpected logs: %q", rec.joined())
	}
}

func TestRunPromptDonePassesStructuredEnv(t *testing.T) {
	dir := t.TempDir()
	ws := filepath.Join(dir, "ws")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	dump := filepath.Join(dir, "env.txt")
	argsDump := filepath.Join(dir, "args.txt")
	hookPath := writeScript(t, dir, "hook", fmt.Sprintf("env > %q\necho \"$PWD|$*\" > %q\n", dump, argsDump))

	t.Setenv("ALLOT_ACCOUNT", "acct-1")
	t.Setenv("ALLOT_HUB_URL", "https://hub.example.invalid")
	t.Setenv("ADJUTANT_TLS_CERT", "/certs/tls.crt")
	t.Setenv("FLOW_URL", "https://flow.example.invalid")
	t.Setenv("ANTHROPIC_API_KEY", "sk-should-not-leak")
	t.Setenv("ADJUTANT_NATIVE_API_KEY", "sk-native-should-not-leak")
	t.Setenv("ADJUTANT_OPENAI_API_KEY", "sk-openai-should-not-leak")
	t.Setenv("ADJUTANT_ANTHROPIC_API_KEY", "sk-anthropic-should-not-leak")
	t.Setenv("HIVE_TOKEN", "hive-should-not-leak")
	t.Setenv("STARPORT_TOKEN", "starport-should-not-leak")
	t.Setenv("ADJUTANT_TURN_STATUS", "stale")
	t.Setenv("ADJUTANT_GEMINI_DIR", "/stale/gemini")
	t.Setenv("ADJUTANT_ACCOUNT", "stale-account")
	t.Setenv("ADJUTANT_MODEL", "stale-model")
	t.Setenv("COPILOT_GITHUB_TOKEN", "ghp-should-not-leak")
	t.Setenv("COPILOT_HOME", "/stale/copilot")

	cfg := Config{Hook: hookPath, Args: []string{"--once", "--quiet"}, Timeout: 5 * time.Second, Workspace: ws}
	meta := Meta{
		AgentName:       "agent-x",
		Runtime:         "acp",
		Account:         "acct-b",
		Provider:        "anthropic",
		Model:           "claude-opus-5-5",
		ACPMode:         "claude",
		StateDir:        "/state",
		Workspace:       ws,
		ClaudeConfigDir: "/state/claude",
		Status:          StatusTimeout,
		Duration:        1500 * time.Millisecond,
		Usage:           &Usage{Model: "m-1", PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15},
	}
	res := RunPromptDone(context.Background(), cfg, meta, t.Logf)
	if !res.Ran || res.Err != nil || res.TimedOut {
		t.Fatalf("unexpected result: %+v", res)
	}

	env := readEnvDump(t, dump)
	want := map[string]string{
		"ADJUTANT_HOOK_EVENT":             "prompt_done",
		"ADJUTANT_AGENT_NAME":             "agent-x",
		"ADJUTANT_RUNTIME":                "acp",
		"ADJUTANT_ACCOUNT":                "acct-b",
		"ADJUTANT_PROVIDER":               "anthropic",
		"ADJUTANT_MODEL":                  "claude-opus-5-5",
		"ADJUTANT_ACP_MODE":               "claude",
		"ADJUTANT_STATE_DIR":              "/state",
		"ADJUTANT_WORKSPACE":              ws,
		"CLAUDE_CONFIG_DIR":               "/state/claude",
		"ADJUTANT_TURN_STATUS":            "timeout",
		"ADJUTANT_TURN_DURATION_MS":       "1500",
		"ADJUTANT_OPENAI_MODEL":           "m-1",
		"ADJUTANT_TURN_PROMPT_TOKENS":     "10",
		"ADJUTANT_TURN_COMPLETION_TOKENS": "5",
		"ADJUTANT_TURN_TOTAL_TOKENS":      "15",
		"ALLOT_ACCOUNT":                   "acct-1",
		"ALLOT_HUB_URL":                   "https://hub.example.invalid",
		"ADJUTANT_TLS_CERT":               "/certs/tls.crt",
		"FLOW_URL":                        "https://flow.example.invalid",
	}
	for k, v := range want {
		if env[k] != v {
			t.Errorf("env %s = %q, want %q", k, env[k], v)
		}
	}
	for _, k := range []string{"ANTHROPIC_API_KEY", "ADJUTANT_NATIVE_API_KEY", "ADJUTANT_OPENAI_API_KEY", "ADJUTANT_ANTHROPIC_API_KEY", "HIVE_TOKEN", "STARPORT_TOKEN", "ADJUTANT_GEMINI_DIR", "COPILOT_GITHUB_TOKEN", "COPILOT_HOME"} {
		if _, ok := env[k]; ok {
			t.Errorf("env %s must not be passed to hook", k)
		}
	}

	args, err := os.ReadFile(argsDump)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(args)); got != ws+"|--once --quiet" {
		t.Fatalf("cwd/args = %q", got)
	}
}

// A Grok runner passes its own GROK_HOME once, and no xAI credential.
func TestRunPromptDoneGrokHomeIsManaged(t *testing.T) {
	dir := t.TempDir()
	dump := filepath.Join(dir, "env.txt")
	hookPath := writeScript(t, dir, "hook", fmt.Sprintf("env > %q\n", dump))
	t.Setenv("GROK_HOME", "/stale/grok")
	for _, name := range []string{"XAI_API_KEY", "GROK_CODE_XAI_API_KEY", "GROK_DEPLOYMENT_KEY", "GROK_EXTRA_AUTH_KEY", "GROK_AUTH"} {
		t.Setenv(name, "should-not-leak")
	}
	res := RunPromptDone(context.Background(), Config{Hook: hookPath, Timeout: 5 * time.Second, Workspace: dir},
		Meta{ACPMode: "grok", GrokHome: "/state/grok"}, t.Logf)
	if !res.Ran || res.Err != nil {
		t.Fatalf("unexpected result: %+v", res)
	}
	got, err := os.ReadFile(dump)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(got), "GROK_HOME=") != 1 || !strings.Contains(string(got), "GROK_HOME=/state/grok\n") || strings.Contains(string(got), "should-not-leak") {
		t.Errorf("hook environment: GROK_HOME or a credential is wrong")
	}
}

// A Copilot runner passes its own COPILOT_HOME once; an inherited copy is dropped.
func TestRunPromptDoneCopilotHomeIsManaged(t *testing.T) {
	dir := t.TempDir()
	dump := filepath.Join(dir, "env.txt")
	hookPath := writeScript(t, dir, "hook", fmt.Sprintf("env > %q\n", dump))
	t.Setenv("COPILOT_HOME", "/stale/copilot")
	t.Setenv("COPILOT_GITHUB_TOKEN", "ghp-should-not-leak")

	cfg := Config{Hook: hookPath, Timeout: 5 * time.Second, Workspace: dir}
	res := RunPromptDone(context.Background(), cfg, Meta{ACPMode: "copilot", CopilotHome: "/state/copilot"}, t.Logf)
	if !res.Ran || res.Err != nil {
		t.Fatalf("unexpected result: %+v", res)
	}
	data, err := os.ReadFile(dump)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(data), "COPILOT_HOME="); n != 1 {
		t.Errorf("COPILOT_HOME appears %d times", n)
	}
	env := readEnvDump(t, dump)
	if env["COPILOT_HOME"] != "/state/copilot" {
		t.Errorf("COPILOT_HOME = %q", env["COPILOT_HOME"])
	}
	if _, ok := env["COPILOT_GITHUB_TOKEN"]; ok {
		t.Error("COPILOT_GITHUB_TOKEN must not be passed to hook")
	}
}

func TestRunPromptDoneKillsHungProcessGroup(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")
	hookPath := writeScript(t, dir, "hook", fmt.Sprintf("sleep 60 &\necho $! > %q\nwait\n", pidFile))

	var rec logRecorder
	start := time.Now()
	res := RunPromptDone(context.Background(), Config{Hook: hookPath, Timeout: 300 * time.Millisecond, Workspace: dir}, Meta{}, rec.logf)
	elapsed := time.Since(start)

	if !res.TimedOut || res.Err == nil {
		t.Fatalf("expected timeout, got %+v", res)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("hung hook not bounded: %s", elapsed)
	}
	if !strings.Contains(rec.joined(), "timed out") {
		t.Fatalf("expected timeout log, got %q", rec.joined())
	}
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("child pid not recorded: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		if err := syscall.Kill(pid, 0); err != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("grandchild %d survived process group kill", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestRunPromptDoneNonZeroExitFailsOpen(t *testing.T) {
	dir := t.TempDir()
	hookPath := writeScript(t, dir, "hook", "echo 'hub unreachable' >&2\nexit 3\n")
	var rec logRecorder
	res := RunPromptDone(context.Background(), Config{Hook: hookPath, Timeout: 5 * time.Second, Workspace: dir}, Meta{}, rec.logf)
	if !res.Ran || res.Err == nil || res.TimedOut {
		t.Fatalf("unexpected result: %+v", res)
	}
	logs := rec.joined()
	if !strings.Contains(logs, "failed (continuing)") || !strings.Contains(logs, "hub unreachable") {
		t.Fatalf("expected concise fail-open log, got %q", logs)
	}
}

func TestRunPromptDoneMissingBinaryFailsOpen(t *testing.T) {
	var rec logRecorder
	res := RunPromptDone(context.Background(), Config{Hook: "/nonexistent/allot-push", Timeout: time.Second, Workspace: t.TempDir()}, Meta{}, rec.logf)
	if !res.Ran || res.Err == nil {
		t.Fatalf("expected logged failure, got %+v", res)
	}
	if !strings.Contains(rec.joined(), "failed (continuing)") {
		t.Fatalf("expected fail-open log, got %q", rec.joined())
	}
}

func TestRunPromptDoneRunsAfterParentCancel(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "ran")
	hookPath := writeScript(t, dir, "hook", "touch "+marker+"\n")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res := RunPromptDone(ctx, Config{Hook: hookPath, Timeout: 5 * time.Second, Workspace: dir}, Meta{}, t.Logf)
	if res.Err != nil {
		t.Fatalf("hook should still run after shutdown signal: %+v", res)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatal("hook did not run with cancelled parent context")
	}
}

func TestResolvePromptDoneHook(t *testing.T) {
	tools := t.TempDir()
	empty := t.TempDir()
	if err := os.MkdirAll(filepath.Join(tools, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(AllotPushPath(tools), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, raw, hub, tools, want string
	}{
		{"unset disabled", "", "", tools, ""},
		{"hub url + binary", "", "https://hub", tools, AllotPushPath(tools)},
		{"hub url without binary", "", "https://hub", empty, ""},
		{"auto", "auto", "", empty, AllotPushPath(empty)},
		{"explicit path", "/usr/local/bin/my-hook", "", tools, "/usr/local/bin/my-hook"},
		{"off beats hub url", "off", "https://hub", tools, ""},
	}
	for _, tc := range cases {
		if got := ResolvePromptDoneHook(tc.raw, tc.hub, tc.tools); got != tc.want {
			t.Errorf("%s: got %q want %q", tc.name, got, tc.want)
		}
	}
}

// Stale parent values of the account metadata never reach the hook.
func TestRunPromptDoneAccountMetadataIsManaged(t *testing.T) {
	dir := t.TempDir()
	dump := filepath.Join(dir, "env.txt")
	hookPath := writeScript(t, dir, "hook", fmt.Sprintf("env > %q\n", dump))
	t.Setenv("ADJUTANT_ACCOUNT", "stale-account")
	t.Setenv("ADJUTANT_PROVIDER", "stale-provider")
	t.Setenv("ADJUTANT_MODEL", "stale-model")
	t.Setenv("ALLOT_ACCOUNT", "allot-b")
	res := RunPromptDone(context.Background(), Config{Hook: hookPath, Timeout: 5 * time.Second, Workspace: dir}, Meta{AgentName: "agent-x"}, t.Logf)
	if !res.Ran || res.Err != nil {
		t.Fatalf("unexpected result: %+v", res)
	}
	env := readEnvDump(t, dump)
	for _, k := range []string{"ADJUTANT_ACCOUNT", "ADJUTANT_PROVIDER", "ADJUTANT_MODEL"} {
		if v, ok := env[k]; ok {
			t.Errorf("env %s = %q, want it unset", k, v)
		}
	}
	if env["ALLOT_ACCOUNT"] != "allot-b" {
		t.Errorf("ALLOT_ACCOUNT = %q, want it passed through", env["ALLOT_ACCOUNT"])
	}
}

// The effective profile's Allot slugs replace stale inherited ALLOT_* (once
// each); without them the inherited values pass through.
func TestRunPromptDoneAllotSlugs(t *testing.T) {
	dir := t.TempDir()
	dump := filepath.Join(dir, "env.txt")
	raw := filepath.Join(dir, "raw.txt")
	hookPath := writeScript(t, dir, "hook", fmt.Sprintf("env > %q\nenv | grep '^ALLOT_' > %q\n", dump, raw))
	t.Setenv("ALLOT_ACCOUNT", "stale-allot")
	t.Setenv("ALLOT_PROVIDER", "stale-provider")

	cfg := Config{Hook: hookPath, Timeout: 5 * time.Second, Workspace: dir}
	meta := Meta{AgentName: "agent-x", Account: "hive-acct", AllotAccount: "allot-slug", AllotProvider: "anthropic-max"}
	if res := RunPromptDone(context.Background(), cfg, meta, t.Logf); !res.Ran || res.Err != nil {
		t.Fatalf("unexpected result: %+v", res)
	}
	env := readEnvDump(t, dump)
	if env["ADJUTANT_ACCOUNT"] != "hive-acct" || env["ALLOT_ACCOUNT"] != "allot-slug" || env["ALLOT_PROVIDER"] != "anthropic-max" {
		t.Errorf("env %v", env)
	}
	data, err := os.ReadFile(raw)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(data), "ALLOT_ACCOUNT="); got != 1 {
		t.Errorf("ALLOT_ACCOUNT appears %d times: %q", got, data)
	}
	if got := strings.Count(string(data), "ALLOT_PROVIDER="); got != 1 {
		t.Errorf("ALLOT_PROVIDER appears %d times: %q", got, data)
	}

	// Only one slug set: the other inherited value passes through.
	meta = Meta{AgentName: "agent-x", AllotProvider: "anthropic-max"}
	if res := RunPromptDone(context.Background(), cfg, meta, t.Logf); !res.Ran || res.Err != nil {
		t.Fatalf("unexpected result: %+v", res)
	}
	env = readEnvDump(t, dump)
	if env["ALLOT_ACCOUNT"] != "stale-allot" || env["ALLOT_PROVIDER"] != "anthropic-max" {
		t.Errorf("env ALLOT_ACCOUNT=%q ALLOT_PROVIDER=%q", env["ALLOT_ACCOUNT"], env["ALLOT_PROVIDER"])
	}

	// No slugs: both inherited values pass through.
	if res := RunPromptDone(context.Background(), cfg, Meta{AgentName: "agent-x"}, t.Logf); !res.Ran || res.Err != nil {
		t.Fatalf("unexpected result: %+v", res)
	}
	env = readEnvDump(t, dump)
	if env["ALLOT_ACCOUNT"] != "stale-allot" || env["ALLOT_PROVIDER"] != "stale-provider" {
		t.Errorf("env ALLOT_ACCOUNT=%q ALLOT_PROVIDER=%q", env["ALLOT_ACCOUNT"], env["ALLOT_PROVIDER"])
	}
}

// ADJUTANT_AGENT_NAME carries the slug and ADJUTANT_AGENT_DISPLAY_NAME the
// display name; stale inherited copies of both never reach the hook.
func TestRunPromptDoneAgentDisplayName(t *testing.T) {
	dir := t.TempDir()
	dump := filepath.Join(dir, "env.txt")
	hookPath := writeScript(t, dir, "hook", fmt.Sprintf("env > %q\n", dump))
	t.Setenv("ADJUTANT_AGENT_NAME", "stale-slug")
	t.Setenv("ADJUTANT_AGENT_DISPLAY_NAME", "Stale Display")
	cfg := Config{Hook: hookPath, Timeout: 5 * time.Second, Workspace: dir}

	meta := Meta{AgentName: "showrunner-lead", AgentDisplayName: "ShowRunner Lead"}
	if res := RunPromptDone(context.Background(), cfg, meta, t.Logf); !res.Ran || res.Err != nil {
		t.Fatalf("unexpected result: %+v", res)
	}
	env := readEnvDump(t, dump)
	if env["ADJUTANT_AGENT_NAME"] != "showrunner-lead" || env["ADJUTANT_AGENT_DISPLAY_NAME"] != "ShowRunner Lead" {
		t.Errorf("ADJUTANT_AGENT_NAME=%q ADJUTANT_AGENT_DISPLAY_NAME=%q", env["ADJUTANT_AGENT_NAME"], env["ADJUTANT_AGENT_DISPLAY_NAME"])
	}

	// No display name: omitted, and the stale inherited one is stripped.
	if res := RunPromptDone(context.Background(), cfg, Meta{AgentName: "agent-x"}, t.Logf); !res.Ran || res.Err != nil {
		t.Fatalf("unexpected result: %+v", res)
	}
	env = readEnvDump(t, dump)
	if v, ok := env["ADJUTANT_AGENT_DISPLAY_NAME"]; ok {
		t.Errorf("ADJUTANT_AGENT_DISPLAY_NAME = %q, want it unset", v)
	}
	if env["ADJUTANT_AGENT_NAME"] != "agent-x" {
		t.Errorf("ADJUTANT_AGENT_NAME = %q, want agent-x", env["ADJUTANT_AGENT_NAME"])
	}
}

func TestEnvAgentDisplayName(t *testing.T) {
	got := strings.Join(Env(Meta{AgentName: "slug", AgentDisplayName: "Display Name"}), "\n") + "\n"
	for _, want := range []string{"ADJUTANT_AGENT_NAME=slug\n", "ADJUTANT_AGENT_DISPLAY_NAME=Display Name\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("Env missing %q in %q", want, got)
		}
	}
	if strings.Contains(strings.Join(Env(Meta{AgentName: "slug"}), "\n"), "ADJUTANT_AGENT_DISPLAY_NAME=") {
		t.Error("Env must omit an empty ADJUTANT_AGENT_DISPLAY_NAME")
	}
}

// ADJUTANT_AGENT_ID is Hive's agent ID; a stale inherited one never reaches
// the hook, also when Hive has none.
func TestRunPromptDoneAgentID(t *testing.T) {
	dir := t.TempDir()
	dump := filepath.Join(dir, "env.txt")
	hookPath := writeScript(t, dir, "hook", fmt.Sprintf("env > %q\n", dump))
	t.Setenv("ADJUTANT_AGENT_ID", "stale-id")
	cfg := Config{Hook: hookPath, Timeout: 5 * time.Second, Workspace: dir}

	for _, id := range []string{"agent-id-1", ""} {
		if res := RunPromptDone(context.Background(), cfg, Meta{AgentName: "slug", AgentID: id}, t.Logf); !res.Ran || res.Err != nil {
			t.Fatalf("unexpected result: %+v", res)
		}
		if got, ok := readEnvDump(t, dump)["ADJUTANT_AGENT_ID"]; got != id || ok != (id != "") {
			t.Errorf("ADJUTANT_AGENT_ID = %q (set: %v), want %q", got, ok, id)
		}
	}
}

// Flow's attribution of the worker attempt passes through unchanged, and
// nothing takes its place when it is unset.
func TestRunPromptDoneFlowAttribution(t *testing.T) {
	dir := t.TempDir()
	dump := filepath.Join(dir, "env.txt")
	hookPath := writeScript(t, dir, "hook", fmt.Sprintf("env > %q\n", dump))
	cfg := Config{Hook: hookPath, Timeout: 5 * time.Second, Workspace: dir}
	want := map[string]string{"FLOW_WORKER_RUN_ID": "run_1", "FLOW_TEAM_ID": "team_1", "FLOW_PROJECT_ID": "proj_1"}
	run := func() map[string]string {
		t.Helper()
		if res := RunPromptDone(context.Background(), cfg, Meta{AgentName: "slug", AgentID: "id"}, t.Logf); !res.Ran || res.Err != nil {
			t.Fatalf("unexpected result: %+v", res)
		}
		return readEnvDump(t, dump)
	}

	for k, v := range want {
		t.Setenv(k, v)
	}
	env := run()
	for k, v := range want {
		if env[k] != v {
			t.Errorf("%s = %q, want %q", k, env[k], v)
		}
	}

	for k := range want {
		if err := os.Unsetenv(k); err != nil { // t.Setenv restores it
			t.Fatal(err)
		}
	}
	env = run()
	for k := range want {
		if v, ok := env[k]; ok {
			t.Errorf("%s = %q, want it unset", k, v)
		}
	}
}

// Only Meta.SingleRun sets ALLOT_SINGLE_RUN; inherited values of it and of
// Flow's proof never reach the hook.
func TestRunPromptDoneSingleRun(t *testing.T) {
	dir := t.TempDir()
	dump := filepath.Join(dir, "env.txt")
	hookPath := writeScript(t, dir, "hook", fmt.Sprintf("env > %q\n", dump))
	t.Setenv("ALLOT_SINGLE_RUN", "spoofed")
	t.Setenv("FLOW_ISOLATED_TRANSCRIPT_STATE", "1")
	cfg := Config{Hook: hookPath, Timeout: 5 * time.Second, Workspace: dir}

	for _, single := range []bool{true, false} {
		if res := RunPromptDone(context.Background(), cfg, Meta{AgentName: "slug", SingleRun: single}, t.Logf); !res.Ran || res.Err != nil {
			t.Fatalf("unexpected result: %+v", res)
		}
		env := readEnvDump(t, dump)
		if got, ok := env["ALLOT_SINGLE_RUN"]; ok != single || (ok && got != "1") {
			t.Errorf("SingleRun %v: ALLOT_SINGLE_RUN = %q (set: %v)", single, got, ok)
		}
		if got, ok := env["FLOW_ISOLATED_TRANSCRIPT_STATE"]; ok {
			t.Errorf("FLOW_ISOLATED_TRANSCRIPT_STATE = %q, want it unset", got)
		}
	}
}
