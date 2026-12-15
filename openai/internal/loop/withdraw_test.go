// SPDX-License-Identifier: Apache-2.0

package loop

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/openai/internal/llm"
)

// Withdraw removes what no completion answered, and nothing else.
func TestWithdraw(t *testing.T) {
	const earlier = "system|earlier|"
	answer := scriptedResponse{msg: bashCall("c1", "true")}
	summary := scriptedResponse{msg: summaryCall("s1", `{"summary":"SUM"}`)}
	limited := scriptedResponse{err: llm.ErrRateLimited}
	overflow := scriptedResponse{err: llm.ErrContextOverflow}
	for name, tc := range map[string]struct {
		script []scriptedResponse
		steer  string
		want   string
	}{
		"unanswered":                    {[]scriptedResponse{limited}, "", earlier},
		"answered":                      {[]scriptedResponse{answer, limited}, "", earlier + "task||ran|"},
		"answered, then steered":        {[]scriptedResponse{answer, limited}, "steer", earlier + "task||ran|"},
		"compacted":                     {[]scriptedResponse{overflow, summary, limited}, "", "system|summary SUM|"},
		"compaction failed":             {[]scriptedResponse{overflow, limited}, "", earlier},
		"answered, compacted, no steer": {[]scriptedResponse{answer, overflow, summary, limited}, "", "system|summary SUM|"},
		"answered, steered, compacted":  {[]scriptedResponse{answer, overflow, summary, limited}, "steer", "system|summary SUM|"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := testConfig()
			cfg.ContextWindow = 1 << 20
			r := NewRunner(&scriptedCompleter{responses: tc.script}, "m", "system", cfg, nil, func(context.Context, string) string { return "ran" })
			r.history = append(r.history, llm.Message{Role: "user", Content: "earlier"})
			r.SetSteerFunc(func() string { s := tc.steer; tc.steer = ""; return s })
			if _, err := r.HandleBurst(context.Background(), "task"); !errors.Is(err, llm.ErrRateLimited) {
				t.Fatalf("err %v", err)
			}
			r.Withdraw()
			r.Withdraw() // does nothing more
			got := ""
			for _, m := range r.History() {
				got += strings.Replace(m.Content, "Conversation summary from earlier turns:\n\n", "summary ", 1) + "|"
			}
			if got != tc.want {
				t.Fatalf("history %q, want %q", got, tc.want)
			}
		})
	}
}
