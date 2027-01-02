// SPDX-License-Identifier: Apache-2.0

package config

import (
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"
)

// reasoningEfforts are the effort names OpenAI defines. Each model accepts a
// subset; the runner does not know which, so it neither maps nor guesses.
// https://developers.openai.com/api/docs/guides/reasoning
var reasoningEfforts = []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}

// ParseReasoningEffort normalizes an effort name ("" = not set).
func ParseReasoningEffort(raw string) (string, error) {
	effort := strings.ToLower(strings.TrimSpace(raw))
	if effort != "" && !slices.Contains(reasoningEfforts, effort) {
		return "", fmt.Errorf("must be one of %s, got %q", strings.Join(reasoningEfforts, ", "), raw)
	}
	return effort, nil
}

// applyEffortSetting overlays a profile effort setting onto dst. Unset, null
// and empty values keep dst.
func applyEffortSetting(dst *string, name string, raw json.RawMessage) error {
	if len(raw) == 0 {
		return nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return fmt.Errorf("%w: settings.%s must be a string, got %s", ErrProfile, name, raw)
	}
	effort, err := ParseReasoningEffort(s)
	if err != nil {
		return fmt.Errorf("%w: settings.%s %v", ErrProfile, name, err)
	}
	if effort != "" {
		*dst = effort
	}
	return nil
}

// IsNativeOpenAI reports whether baseURL is OpenAI itself (including regional
// hosts) or Azure OpenAI, whose Chat Completions API takes
// max_completion_tokens and reasoning_effort, and rejects max_tokens on
// reasoning models and the non-standard reasoning_budget_tokens.
func IsNativeOpenAI(baseURL string) bool {
	return isOpenAI(baseURL) || strings.HasSuffix(urlHost(baseURL), ".openai.azure.com")
}

// isOpenAI reports whether baseURL is OpenAI itself, including regional hosts.
func isOpenAI(baseURL string) bool {
	host := urlHost(baseURL)
	return host == "api.openai.com" || strings.HasSuffix(host, ".api.openai.com")
}

// IsXAI reports whether baseURL is xAI itself, including regional hosts.
func IsXAI(baseURL string) bool {
	host := urlHost(baseURL)
	return host == "api.x.ai" || strings.HasSuffix(host, ".api.x.ai") || host == "api.grok.com"
}

func urlHost(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}
