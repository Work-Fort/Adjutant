// SPDX-License-Identifier: Apache-2.0

package config

import (
	"errors"
	"testing"
)

func TestHarnessSelection(t *testing.T) {
	const openAI, other = "https://api.openai.com/v1", "https://llm.example.test/v1"
	for _, tc := range []struct {
		name, provider, harness, url string
		profile                      *Profile
		want                         string
	}{
		{"OpenAI", "", "", openAI, nil, HarnessResponsesLoop},
		{"regional OpenAI", "openai", "", "https://eu.api.openai.com/v1", nil, HarnessResponsesLoop},
		{"Azure", "", "", "https://x.openai.azure.com/openai/v1", nil, HarnessOpenAILoop},
		{"other endpoint", "", "", other, nil, HarnessOpenAILoop},
		{"look-alike host", "", "", "https://api.openai.com.example.test/v1", nil, HarnessOpenAILoop},
		{"env wins on OpenAI", "", "openai-loop", openAI, nil, HarnessOpenAILoop},
		{"env wins elsewhere", "", "responses-loop", other, nil, HarnessResponsesLoop},
		{"profile wins", "", "responses-loop", other, &Profile{Harness: "openai-loop", BaseURL: openAI}, HarnessOpenAILoop},
		{"profile endpoint decides", "", "", other, &Profile{BaseURL: openAI}, HarnessResponsesLoop},
		{"env without one in the profile", "", "openai-loop", other, &Profile{BaseURL: openAI}, HarnessOpenAILoop},
		{"env of another provider", "", "responses-loop", other, &Profile{Provider: "anthropic", BaseURL: other}, HarnessAnthropicLoop},
	} {
		cfg, err := parse(func(k string) (string, bool) {
			v := map[string]string{"ADJUTANT_PROVIDER": tc.provider, "ADJUTANT_HARNESS": tc.harness, "ADJUTANT_OPENAI_BASE_URL": tc.url}[k]
			return v, v != ""
		})
		if err == nil {
			err = cfg.ApplyProfile(tc.profile)
		}
		if err == nil {
			err = cfg.Finalize()
		}
		if err != nil || cfg.Harness != tc.want {
			t.Errorf("%s: harness %q, want %q (err %v)", tc.name, cfg.Harness, tc.want, err)
		}
	}
	for _, provider := range []string{ProviderGoogle, ProviderAnthropic} {
		if _, err := ParseHarness(HarnessResponsesLoop, provider); !errors.Is(err, ErrInvalidProvider) {
			t.Errorf("%s: err = %v", provider, err)
		}
	}
}

func TestPlanUsageNeedsOpenAIResponses(t *testing.T) {
	for _, tc := range []struct {
		url, harness string
		ok           bool
	}{
		{"https://api.openai.com/v1", "", true},
		{"https://api.openai.com/v1", "openai-loop", false},
		{"https://llm.example.test/v1", "responses-loop", false},
	} {
		cfg, err := envLoader(map[string]string{"ADJUTANT_OPENAI_PLAN_USAGE": "true", "ADJUTANT_OPENAI_MODEL": "m", "ADJUTANT_OPENAI_BASE_URL": tc.url, "ADJUTANT_HARNESS": tc.harness})
		if (err == nil) != tc.ok || cfg.PlanUsage != tc.ok {
			t.Errorf("%+v: plan usage %v, err %v", tc, cfg.PlanUsage, err)
		}
	}
}
