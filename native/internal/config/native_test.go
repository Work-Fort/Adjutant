// SPDX-License-Identifier: Apache-2.0

package config

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The four runtime tokens of the adjutant-openai -> adjutant-native
// transition are all served and normalize to RuntimeName.
func TestRuntimeAliases(t *testing.T) {
	if RuntimeName != "adjutant-native" {
		t.Fatalf("RuntimeName = %q", RuntimeName)
	}
	aliases := []string{"adjutant-native", "adjutant-openai", "native", "openai"}
	for _, rt := range aliases {
		if !IsRuntimeAlias(rt) {
			t.Errorf("IsRuntimeAlias(%q) = false", rt)
		}

		p, err := ParseDispatchProfile(`{"account":"a","runtime":"` + rt + `","model":"m"}`)
		if err != nil || p.Runtime != RuntimeName {
			t.Errorf("ParseDispatchProfile runtime %q: %+v, %v", rt, p, err)
		}

		cfg, err := envLoader(map[string]string{"ADJUTANT_OPENAI_BASE_URL": "http://127.0.0.1:8080/v1", "ADJUTANT_OPENAI_MODEL": "m"})
		if err != nil {
			t.Fatal(err)
		}
		prof := &Profile{Runtime: rt}
		if err := cfg.ApplyProfile(prof); err != nil || prof.Runtime != RuntimeName {
			t.Errorf("ApplyProfile runtime %q: runtime=%q, %v", rt, prof.Runtime, err)
		}
	}
	for _, rt := range []string{"adjutant-acp", "acp", "claude"} {
		if IsRuntimeAlias(rt) {
			t.Errorf("IsRuntimeAlias(%q) = true", rt)
		}
		cfg, _ := envLoader(map[string]string{"ADJUTANT_OPENAI_BASE_URL": "http://127.0.0.1:8080/v1", "ADJUTANT_OPENAI_MODEL": "m"})
		if err := cfg.ApplyProfile(&Profile{Runtime: rt}); err == nil {
			t.Errorf("ApplyProfile accepted runtime %q", rt)
		}
	}

	cfg, err := envLoader(map[string]string{"ADJUTANT_OPENAI_BASE_URL": "http://127.0.0.1:8080/v1", "ADJUTANT_OPENAI_MODEL": "m"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ExpectedRuntimeSet || !sameSet(cfg.ExpectedRuntimes, aliases) {
		t.Fatalf("default expected runtimes = %q (set=%t)", cfg.ExpectedRuntimes, cfg.ExpectedRuntimeSet)
	}
	if cfg.AgentName != "adjutant-native" {
		t.Fatalf("default agent name = %q", cfg.AgentName)
	}
	cfg, err = envLoader(map[string]string{"ADJUTANT_OPENAI_BASE_URL": "http://127.0.0.1:8080/v1", "ADJUTANT_OPENAI_MODEL": "m", "ADJUTANT_EXPECTED_RUNTIME": "openai"})
	if err != nil || !cfg.ExpectedRuntimeSet || !slices.Equal(cfg.ExpectedRuntimes, []string{"openai"}) {
		t.Fatalf("explicit expected runtime = %q (set=%t), %v", cfg.ExpectedRuntimes, cfg.ExpectedRuntimeSet, err)
	}
}

func sameSet(a, b []string) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

// ADJUTANT_NATIVE_* comes first, then the provider-specific compat variables,
// then ADJUTANT_OPENAI_*.
func TestNativeEnvPrecedence(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"native-key", "anthropic-key", "google-key", "openai-key"} {
		writeSecret(t, dir, name, name+"-value")
	}
	all := map[string]string{
		"ADJUTANT_NATIVE_BASE_URL":        "https://native.example.invalid/v1",
		"ADJUTANT_NATIVE_MODEL":           "native-model",
		"ADJUTANT_NATIVE_API_KEY_FILE":    filepath.Join(dir, "native-key"),
		"ADJUTANT_NATIVE_TLS_CA":          "/native/ca.pem",
		"ADJUTANT_ANTHROPIC_BASE_URL":     "https://anthropic.example.invalid",
		"ADJUTANT_ANTHROPIC_MODEL":        "anthropic-model",
		"ADJUTANT_ANTHROPIC_API_KEY_FILE": filepath.Join(dir, "anthropic-key"),
		"ADJUTANT_ANTHROPIC_TLS_CA":       "/anthropic/ca.pem",
		"ADJUTANT_GOOGLE_API_KEY_FILE":    filepath.Join(dir, "google-key"),
		"ADJUTANT_OPENAI_BASE_URL":        "https://openai.example.invalid/v1",
		"ADJUTANT_OPENAI_MODEL":           "openai-model",
		"ADJUTANT_OPENAI_API_KEY_FILE":    filepath.Join(dir, "openai-key"),
		"ADJUTANT_OPENAI_TLS_CA":          "/openai/ca.pem",
		"ADJUTANT_TLS_CA":                 "/runner/ca.pem",
	}
	without := func(prefix string, extra map[string]string) map[string]string {
		m := map[string]string{}
		for k, v := range all {
			if prefix == "" || !strings.HasPrefix(k, prefix) {
				m[k] = v
			}
		}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}

	type want struct{ base, model, key, ca string }
	for _, tc := range []struct {
		name string
		env  map[string]string
		want want
	}{
		{"openai-compatible native first", without("", map[string]string{"ADJUTANT_PROVIDER": "openai-compatible"}),
			want{"https://native.example.invalid/v1", "native-model", "native-key-value", "/native/ca.pem"}},
		{"openai-compatible falls back to openai", without("ADJUTANT_NATIVE_", map[string]string{"ADJUTANT_PROVIDER": "openai-compatible"}),
			want{"https://openai.example.invalid/v1", "openai-model", "openai-key-value", "/openai/ca.pem"}},
		{"anthropic native first", without("", map[string]string{"ADJUTANT_PROVIDER": "anthropic"}),
			want{"https://native.example.invalid/v1", "native-model", "native-key-value", "/native/ca.pem"}},
		{"anthropic falls back to anthropic", without("ADJUTANT_NATIVE_", map[string]string{"ADJUTANT_PROVIDER": "anthropic"}),
			want{"https://anthropic.example.invalid", "anthropic-model", "anthropic-key-value", "/anthropic/ca.pem"}},
		{"anthropic falls back to openai", without("ADJUTANT_ANTHROPIC_", map[string]string{"ADJUTANT_PROVIDER": "anthropic", "ADJUTANT_NATIVE_BASE_URL": "", "ADJUTANT_NATIVE_MODEL": "", "ADJUTANT_NATIVE_API_KEY_FILE": "", "ADJUTANT_NATIVE_TLS_CA": ""}),
			want{"https://openai.example.invalid/v1", "openai-model", "openai-key-value", "/openai/ca.pem"}},
		{"google native first", without("", map[string]string{"ADJUTANT_PROVIDER": "google"}),
			want{"https://native.example.invalid/v1", "native-model", "native-key-value", "/native/ca.pem"}},
		{"google falls back to google key file", without("ADJUTANT_NATIVE_", map[string]string{"ADJUTANT_PROVIDER": "google"}),
			want{"https://openai.example.invalid/v1", "openai-model", "google-key-value", "/openai/ca.pem"}},
		{"google falls back to openai key file", without("ADJUTANT_GOOGLE_", map[string]string{"ADJUTANT_PROVIDER": "google", "ADJUTANT_NATIVE_API_KEY_FILE": ""}),
			want{"https://native.example.invalid/v1", "native-model", "openai-key-value", "/native/ca.pem"}},
		{"runner TLS last", without("ADJUTANT_NATIVE_", map[string]string{"ADJUTANT_PROVIDER": "openai-compatible", "ADJUTANT_OPENAI_TLS_CA": ""}),
			want{"https://openai.example.invalid/v1", "openai-model", "openai-key-value", "/runner/ca.pem"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := parse(func(k string) (string, bool) { v, ok := tc.env[k]; return v, ok })
			if err != nil {
				t.Fatal(err)
			}
			got := want{cfg.OpenAIBaseURL, cfg.OpenAIModel, cfg.OpenAIAPIKey, cfg.OpenAITLS.CAFile}
			if got != tc.want {
				t.Fatalf("got base=%q model=%q ca=%q key_ok=%v, want base=%q model=%q ca=%q", got.base, got.model, got.ca, got.key == tc.want.key, tc.want.base, tc.want.model, tc.want.ca)
			}
		})
	}

	// A direct ADJUTANT_NATIVE_API_KEY wins over the compat values.
	cfg, err := envLoader(map[string]string{
		"ADJUTANT_PROVIDER": "anthropic", "ADJUTANT_NATIVE_MODEL": "m",
		"ADJUTANT_NATIVE_API_KEY": "sk-native", "ADJUTANT_ANTHROPIC_API_KEY": "sk-anthropic", "ADJUTANT_OPENAI_API_KEY": "sk-openai",
	})
	if err != nil || cfg.OpenAIAPIKey != "sk-native" || cfg.OpenAIModel != "m" {
		t.Fatalf("direct native key: key=%q model=%q, %v", cfg.OpenAIAPIKey, cfg.OpenAIModel, err)
	}

	// Env-value keys stay refused for google and openai-chatgpt.
	for _, provider := range []string{"google", "openai-chatgpt"} {
		if _, err := envLoader(map[string]string{"ADJUTANT_PROVIDER": provider, "ADJUTANT_NATIVE_MODEL": "m", "ADJUTANT_NATIVE_API_KEY": "k"}); err == nil {
			t.Errorf("%s accepted ADJUTANT_NATIVE_API_KEY in an env value", provider)
		}
	}
}
