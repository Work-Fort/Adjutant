// SPDX-License-Identifier: Apache-2.0

package llm

import "encoding/json"

// Usage captures token counts reported by the inference endpoint.
type Usage struct {
	PromptTokens     int
	CompletionTokens int
	TotalTokens      int
	// CachedTokens is the part of PromptTokens read from the provider's prompt
	// cache, ReasoningTokens the part of CompletionTokens spent on reasoning
	// (nil = not reported).
	CachedTokens    *int
	ReasoningTokens *int
	// Reported says that the endpoint reported PromptTokens and
	// CompletionTokens, so that 0 is a count.
	Reported bool
	// CompactionPromptTokens and CompactionCompletionTokens are the tokens of
	// a server-side compaction step that ran before this response (billed
	// separately; not part of PromptTokens / CompletionTokens, but part of
	// TotalTokens).
	CompactionPromptTokens     int
	CompactionCompletionTokens int
}

// UnmarshalJSON decodes the usage object of Chat Completions.
func (u *Usage) UnmarshalJSON(data []byte) error {
	var w struct {
		Prompt        *int `json:"prompt_tokens"`
		Completion    *int `json:"completion_tokens"`
		Total         int  `json:"total_tokens"`
		PromptDetails *struct {
			Cached *int `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
		CompletionDetails *struct {
			Reasoning *int `json:"reasoning_tokens"`
		} `json:"completion_tokens_details"`
	}
	if err := json.Unmarshal(data, &w); err != nil {
		return err
	}
	*u = Usage{TotalTokens: w.Total, Reported: w.Prompt != nil && w.Completion != nil}
	if w.Prompt != nil {
		u.PromptTokens = *w.Prompt
	}
	if w.Completion != nil {
		u.CompletionTokens = *w.Completion
	}
	if w.PromptDetails != nil {
		u.CachedTokens = w.PromptDetails.Cached
	}
	if w.CompletionDetails != nil {
		u.ReasoningTokens = w.CompletionDetails.Reasoning
	}
	return nil
}

// Add adds the counts of o to u; u is Reported once either is.
func (u *Usage) Add(o Usage) {
	u.PromptTokens += o.PromptTokens
	u.CompletionTokens += o.CompletionTokens
	u.TotalTokens += o.TotalTokens
	u.CompactionPromptTokens += o.CompactionPromptTokens
	u.CompactionCompletionTokens += o.CompactionCompletionTokens
	u.CachedTokens = addCount(u.CachedTokens, o.CachedTokens)
	u.ReasoningTokens = addCount(u.ReasoningTokens, o.ReasoningTokens)
	u.Reported = u.Reported || o.Reported
}

func addCount(a, b *int) *int {
	if a == nil || b == nil {
		if a == nil {
			return b
		}
		return a
	}
	sum := *a + *b
	return &sum
}
