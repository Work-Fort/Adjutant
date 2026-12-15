// SPDX-License-Identifier: Apache-2.0

package anthropic

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/Work-Fort/Adjutant/openai/internal/llm"
)

func TestSamplingAndMaxTokensRequestBody(t *testing.T) {
	ptr := func(f float64) *float64 { return &f }
	cases := []struct {
		name        string
		thinking    string
		temp, topP  *float64
		limit       int // per-request limit from the loop
		budget      int
		wantTemp    any
		wantTopP    any
		wantMax     float64
		wantEnabled bool
	}{
		{"adaptive drops temperature", "adaptive", ptr(0.5), nil, 0, 0, nil, nil, 64000, false},
		{"adaptive omits the default 1", "adaptive", ptr(1), nil, 0, 0, nil, nil, 64000, false},
		{"adaptive drops low top_p", "adaptive", nil, ptr(0.8), 0, 0, nil, nil, 64000, false},
		{"adaptive keeps allowed top_p", "adaptive", nil, ptr(0.95), 0, 0, nil, 0.95, 64000, false},
		{"enabled drops temperature", "enabled", ptr(0.5), nil, 0, 2048, nil, nil, 64000, true},
		{"enabled without room for the budget is off", "enabled", ptr(0.5), nil, 2000, 2048, 0.5, nil, 2000, false},
		{"off keeps sampling", "off", ptr(0.5), ptr(0.8), 0, 0, 0.5, 0.8, 64000, false},
		{"request limit overrides the default", "off", nil, nil, 128000, 0, nil, nil, 128000, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cap := &captured{}
			srv := newServer(t, cap, streamResp(textStream("ok")))
			c, err := NewClient(Options{BaseURL: srv.URL, APIKey: "k", Thinking: tc.thinking, Temperature: tc.temp, TopP: tc.topP})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := c.Complete(context.Background(), llm.ChatRequest{
				Model: "claude-test", Messages: []llm.Message{{Role: "user", Content: "hi"}},
				MaxOutputTokens: tc.limit, ReasoningBudgetTokens: tc.budget,
			}); err != nil {
				t.Fatal(err)
			}
			b := cap.bodies[0]
			if b["temperature"] != tc.wantTemp || b["top_p"] != tc.wantTopP || b["max_tokens"] != tc.wantMax {
				t.Fatalf("body: %v", b)
			}
			thinking, _ := b["thinking"].(map[string]any)
			if (thinking["type"] == "enabled") != tc.wantEnabled {
				t.Fatalf("thinking: %v", thinking)
			}
		})
	}
}

func TestInputPlusMaxTokensIsOverflow(t *testing.T) {
	cap := &captured{}
	srv := newServer(t, cap, errResp(http.StatusBadRequest, "invalid_request_error", "input length and `max_tokens` exceed context limit: 150000 + 64000 > 200000, decrease input length or `max_tokens` and try again"))
	c, err := NewClient(Options{BaseURL: srv.URL, APIKey: "k"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Complete(context.Background(), llm.ChatRequest{Model: "claude-test", Messages: []llm.Message{{Role: "user", Content: "hi"}}})
	if !errors.Is(err, llm.ErrContextOverflow) {
		t.Fatalf("err=%v", err)
	}
}
