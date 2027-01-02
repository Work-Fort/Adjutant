// SPDX-License-Identifier: Apache-2.0

package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func xaiEnv(extra map[string]string) map[string]string {
	env := map[string]string{"ADJUTANT_PROVIDER": "xai", "ADJUTANT_NATIVE_MODEL": "grok-5-beta"}
	for k, v := range extra {
		env[k] = v
	}
	return env
}

func TestXAIKeyResolution(t *testing.T) {
	dir := t.TempDir()
	file := func(name string) string {
		writeSecret(t, dir, name, name+"-value")
		return filepath.Join(dir, name)
	}
	xaiFile, openAIFile, refFile := file("xai-file"), file("openai-file"), file("acct")
	for _, tc := range []struct {
		name      string
		env       map[string]string
		key, path string
	}{
		{"value", map[string]string{"XAI_API_KEY": "xai-env"}, "xai-env", ""},
		{"file wins over value", map[string]string{"XAI_API_KEY": "xai-env", "XAI_API_KEY_FILE": xaiFile}, "xai-file-value", xaiFile},
		{"prefixed value first", map[string]string{"XAI_API_KEY": "xai-env", "ADJUTANT_XAI_API_KEY": "prefixed"}, "prefixed", ""},
		{"OpenAI value as fallback", map[string]string{"ADJUTANT_OPENAI_API_KEY": "fallback"}, "fallback", ""},
		{"OpenAI file as fallback", map[string]string{"ADJUTANT_OPENAI_API_KEY_FILE": openAIFile}, "openai-file-value", openAIFile},
		{"an OpenAI file never replaces an xAI value", map[string]string{"XAI_API_KEY": "xai-env", "ADJUTANT_OPENAI_API_KEY_FILE": openAIFile}, "xai-env", ""},
		{"credential_ref", map[string]string{"XAI_API_KEY": "xai-env", "ADJUTANT_CREDENTIAL_REF": "acct", "ADJUTANT_SECRETS_DIR": dir, "ADJUTANT_AUTH_SHARE_DIR": filepath.Join(dir, "none")}, "acct-value", refFile},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := envLoader(xaiEnv(tc.env))
			if err != nil {
				t.Fatal(err)
			}
			if cfg.OpenAIAPIKey != tc.key || cfg.OpenAIAPIKeyFile != tc.path {
				t.Errorf("key=%q file=%q, want %q %q", cfg.OpenAIAPIKey, cfg.OpenAIAPIKeyFile, tc.key, tc.path)
			}
			if cfg.Provider != ProviderXAI || cfg.Harness != HarnessResponsesLoop || cfg.OpenAIBaseURL != XAIBaseURL {
				t.Errorf("provider=%q harness=%q base=%q", cfg.Provider, cfg.Harness, cfg.OpenAIBaseURL)
			}
		})
	}

	for name, env := range map[string]map[string]string{
		"no key":              nil,
		"foreign keys only":   {"OPENAI_API_KEY": "sk-o", "ANTHROPIC_API_KEY": "sk-a", "ADJUTANT_ANTHROPIC_API_KEY": "sk-a"},
		"missing file":        {"XAI_API_KEY": "xai-env", "XAI_API_KEY_FILE": filepath.Join(dir, "missing")},
		"OpenAI key is unset": {"ADJUTANT_OPENAI_API_KEY": " "},
	} {
		if _, err := envLoader(xaiEnv(env)); !errors.Is(err, ErrNoKey) {
			t.Errorf("%s: err = %v, want ErrNoKey", name, err)
		}
	}

	// An xAI key is never used for another provider.
	cfg, err := envLoader(map[string]string{"XAI_API_KEY": "xai-env", "ADJUTANT_XAI_API_KEY": "xai-env", "ADJUTANT_OPENAI_BASE_URL": "http://llm.test/v1", "ADJUTANT_OPENAI_MODEL": "m"})
	if err != nil || cfg.OpenAIAPIKey != "" {
		t.Errorf("openai-compatible: key=%q err=%v", cfg.OpenAIAPIKey, err)
	}
}

