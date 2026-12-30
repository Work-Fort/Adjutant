// SPDX-License-Identifier: Apache-2.0

package config

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestIsNativeOpenAI(t *testing.T) {
	for url, want := range map[string]bool{
		"https://api.openai.com/v1":               true,
		"https://eu.api.openai.com/v1":            true,
		"https://x.openai.azure.com/openai/v1":    true,
		"https://api.novita.ai/openai":            false,
		"https://openrouter.ai/api/v1":            false,
		"http://gpu-box:11434/v1":                 false,
		"https://api.openai.com.example.test/v1":  false,
		"https://generativelanguage.example.test": false,
	} {
		if got := IsNativeOpenAI(url); got != want {
			t.Errorf("%s: %v, want %v", url, got, want)
		}
	}
}

func TestReasoningEffortEnv(t *testing.T) {
	load := func(name, v string) (Config, error) {
		env := map[string]string{"ADJUTANT_OPENAI_BASE_URL": "https://api.openai.com/v1", "ADJUTANT_OPENAI_MODEL": "m"}
		env[name] = v
		return LoadFromLookup(func(k string) (string, bool) { s, ok := env[k]; return s, ok })
	}
	cfg, err := load("UNRELATED", "")
	if err != nil || cfg.ReasoningEffort != "" || cfg.CompactReasoningEffort != "" {
		t.Fatalf("default must be unset: %q %q %v", cfg.ReasoningEffort, cfg.CompactReasoningEffort, err)
	}
	for _, v := range []string{"none", "minimal", "low", "medium", "high", "xhigh", "max", " High "} {
		want := strings.ToLower(strings.TrimSpace(v))
		if cfg, err := load("ADJUTANT_REASONING_EFFORT", v); err != nil || cfg.ReasoningEffort != want || cfg.CompactReasoningEffort != "" {
			t.Errorf("normal %q: %q %q %v", v, cfg.ReasoningEffort, cfg.CompactReasoningEffort, err)
		}
		if cfg, err := load("ADJUTANT_COMPACT_REASONING_EFFORT", v); err != nil || cfg.CompactReasoningEffort != want || cfg.ReasoningEffort != "" {
			t.Errorf("compact %q: %q %q %v", v, cfg.ReasoningEffort, cfg.CompactReasoningEffort, err)
		}
	}
	for _, name := range []string{"ADJUTANT_REASONING_EFFORT", "ADJUTANT_COMPACT_REASONING_EFFORT"} {
		if _, err := load(name, "extreme"); err == nil || !strings.Contains(err.Error(), name+" must be one of") {
			t.Errorf("%s: invalid value: %v", name, err)
		}
	}
}

func TestReasoningEffortProfile(t *testing.T) {
	apply := func(settings string) (Config, error) {
		t.Helper()
		var p Profile
		if err := json.Unmarshal([]byte(`{"settings":`+settings+`}`), &p); err != nil {
			t.Fatal(err)
		}
		cfg := Config{Provider: ProviderOpenAICompatible, ReasoningEffort: "high", CompactReasoningEffort: "low"}
		err := cfg.ApplyProfile(&p)
		return cfg, err
	}
	for _, tc := range []struct{ settings, normal, compact string }{
		{`{}`, "high", "low"},
		{`{"reasoning_effort":null,"compact_reasoning_effort":""}`, "high", "low"},
		{`{"reasoning_effort":"max"}`, "max", "low"},
		{`{"compact_reasoning_effort":"none"}`, "high", "none"},
	} {
		if cfg, err := apply(tc.settings); err != nil || cfg.ReasoningEffort != tc.normal || cfg.CompactReasoningEffort != tc.compact {
			t.Errorf("%s: %q %q %v", tc.settings, cfg.ReasoningEffort, cfg.CompactReasoningEffort, err)
		}
	}
	for _, settings := range []string{`{"reasoning_effort":"extreme"}`, `{"compact_reasoning_effort":"extreme"}`, `{"reasoning_effort":3}`} {
		if _, err := apply(settings); !errors.Is(err, ErrProfile) {
			t.Errorf("%s: want ErrProfile, got %v", settings, err)
		}
	}
}

func TestDefaultReasoningBudgetFitsOutputCap(t *testing.T) {
	for _, tc := range []struct {
		name, budget, limit, profileLimit string
		want                              int
	}{
		{"no cap", "", "", "", 4096},
		{"small cap", "", "256", "", 0},
		{"cap equals default", "", "4096", "", 0},
		{"cap above default", "", "4097", "", 4096},
		{"unreadable budget", "x", "256", "", 0},
		{"explicit budget kept", "128", "256", "", 128},
		{"explicit budget above cap kept", "4096", "256", "", 4096},
		{"explicit zero", "0", "", "", 0},
		{"small profile cap", "", "", "256", 0},
		{"profile raises the cap", "", "256", "8192", 4096},
		{"explicit budget, profile cap", "2048", "", "256", 2048},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := map[string]string{
				"ADJUTANT_OPENAI_BASE_URL": "http://llm.invalid/v1", "ADJUTANT_OPENAI_MODEL": "m",
				"ADJUTANT_REASONING_BUDGET_TOKENS": tc.budget, "ADJUTANT_MAX_OUTPUT_TOKENS": tc.limit,
			}
			cfg, err := LoadUnresolvedFrom(envLookup(env))
			if err != nil {
				t.Fatal(err)
			}
			if tc.profileLimit != "" {
				if err := cfg.ApplyProfile(&Profile{Settings: ProfileSettings{MaxOutputTokens: json.RawMessage(tc.profileLimit)}}); err != nil {
					t.Fatal(err)
				}
			}
			if err := cfg.Finalize(); err != nil {
				t.Fatal(err)
			}
			if cfg.ReasoningBudgetTokens != tc.want {
				t.Errorf("budget %d, want %d", cfg.ReasoningBudgetTokens, tc.want)
			}
		})
	}
}
