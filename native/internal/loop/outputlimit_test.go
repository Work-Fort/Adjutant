// SPDX-License-Identifier: Apache-2.0

package loop

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/llm"
)

// strictCompleter behaves like vLLM: a request whose prompt plus output limit
// exceeds window is rejected as an overflow. Tokens are counted at 4 bytes each.
type strictCompleter struct {
	window   int
	usage    bool
	requests []llm.ChatRequest
	reply    func(n int, req llm.ChatRequest) llm.Message
}

func (s *strictCompleter) Complete(_ context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
	s.requests = append(s.requests, req)
	prompt := promptTokensUpper(req.Messages) * 3 / 4
	if prompt+req.MaxOutputTokens > s.window {
		return llm.ChatResponse{}, fmt.Errorf("%w: %d + %d > %d", llm.ErrContextOverflow, prompt, req.MaxOutputTokens, s.window)
	}
	resp := llm.ChatResponse{Message: s.reply(len(s.requests), req)}
	if s.usage {
		resp.Usage = llm.Usage{PromptTokens: prompt, CompletionTokens: 10}
	}
	return resp, nil
}

func isCompaction(req llm.ChatRequest) bool {
	return req.Messages[len(req.Messages)-1].Content == compactPrompt
}

// A provider that advertises an output limit as large as its window must work
// through a growing history and compaction without a single overflow.
func TestLargeOutputLimitNeverOverflows(t *testing.T) {
	for _, usage := range []bool{true, false} {
		t.Run(fmt.Sprintf("usage=%v", usage), func(t *testing.T) {
			const window = 64000
			compactions := 0
			client := &strictCompleter{window: window, usage: usage}
			client.reply = func(n int, req llm.ChatRequest) llm.Message {
				if isCompaction(req) {
					compactions++
					return summaryCall("sum", `{"summary":"short"}`)
				}
				if n > 25 {
					return llm.Message{Role: "assistant", Content: "done"}
				}
				return llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{
					ID: fmt.Sprint(n), Type: "function", Function: llm.FunctionCall{Name: "bash", Arguments: `{"command":"ls"}`},
				}}}
			}
			cfg := testConfig()
			cfg.ContextWindow, cfg.MaxOutputTokens, cfg.MaxTurns = window, window, 40
			r := NewRunner(client, "m", "sys", cfg, nil, func(context.Context, string) string { return strings.Repeat("x", 20000) })
			if out, err := r.HandleBurst(context.Background(), "go"); err != nil || out != "done" {
				t.Fatalf("out=%q err=%v", out, err)
			}
			if compactions == 0 {
				t.Fatal("expected at least one compaction")
			}
			if first := client.requests[0].MaxOutputTokens; first < window*9/10 {
				t.Fatalf("first turn limit %d is needlessly low", first)
			}
			for i, req := range client.requests {
				if req.MaxOutputTokens <= 0 {
					t.Fatalf("request %d has no limit", i)
				}
				if isCompaction(req) && req.MaxOutputTokens > compactMaxOutputTokens+cfg.CompactReasoningBudgetTokens {
					t.Fatalf("compaction limit %d", req.MaxOutputTokens)
				}
			}
		})
	}
}

func TestOutputLimit(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		window, limit, prompt, out int
	}{
		{"unset", 100000, 0, 50000, 0},
		{"fits", 100000, 8192, 50000, 8192},
		{"clamped to room", 100000, 100000, 50000, 48976},
		{"floor when full", 100000, 100000, 99999, 4096},
		{"small limit below floor", 100000, 100, 99999, 100},
		{"small window", 1600, 1600, 800, 700},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig()
			cfg.ContextWindow, cfg.MaxOutputTokens = tc.window, tc.limit
			if got := NewRunner(nil, "m", "s", cfg, nil, nil).outputLimit(tc.prompt); got != tc.out {
				t.Fatalf("got %d, want %d", got, tc.out)
			}
		})
	}
}

