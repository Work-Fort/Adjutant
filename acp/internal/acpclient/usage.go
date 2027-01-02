// SPDX-License-Identifier: Apache-2.0

package acpclient

import "encoding/json"

// PromptUsage is the token usage an agent reported in session/prompt results.
// CachedRead and CachedWrite are part of Input, Reasoning is part of Output.
// A nil count was not reported.
type PromptUsage struct {
	Input       *int
	Output      *int
	Total       *int
	CachedRead  *int
	CachedWrite *int
	Reasoning   *int
}

// wireUsage is a usage object of a prompt result: ACP's own names and those of
// the Grok Build CLI, where they differ.
type wireUsage struct {
	InputTokens         *int `json:"inputTokens"`
	OutputTokens        *int `json:"outputTokens"`
	TotalTokens         *int `json:"totalTokens"`
	CachedReadTokens    *int `json:"cachedReadTokens"`
	CachedWriteTokens   *int `json:"cachedWriteTokens"`
	CacheCreationTokens *int `json:"cacheCreationTokens"` // grok
	ThoughtTokens       *int `json:"thoughtTokens"`
	ReasoningTokens     *int `json:"reasoningTokens"` // grok
}

// parsePromptUsage reads the usage of a session/prompt result: ACP's "usage",
// else "_meta.usage", where grok 1.0.122 puts it. It returns nil if there is
// none, if it cannot be read, or if all its counts are zero.
func parsePromptUsage(result json.RawMessage) *PromptUsage {
	var standard struct {
		Usage json.RawMessage `json:"usage"`
	}
	if json.Unmarshal(result, &standard) == nil {
		if u := decodeUsage(standard.Usage); u != nil {
			return u
		}
	}
	var vendor struct {
		Meta struct {
			Usage json.RawMessage `json:"usage"`
		} `json:"_meta"`
	}
	if json.Unmarshal(result, &vendor) != nil {
		return nil
	}
	return decodeUsage(vendor.Meta.Usage)
}

func decodeUsage(raw json.RawMessage) *PromptUsage {
	var w wireUsage
	if len(raw) == 0 || json.Unmarshal(raw, &w) != nil {
		return nil
	}
	u := &PromptUsage{
		Input:       w.InputTokens,
		Output:      w.OutputTokens,
		Total:       w.TotalTokens,
		CachedRead:  w.CachedReadTokens,
		CachedWrite: firstCount(w.CachedWriteTokens, w.CacheCreationTokens),
		Reasoning:   firstCount(w.ThoughtTokens, w.ReasoningTokens),
	}
	for _, n := range []*int{u.Input, u.Output, u.Total, u.CachedRead, u.CachedWrite, u.Reasoning} {
		if n != nil && *n > 0 {
			return u
		}
	}
	return nil
}

func firstCount(a, b *int) *int {
	if a != nil {
		return a
	}
	return b
}

// plus returns the sum of u and v, either of which can be nil.
func (u *PromptUsage) plus(v *PromptUsage) *PromptUsage {
	if u == nil {
		return v
	}
	if v == nil {
		return u
	}
	return &PromptUsage{
		Input:       addCounts(u.Input, v.Input),
		Output:      addCounts(u.Output, v.Output),
		Total:       addCounts(u.Total, v.Total),
		CachedRead:  addCounts(u.CachedRead, v.CachedRead),
		CachedWrite: addCounts(u.CachedWrite, v.CachedWrite),
		Reasoning:   addCounts(u.Reasoning, v.Reasoning),
	}
}

func addCounts(a, b *int) *int {
	if a == nil || b == nil {
		return firstCount(a, b)
	}
	sum := *a + *b
	return &sum
}

// TakePromptUsage returns the usage of all prompts since the last call, nil if
// the agent reported none, and starts again from zero. It includes prompts that
// were cancelled or stalled, if the agent still answered them. Like StopReason,
// it must not be called during a prompt.
func (c *Client) TakePromptUsage() *PromptUsage {
	u := c.promptUsage
	c.promptUsage = nil
	return u
}
