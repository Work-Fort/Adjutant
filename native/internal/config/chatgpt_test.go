// SPDX-License-Identifier: Apache-2.0

package config

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/native/internal/drain"
)

// fakeJWT builds an unsigned JWT with the given claims (only the payload is
// read).
func fakeJWT(t *testing.T, claims map[string]any) string {
	t.Helper()
	payload, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(`{"alg":"none"}`)) + "." + enc(payload) + ".sig"
}

// hiveChatGPTProfile is the profile Hive v0.25+ returns for an openai-chatgpt
// account (#workfort#812, #workfort#842).
const hiveChatGPTProfile = `{
	"account": "chatgpt-plan",
	"account_kind": "openai-chatgpt",
	"runtime": "adjutant-native",
	"harness": "responses-loop",
	"provider": "openai-chatgpt",
	"model": "gpt-5.5",
	"base_url": "",
	"credential_ref": "chatgpt-plan",
	"settings": {"context_window": 272000, "compact_threshold": 0.8, "reasoning_effort": "high", "compact_reasoning_effort": "low"},
	"profile_revision": 3
}`

func chatGPTProfile(t *testing.T) *Profile {
	t.Helper()
	var p Profile
	if err := json.Unmarshal([]byte(hiveChatGPTProfile), &p); err != nil {
		t.Fatal(err)
	}
	return &p
}

