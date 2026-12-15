// SPDX-License-Identifier: Apache-2.0

package llm

import (
	"net/http"
	"net/url"
	"strings"
)

// requiresMaxCompletionTokens reports whether baseURL is an endpoint whose
// output limit must be sent as max_completion_tokens. OpenAI deprecated
// max_tokens and its reasoning models reject it; Azure OpenAI serves the same
// models. Everything else gets max_tokens, the only field Novita, Ollama,
// Mistral and DeepSeek document, and one that OpenRouter, vLLM, Groq and
// Moonshot also accept.
//
//   - OpenAI: https://developers.openai.com/api/reference (chat completions)
//   - Novita: https://docs.novita.ai/api-reference/model-apis-llm-create-chat-completion
//   - OpenRouter: https://openrouter.ai/docs/api/reference/parameters
//   - Mistral: https://docs.mistral.ai/api/endpoint/chat
//   - DeepSeek: https://api-docs.deepseek.com/api/create-chat-completion
//   - Groq: https://console.groq.com/docs/api-reference
//   - Moonshot: https://platform.kimi.ai/docs/api/chat
func requiresMaxCompletionTokens(baseURL string) bool {
	u, err := url.Parse(baseURL)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "api.openai.com" || strings.HasSuffix(host, ".api.openai.com") ||
		strings.HasSuffix(host, ".openai.azure.com")
}

// setOutputLimit moves req.MaxOutputTokens into the field the endpoint
// supports. A limit set through extra_body wins: endpoints reject requests
// carrying both fields.
func (c *Client) setOutputLimit(req *ChatRequest) {
	req.MaxTokens, req.MaxCompletionTokens = 0, 0
	for _, key := range []string{"max_tokens", "max_completion_tokens"} {
		if _, ok := c.extraBody[key]; ok {
			return
		}
	}
	if c.useMaxCompletionTokens.Load() {
		req.MaxCompletionTokens = req.MaxOutputTokens
	} else {
		req.MaxTokens = req.MaxOutputTokens
	}
}

// wantsMaxCompletionTokens reports a rejection of max_tokens in favour of
// max_completion_tokens (OpenAI reasoning models behind a gateway):
// "Unsupported parameter: 'max_tokens' is not supported with this model. Use
// 'max_completion_tokens' instead."
func (e *providerError) wantsMaxCompletionTokens() bool {
	msg := strings.ToLower(e.message)
	return e.status == http.StatusBadRequest &&
		strings.Contains(msg, "max_tokens") && strings.Contains(msg, "max_completion_tokens") &&
		(strings.Contains(msg, "unsupported") || strings.Contains(msg, "not supported"))
}