func TestXAIEndpointAndHarness(t *testing.T) {
	cfg, err := envLoader(xaiEnv(map[string]string{"XAI_API_KEY": "k", "ADJUTANT_XAI_BASE_URL": XAIBaseURL + "/", "ADJUTANT_HARNESS": "openai-loop"}))
	if err != nil || cfg.OpenAIBaseURL != XAIBaseURL || cfg.Harness != HarnessOpenAILoop {
		t.Errorf("openai-loop: base=%q harness=%q err=%v", cfg.OpenAIBaseURL, cfg.Harness, err)
	}
	// No variable sends the key to another host.
	for _, name := range []string{"ADJUTANT_NATIVE_BASE_URL", "ADJUTANT_XAI_BASE_URL", "ADJUTANT_OPENAI_BASE_URL"} {
		for _, url := range []string{"https://gateway.test/v1", "https://eu-west-1.api.x.ai/v1", "http://api.x.ai/v1", "vsock://2:1234/v1"} {
			_, err := envLoader(xaiEnv(map[string]string{"XAI_API_KEY": "xai-secret-key", name: url}))
			if !errors.Is(err, ErrInvalidProvider) || strings.Contains(err.Error(), "xai-secret-key") {
				t.Errorf("%s=%s: err = %v, want ErrInvalidProvider", name, url, err)
			}
		}
	}
	if _, err := ParseHarness(HarnessAnthropicLoop, ProviderXAI); !errors.Is(err, ErrInvalidProvider) {
		t.Errorf("anthropic-loop: err = %v", err)
	}
	if _, err := ParseProvider("nope"); err == nil || !strings.Contains(err.Error(), "xai") {
		t.Errorf("the error does not list xai: %v", err)
	}
	for url, want := range map[string]bool{
		"https://api.x.ai/v1": true, "https://us-east-1.api.x.ai/v1": true, "https://api.grok.com/v1": true,
		"https://api.x.ai.example.test/v1": false, "https://notapi.x.ai/v1": false, "": false,
	} {
		if IsXAI(url) != want {
			t.Errorf("IsXAI(%q) = %v", url, !want)
		}
	}
	if !UsesVsock([]string{"ADJUTANT_XAI_BASE_URL=vsock://2:1234/v1"}) {
		t.Error("ADJUTANT_XAI_BASE_URL is not checked for vsock")
	}
}

