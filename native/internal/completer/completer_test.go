// SPDX-License-Identifier: Apache-2.0

package completer_test

import (
	"testing"

	"github.com/Work-Fort/Adjutant/native/internal/completer"
	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/llm"
)

// Both runtimes build their client here, so both must pass the provider on:
// it makes the client ask xAI for encrypted reasoning.
func TestXAI(t *testing.T) {
	env := map[string]string{"ADJUTANT_PROVIDER": "xai", "XAI_API_KEY": "xai-key", "ADJUTANT_NATIVE_MODEL": "grok-5-beta"}
	cfg, err := config.LoadFromLookup(func(k string) (string, bool) { v, ok := env[k]; return v, ok })
	if err != nil {
		t.Fatal(err)
	}
	var got llm.ResponsesOptions
	c, err := completer.New(cfg, func(o llm.ResponsesOptions) (*llm.ResponsesClient, error) {
		got = o
		return llm.NewResponsesClient(o)
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := c.(*llm.ResponsesClient); !ok || got.Provider != config.ProviderXAI || got.BaseURL != config.XAIBaseURL || got.APIKey != "xai-key" {
		t.Errorf("client %T, provider %q, base URL %q", c, got.Provider, got.BaseURL)
	}
}