func TestOutputLimitUnsetIsOmitted(t *testing.T) {
	client := &scriptedCompleter{responses: []scriptedResponse{{msg: summaryCall("s", `{"summary":"ok"}`)}, {msg: llm.Message{Role: "assistant", Content: "hi"}}}}
	r := newCompactRunner(t, client)
	if err := r.Compact(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := r.HandleBurst(context.Background(), "hello"); err != nil {
		t.Fatal(err)
	}
	for i, req := range client.requests {
		if req.MaxOutputTokens != 0 {
			t.Fatalf("request %d: limit %d, want unset", i, req.MaxOutputTokens)
		}
	}
}

func TestCompactOutputLimitReasoningReserve(t *testing.T) {
	const unbudgeted = compactMaxOutputTokens + compactUnbudgetedReasoningTokens
	for _, tc := range []struct {
		name string
		set  func(*config.Config)
		want int
	}{
		{"budget sent", func(*config.Config) {}, compactMaxOutputTokens + 512},
		{"effort", func(c *config.Config) { c.CompactReasoningEffort = "low" }, unbudgeted},
		{"turn effort only", func(c *config.Config) { c.ReasoningEffort = "low" }, compactMaxOutputTokens + 512},
		{"extra_body effort", func(c *config.Config) {
			c.ExtraBody = map[string]json.RawMessage{"reasoning_effort": json.RawMessage(`"low"`)}
		}, unbudgeted},
		{"native OpenAI", func(c *config.Config) { c.OpenAIBaseURL = "https://api.openai.com/v1" }, unbudgeted},
		{"native OpenAI, zero budget", func(c *config.Config) {
			c.OpenAIBaseURL, c.CompactReasoningBudgetTokens = "https://api.openai.com/v1", 0
		}, unbudgeted},
		{"larger configured budget", func(c *config.Config) {
			c.CompactReasoningEffort, c.CompactReasoningBudgetTokens = "high", 20000
		}, compactMaxOutputTokens + 20000},
		{"anthropic ignores effort", func(c *config.Config) {
			c.Harness, c.CompactReasoningEffort = config.HarnessAnthropicLoop, "low"
		}, compactMaxOutputTokens + 512},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig()
			cfg.ContextWindow, cfg.MaxOutputTokens = 200000, 100000
			tc.set(&cfg)
			if got := NewRunner(nil, "m", "s", cfg, nil, nil).compactOutputLimit(nil); got != tc.want {
				t.Fatalf("got %d, want %d", got, tc.want)
			}
		})
	}
}

// No request, turn or compaction, may carry a reasoning budget that is not
// below its own output limit, whatever is configured.
func TestTurnRequestNeverExceedsMaxOutputTokensWithReasoningBudget(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		window, limit, budget, extra int // extra: bytes already in the history
		want                         int
	}{
		{"budget above limit", 100000, 256, 4096, 0, 0},
		{"budget equals limit", 100000, 4096, 4096, 0, 0},
		{"budget just below limit", 100000, 4097, 4096, 0, 4096},
		{"no limit", 100000, 0, 4096, 0, 4096},
		{"no budget", 100000, 256, 0, 0, 0},
		{"limit lowered by a full window", 100000, 50000, 8192, 290000, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig()
			cfg.ContextWindow, cfg.MaxOutputTokens, cfg.ReasoningBudgetTokens = tc.window, tc.limit, tc.budget
			r := NewRunner(nil, "m", "s", cfg, nil, nil)
			r.history = append(r.history, llm.Message{Role: "user", Content: strings.Repeat("x", tc.extra)})
			req := r.turnRequest()
			if req.ReasoningBudgetTokens != tc.want {
				t.Errorf("budget %d, want %d", req.ReasoningBudgetTokens, tc.want)
			}
			if req.MaxOutputTokens > 0 && req.ReasoningBudgetTokens >= req.MaxOutputTokens {
				t.Errorf("budget %d with output limit %d", req.ReasoningBudgetTokens, req.MaxOutputTokens)
			}
		})
	}

	t.Run("compaction and its retry", func(t *testing.T) {
		client := &scriptedCompleter{responses: []scriptedResponse{
			{msg: summaryCall("a", `{"summary":"`+strings.Repeat("long ", 60)+`"}`)},
			{msg: summaryCall("b", `{"summary":"short"}`)},
		}}
		r := newCompactRunner(t, client)
		r.cfg.MaxOutputTokens, r.cfg.CompactReasoningBudgetTokens, r.cfg.CompactMaxBytes = 256, 512, 128
		if err := r.Compact(context.Background()); err != nil {
			t.Fatal(err)
		}
		if len(client.requests) != 2 {
			t.Fatalf("%d requests, want 2", len(client.requests))
		}
		for i, req := range client.requests {
			if req.MaxOutputTokens <= 0 || req.MaxOutputTokens > 256 || req.ReasoningBudgetTokens != 0 {
				t.Errorf("request %d: budget %d with output limit %d", i, req.ReasoningBudgetTokens, req.MaxOutputTokens)
			}
		}
	})
}