func TestXAIProfile(t *testing.T) {
	secrets, share := t.TempDir(), t.TempDir()
	writeSecret(t, secrets, "xai-main", "secret-key")
	if err := os.Mkdir(filepath.Join(share, "xai-kept"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeSecret(t, filepath.Join(share, "xai-kept"), "api-key", "keeper-key")
	base := map[string]string{ // an agent configured for another provider
		"ADJUTANT_OPENAI_BASE_URL": "https://other.test/v1", "ADJUTANT_OPENAI_API_KEY": "sk-other", "ADJUTANT_OPENAI_MODEL": "m",
		"ADJUTANT_SECRETS_DIR": secrets, "ADJUTANT_AUTH_SHARE_DIR": share,
	}
	for _, tc := range []struct {
		name, ref, key string
	}{
		{"secret", "xai-main", "secret-key"},
		{"keeper", "xai-kept", "keeper-key"},
	} {
		cfg, err := envLoader(base)
		if err != nil {
			t.Fatal(err)
		}
		if err = cfg.ApplyProfile(&Profile{Provider: "xai", Model: "grok-5-beta", CredentialRef: tc.ref}); err == nil {
			err = cfg.Finalize()
		}
		if err != nil || cfg.OpenAIAPIKey != tc.key || cfg.OpenAIBaseURL != XAIBaseURL || cfg.Harness != HarnessResponsesLoop || cfg.ContextWindow != 250000 {
			t.Errorf("%s: key=%q base=%q harness=%q window=%d err=%v", tc.name, cfg.OpenAIAPIKey, cfg.OpenAIBaseURL, cfg.Harness, cfg.ContextWindow, err)
		}
	}

	// The key of the former provider never goes to xAI.
	cfg, err := envLoader(base)
	if err != nil {
		t.Fatal(err)
	}
	if err = cfg.ApplyProfile(&Profile{Provider: "xai", Model: "grok-5-beta"}); err == nil {
		err = cfg.Finalize()
	}
	if !errors.Is(err, ErrNoKey) || cfg.OpenAIAPIKey != "" {
		t.Errorf("without credential_ref: key=%q err=%v", cfg.OpenAIAPIKey, err)
	}
}

// A profile's base_url is refused, also if the env already selects xai.
func TestXAIProfileRefusesBaseURL(t *testing.T) {
	secrets := t.TempDir()
	writeSecret(t, secrets, "xai-main", "secret-key")
	for _, env := range []map[string]string{
		xaiEnv(map[string]string{"XAI_API_KEY": "k", "ADJUTANT_SECRETS_DIR": secrets}),
		{"ADJUTANT_OPENAI_BASE_URL": "https://other.test/v1", "ADJUTANT_OPENAI_MODEL": "m", "ADJUTANT_SECRETS_DIR": secrets},
	} {
		for _, url := range []string{"https://gateway.test/v1", "https://eu-west-1.api.x.ai/v1", XAIBaseURL} {
			for _, provider := range []string{"xai", ""} {
				cfg, err := envLoader(env)
				if err != nil {
					t.Fatal(err)
				}
				if provider == "" && cfg.Provider != ProviderXAI {
					continue
				}
				err = cfg.ApplyProfile(&Profile{Provider: provider, CredentialRef: "xai-main", BaseURL: url})
				if !errors.Is(err, ErrProfile) || cfg.OpenAIBaseURL == url && url != XAIBaseURL {
					t.Errorf("env %s, profile %q, %s: base=%q err=%v, want ErrProfile", env["ADJUTANT_PROVIDER"], provider, url, cfg.OpenAIBaseURL, err)
				}
			}
		}
	}
}

// The subscription sign-in of the Grok CLI is never a key source.
func TestXAIIgnoresGrokSignIn(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.Mkdir(filepath.Join(home, ".grok"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeSecret(t, filepath.Join(home, ".grok"), "auth.json", `{"access_token":"grok-plan-token"}`)
	for name, env := range map[string]map[string]string{
		"no key":                 {"HOME": home},
		"missing credential_ref": {"HOME": home, "ADJUTANT_CREDENTIAL_REF": "acct", "ADJUTANT_SECRETS_DIR": t.TempDir(), "ADJUTANT_AUTH_SHARE_DIR": t.TempDir()},
	} {
		cfg, err := envLoader(xaiEnv(env))
		if !errors.Is(err, ErrNoKey) || cfg.OpenAIAPIKey != "" || cfg.OpenAIAPIKeyFile != "" {
			t.Errorf("%s: key set=%t file=%q err=%v, want ErrNoKey", name, cfg.OpenAIAPIKey != "", cfg.OpenAIAPIKeyFile, err)
		}
	}
}

func TestGrok5ContextWindow(t *testing.T) {
	for _, tc := range []struct {
		name, model, env string
		profile          int
		want             int
	}{
		{"default", "grok-5-beta", "", 0, 250000},
		{"vendor prefix", "x-ai/grok-5", "", 0, 250000},
		{"other Grok", "grok-4.7", "", 0, 102400},
		{"env override", "grok-5-beta", "576000", 0, 576000},
		{"smaller override", "grok-5-beta", "100000", 0, 100000},
		{"profile override", "grok-5-beta", "", 400000, 400000},
		{"above the model's window", "grok-5-beta", "", 1000000, 576000},
		{"unknown window of a later model", "grok-5-large", "", 1000000, 1000000},
	} {
		cfg, err := parse(func(k string) (string, bool) {
			v := xaiEnv(map[string]string{"XAI_API_KEY": "k", "ADJUTANT_NATIVE_MODEL": tc.model, "ADJUTANT_CONTEXT_WINDOW": tc.env})[k]
			return v, v != ""
		})
		if err == nil {
			err = cfg.ApplyProfile(&Profile{Settings: ProfileSettings{ContextWindow: tc.profile}})
		}
		if err == nil {
			err = cfg.Finalize()
		}
		if err != nil || cfg.ContextWindow != tc.want {
			t.Errorf("%s: window = %d, want %d (err %v)", tc.name, cfg.ContextWindow, tc.want, err)
		}
		if trigger := float64(cfg.ContextWindow) * cfg.CompactThreshold; tc.want == 250000 && trigger >= 256000 {
			t.Errorf("%s: compaction at %.0f tokens", tc.name, trigger)
		}
	}

	// The model can also come from Hive's agent record, after Finalize.
	cfg, err := envLoader(map[string]string{"ADJUTANT_PROVIDER": "xai", "XAI_API_KEY": "k", "HIVE_URL": "https://hive.test"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ApplyModelDefaults("grok-5-beta"); cfg.ContextWindow != 250000 {
		t.Errorf("model from the agent record: window = %d", cfg.ContextWindow)
	}
}