// openAIEnv is an env config of another provider, whose settings must not
// leak into the ChatGPT plan.
func openAIEnv(t *testing.T, dir string) Config {
	t.Helper()
	writeSecret(t, dir, "api-key", "sk-proj-test")
	cfg, err := envLoader(map[string]string{
		"ADJUTANT_OPENAI_BASE_URL":               "https://llm.example.test/v1",
		"ADJUTANT_OPENAI_MODEL":                  "m",
		"ADJUTANT_OPENAI_API_KEY_FILE":           filepath.Join(dir, "api-key"),
		"ADJUTANT_HARNESS":                       "openai-loop",
		"ADJUTANT_EXTRA_BODY":                    `{"top_k":5}`,
		"ADJUTANT_OPENAI_ECHO_REASONING_CONTENT": "true",
		"ADJUTANT_SECRETS_DIR":                   dir,
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg.Temperature, cfg.TopP, cfg.MaxOutputTokens = new(float64), new(float64), 100
	return cfg
}

func TestHiveChatGPTProfileContract(t *testing.T) {
	dir := t.TempDir()
	token := fakeJWT(t, map[string]any{"scope": "openid " + ChatGPTTokenScope})
	writeSecret(t, dir, "chatgpt-plan", token)
	cfg := openAIEnv(t, dir)
	if err := cfg.ApplyProfile(chatGPTProfile(t)); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Finalize(); err != nil {
		t.Fatal(err)
	}
	if cfg.Provider != ProviderOpenAIChatGPT || cfg.Harness != HarnessResponsesLoop || cfg.OpenAIBaseURL != OpenAIChatGPTBaseURL || !cfg.PlanUsage {
		t.Fatalf("provider=%q harness=%q base=%q plan=%v", cfg.Provider, cfg.Harness, cfg.OpenAIBaseURL, cfg.PlanUsage)
	}
	if cfg.OpenAIAPIKey != token || cfg.OpenAIAPIKeyFile != filepath.Join(dir, "chatgpt-plan") || cfg.CredentialRef != "chatgpt-plan" {
		t.Fatalf("credential: file=%q ref=%q", cfg.OpenAIAPIKeyFile, cfg.CredentialRef)
	}
	if cfg.ContextWindow != 272000 || cfg.CompactThreshold != 0.8 || cfg.ReasoningEffort != "high" || cfg.CompactReasoningEffort != "low" || cfg.OpenAIModel != "gpt-5.5" || cfg.Account != "chatgpt-plan" {
		t.Fatalf("settings: window=%d threshold=%g effort=%q compact_effort=%q model=%q account=%q", cfg.ContextWindow, cfg.CompactThreshold, cfg.ReasoningEffort, cfg.CompactReasoningEffort, cfg.OpenAIModel, cfg.Account)
	}
	if cfg.ExtraBody != nil || cfg.EchoReasoningContent || cfg.Temperature != nil || cfg.TopP != nil || cfg.MaxOutputTokens != 0 {
		t.Fatalf("env settings leaked: extra=%v echo=%v temp=%v top_p=%v max=%d", cfg.ExtraBody, cfg.EchoReasoningContent, cfg.Temperature, cfg.TopP, cfg.MaxOutputTokens)
	}
}

func TestChatGPTProfileRefusals(t *testing.T) {
	one := 1.0
	yes := true
	for name, change := range map[string]func(*Profile){
		"base_url":               func(p *Profile) { p.BaseURL = "https://proxy.example.test/v1" },
		"official base_url too":  func(p *Profile) { p.BaseURL = OpenAIChatGPTBaseURL },
		"openai-loop":            func(p *Profile) { p.Harness = HarnessOpenAILoop },
		"anthropic-loop":         func(p *Profile) { p.Harness = HarnessAnthropicLoop },
		"temperature":            func(p *Profile) { p.Settings.Temperature = &one },
		"top_p":                  func(p *Profile) { p.Settings.TopP = &one },
		"max_output_tokens":      func(p *Profile) { p.Settings.MaxOutputTokens = json.RawMessage(`100`) },
		"echo_reasoning_content": func(p *Profile) { p.Settings.EchoReasoningContent = &yes },
		"extra_body":             func(p *Profile) { p.Settings.ExtraBody = map[string]json.RawMessage{} },
	} {
		dir := t.TempDir()
		writeSecret(t, dir, "chatgpt-plan", "opaque-token")
		cfg := Config{SecretsDir: dir}
		p := chatGPTProfile(t)
		change(p)
		if err := cfg.ApplyProfile(p); !errors.Is(err, ErrProfile) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestChatGPTEnvConfig(t *testing.T) {
	dir := t.TempDir()
	writeSecret(t, dir, "token", "opaque-token")
	writeSecret(t, dir, "api-key", "sk-proj-abcdef")
	writeSecret(t, dir, "wrong-scope", fakeJWT(t, map[string]any{"scp": []string{"openid", "api.read"}}))
	writeSecret(t, dir, "right-scope", fakeJWT(t, map[string]any{"scp": []string{"openid", ChatGPTTokenScope}}))
	writeSecret(t, dir, "no-scope", fakeJWT(t, map[string]any{"sub": "u"}))
	base := map[string]string{"ADJUTANT_PROVIDER": "openai-chatgpt", "ADJUTANT_OPENAI_MODEL": "m", "ADJUTANT_SECRETS_DIR": dir}
	with := func(kv ...string) map[string]string {
		env := map[string]string{}
		for k, v := range base {
			env[k] = v
		}
		for i := 0; i < len(kv); i += 2 {
			env[kv[i]] = kv[i+1]
		}
		return env
	}

	for _, file := range []string{"token", "right-scope", "no-scope"} {
		cfg, err := envLoader(with("ADJUTANT_OPENAI_API_KEY_FILE", filepath.Join(dir, file)))
		if err != nil || cfg.OpenAIBaseURL != OpenAIChatGPTBaseURL || cfg.Harness != HarnessResponsesLoop || !cfg.PlanUsage {
			t.Fatalf("%s: err=%v base=%q harness=%q plan=%v", file, err, cfg.OpenAIBaseURL, cfg.Harness, cfg.PlanUsage)
		}
	}
	cfg, err := envLoader(with("ADJUTANT_CREDENTIAL_REF", "token", "ADJUTANT_OPENAI_BASE_URL", OpenAIChatGPTBaseURL+"/", "ADJUTANT_HARNESS", "responses-loop"))
	if err != nil || cfg.CredentialRef != "token" {
		t.Fatalf("credential_ref: err=%v", err)
	}

	// Refused credentials wait for a right one (ErrNoKey, drain.ErrNoSignIn)
	// and never repeat it.
	for _, file := range []string{"api-key", "wrong-scope", "missing"} {
		_, err := envLoader(with("ADJUTANT_OPENAI_API_KEY_FILE", filepath.Join(dir, file)))
		if !errors.Is(err, ErrNoKey) || !errors.Is(err, drain.ErrNoSignIn) || strings.Contains(err.Error(), "abcdef") {
			t.Errorf("%s: err = %v", file, err)
		}
	}
	if _, err := envLoader(base); !errors.Is(err, ErrNoKey) {
		t.Errorf("no credential: err = %v", err)
	}

	// Configuration errors.
	for name, env := range map[string]map[string]string{
		"raw env key":    with("ADJUTANT_OPENAI_API_KEY", "opaque-token"),
		"base URL":       with("ADJUTANT_CREDENTIAL_REF", "token", "ADJUTANT_OPENAI_BASE_URL", "https://proxy.example.test/v1"),
		"openai-loop":    with("ADJUTANT_CREDENTIAL_REF", "token", "ADJUTANT_HARNESS", "openai-loop"),
		"extra body":     with("ADJUTANT_CREDENTIAL_REF", "token", "ADJUTANT_EXTRA_BODY", `{"top_k":1}`),
		"echo reasoning": with("ADJUTANT_CREDENTIAL_REF", "token", "ADJUTANT_OPENAI_ECHO_REASONING_CONTENT", "true"),
	} {
		if _, err := envLoader(env); !errors.Is(err, ErrInvalidProvider) || errors.Is(err, ErrNoKey) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestPlanUsageRefusesAPIKey(t *testing.T) {
	dir := t.TempDir()
	writeSecret(t, dir, "api-key", "sk-proj-abcdef")
	_, err := envLoader(map[string]string{"ADJUTANT_OPENAI_PLAN_USAGE": "true", "ADJUTANT_OPENAI_MODEL": "m",
		"ADJUTANT_OPENAI_BASE_URL": OpenAIChatGPTBaseURL, "ADJUTANT_OPENAI_API_KEY_FILE": filepath.Join(dir, "api-key")})
	if !errors.Is(err, ErrNoKey) || strings.Contains(err.Error(), "abcdef") {
		t.Fatalf("err = %v", err)
	}
}

func TestCheckPlanCredential(t *testing.T) {
	for _, tc := range []struct {
		key string
		ok  bool
	}{
		{"opaque-token", true},
		{"sk-proj-abc", false},
		{"sk-abc", false},
		{fakeJWT(t, map[string]any{"sub": "u"}), true},
		{fakeJWT(t, map[string]any{"scope": ChatGPTTokenScope}), true},
		{fakeJWT(t, map[string]any{"scope": "openid offline_access"}), false},
		{fakeJWT(t, map[string]any{"scp": ChatGPTTokenScope + " openid"}), true},
		{fakeJWT(t, map[string]any{"scp": []string{"openid"}}), false},
		{"a.not-base64!.c", true},
	} {
		if err := CheckPlanCredential(tc.key); (err == nil) != tc.ok || (err != nil && !errors.Is(err, ErrNotPlanCredential)) {
			t.Errorf("%.20s: err = %v", tc.key, err)
		}
	}
}

func TestParseChatGPTProviderAndHarness(t *testing.T) {
	if p, err := ParseProvider(" OpenAI-ChatGPT "); err != nil || p != ProviderOpenAIChatGPT {
		t.Fatalf("provider %q, %v", p, err)
	}
	for harness, ok := range map[string]bool{"": true, HarnessResponsesLoop: true, HarnessOpenAILoop: false, HarnessAnthropicLoop: false} {
		if _, err := ParseHarness(harness, ProviderOpenAIChatGPT); (err == nil) != ok {
			t.Errorf("%q: err = %v", harness, err)
		}
	}
}

// writeShareToken writes <share>/<ref>/access-token as the ChatGPT keeper does.
func writeShareToken(t *testing.T, share, ref, val string) string {
	t.Helper()
	dir := filepath.Join(share, ref)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeSecret(t, dir, "access-token", val)
	return filepath.Join(dir, "access-token")
}

// TestChatGPTCredentialRefAuthShare: provider openai-chatgpt resolves
// credential_ref from the keeper's auth share first and falls back to the
// secrets directory only when the share has no access-token file.
func TestChatGPTCredentialRefAuthShare(t *testing.T) {
	token := fakeJWT(t, map[string]any{"scope": "openid " + ChatGPTTokenScope})
	other := fakeJWT(t, map[string]any{"scope": "openid " + ChatGPTTokenScope, "sub": "other"})

	t.Run("share wins", func(t *testing.T) {
		secrets, share := t.TempDir(), t.TempDir()
		path := writeShareToken(t, share, "chatgpt-plan", token)
		writeSecret(t, secrets, "chatgpt-plan", other)
		cfg := Config{SecretsDir: secrets, AuthShareDir: share}
		if err := cfg.ApplyProfile(chatGPTProfile(t)); err != nil {
			t.Fatal(err)
		}
		if cfg.OpenAIAPIKeyFile != path || cfg.OpenAIAPIKey != token || cfg.CredentialRef != "chatgpt-plan" {
			t.Fatalf("file=%q ref=%q", cfg.OpenAIAPIKeyFile, cfg.CredentialRef)
		}
	})

	t.Run("share without secret", func(t *testing.T) {
		share := t.TempDir()
		path := writeShareToken(t, share, "chatgpt-plan", token)
		cfg := Config{SecretsDir: t.TempDir(), AuthShareDir: share}
		if err := cfg.ApplyProfile(chatGPTProfile(t)); err != nil {
			t.Fatal(err)
		}
		if err := cfg.Finalize(); err != nil {
			t.Fatal(err)
		}
		if cfg.OpenAIAPIKeyFile != path {
			t.Fatalf("file=%q", cfg.OpenAIAPIKeyFile)
		}
	})

	t.Run("fallback to secrets", func(t *testing.T) {
		secrets := t.TempDir()
		writeSecret(t, secrets, "chatgpt-plan", token)
		cfg := Config{SecretsDir: secrets, AuthShareDir: t.TempDir()}
		if err := cfg.ApplyProfile(chatGPTProfile(t)); err != nil {
			t.Fatal(err)
		}
		if cfg.OpenAIAPIKeyFile != filepath.Join(secrets, "chatgpt-plan") || cfg.OpenAIAPIKey != token {
			t.Fatalf("file=%q", cfg.OpenAIAPIKeyFile)
		}
	})

	t.Run("empty share token does not fall back", func(t *testing.T) {
		secrets, share := t.TempDir(), t.TempDir()
		path := writeShareToken(t, share, "chatgpt-plan", "")
		writeSecret(t, secrets, "chatgpt-plan", token)
		cfg := Config{SecretsDir: secrets, AuthShareDir: share}
		err := cfg.ApplyProfile(chatGPTProfile(t))
		if !errors.Is(err, drain.ErrNoSignIn) || !errors.Is(err, ErrNoKey) || errors.Is(err, ErrProfile) || !strings.Contains(err.Error(), path) {
			t.Fatalf("err = %v", err)
		}
		if cfg.OpenAIAPIKeyFile != "" {
			t.Fatalf("fell back to %q", cfg.OpenAIAPIKeyFile)
		}
	})

	t.Run("neither exists", func(t *testing.T) {
		share := t.TempDir()
		cfg := Config{SecretsDir: t.TempDir(), AuthShareDir: share}
		err := cfg.ApplyProfile(chatGPTProfile(t))
		want := filepath.Join(share, "chatgpt-plan", "access-token")
		if !errors.Is(err, drain.ErrNoSignIn) || errors.Is(err, ErrProfile) || !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("env credential ref", func(t *testing.T) {
		share := t.TempDir()
		path := writeShareToken(t, share, "chatgpt-plan", token)
		cfg, err := envLoader(map[string]string{
			"ADJUTANT_PROVIDER":       "openai-chatgpt",
			"ADJUTANT_OPENAI_MODEL":   "m",
			"ADJUTANT_CREDENTIAL_REF": "chatgpt-plan",
			"ADJUTANT_SECRETS_DIR":    t.TempDir(),
			"ADJUTANT_AUTH_SHARE_DIR": share,
		})
		if err != nil {
			t.Fatal(err)
		}
		if cfg.OpenAIAPIKeyFile != path || cfg.OpenAIAPIKey != token || cfg.CredentialRef != "chatgpt-plan" {
			t.Fatalf("file=%q ref=%q", cfg.OpenAIAPIKeyFile, cfg.CredentialRef)
		}
	})
}

// TestOtherProvidersIgnoreAccessToken: only openai-chatgpt reads the keeper's
// access-token; the API key providers read only an api-key file (see
// TestKeeperAPIKeyCredentialRef) and never a ChatGPT token.
func TestOtherProvidersIgnoreAccessToken(t *testing.T) {
	for _, provider := range []string{"anthropic", "openai-compatible"} {
		t.Run(provider, func(t *testing.T) {
			secrets, share := t.TempDir(), t.TempDir()
			writeSecret(t, secrets, "acct", "secret-token")
			// No folder of the ref: the secret is read.
			cfg := Config{SecretsDir: secrets, AuthShareDir: share}
			if err := cfg.ApplyProfile(&Profile{Provider: provider, CredentialRef: "acct"}); err != nil {
				t.Fatal(err)
			}
			if cfg.OpenAIAPIKeyFile != filepath.Join(secrets, "acct") || cfg.OpenAIAPIKey != "secret-token" {
				t.Fatalf("file=%q", cfg.OpenAIAPIKeyFile)
			}

			// A folder with an access token: that is no API key, and the old
			// secret is not used instead.
			writeShareToken(t, share, "acct", "share-token")
			cfg = Config{SecretsDir: secrets, AuthShareDir: share}
			if err := cfg.ApplyProfile(&Profile{Provider: provider, CredentialRef: "acct"}); !errors.Is(err, drain.ErrNoSignIn) || cfg.OpenAIAPIKey != "" {
				t.Fatalf("err = %v key = %q", err, cfg.OpenAIAPIKey)
			}
		})
	}
}

func TestChatGPTModelContextIsInformational(t *testing.T) {
	p := chatGPTProfile(t)
	if p.ModelContext != nil {
		t.Fatal("legacy profile has metadata")
	}
	if err := json.Unmarshal([]byte(`{"context_window":500000,"settings":{"context_window":128000},"model_context":{"context_window":272000,"max_context_window":872000,"auto_compact_token_limit":230000,"effective_context_window_percent":95}}`), p); err != nil {
		t.Fatal(err)
	}
	m := p.ModelContext
	if !reflect.DeepEqual(m, &ModelContextMetadata{ContextWindow: new(int64(272000)), MaxContextWindow: new(int64(872000)), AutoCompactTokenLimit: new(int64(230000)), EffectiveContextWindowPercent: new(int32(95))}) {
		t.Fatalf("metadata: %+v", m)
	}
	dir := t.TempDir()
	writeSecret(t, dir, "chatgpt-plan", fakeJWT(t, map[string]any{"scope": ChatGPTTokenScope}))
	cfg := openAIEnv(t, dir)
	if err := cfg.ApplyProfile(p); err != nil {
		t.Fatal(err)
	}
	if cfg.ContextWindow != 128000 || cfg.CompactThreshold != 0.8 || cfg.ExtraBody != nil {
		t.Fatalf("window=%d threshold=%g extra=%v", cfg.ContextWindow, cfg.CompactThreshold, cfg.ExtraBody)
	}
}

func TestProfileModelContextPresence(t *testing.T) {
	var p Profile
	if err := json.Unmarshal([]byte(`{"model_context":{"context_window":500000,"auto_compact_token_limit":null,"effective_context_window_percent":0}}`), &p); err != nil {
		t.Fatal(err)
	}
	m := p.ModelContext
	if m == nil || m.ContextWindow == nil || *m.ContextWindow != 500000 || m.MaxContextWindow != nil || m.AutoCompactTokenLimit != nil || m.EffectiveContextWindowPercent == nil {
		t.Fatalf("metadata: %v", m)
	}
}
