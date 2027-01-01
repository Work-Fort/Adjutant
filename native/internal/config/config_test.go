// SPDX-License-Identifier: Apache-2.0

package config

import (
	"bytes"
	"crypto/tls"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLoadFromEnvDefaultsAndSecretFiles(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "openai.key")
	if err := os.WriteFile(keyPath, []byte("test-key-from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	env := map[string]string{
		"ADJUTANT_OPENAI_BASE_URL":     "http://localhost:8080/v1/",
		"ADJUTANT_OPENAI_MODEL":        "local-model",
		"ADJUTANT_OPENAI_API_KEY_FILE": keyPath,
		"ADJUTANT_TLS_CERT":            "/etc/certs/client.pem",
		"ADJUTANT_TLS_KEY":             "/etc/certs/client.key",
		"ADJUTANT_TLS_CA":              "/etc/certs/ca.pem",
	}

	cfg, err := LoadFromEnv(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("LoadFromEnv: %v", err)
	}
	if cfg.OpenAIBaseURL != "http://localhost:8080/v1" {
		t.Fatalf("unexpected base URL: %q", cfg.OpenAIBaseURL)
	}
	if cfg.OpenAIAPIKey != "test-key-from-file" {
		t.Fatalf("unexpected api key: %q", cfg.OpenAIAPIKey)
	}
	if cfg.HiveTLS.CertFile != "/etc/certs/client.pem" || cfg.OpenAITLS.CAFile != "/etc/certs/ca.pem" {
		t.Fatalf("expected fallback TLS paths to propagate: hive=%+v openai=%+v", cfg.HiveTLS, cfg.OpenAITLS)
	}
	if cfg.ReasoningBudgetTokens != 4096 || cfg.CompactReasoningBudgetTokens != 512 || cfg.CompactMaxBytes != 8192 {
		t.Fatalf("unexpected defaults: budget=%d compact_budget=%d compact_max=%d", cfg.ReasoningBudgetTokens, cfg.CompactReasoningBudgetTokens, cfg.CompactMaxBytes)
	}
	if cfg.AgentName != "adjutant-native" {
		t.Fatalf("expected default AgentName adjutant-native, got %q", cfg.AgentName)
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
	if cfg.BootstrapFileSet {
		t.Fatal("expected BootstrapFileSet false when ADJUTANT_BOOTSTRAP_FILE is unset")
	}

	env["ADJUTANT_AGENT_NAME"] = "agent-sandbox-openai"
	env["ADJUTANT_HIVE_MEMORY_MAX_BYTES"] = "8192"
	env["ADJUTANT_HIVE_TEAM_MEMORY_MAX_BYTES"] = "0"
	env["ADJUTANT_HIVE_ORG_MEMORY_MAX_BYTES"] = "2048"
	env["ADJUTANT_HIVE_PROJECT_MEMORY_MAX_BYTES"] = "-1"
	env["ADJUTANT_BOOTSTRAP_FILE"] = "/tmp/custom-bootstrap.md"
	cfg, err = LoadFromEnv(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("LoadFromEnv with ADJUTANT_AGENT_NAME: %v", err)
	}
	if !cfg.BootstrapFileSet || cfg.BootstrapFile != "/tmp/custom-bootstrap.md" {
		t.Fatalf("expected custom BootstrapFileSet=true, got set=%v file=%q", cfg.BootstrapFileSet, cfg.BootstrapFile)
	}
	if cfg.AgentName != "agent-sandbox-openai" {
		t.Fatalf("expected custom AgentName agent-sandbox-openai, got %q", cfg.AgentName)
	}
	if cfg.HiveMemoryMaxBytes != 8192 {
		t.Fatalf("expected custom HiveMemoryMaxBytes 8192, got %d", cfg.HiveMemoryMaxBytes)
	}
	if cfg.HiveTeamMemoryMaxBytes != 0 {
		t.Fatalf("expected custom HiveTeamMemoryMaxBytes 0, got %d", cfg.HiveTeamMemoryMaxBytes)
	}
	if cfg.HiveOrgMemoryMaxBytes != 2048 || cfg.HiveProjectMemoryMaxBytes != -1 {
		t.Fatalf("expected custom org/project memory max 2048/-1, got %d/%d", cfg.HiveOrgMemoryMaxBytes, cfg.HiveProjectMemoryMaxBytes)
	}
}

func TestBuildTLSConfigRequiresPair(t *testing.T) {
	if _, err := BuildTLSConfig(TLSConfig{CertFile: "/tmp/only-cert.pem"}); err == nil {
		t.Fatal("expected error when only CertFile is set")
	}

	tc, err := BuildTLSConfig(TLSConfig{})
	if err != nil {
		t.Fatalf("BuildTLSConfig(empty): %v", err)
	}
	if tc.MinVersion != tls.VersionTLS13 {
		t.Fatalf("expected TLS 1.3 MinVersion, got %x", tc.MinVersion)
	}
}

func TestLoadFromLookupSharkfinHandle(t *testing.T) {
	lookupMap := func(m map[string]string) func(string) (string, bool) {
		return func(k string) (string, bool) {
			v, ok := m[k]
			return v, ok
		}
	}

	cfg, err := LoadFromLookup(lookupMap(map[string]string{"ADJUTANT_OPENAI_BASE_URL": "http://127.0.0.1:8080/v1", "ADJUTANT_OPENAI_MODEL": "m"}))
	if err != nil || cfg.SharkfinHandleSet || cfg.SharkfinHandle != "" {
		t.Fatalf("expected unset handle defaults, got set=%v handle=%q err=%v", cfg.SharkfinHandleSet, cfg.SharkfinHandle, err)
	}
	if cfg.PreemptGrace != 15*time.Second {
		t.Fatalf("unexpected PreemptGrace default: %s", cfg.PreemptGrace)
	}

	cfg, err = LoadFromLookup(lookupMap(map[string]string{"ADJUTANT_OPENAI_BASE_URL": "http://127.0.0.1:8080/v1", "ADJUTANT_OPENAI_MODEL": "m", "ADJUTANT_SHARKFIN_HANDLE": ""}))
	if err != nil || !cfg.SharkfinHandleSet || cfg.SharkfinHandle != "" {
		t.Fatalf("expected explicit empty override, got set=%v handle=%q err=%v", cfg.SharkfinHandleSet, cfg.SharkfinHandle, err)
	}

	cfg, err = LoadFromLookup(lookupMap(map[string]string{"ADJUTANT_OPENAI_BASE_URL": "http://127.0.0.1:8080/v1", "ADJUTANT_OPENAI_MODEL": "m", "ADJUTANT_SHARKFIN_HANDLE": "showrunner"}))
	if err != nil || !cfg.SharkfinHandleSet || cfg.SharkfinHandle != "showrunner" {
		t.Fatalf("expected custom handle, got set=%v handle=%q err=%v", cfg.SharkfinHandleSet, cfg.SharkfinHandle, err)
	}
}

func TestPromptDoneHookConfig(t *testing.T) {
	tools := t.TempDir()
	if err := os.MkdirAll(filepath.Join(tools, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	base := map[string]string{
		"ADJUTANT_OPENAI_BASE_URL": "http://localhost:8080/v1",
		"ADJUTANT_OPENAI_MODEL":    "m",
		"ADJUTANT_TOOLS_DIR":       tools,
	}
	load := func(extra map[string]string) Config {
		t.Helper()
		env := map[string]string{}
		for k, v := range base {
			env[k] = v
		}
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
	if err := os.WriteFile(allot, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if cfg := load(map[string]string{"ALLOT_HUB_URL": "https://hub"}); cfg.PromptDoneHook != allot {
		t.Fatalf("hub URL + staged binary: got %q want %q", cfg.PromptDoneHook, allot)
	}
	if cfg := load(map[string]string{"ALLOT_HUB_URL": "https://hub", "ADJUTANT_PROMPT_DONE_HOOK": "off"}); cfg.PromptDoneHook != "" {
		t.Fatalf("explicit off must win: %q", cfg.PromptDoneHook)
	}
	cfg = load(map[string]string{
		"ADJUTANT_PROMPT_DONE_HOOK":    "/opt/hook",
		"ADJUTANT_PROMPT_DONE_ARGS":    " --once  --quiet ",
		"ADJUTANT_PROMPT_DONE_TIMEOUT": "3s",
	})
	if cfg.PromptDoneHook != "/opt/hook" || cfg.PromptDoneTimeout != 3*time.Second ||
		len(cfg.PromptDoneArgs) != 2 || cfg.PromptDoneArgs[0] != "--once" || cfg.PromptDoneArgs[1] != "--quiet" {
		t.Fatalf("explicit hook config not applied: hook=%q timeout=%v args=%q", cfg.PromptDoneHook, cfg.PromptDoneTimeout, cfg.PromptDoneArgs)
	}
}

func TestProviderPresets(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "gemini.key")
	if err := os.WriteFile(keyPath, []byte("AIza-test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	load := func(env map[string]string) (Config, error) {
		return LoadFromEnv(func(k string) string { return env[k] })
	}

	// Default and aliases.
	for _, v := range []string{"", "openai-compatible", "openai", " OpenAI "} {
		cfg, err := load(map[string]string{"ADJUTANT_PROVIDER": v, "ADJUTANT_OPENAI_BASE_URL": "http://x/v1", "ADJUTANT_OPENAI_MODEL": "m"})
		if err != nil || cfg.Provider != ProviderOpenAICompatible {
			t.Fatalf("provider %q: got %q err=%v", v, cfg.Provider, err)
		}
	}
	// openai-compatible still requires a base URL.
	if _, err := load(map[string]string{"ADJUTANT_OPENAI_MODEL": "m"}); err == nil {
		t.Fatal("expected base URL required for openai-compatible")
	}

	// google: default base URL, key file required.
	cfg, err := load(map[string]string{"ADJUTANT_PROVIDER": "google", "ADJUTANT_OPENAI_MODEL": "gemini-2.5-pro", "ADJUTANT_OPENAI_API_KEY_FILE": keyPath})
	if err != nil {
		t.Fatalf("google: %v", err)
	}
	if cfg.Provider != ProviderGoogle || cfg.OpenAIBaseURL != GoogleOpenAIBaseURL || cfg.OpenAIAPIKey != "AIza-test" {
		t.Fatalf("google preset not applied: provider=%q base=%q keyset=%v", cfg.Provider, cfg.OpenAIBaseURL, cfg.OpenAIAPIKey != "")
	}
	// Alias key file and explicit base URL override.
	cfg, err = load(map[string]string{"ADJUTANT_PROVIDER": "google", "ADJUTANT_OPENAI_MODEL": "m", "ADJUTANT_GOOGLE_API_KEY_FILE": keyPath, "ADJUTANT_OPENAI_BASE_URL": "https://proxy.example.invalid/v1beta/openai/"})
	if err != nil || cfg.OpenAIAPIKey != "AIza-test" || cfg.OpenAIBaseURL != "https://proxy.example.invalid/v1beta/openai" {
		t.Fatalf("alias key file / base override: %+v err=%v", cfg.OpenAIBaseURL, err)
	}
	// Missing key, env-value key, and empty key file are refused.
	if _, err := load(map[string]string{"ADJUTANT_PROVIDER": "google", "ADJUTANT_OPENAI_MODEL": "m"}); err == nil || !strings.Contains(err.Error(), "ADJUTANT_OPENAI_API_KEY_FILE") {
		t.Fatalf("expected missing key file error, got %v", err)
	}
	if _, err := load(map[string]string{"ADJUTANT_PROVIDER": "google", "ADJUTANT_OPENAI_MODEL": "m", "ADJUTANT_OPENAI_API_KEY": "AIza-env"}); err == nil || strings.Contains(err.Error(), "AIza-env") {
		t.Fatalf("expected env-value key refusal without echoing it, got %v", err)
	}
	empty := filepath.Join(dir, "empty.key")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := load(map[string]string{"ADJUTANT_PROVIDER": "google", "ADJUTANT_OPENAI_MODEL": "m", "ADJUTANT_GOOGLE_API_KEY_FILE": empty}); err == nil {
		t.Fatal("expected empty key file error")
	}

	// Reserved and unknown providers.
	for _, v := range []string{"github-copilot", "gemini", "bogus"} {
		_, err := load(map[string]string{"ADJUTANT_PROVIDER": v, "ADJUTANT_OPENAI_BASE_URL": "http://x/v1", "ADJUTANT_OPENAI_MODEL": "m"})
		if !errors.Is(err, ErrInvalidProvider) {
			t.Fatalf("provider %q: expected ErrInvalidProvider, got %v", v, err)
		}
	}
	if _, err := ParseProvider("github-copilot"); err == nil || !strings.Contains(err.Error(), "reserved") {
		t.Fatalf("github-copilot must be rejected as reserved: %v", err)
	}
}

func TestLLMRetryConfig(t *testing.T) {
	env := map[string]string{"ADJUTANT_OPENAI_BASE_URL": "http://x/v1", "ADJUTANT_OPENAI_MODEL": "m"}
	cfg, err := LoadFromEnv(func(k string) string { return env[k] })
	if err != nil || cfg.LLMMaxRetries != 4 || cfg.LLMRetryMaxDelay != 60*time.Second {
		t.Fatalf("defaults: retries=%d delay=%s err=%v", cfg.LLMMaxRetries, cfg.LLMRetryMaxDelay, err)
	}
	env["ADJUTANT_LLM_MAX_RETRIES"] = "-3"
	env["ADJUTANT_LLM_RETRY_MAX_DELAY"] = "2m"
	cfg, err = LoadFromEnv(func(k string) string { return env[k] })
	if err != nil || cfg.LLMMaxRetries != 0 || cfg.LLMRetryMaxDelay != 2*time.Minute {
		t.Fatalf("overrides: retries=%d delay=%s err=%v", cfg.LLMMaxRetries, cfg.LLMRetryMaxDelay, err)
	}
}

func TestEchoReasoningContentConfig(t *testing.T) {
	base := map[string]string{
		"ADJUTANT_OPENAI_BASE_URL": "https://api.novita.ai/openai",
		"ADJUTANT_OPENAI_MODEL":    "moonshotai/kimi-k2-thinking",
	}
	load := func(v string) (Config, error) {
		env := map[string]string{}
		for k, val := range base {
			env[k] = val
		}
		env["ADJUTANT_OPENAI_ECHO_REASONING_CONTENT"] = v
		return LoadFromEnv(func(k string) string { return env[k] })
	}
	if cfg, err := load(""); err != nil || cfg.EchoReasoningContent {
		t.Fatalf("default must be off: %+v %v", cfg.EchoReasoningContent, err)
	}
	if cfg, err := load("true"); err != nil || !cfg.EchoReasoningContent {
		t.Fatalf("true must enable: %v", err)
	}
	if _, err := load("maybe"); err == nil {
		t.Fatal("invalid boolean must be a config error")
	}
}

func TestBackgroundJobLimits(t *testing.T) {
	load := func(env map[string]string) Config {
		t.Helper()
		env["ADJUTANT_OPENAI_BASE_URL"] = "http://localhost/v1"
		env["ADJUTANT_OPENAI_MODEL"] = "m"
		cfg, err := LoadFromEnv(func(k string) string { return env[k] })
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	cfg := load(map[string]string{})
	if cfg.BgMaxJobs != 4 || cfg.BgTimeout != 30*time.Minute || cfg.BgMaxTimeout != 2*time.Hour || cfg.BgLogMaxBytes != 10<<20 {
		t.Errorf("defaults: %d %s %s %d", cfg.BgMaxJobs, cfg.BgTimeout, cfg.BgMaxTimeout, cfg.BgLogMaxBytes)
	}
	cfg = load(map[string]string{
		"ADJUTANT_BG_MAX_JOBS": "0", "ADJUTANT_BG_TIMEOUT": "5m", "ADJUTANT_BG_MAX_TIMEOUT": "0s", "ADJUTANT_BG_LOG_MAX_BYTES": "100000",
	})
	if cfg.BgMaxJobs != 0 || cfg.BgTimeout != 5*time.Minute || cfg.BgMaxTimeout != 2*time.Hour || cfg.BgLogMaxBytes != 100000 {
		t.Errorf("overrides: %d %s %s %d", cfg.BgMaxJobs, cfg.BgTimeout, cfg.BgMaxTimeout, cfg.BgLogMaxBytes)
	}
}

func TestScheduleLimits(t *testing.T) {
	load := func(env map[string]string) [3]int {
		t.Helper()
		env["ADJUTANT_OPENAI_BASE_URL"] = "http://localhost/v1"
		env["ADJUTANT_OPENAI_MODEL"] = "m"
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
}

func TestRecentMessageLimits(t *testing.T) {
	env := map[string]string{"ADJUTANT_OPENAI_BASE_URL": "http://localhost:11434/v1", "ADJUTANT_OPENAI_MODEL": "m"}
	load := func() Config {
		t.Helper()
		cfg, err := LoadFromEnv(func(k string) string { return env[k] })
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	if cfg := load(); cfg.RecentMessagesMax != 20 || cfg.RecentMessagesMaxBytes != 4096 {
		t.Fatalf("defaults: %d messages, %d bytes", cfg.RecentMessagesMax, cfg.RecentMessagesMaxBytes)
	}
	env["ADJUTANT_RECENT_MESSAGES_MAX"], env["ADJUTANT_RECENT_MESSAGES_MAX_BYTES"] = "0", "100"
	if cfg := load(); cfg.RecentMessagesMax != 0 || cfg.RecentMessagesMaxBytes != 100 {
		t.Fatalf("overrides: %d messages, %d bytes", cfg.RecentMessagesMax, cfg.RecentMessagesMaxBytes)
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
		env := map[string]string{"ADJUTANT_OPENAI_BASE_URL": "http://localhost/v1", "ADJUTANT_OPENAI_MODEL": "m", "ADJUTANT_WORKER_TIMEOUT": tc.value}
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

func TestWorkerWrapup(t *testing.T) {
	for value, want := range map[string]time.Duration{"": 5 * time.Minute, "0": 0, "90s": 90 * time.Second, "-1m": 0, "junk": 5 * time.Minute} {
		env := map[string]string{
			"ADJUTANT_OPENAI_BASE_URL": "http://localhost/v1",
			"ADJUTANT_OPENAI_MODEL":    "m",
			"ADJUTANT_WORKER_WRAPUP":   value,
		}
		cfg, err := LoadFromEnv(func(k string) string { return env[k] })
		if err != nil {
			t.Fatal(err)
		}
		if cfg.WorkerWrapup != want {
			t.Errorf("ADJUTANT_WORKER_WRAPUP=%q: got %s, want %s", value, cfg.WorkerWrapup, want)
		}
	}
}

func TestWorkerAuthRetryWait(t *testing.T) {
	for value, want := range map[string]time.Duration{"": 30 * time.Second, "0": 0, "-1s": 0, "1m": time.Minute, "soon": 30 * time.Second} {
		env := map[string]string{"ADJUTANT_OPENAI_BASE_URL": "http://localhost/v1", "ADJUTANT_OPENAI_MODEL": "m", "ADJUTANT_WORKER_AUTH_RETRY_WAIT": value}
		cfg, err := LoadFromEnv(func(k string) string { return env[k] })
		if err != nil {
			t.Fatal(err)
		}
		if cfg.WorkerAuthRetryWait != want {
			t.Errorf("ADJUTANT_WORKER_AUTH_RETRY_WAIT=%q: got %s, want %s", value, cfg.WorkerAuthRetryWait, want)
		}
	}
}
