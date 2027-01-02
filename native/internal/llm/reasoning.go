// SPDX-License-Identifier: Apache-2.0

package llm

import (
	"encoding/json"
	"maps"

	"github.com/Work-Fort/Adjutant/native/internal/config"
)

const (
	reasoningBudgetKey = "reasoning_budget_tokens"
	reasoningEffortKey = "reasoning_effort"
)

// setReasoning leaves at most one reasoning control in req: the effort if there
// is one, else the numeric budget, which native OpenAI endpoints and xAI never get. A
// control set through extra_body replaces both.
func (c *Client) setReasoning(req *ChatRequest) {
	_, extraEffort := c.extraBody[reasoningEffortKey]
	_, extraBudget := c.extraBody[reasoningBudgetKey]
	if extraEffort || (extraBudget && !c.nativeOpenAI && c.provider != ProviderGoogle) {
		req.ReasoningEffort, req.ReasoningBudgetTokens = "", 0
		return
	}
	if c.nativeOpenAI || c.provider == config.ProviderXAI || req.ReasoningEffort != "" {
		req.ReasoningBudgetTokens = 0
	}
}

// requestExtraBody is extraBody without the numeric budget on native OpenAI
// endpoints, which reject that field.
func (c *Client) requestExtraBody() map[string]json.RawMessage {
	if _, ok := c.extraBody[reasoningBudgetKey]; !ok || !c.nativeOpenAI {
		return c.extraBody
	}
	extra := maps.Clone(c.extraBody)
	delete(extra, reasoningBudgetKey)
	return extra
}
