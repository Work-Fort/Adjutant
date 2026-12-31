// SPDX-License-Identifier: Apache-2.0

package loop

import (
	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/llm"
)

const (
	// minOutputTokens is the output limit kept when the prompt leaves little
	// room. If it does not fit either, the endpoint reports a context overflow
	// and HandleBurst compacts.
	minOutputTokens = 4096
	// outputMarginTokens covers tool schemas and chat-template tokens that the
	// prompt estimate does not see.
	outputMarginTokens = 1024
	// compactMaxOutputTokens is ample for a summary (CompactMaxBytes) plus
	// reasoning; a full max_output_tokens reservation could itself overflow.
	compactMaxOutputTokens = 16384
	// compactUnbudgetedReasoningTokens is the reasoning reserve of a compaction
	// request without a numeric budget. With compactMaxOutputTokens it makes
	// 25600; OpenAI advises at least 25000 for reasoning and output together.
	compactUnbudgetedReasoningTokens = 9216
)

// measuredPrompt is the last provider-reported context size: the first
// `messages` history entries took `tokens` tokens.
type measuredPrompt struct {
	tokens   int
	messages int
}

func (r *Runner) resetPromptUsage() {
	r.lastPromptTokens = 0
	r.measured = measuredPrompt{}
}

// measuredWithTail counts the provider-measured prefix once, estimating only
// messages added since then (notably tool results awaiting their first turn).
func (r *Runner) measuredWithTail() (int, bool) {
	m := r.measured
	if m.tokens <= 0 || m.messages <= 0 || m.messages > len(r.history) {
		return 0, false
	}
	return m.tokens + promptTokensUpper(r.history[m.messages:]), true
}

// turnOutputLimit is the output limit for the next normal turn (0 = unset).
func (r *Runner) turnOutputLimit() int {
	if prompt, ok := r.measuredWithTail(); ok {
		return r.outputLimit(prompt)
	}
	return r.outputLimit(promptTokensUpper(r.history))
}

// compactOutputLimit is the output limit for a compaction request (0 = unset).
func (r *Runner) compactOutputLimit(msgs []llm.Message) int {
	prompt := promptTokensUpper(msgs)
	if measured, ok := r.measuredWithTail(); ok {
		// msgs is a trimmed copy of the measured history plus a short prompt.
		prompt = min(prompt, measured)
	}
	return min(r.outputLimit(prompt), compactMaxOutputTokens+r.compactReasoningReserve())
}

// compactReasoningReserve is the output room for reasoning in a compaction
// request: the configured budget, or more when an effort (or the model's
// default) leaves the amount of reasoning open.
func (r *Runner) compactReasoningReserve() int {
	budget := r.cfg.CompactReasoningBudgetTokens
	if r.cfg.Harness == config.HarnessAnthropicLoop {
		return budget
	}
	_, extraEffort := r.cfg.ExtraBody["reasoning_effort"]
	if r.cfg.Harness == config.HarnessResponsesLoop || extraEffort || r.cfg.CompactReasoningEffort != "" || config.IsNativeOpenAI(r.cfg.OpenAIBaseURL) {
		return max(budget, compactUnbudgetedReasoningTokens)
	}
	return budget
}

// outputLimit lowers cfg.MaxOutputTokens so that prompt and output fit the
// context window together: vLLM, Mistral and others reject a request when
// prompt + max_tokens exceeds the window, and providers advertise output
// limits as large as the window itself.
func (r *Runner) outputLimit(promptTokens int) int {
	limit, window := r.cfg.MaxOutputTokens, r.cfg.ContextWindow
	if limit <= 0 {
		return 0
	}
	room := window - promptTokens - min(outputMarginTokens, window/16)
	floor := max(1, min(minOutputTokens, window/16))
	return min(limit, max(room, floor))
}

// reasoningBudgetWithin returns budget, or 0 (not sent) when it is not below
// maxOut, the output limit of the same request (0 = unset). Reasoning counts
// as output, so such a budget leaves no room for a reply, and endpoints that
// cap the output refuse it. It is dropped rather than lowered: a lowered budget
// could still use up the output or be below the provider's minimum.
func reasoningBudgetWithin(budget, maxOut int) int {
	if maxOut > 0 && budget >= maxOut {
		return 0
	}
	return budget
}

// promptTokensUpper estimates msgs at 3 bytes per token. For proactive compaction,
// use this only on the unmeasured tail, never the full history.
func promptTokensUpper(msgs []llm.Message) int {
	n, images := 0, 0
	for _, m := range msgs {
		n += len(m.Content) + len(m.ReasoningContent)
		for _, tc := range m.ToolCalls {
			n += len(tc.Function.Name) + len(tc.Function.Arguments)
		}
		images += len(m.Images)
	}
	return n/3 + images*imageTokensUpper
}
