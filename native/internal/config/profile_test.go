// SPDX-License-Identifier: Apache-2.0

package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func envLoader(env map[string]string) (Config, error) {
	return LoadFromEnv(func(k string) string { return env[k] })
}

func writeSecret(t *testing.T, dir, name, val string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(val+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestAnthropicProviderConfig(t *testing.T) {
	// As on a Lead or worker VM: the default sign-in share holds a different
	// key for the ref. The test sets its own share and must never read it.
	simulateHostSignIn(t, map[string]string{"anthropic-api-key": "sk-ant-api-host-share"})
	share := t.TempDir()
	dir := t.TempDir()
	writeSecret(t, dir, "anthropic-api-key", "sk-ant-api-test")
	writeSecret(t, dir, "oat", "sk-ant-oat01-test")

	cfg, err := envLoader(map[string]string{
		"ADJUTANT_PROVIDER":               "anthropic",
		"ADJUTANT_ANTHROPIC_MODEL":        "claude-opus-5-5",
		"ADJUTANT_ANTHROPIC_API_KEY_FILE": filepath.Join(dir, "anthropic-api-key"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Harness != HarnessAnthropicLoop || cfg.OpenAIBaseURL != AnthropicBaseURL || cfg.OpenAIAPIKey != "sk-ant-api-test" || cfg.OpenAIModel != "claude-opus-5-5" {
		t.Fatalf("unexpected anthropic config: harness=%q base=%q model=%q", cfg.Harness, cfg.OpenAIBaseURL, cfg.OpenAIModel)
	}
	if cfg.AnthropicMaxTokens != 64000 || cfg.AnthropicThinking != "adaptive" || !cfg.AnthropicPromptCache || cfg.AnthropicAuthScheme != "x-api-key" {
		t.Fatalf("unexpected anthropic defaults: max=%d thinking=%q cache=%v scheme=%q", cfg.AnthropicMaxTokens, cfg.AnthropicThinking, cfg.AnthropicPromptCache, cfg.AnthropicAuthScheme)
	}
	if cfg.AnthropicServerCompaction {
		t.Fatal("server-side compaction must be off unless ADJUTANT_ANTHROPIC_SERVER_COMPACTION enables it")
	}

	// credential_ref resolves under ADJUTANT_SECRETS_DIR.
	cfg, err = envLoader(map[string]string{
		"ADJUTANT_PROVIDER": "anthropic", "ADJUTANT_OPENAI_MODEL": "m",
		"ADJUTANT_SECRETS_DIR": dir, "ADJUTANT_AUTH_SHARE_DIR": share, "ADJUTANT_CREDENTIAL_REF": "anthropic-api-key",
	})
	if err != nil || cfg.OpenAIAPIKey != "sk-ant-api-test" || cfg.CredentialRef != "anthropic-api-key" {
		t.Fatalf("credential_ref: err=%v ref=%q", err, cfg.CredentialRef)
	}

	// Keyless with default base URL is refused; keyless custom gateway is allowed.
	if _, err := envLoader(map[string]string{"ADJUTANT_PROVIDER": "anthropic", "ADJUTANT_OPENAI_MODEL": "m"}); err == nil {
		t.Fatal("expected key required with default anthropic base URL")
	}
	cfg, err = envLoader(map[string]string{"ADJUTANT_PROVIDER": "anthropic", "ADJUTANT_OPENAI_MODEL": "m", "ADJUTANT_ANTHROPIC_BASE_URL": "https://gateway.example.invalid/anthropic/"})
	if err != nil || cfg.OpenAIBaseURL != "https://gateway.example.invalid/anthropic" || cfg.OpenAIAPIKey != "" {
		t.Fatalf("keyless gateway: err=%v base=%q", err, cfg.OpenAIBaseURL)
	}

	// Subscription OAuth tokens are refused without echoing the token.
	_, err = envLoader(map[string]string{"ADJUTANT_PROVIDER": "anthropic", "ADJUTANT_OPENAI_MODEL": "m", "ADJUTANT_ANTHROPIC_API_KEY_FILE": filepath.Join(dir, "oat")})
	if err == nil || strings.Contains(err.Error(), "oat01-test") {
		t.Fatalf("expected sk-ant-oat refusal, got %v", err)
	}

	// Bad knobs.
	for k, v := range map[string]string{"ADJUTANT_ANTHROPIC_AUTH_SCHEME": "basic", "ADJUTANT_ANTHROPIC_THINKING": "always", "ADJUTANT_ANTHROPIC_EFFORT": "extreme"} {
		if _, err := envLoader(map[string]string{"ADJUTANT_PROVIDER": "anthropic", "ADJUTANT_OPENAI_MODEL": "m", "ADJUTANT_ANTHROPIC_BASE_URL": "https://g.example.invalid", k: v}); err == nil {
			t.Fatalf("%s=%s: expected error", k, v)
		}
	}
	// anthropic-loop harness requires provider anthropic.
	if _, err := envLoader(map[string]string{"ADJUTANT_HARNESS": "anthropic-loop", "ADJUTANT_OPENAI_BASE_URL": "http://x/v1", "ADJUTANT_OPENAI_MODEL": "m"}); !errors.Is(err, ErrInvalidProvider) {
		t.Fatalf("expected ErrInvalidProvider, got %v", err)
	}
}

func TestExtraBodyEnv(t *testing.T) {
	base := map[string]string{"ADJUTANT_OPENAI_BASE_URL": "http://x/v1", "ADJUTANT_OPENAI_MODEL": "m"}
	env := func(extra string) map[string]string {
		m := map[string]string{"ADJUTANT_EXTRA_BODY": extra}
		for k, v := range base {
			m[k] = v
		}
		return m
	}
	cfg, err := envLoader(env(`{"chat_template_kwargs":{"thinking":true},"seed":7}`))
	if err != nil || len(cfg.ExtraBody) != 2 {
		t.Fatalf("extra body: %v %v", cfg.ExtraBody, err)
	}
	for _, k := range []string{"model", "messages", "tools"} {
		if _, err := envLoader(env(`{"` + k + `":1}`)); err == nil {
			t.Fatalf("extra_body key %q must be refused", k)
		}
	}
	if _, err := envLoader(env(`[1]`)); err == nil {
		t.Fatal("non-object extra body must be refused")
	}
}

func TestKeylessOpenAICompatibleAnyHostPort(t *testing.T) {
	for _, u := range []string{"http://gpu-box:11434/v1", "https://10.1.2.3:8443/v1", "http://[fd00::1]:8080/v1"} {
		cfg, err := envLoader(map[string]string{"ADJUTANT_OPENAI_BASE_URL": u, "ADJUTANT_OPENAI_MODEL": "m"})
		if err != nil || cfg.OpenAIAPIKey != "" {
			t.Fatalf("%s: err=%v", u, err)
		}
	}
	for _, u := range []string{"ftp://h/v1", "http:///v1", "http://user:pw@h/v1", "http://h:99999/v1"} {
		if _, err := envLoader(map[string]string{"ADJUTANT_OPENAI_BASE_URL": u, "ADJUTANT_OPENAI_MODEL": "m"}); err == nil {
			t.Fatalf("%s: expected invalid base URL", u)
		}
	}
}

func TestLocalModeLoopbackRewrite(t *testing.T) {
	cases := map[string]string{
		"http://localhost:11434/v1":    "http://host.docker.internal:11434/v1",
		"http://127.0.0.1:8080/v1":     "http://host.docker.internal:8080/v1",
		"http://[::1]:8080/v1":         "http://host.docker.internal:8080/v1",
		"https://api.localhost/v1":     "https://host.docker.internal/v1",
		"http://gpu-box:11434/v1":      "http://gpu-box:11434/v1",
		"https://api.example.invalid/": "https://api.example.invalid/",
	}
	for in, want := range cases {
		if got := RewriteLoopback(in, "host.docker.internal"); got != want {
			t.Fatalf("RewriteLoopback(%q) = %q, want %q", in, got, want)
		}
	}
	if HostGateway("podman") != "host.containers.internal" || HostGateway("docker") != "host.docker.internal" || HostGateway("gw.example.invalid") != "gw.example.invalid" {
		t.Fatal("HostGateway mapping")
	}

	// Rewrite applies only when ADJUTANT_LOCAL_MODE is set (and truthy).
	cfg, err := envLoader(map[string]string{"ADJUTANT_OPENAI_BASE_URL": "http://localhost:11434/v1", "ADJUTANT_OPENAI_MODEL": "m"})
	if err != nil || cfg.OpenAIBaseURL != "http://localhost:11434/v1" {
		t.Fatalf("no local mode: %q %v", cfg.OpenAIBaseURL, err)
	}
	cfg, err = envLoader(map[string]string{"ADJUTANT_OPENAI_BASE_URL": "http://localhost:11434/v1", "ADJUTANT_OPENAI_MODEL": "m", "ADJUTANT_LOCAL_MODE": "false"})
	if err != nil || cfg.OpenAIBaseURL != "http://localhost:11434/v1" {
		t.Fatalf("local mode false: %q %v", cfg.OpenAIBaseURL, err)
	}
	cfg, err = envLoader(map[string]string{"ADJUTANT_OPENAI_BASE_URL": "http://localhost:11434/v1", "ADJUTANT_OPENAI_MODEL": "m", "ADJUTANT_LOCAL_MODE": "podman"})
	if err != nil || cfg.OpenAIBaseURL != "http://host.containers.internal:11434/v1" {
		t.Fatalf("local mode podman: %q %v", cfg.OpenAIBaseURL, err)
	}
}

func TestApplyProfile(t *testing.T) {
	simulateHostSignIn(t, map[string]string{"anthropic-api-key": "sk-ant-api-host-share", "novita-api-key": "nv-host-share"})
	share := t.TempDir()
	dir := t.TempDir()
	writeSecret(t, dir, "anthropic-api-key", "sk-ant-api-test")
	writeSecret(t, dir, "novita-api-key", "nv-test")

	unresolved := func(env map[string]string) Config {
		t.Helper()
		env["ADJUTANT_SECRETS_DIR"] = dir
		env["ADJUTANT_AUTH_SHARE_DIR"] = share
		env["HIVE_URL"] = "http://hive.example.invalid"
		cfg, err := parse(func(k string) (string, bool) { v, ok := env[k]; return v, ok })
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}

	// anthropic-api profile switches an env openai-compatible config.
	cfg := unresolved(map[string]string{"ADJUTANT_OPENAI_BASE_URL": "http://x/v1", "ADJUTANT_OPENAI_API_KEY": "env-key"})
	var p Profile
	if err := json.Unmarshal([]byte(`{"account":"anthropic-main","account_kind":"anthropic-api","runtime":"adjutant-native","harness":"anthropic-loop","provider":"anthropic","model":"claude-opus-5-5","credential_ref":"anthropic-api-key","settings":{"context_window":200000,"temperature":0.5,"extra_body":{"metadata":{"user_id":"a"}}},"profile_revision":7,"restart_requested_revision":5}`), &p); err != nil {
		t.Fatal(err)
	}
	if err := cfg.ApplyProfile(&p); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Finalize(); err != nil {
		t.Fatal(err)
	}
	if cfg.Provider != ProviderAnthropic || cfg.Harness != HarnessAnthropicLoop || cfg.OpenAIBaseURL != AnthropicBaseURL ||
		cfg.OpenAIAPIKey != "sk-ant-api-test" || cfg.OpenAIModel != "claude-opus-5-5" || cfg.ContextWindow != 200000 ||
		cfg.Temperature == nil || *cfg.Temperature != 0.5 || len(cfg.ExtraBody) != 1 || cfg.ProfileRevision != 7 || cfg.Account != "anthropic-main" {
		t.Fatalf("profile not applied: provider=%q harness=%q base=%q key_ok=%v model=%q window=%d temp=%v extra=%d revision=%d account=%q",
			cfg.Provider, cfg.Harness, cfg.OpenAIBaseURL, cfg.OpenAIAPIKey == "sk-ant-api-test", cfg.OpenAIModel, cfg.ContextWindow, cfg.Temperature, len(cfg.ExtraBody), cfg.ProfileRevision, cfg.Account)
	}

	// openai-compatible profile without credential_ref is keyless even if env had a key.
	cfg = unresolved(map[string]string{"ADJUTANT_OPENAI_API_KEY": "env-key"})
	if err := cfg.ApplyProfile(&Profile{Runtime: "adjutant-native", Harness: "openai-loop", Provider: "openai-compatible", Model: "qwen3", BaseURL: "http://gpu-box:11434/v1/", Settings: ProfileSettings{EchoReasoningContent: boolPtr(true)}}); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Finalize(); err != nil {
		t.Fatal(err)
	}
	if cfg.OpenAIAPIKey != "" || cfg.OpenAIBaseURL != "http://gpu-box:11434/v1" || !cfg.EchoReasoningContent {
		t.Fatalf("keyless profile: key=%v base=%q echo=%v", cfg.OpenAIAPIKey != "", cfg.OpenAIBaseURL, cfg.EchoReasoningContent)
	}

	// openai-compatible with credential_ref.
	cfg = unresolved(map[string]string{})
	if err := cfg.ApplyProfile(&Profile{Provider: "openai-compatible", BaseURL: "https://api.novita.ai/openai", CredentialRef: "novita-api-key"}); err != nil || cfg.OpenAIAPIKey != "nv-test" {
		t.Fatalf("credential_ref: %v", err)
	}
	if cfg.OpenAIAPIKeyFile != filepath.Join(cfg.SecretsDir, "novita-api-key") {
		t.Errorf("key file %q: the clients would not read a renewed key", cfg.OpenAIAPIKeyFile)
	}
	// A profile without credential_ref drops the file with the key.
	if err := cfg.ApplyProfile(&Profile{Provider: "openai-compatible", BaseURL: "http://gpu-box:11434/v1"}); err != nil || cfg.OpenAIAPIKeyFile != "" {
		t.Errorf("key file %q after a keyless profile (%v)", cfg.OpenAIAPIKeyFile, err)
	}
	keyFile := filepath.Join(t.TempDir(), "access-token")
	if err := os.WriteFile(keyFile, []byte("tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if cfg = unresolved(map[string]string{"ADJUTANT_OPENAI_API_KEY_FILE": keyFile}); cfg.OpenAIAPIKey != "tok" || cfg.OpenAIAPIKeyFile != keyFile {
		t.Errorf("ADJUTANT_OPENAI_API_KEY_FILE: key %v file %q", cfg.OpenAIAPIKey == "tok", cfg.OpenAIAPIKeyFile)
	}

	// Errors.
	bad := []Profile{
		{Runtime: "adjutant-acp", Harness: "claude-agent-acp", Provider: "anthropic"},
		{Provider: "github-copilot"},
		{Provider: "google", Harness: "anthropic-loop"},
		{Provider: "openai-compatible", BaseURL: "file:///etc/passwd"},
		{Provider: "openai-compatible", BaseURL: "http://h/v1", CredentialRef: "../etc/passwd"},
		{Provider: "openai-compatible", BaseURL: "http://h/v1", Settings: ProfileSettings{ExtraBody: map[string]json.RawMessage{"model": json.RawMessage(`"x"`)}}},
	}
	for i, bp := range bad {
		cfg := unresolved(map[string]string{})
		if err := cfg.ApplyProfile(&bp); !errors.Is(err, ErrProfile) {
			t.Fatalf("bad profile %d: expected ErrProfile, got %v", i, err)
		}
	}
	// Missing secret is a plain (retryable) error.
	cfg = unresolved(map[string]string{})
	if err := cfg.ApplyProfile(&Profile{Provider: "anthropic", CredentialRef: "missing"}); err == nil || errors.Is(err, ErrProfile) {
		t.Fatalf("missing secret: %v", err)
	}
	// A nil profile is a no-op.
	if err := cfg.ApplyProfile(nil); err != nil {
		t.Fatal(err)
	}
}

func TestApplyProfileCompactThreshold(t *testing.T) {
	apply := func(t *testing.T, settings string) (Config, error) {
		t.Helper()
		cfg, err := envLoader(map[string]string{
			"ADJUTANT_OPENAI_BASE_URL":   "http://x/v1",
			"ADJUTANT_OPENAI_MODEL":      "m",
			"ADJUTANT_COMPACT_THRESHOLD": "0.6",
		})
		if err != nil {
			t.Fatal(err)
		}
		var p Profile
		if err := json.Unmarshal([]byte(`{"settings":`+settings+`}`), &p); err != nil {
			t.Fatal(err)
		}
		err = cfg.ApplyProfile(&p)
		return cfg, err
	}

	for _, tc := range []struct {
		name, settings string
		want           float64
	}{
		{"override", `{"compact_threshold":0.5}`, 0.5},
		{"absent keeps env", `{}`, 0.6},
		{"upper bound", `{"compact_threshold":1}`, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := apply(t, tc.settings)
			if err != nil {
				t.Fatal(err)
			}
			if err := cfg.Finalize(); err != nil {
				t.Fatal(err)
			}
			if cfg.CompactThreshold != tc.want {
				t.Fatalf("CompactThreshold = %v, want %v", cfg.CompactThreshold, tc.want)
			}
		})
	}

	for _, v := range []string{"0", "-0.5", "1.01", "75"} {
		t.Run("reject "+v, func(t *testing.T) {
			_, err := apply(t, `{"compact_threshold":`+v+`}`)
			if !errors.Is(err, ErrProfile) || !strings.Contains(err.Error(), "settings.compact_threshold") {
				t.Fatalf("expected ErrProfile naming settings.compact_threshold, got %v", err)
			}
		})
	}
}

func boolPtr(b bool) *bool { return &b }

func TestApplyProfileMaxOutputTokens(t *testing.T) {
	apply := func(t *testing.T, settings string) (Config, error) {
		t.Helper()
		cfg, err := envLoader(map[string]string{
			"ADJUTANT_OPENAI_BASE_URL":      "http://x/v1",
			"ADJUTANT_OPENAI_MODEL":         "m",
			"ADJUTANT_ANTHROPIC_MAX_TOKENS": "32000",
		})
		if err != nil {
			t.Fatal(err)
		}
		var p Profile
		if err := json.Unmarshal([]byte(`{"settings":`+settings+`}`), &p); err != nil {
			t.Fatal(err)
		}
		err = cfg.ApplyProfile(&p)
		return cfg, err
	}
	for settings, want := range map[string][2]int{
		`{"max_output_tokens":65536}`: {65536, 65536},
		`{"max_output_tokens":null}`:  {0, 32000},
		`{}`:                          {0, 32000},
	} {
		cfg, err := apply(t, settings)
		if err != nil || cfg.MaxOutputTokens != want[0] || cfg.AnthropicMaxTokens != want[1] {
			t.Errorf("%s: max=%d anthropic=%d err=%v, want %v", settings, cfg.MaxOutputTokens, cfg.AnthropicMaxTokens, err, want)
		}
	}
	for _, v := range []string{"0", "-1", "10.5", `"8192"`, "true", "{}", "99999999999999999999"} {
		if _, err := apply(t, `{"max_output_tokens":`+v+`}`); !errors.Is(err, ErrProfile) || !strings.Contains(err.Error(), "settings.max_output_tokens") {
			t.Errorf("%s: expected ErrProfile naming settings.max_output_tokens, got %v", v, err)
		}
	}
}
