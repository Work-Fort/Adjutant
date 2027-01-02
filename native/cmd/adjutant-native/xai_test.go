// SPDX-License-Identifier: Apache-2.0

package main

import (
	"testing"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/llm"
)

func TestXAICompleterAndReload(t *testing.T) {
	saved := newResponsesClient
	t.Cleanup(func() { newResponsesClient = saved })
	var got llm.ResponsesOptions
	newResponsesClient = func(o llm.ResponsesOptions) (*llm.ResponsesClient, error) {
		got = o
		return saved(o)
	}
	env := map[string]string{"ADJUTANT_PROVIDER": "xai", "XAI_API_KEY": "xai-key"}
	base, err := config.LoadUnresolvedFrom(func(k string) (string, bool) { v, ok := env[k]; return v, ok })
	if err != nil {
		t.Fatal(err)
	}
	// Neither the env nor the profile names a model: the running one is kept.
	next, model, _, err := reloadConfig(base, &config.Profile{}, "grok-5-beta")
	if err != nil {
		t.Fatal(err)
	}
	if model != "grok-5-beta" || next.ContextWindow != 250000 {
		t.Errorf("model=%q window=%d", model, next.ContextWindow)
	}
	if got.Provider != config.ProviderXAI || got.BaseURL != config.XAIBaseURL || got.APIKey != "xai-key" {
		t.Errorf("provider=%q base=%q key ok=%t", got.Provider, got.BaseURL, got.APIKey == "xai-key")
	}
}
