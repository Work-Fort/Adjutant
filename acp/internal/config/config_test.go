// SPDX-License-Identifier: Apache-2.0

package config

import (
	"bytes"
	"crypto/tls"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLoadFromEnvAgyDefaultsAndTLS13(t *testing.T) {
	env := map[string]string{
		"ADJUTANT_STATE_DIR": "/var/state",
		"ADJUTANT_TLS_CERT":  "/etc/tls/cert.pem",
		"ADJUTANT_TLS_KEY":   "/etc/tls/key.pem",
	}

	cfg, err := LoadFromEnv(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("LoadFromEnv: %v", err)
	}
	if cfg.GeminiDir != "/var/state/gemini" {
		t.Fatalf("unexpected GeminiDir: %q", cfg.GeminiDir)
	}
	wantSentinel := filepath.Join("/var/state/gemini", "antigravity-cli", "antigravity-oauth-token")
	if cfg.AuthSentinel != wantSentinel {
		t.Fatalf("unexpected AuthSentinel: %q", cfg.AuthSentinel)
	}
	if len(cfg.ACPArgs) < 4 || cfg.ACPArgs[0] != "acp" || cfg.ACPArgs[1] != "--stdio" {
		t.Fatalf("unexpected ACPArgs: %v", cfg.ACPArgs)
	}
	if cfg.HiveTLS.CertFile != "/etc/tls/cert.pem" {
		t.Fatalf("expected fallback TLS cert: %+v", cfg.HiveTLS)
	}

	tc, err := BuildTLSConfig(TLSConfig{})
	if err != nil {
		t.Fatalf("BuildTLSConfig: %v", err)
	}
	if tc.MinVersion != tls.VersionTLS13 {
		t.Fatalf("expected TLS 1.3 MinVersion, got %x", tc.MinVersion)
	}
}

func TestLoadFromEnvToolsDirResolution(t *testing.T) {
	toolsDir := t.TempDir()
	binDir := filepath.Join(toolsDir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	// Without <ToolsDir>/bin/agy present, falls back to /usr/local/bin/agy.
	cfg, err := LoadFromEnv(func(k string) string {
		if k == "ADJUTANT_TOOLS_DIR" {
			return toolsDir
		}
		return ""
	})
	if err != nil {
		t.Fatalf("LoadFromEnv: %v", err)
	}
	if cfg.ToolsDir != toolsDir {
		t.Fatalf("expected ToolsDir=%q, got %q", toolsDir, cfg.ToolsDir)
	}
	if cfg.ACPBin != "/usr/local/bin/agy" {
		t.Fatalf("expected fallback /usr/local/bin/agy, got %q", cfg.ACPBin)
	}

	// When <ToolsDir>/bin/agy exists, ADJUTANT_ACP_BIN unset prefers it.
	toolsAgy := filepath.Join(binDir, "agy")
	if err := os.WriteFile(toolsAgy, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	cfg, err = LoadFromEnv(func(k string) string {
		if k == "ADJUTANT_TOOLS_DIR" {
			return toolsDir
		}
		return ""
	})
	if err != nil {
		t.Fatalf("LoadFromEnv: %v", err)
	}
	if cfg.ACPBin != toolsAgy {
		t.Fatalf("expected %q, got %q", toolsAgy, cfg.ACPBin)
	}

	// Explicit ADJUTANT_ACP_BIN overrides ToolsDir resolution.
	cfg, err = LoadFromEnv(func(k string) string {
		switch k {
		case "ADJUTANT_TOOLS_DIR":
			return toolsDir
		case "ADJUTANT_ACP_BIN":
			return "/custom/agy"
		default:
			return ""
		}
	})
	if err != nil {
		t.Fatalf("LoadFromEnv: %v", err)
	}
	if cfg.ACPBin != "/custom/agy" {
		t.Fatalf("expected /custom/agy, got %q", cfg.ACPBin)
	}
}

func TestLoadFromEnvAgentNameAndClaudePreset(t *testing.T) {
	toolsDir := t.TempDir()
	binDir := filepath.Join(toolsDir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	claudeACP := filepath.Join(binDir, "claude-agent-acp")
	claudeCLI := filepath.Join(binDir, "claude")
	for _, p := range []string{claudeACP, claudeCLI} {
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatalf("WriteFile(%s): %v", p, err)
		}
	}

	// Default AgentName in standard mode.
	cfg, err := LoadFromEnv(func(string) string { return "" })
	if err != nil {
		t.Fatalf("LoadFromEnv: %v", err)
	}
	if cfg.AgentName != "adjutant-acp" {
		t.Fatalf("expected default AgentName adjutant-acp, got %q", cfg.AgentName)
	}
	if cfg.HiveMemoryMaxBytes != 16384 {
		t.Fatalf("expected default HiveMemoryMaxBytes 16384, got %d", cfg.HiveMemoryMaxBytes)
	}

	if cfg.HiveTeamMemoryMaxBytes != 8192 {
		t.Fatalf("expected default HiveTeamMemoryMaxBytes 8192, got %d", cfg.HiveTeamMemoryMaxBytes)
	}
	if cfg.HiveOrgMemoryMaxBytes != 8192 || cfg.HiveProjectMemoryMaxBytes != 8192 {
		t.Fatalf("expected default org/project memory max 8192, got %d/%d", cfg.HiveOrgMemoryMaxBytes, cfg.HiveProjectMemoryMaxBytes)
	}

	// Custom memory budget overrides.
	memCfg, err := LoadFromEnv(func(k string) string {
		if k == "ADJUTANT_HIVE_MEMORY_MAX_BYTES" {
			return "4096"
		}
		if k == "ADJUTANT_HIVE_TEAM_MEMORY_MAX_BYTES" {
			return "0"
		}
		if k == "ADJUTANT_HIVE_ORG_MEMORY_MAX_BYTES" {
			return "2048"
		}
		if k == "ADJUTANT_HIVE_PROJECT_MEMORY_MAX_BYTES" {
			return "-1"
		}
		return ""
	})
	if err != nil {
		t.Fatalf("LoadFromEnv(memory max): %v", err)
	}
	if memCfg.HiveMemoryMaxBytes != 4096 {
		t.Fatalf("expected HiveMemoryMaxBytes 4096, got %d", memCfg.HiveMemoryMaxBytes)
	}
	if memCfg.HiveTeamMemoryMaxBytes != 0 {
		t.Fatalf("expected HiveTeamMemoryMaxBytes 0, got %d", memCfg.HiveTeamMemoryMaxBytes)
	}
	if memCfg.HiveOrgMemoryMaxBytes != 2048 || memCfg.HiveProjectMemoryMaxBytes != -1 {
		t.Fatalf("expected org/project memory max 2048/-1, got %d/%d", memCfg.HiveOrgMemoryMaxBytes, memCfg.HiveProjectMemoryMaxBytes)
	}

	// Shared cluster credential paths override AuthSentinel defaults when API key is unset.
	sharedClaudeCfg, err := LoadFromEnv(func(k string) string {
		switch k {
		case "ADJUTANT_ACP_MODE":
			return "claude-agent-acp"
		case "ADJUTANT_CLAUDE_CREDENTIALS_FILE":
			return "/run/workfort-auth/claude/.credentials.json"
		default:
			return ""
		}
	})
	if err != nil {
		t.Fatalf("LoadFromEnv(shared claude): %v", err)
	}
	if sharedClaudeCfg.AuthSentinel != "/run/workfort-auth/claude/.credentials.json" {
		t.Fatalf("expected shared Claude sentinel, got %q", sharedClaudeCfg.AuthSentinel)
	}

	sharedAgyCfg, err := LoadFromEnv(func(k string) string {
		switch k {
		case "ADJUTANT_ACP_MODE":
			return "agy"
		case "ADJUTANT_GEMINI_TOKEN_FILE":
			return "/run/workfort-auth/gemini/antigravity-oauth-token"
		default:
			return ""
		}
	})
	if err != nil {
		t.Fatalf("LoadFromEnv(shared agy): %v", err)
	}
	if sharedAgyCfg.AuthSentinel != "/run/workfort-auth/gemini/antigravity-oauth-token" {
		t.Fatalf("expected shared Gemini sentinel, got %q", sharedAgyCfg.AuthSentinel)
	}

	// claude-agent-acp preset with OAuth credential sentinel.
	for _, mode := range []string{"claude-agent-acp", "claude"} {
		env := map[string]string{
			"ADJUTANT_AGENT_NAME": "agent-sandbox-claude-acp",
			"ADJUTANT_STATE_DIR":  "/var/state",
			"ADJUTANT_TOOLS_DIR":  toolsDir,
			"ADJUTANT_ACP_MODE":   mode,
		}
		cfg, err = LoadFromEnv(func(k string) string { return env[k] })
		if err != nil {
			t.Fatalf("LoadFromEnv(%s): %v", mode, err)
		}
		if cfg.AgentName != "agent-sandbox-claude-acp" {
			t.Fatalf("expected custom AgentName, got %q", cfg.AgentName)
		}
		if cfg.ACPBin != claudeACP {
			t.Fatalf("expected %q, got %q", claudeACP, cfg.ACPBin)
		}
		if cfg.ClaudeCodeExecutable != claudeCLI {
			t.Fatalf("expected %q, got %q", claudeCLI, cfg.ClaudeCodeExecutable)
		}
		if cfg.ClaudeConfigDir != "/var/state/claude" {
			t.Fatalf("expected /var/state/claude, got %q", cfg.ClaudeConfigDir)
		}
		wantSentinel := filepath.Join("/var/state/claude", ".credentials.json")
		if cfg.AuthSentinel != wantSentinel {
			t.Fatalf("expected %q, got %q", wantSentinel, cfg.AuthSentinel)
		}
		if len(cfg.ACPArgs) != 0 {
			t.Fatalf("expected empty ACPArgs for %s, got %v", mode, cfg.ACPArgs)
		}
	}

	// ANTHROPIC_API_KEY_FILE skips OAuth sentinel gate cleanly.
	keyFile := filepath.Join(t.TempDir(), "anthropic.key")
	if err := os.WriteFile(keyFile, []byte("sk-ant-test\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(key): %v", err)
	}
	cfg, err = LoadFromEnv(func(k string) string {
		switch k {
		case "ADJUTANT_ACP_MODE":
			return "claude-agent-acp"
		case "ANTHROPIC_API_KEY_FILE":
			return keyFile
		default:
			return ""
		}
	})
	if err != nil {
		t.Fatalf("LoadFromEnv(api-key): %v", err)
	}
	if cfg.AnthropicAPIKey != "sk-ant-test" {
		t.Fatalf("expected AnthropicAPIKey sk-ant-test, got %q", cfg.AnthropicAPIKey)
	}
	if cfg.AuthSentinel != "" {
		t.Fatalf("expected empty AuthSentinel with API key, got %q", cfg.AuthSentinel)
	}

	// Refuses Claude subscription OAuth token in ANTHROPIC_API_KEY.
	_, err = LoadFromEnv(func(k string) string {
		if k == "ANTHROPIC_API_KEY" {
			return "sk-ant-oat01-example"
		}
		return ""
	})
	if err == nil || !strings.Contains(err.Error(), "sk-ant-oat") {
		t.Fatalf("expected sk-ant-oat refusal error, got %v", err)
	}
}

func TestLoadFromEnvAuthKeeperDefaultsAndOverrides(t *testing.T) {
	toolsDir := t.TempDir()
	binDir := filepath.Join(toolsDir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	claudeCLI := filepath.Join(binDir, "claude")
	if err := os.WriteFile(claudeCLI, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Default keeper fallbacks derive output path from ADJUTANT_CLAUDE_CREDENTIALS_FILE
	// and resolve ClaudeCodeExecutable from ADJUTANT_TOOLS_DIR even in default ADJUTANT_ACP_MODE.
	env := map[string]string{
		"ADJUTANT_AUTH_KEEPER":             "true",
		"ADJUTANT_TOOLS_DIR":               toolsDir,
		"ADJUTANT_CLAUDE_CREDENTIALS_FILE": "/run/workfort-auth-rw/claude/.credentials.json",
	}
	cfg, err := LoadFromEnv(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("LoadFromEnv(keeper fallback): %v", err)
	}
	if !cfg.AuthKeeper {
		t.Fatal("expected AuthKeeper=true")
	}
	if cfg.AuthKeeperInterval != 15*time.Second || cfg.AuthKeeperRefreshLead != 5*time.Minute || cfg.AuthKeeperRefreshTimeout != 2*time.Minute || cfg.AuthKeeperOutputMode != 0o600 {
		t.Fatalf("unexpected keeper defaults: interval=%s lead=%s timeout=%s mode=%o", cfg.AuthKeeperInterval, cfg.AuthKeeperRefreshLead, cfg.AuthKeeperRefreshTimeout, cfg.AuthKeeperOutputMode)
	}
	if cfg.AuthKeeperClaudeOut != "/run/workfort-auth-rw/claude/.credentials.json" {
		t.Fatalf("unexpected AuthKeeperClaudeOut: %q", cfg.AuthKeeperClaudeOut)
	}
	if cfg.ClaudeCodeExecutable != claudeCLI {
		t.Fatalf("expected keeper ClaudeCodeExecutable %q, got %q", claudeCLI, cfg.ClaudeCodeExecutable)
	}

	// Explicit keeper output, mode, intervals, and custom claude args win.
	env["ADJUTANT_AUTH_KEEPER"] = "1"
	env["ADJUTANT_AUTH_KEEPER_INTERVAL"] = "30s"
	env["ADJUTANT_AUTH_KEEPER_REFRESH_LEAD"] = "10m"
	env["ADJUTANT_AUTH_KEEPER_REFRESH_TIMEOUT"] = "90s"
	env["ADJUTANT_AUTH_KEEPER_OUTPUT_MODE"] = "0640"
	env["ADJUTANT_AUTH_KEEPER_CLAUDE_OUT"] = "/custom/claude.json"
	env["ADJUTANT_AUTH_KEEPER_CLAUDE_ARGS"] = "-p --no-session-persistence ping"

	cfg, err = LoadFromEnv(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("LoadFromEnv(keeper overrides): %v", err)
	}
	if cfg.AuthKeeperInterval != 30*time.Second || cfg.AuthKeeperRefreshLead != 10*time.Minute || cfg.AuthKeeperRefreshTimeout != 90*time.Second || cfg.AuthKeeperOutputMode != 0o640 {
		t.Fatalf("unexpected keeper overrides: interval=%s lead=%s timeout=%s mode=%o", cfg.AuthKeeperInterval, cfg.AuthKeeperRefreshLead, cfg.AuthKeeperRefreshTimeout, cfg.AuthKeeperOutputMode)
	}
	if cfg.AuthKeeperClaudeOut != "/custom/claude.json" {
		t.Fatalf("unexpected custom keeper out: %q", cfg.AuthKeeperClaudeOut)
	}
	if len(cfg.AuthKeeperClaudeArgs) != 3 || cfg.AuthKeeperClaudeArgs[2] != "ping" {
		t.Fatalf("unexpected AuthKeeperClaudeArgs: %v", cfg.AuthKeeperClaudeArgs)
	}
}

func TestLoadFromLookupSharkfinHandle(t *testing.T) {
	lookupMap := func(m map[string]string) func(string) (string, bool) {
		return func(k string) (string, bool) {
			v, ok := m[k]
			return v, ok
		}
	}

	// Unset leaves SharkfinHandleSet=false and guardrail defaults active.
	cfg, err := LoadFromLookup(lookupMap(map[string]string{}))
	if err != nil || cfg.SharkfinHandleSet || cfg.SharkfinHandle != "" {
		t.Fatalf("expected unset handle defaults, got set=%v handle=%q err=%v", cfg.SharkfinHandleSet, cfg.SharkfinHandle, err)
	}
	if cfg.IdleTurnTimeout != 5*time.Minute || cfg.BashDefaultTimeoutMS != 120000 || cfg.BashMaxTimeoutMS != 300000 || cfg.PreemptGrace != 15*time.Second {
		t.Fatalf("unexpected guardrail defaults: idle=%s defMS=%d maxMS=%d grace=%s", cfg.IdleTurnTimeout, cfg.BashDefaultTimeoutMS, cfg.BashMaxTimeoutMS, cfg.PreemptGrace)
	}

	// Explicitly set empty value sets SharkfinHandleSet=true so claim is skipped.
	cfg, err = LoadFromLookup(lookupMap(map[string]string{"ADJUTANT_SHARKFIN_HANDLE": ""}))
	if err != nil || !cfg.SharkfinHandleSet || cfg.SharkfinHandle != "" {
		t.Fatalf("expected explicit empty override, got set=%v handle=%q err=%v", cfg.SharkfinHandleSet, cfg.SharkfinHandle, err)
	}

	// Custom value overrides derived handle.
	cfg, err = LoadFromLookup(lookupMap(map[string]string{"ADJUTANT_SHARKFIN_HANDLE": "showrunner"}))
	if err != nil || !cfg.SharkfinHandleSet || cfg.SharkfinHandle != "showrunner" {
		t.Fatalf("expected custom handle, got set=%v handle=%q err=%v", cfg.SharkfinHandleSet, cfg.SharkfinHandle, err)
	}
}

func TestPromptDoneHookConfig(t *testing.T) {
	tools := t.TempDir()
	if err := os.MkdirAll(filepath.Join(tools, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	load := func(extra map[string]string) Config {
		t.Helper()
		env := map[string]string{"ADJUTANT_TOOLS_DIR": tools}
		for k, v := range extra {
			env[k] = v
		}
		cfg, err := LoadFromEnv(func(k string) string { return env[k] })
		if err != nil {
			t.Fatalf("LoadFromEnv: %v", err)
		}
		return cfg
	}

	cfg := load(nil)
	if cfg.PromptDoneHook != "" || cfg.PromptDoneTimeout != 15*time.Second || len(cfg.PromptDoneArgs) != 0 {
		t.Fatalf("hook must be disabled by default: hook=%q timeout=%v args=%q", cfg.PromptDoneHook, cfg.PromptDoneTimeout, cfg.PromptDoneArgs)
	}
	if cfg := load(map[string]string{"ALLOT_HUB_URL": "https://hub"}); cfg.PromptDoneHook != "" {
		t.Fatalf("hub URL without staged binary must stay disabled, got %q", cfg.PromptDoneHook)
	}
	allot := filepath.Join(tools, "bin", "allot-push")
	if cfg := load(map[string]string{"ADJUTANT_PROMPT_DONE_HOOK": "auto"}); cfg.PromptDoneHook != allot {
		t.Fatalf("auto: got %q want %q", cfg.PromptDoneHook, allot)
	}
	if err := os.WriteFile(allot, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if cfg := load(map[string]string{"ALLOT_HUB_URL": "https://hub"}); cfg.PromptDoneHook != allot {
		t.Fatalf("hub URL + staged binary: got %q want %q", cfg.PromptDoneHook, allot)
	}
	if cfg := load(map[string]string{"ALLOT_HUB_URL": "https://hub", "ADJUTANT_PROMPT_DONE_HOOK": "none"}); cfg.PromptDoneHook != "" {
		t.Fatalf("explicit none must win: %q", cfg.PromptDoneHook)
	}
	cfg = load(map[string]string{
		"ADJUTANT_PROMPT_DONE_HOOK":    "/opt/hook",
		"ADJUTANT_PROMPT_DONE_ARGS":    "--once",
		"ADJUTANT_PROMPT_DONE_TIMEOUT": "2s",
	})
	if cfg.PromptDoneHook != "/opt/hook" || cfg.PromptDoneTimeout != 2*time.Second || len(cfg.PromptDoneArgs) != 1 {
		t.Fatalf("explicit hook config not applied: hook=%q timeout=%v args=%q", cfg.PromptDoneHook, cfg.PromptDoneTimeout, cfg.PromptDoneArgs)
	}
}

func TestFlowWorkerConfig(t *testing.T) {
	cfg, err := LoadFromEnv(func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	if cfg.WorkerMode() || cfg.FlowWorkItemID != "" || cfg.FlowInstanceID != "" {
		t.Fatalf("worker mode must be off by default: work_item=%q instance=%q", cfg.FlowWorkItemID, cfg.FlowInstanceID)
	}
	if cfg.FlowBin != "flow" || cfg.WorkerTimeout != 2*time.Hour || cfg.PromptTimeout != 15*time.Minute ||
		cfg.IdleTurnTimeout != 5*time.Minute || cfg.FlowRetryAttempts != 5 || cfg.FlowRetryInterval != 2*time.Second ||
		cfg.WorkerWrapup != 5*time.Minute {
		t.Fatalf("unexpected worker defaults: bin=%q worker=%v prompt=%v idle=%v attempts=%d interval=%v wrapup=%v", cfg.FlowBin, cfg.WorkerTimeout, cfg.PromptTimeout, cfg.IdleTurnTimeout, cfg.FlowRetryAttempts, cfg.FlowRetryInterval, cfg.WorkerWrapup)
	}

	env := map[string]string{
		"FLOW_WORK_ITEM_ID":            " wi_env ",
		"FLOW_INSTANCE_ID":             "ins_env",
		"ADJUTANT_FLOW_BIN":            "/opt/flow",
		"ADJUTANT_WORKER_TIMEOUT":      "90m",
		"ADJUTANT_WORKER_WRAPUP":       "0",
		"ADJUTANT_FLOW_RETRY_ATTEMPTS": "7",
		"ADJUTANT_FLOW_RETRY_INTERVAL": "500ms",
	}
	cfg, err = LoadFromEnv(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.WorkerMode() || cfg.FlowWorkItemID != "wi_env" || cfg.FlowInstanceID != "ins_env" || cfg.FlowBin != "/opt/flow" ||
		cfg.WorkerTimeout != 90*time.Minute || cfg.WorkerWrapup != 0 || cfg.FlowRetryAttempts != 7 || cfg.FlowRetryInterval != 500*time.Millisecond {
		t.Fatalf("unexpected worker env config: work_item=%q instance=%q bin=%q worker=%v wrapup=%v attempts=%d interval=%v", cfg.FlowWorkItemID, cfg.FlowInstanceID, cfg.FlowBin, cfg.WorkerTimeout, cfg.WorkerWrapup, cfg.FlowRetryAttempts, cfg.FlowRetryInterval)
	}

	// Flags override env; empty flags keep env values.
	cfg.ApplyWorkerOverrides("", "")
	if cfg.FlowWorkItemID != "wi_env" || cfg.FlowInstanceID != "ins_env" {
		t.Fatalf("empty overrides must not clear env values: work_item=%q instance=%q", cfg.FlowWorkItemID, cfg.FlowInstanceID)
	}
	cfg.ApplyWorkerOverrides("wi_flag", " ins_flag ")
	if cfg.FlowWorkItemID != "wi_flag" || cfg.FlowInstanceID != "ins_flag" {
		t.Fatalf("flag overrides not applied: work_item=%q instance=%q", cfg.FlowWorkItemID, cfg.FlowInstanceID)
	}

	// --work-item alone enables worker mode.
	var plain Config
	plain.ApplyWorkerOverrides("wi_only", "")
	if !plain.WorkerMode() {
		t.Fatal("--work-item must enable worker mode")
	}
}

func TestLoadFromEnvExpectedRuntimes(t *testing.T) {
	cases := []struct {
		name     string
		env      map[string]string
		wantOne  string
		wantList []string
	}{
		{"agy default", map[string]string{"ADJUTANT_ACP_MODE": "agy"}, "acp", []string{"acp", "agy", "antigravity"}},
		{"claude default", map[string]string{"ADJUTANT_ACP_MODE": "claude", "ANTHROPIC_API_KEY": "k"}, "acp", []string{"acp", "claude", "claude-agent-acp"}},
		{"claude-agent-acp default", map[string]string{"ADJUTANT_ACP_MODE": "claude-agent-acp", "ANTHROPIC_API_KEY": "k"}, "acp", []string{"acp", "claude", "claude-agent-acp"}},
		{"explicit overrides mode", map[string]string{"ADJUTANT_ACP_MODE": "agy", "ADJUTANT_EXPECTED_RUNTIME": " acp "}, "acp", []string{"acp"}},
		{"explicit custom", map[string]string{"ADJUTANT_ACP_MODE": "claude", "ANTHROPIC_API_KEY": "k", "ADJUTANT_EXPECTED_RUNTIME": "agy"}, "agy", []string{"agy"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.env["ADJUTANT_STATE_DIR"] = t.TempDir()
			cfg, err := LoadFromEnv(func(k string) string { return tc.env[k] })
			if err != nil {
				t.Fatalf("LoadFromEnv: %v", err)
			}
			if cfg.ExpectedRuntime != tc.wantOne {
				t.Fatalf("ExpectedRuntime = %q, want %q", cfg.ExpectedRuntime, tc.wantOne)
			}
			if strings.Join(cfg.ExpectedRuntimes, ",") != strings.Join(tc.wantList, ",") {
				t.Fatalf("ExpectedRuntimes = %v, want %v", cfg.ExpectedRuntimes, tc.wantList)
			}
			for _, bad := range []string{"openai", ""} {
				for _, rt := range cfg.ExpectedRuntimes {
					if rt == bad {
						t.Fatalf("ExpectedRuntimes %v must not contain %q", cfg.ExpectedRuntimes, bad)
					}
				}
			}
		})
	}
}

func TestAgentProvider(t *testing.T) {
	for _, tc := range []struct{ explicit, mode, want string }{
		{"", "claude", "anthropic"},
		{"", "claude-agent-acp", "anthropic"},
		{"", "agy", "google"},
		{"", "generic", ""},
		{" Google ", "generic", "google"},
		{"openai", "generic", "openai-compatible"},
		{"github-copilot", "claude", "github-copilot"},
		{"", "copilot", "github-copilot"},
		{"", "grok", "xai"},
		{"xai", "claude", "xai"},
		{"grok", "grok", "xai"},
		{"https://llm.example.invalid", "claude", ""},
	} {
		if got := agentProvider(tc.explicit, tc.mode); got != tc.want {
			t.Errorf("agentProvider(%q, %q) = %q, want %q", tc.explicit, tc.mode, got, tc.want)
		}
	}
}

func TestScheduleLimits(t *testing.T) {
	load := func(env map[string]string) [3]int {
		t.Helper()
		cfg, err := LoadFromEnv(func(k string) string { return env[k] })
		if err != nil {
			t.Fatal(err)
		}
		return [3]int{cfg.CronMaxSchedules, int(cfg.CronMinInterval / time.Second), cfg.CronMaxPromptBytes}
	}
	if got := load(map[string]string{}); got != [3]int{10, 300, 8192} {
		t.Errorf("defaults: %v", got)
	}
	if got := load(map[string]string{
		"ADJUTANT_CRON_MAX_SCHEDULES": "0", "ADJUTANT_CRON_MIN_INTERVAL": "1m", "ADJUTANT_CRON_MAX_PROMPT_BYTES": "100",
	}); got != [3]int{0, 60, 100} {
		t.Errorf("overrides: %v", got)
	}
	if got := load(map[string]string{"ADJUTANT_CRON_MIN_INTERVAL": "-1m"}); got[1] != 300 {
		t.Errorf("negative interval: %v", got)
	}
}

func TestRecentMessageLimits(t *testing.T) {
	env := map[string]string{}
	for _, c := range []struct {
		max, bytes         string
		wantMax, wantBytes int
	}{{"", "", 20, 4096}, {"0", "100", 0, 100}, {"5", "-1", 5, -1}} {
		env["ADJUTANT_RECENT_MESSAGES_MAX"], env["ADJUTANT_RECENT_MESSAGES_MAX_BYTES"] = c.max, c.bytes
		cfg, err := LoadFromEnv(func(k string) string { return env[k] })
		if err != nil {
			t.Fatal(err)
		}
		if cfg.RecentMessagesMax != c.wantMax || cfg.RecentMessagesMaxBytes != c.wantBytes {
			t.Errorf("%q, %q: %d messages, %d bytes", c.max, c.bytes, cfg.RecentMessagesMax, cfg.RecentMessagesMaxBytes)
		}
	}
}

func TestWorkerTimeoutDefault2hAndUnlimitedZero(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	for _, tc := range []struct {
		value string
		want  time.Duration
		warns bool
	}{
		{"", 2 * time.Hour, false},
		{" ", 2 * time.Hour, false},
		{"soon", 2 * time.Hour, true},
		{"90", 2 * time.Hour, true},
		{"0", 0, false},
		{"0s", 0, false},
		{"0m", 0, false},
		{"0h", 0, false},
		{"unlimited", 0, false},
		{"Unlimited", 0, false},
		{" NONE ", 0, false},
		{"none", 0, false},
		{"90m", 90 * time.Minute, false},
		{"-5m", 2 * time.Hour, true},
	} {
		buf.Reset()
		env := map[string]string{"ADJUTANT_WORKER_TIMEOUT": tc.value}
		cfg, err := LoadFromEnv(func(k string) string { return env[k] })
		if err != nil {
			t.Fatal(err)
		}
		if cfg.WorkerTimeout != tc.want {
			t.Errorf("ADJUTANT_WORKER_TIMEOUT=%q: got %s, want %s", tc.value, cfg.WorkerTimeout, tc.want)
		}
		if got := strings.Contains(buf.String(), "warning: ADJUTANT_WORKER_TIMEOUT"); got != tc.warns {
			t.Errorf("ADJUTANT_WORKER_TIMEOUT=%q: warned %t, want %t: %q", tc.value, got, tc.warns, buf.String())
		}
	}
}

func TestSessionStartTimeout(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  time.Duration
	}{
		{"", DefaultSessionStartTimeout},
		{"2m", 2 * time.Minute},
		{"45s", 45 * time.Second},
		{"0", DefaultSessionStartTimeout},
		{"-10s", DefaultSessionStartTimeout},
		{"soon", DefaultSessionStartTimeout},
	} {
		cfg, err := LoadFromEnv(func(k string) string {
			if k == "ADJUTANT_SESSION_START_TIMEOUT" {
				return tc.value
			}
			return ""
		})
		if err != nil {
			t.Fatal(err)
		}
		if cfg.SessionStartTimeout != tc.want {
			t.Errorf("ADJUTANT_SESSION_START_TIMEOUT=%q: SessionStartTimeout = %s, want %s", tc.value, cfg.SessionStartTimeout, tc.want)
		}
	}
	if DefaultSessionStartTimeout != 90*time.Second {
		t.Fatalf("DefaultSessionStartTimeout = %s, want 1m30s", DefaultSessionStartTimeout)
	}
}

func TestWorkerAuthRetryWait(t *testing.T) {
	for value, want := range map[string]time.Duration{"": 30 * time.Second, "0": 0, "-1s": 0, "1m": time.Minute, "soon": 30 * time.Second} {
		env := map[string]string{"ADJUTANT_WORKER_AUTH_RETRY_WAIT": value}
		cfg, err := LoadFromEnv(func(k string) string { return env[k] })
		if err != nil {
			t.Fatal(err)
		}
		if cfg.WorkerAuthRetryWait != want {
			t.Errorf("ADJUTANT_WORKER_AUTH_RETRY_WAIT=%q: got %s, want %s", value, cfg.WorkerAuthRetryWait, want)
		}
	}
}
