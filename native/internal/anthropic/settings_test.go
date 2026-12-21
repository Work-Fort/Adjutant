// SPDX-License-Identifier: Apache-2.0

package anthropic

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/Work-Fort/Adjutant/native/internal/llm"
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

// TestUnsupportedThinkingAndEffortFallBack covers the live Messages API
// answers of models that reject a thinking type or the effort parameter: the
// request is resent without the control and later requests leave it out.
func TestUnsupportedThinkingAndEffortFallBack(t *testing.T) {
	const (
		noAdaptive = "adaptive thinking is not supported on this model"
		noEnabled  = "\"thinking.type.enabled\" is not supported for this model. Use \"thinking.type.adaptive\" and \"output_config.effort\" to control thinking behavior."
		noEffort   = "This model does not support the effort parameter."
	)
	req := llm.ChatRequest{Model: "claude-test", Messages: []llm.Message{{Role: "user", Content: "hi"}}, ReasoningBudgetTokens: 2048}
	thinkingType := func(b map[string]any) any {
		th, _ := b["thinking"].(map[string]any)
		return th["type"]
	}
	effortOf := func(b map[string]any) any {
		oc, _ := b["output_config"].(map[string]any)
		return oc["effort"]
	}

	t.Run("adaptive and effort on an older model", func(t *testing.T) {
		cap := &captured{}
		srv := newServer(t, cap,
			errResp(http.StatusBadRequest, "invalid_request_error", noAdaptive),
			errResp(http.StatusBadRequest, "invalid_request_error", noEffort),
			streamResp(textStream("ok")), streamResp(textStream("ok")))
		c, err := NewClient(Options{BaseURL: srv.URL, APIKey: "k", Effort: "high"})
		if err != nil {
			t.Fatal(err)
		}
		attempts := 0
		ctx := llm.WithAttemptObserver(context.Background(), llm.AttemptObserver{BeforeSend: func() { attempts++ }})
		for i := 0; i < 2; i++ {
			if _, err := c.Complete(ctx, req); err != nil {
				t.Fatalf("request %d: %v", i, err)
			}
		}
		if attempts != 4 {
			t.Errorf("observed %d attempts, want 4", attempts)
		}
		if len(cap.bodies) != 4 {
			t.Fatalf("requests: %d", len(cap.bodies))
		}
		want := []struct{ thinking, effort any }{{"adaptive", "high"}, {"enabled", "high"}, {"enabled", nil}, {"enabled", nil}}
		for i, w := range want {
			if got := thinkingType(cap.bodies[i]); got != w.thinking {
				t.Errorf("request %d thinking=%v, want %v", i, got, w.thinking)
			}
			if got := effortOf(cap.bodies[i]); got != w.effort {
				t.Errorf("request %d effort=%v, want %v", i, got, w.effort)
			}
		}
		if th := cap.bodies[3]["thinking"].(map[string]any); th["budget_tokens"] != float64(2048) {
			t.Errorf("budget: %v", th)
		}
	})

	t.Run("enabled on an adaptive-only model", func(t *testing.T) {
		cap := &captured{}
		srv := newServer(t, cap, errResp(http.StatusBadRequest, "invalid_request_error", noEnabled), streamResp(textStream("ok")))
		c, err := NewClient(Options{BaseURL: srv.URL, APIKey: "k", Thinking: "enabled"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Complete(context.Background(), req); err != nil {
			t.Fatal(err)
		}
		if len(cap.bodies) != 2 || thinkingType(cap.bodies[0]) != "enabled" || thinkingType(cap.bodies[1]) != "adaptive" {
			t.Fatalf("bodies: %v", cap.bodies)
		}
	})

	t.Run("other 400 is not retried", func(t *testing.T) {
		cap := &captured{}
		srv := newServer(t, cap, errResp(http.StatusBadRequest, "invalid_request_error", "messages: bad"))
		c, err := NewClient(Options{BaseURL: srv.URL, APIKey: "k"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Complete(context.Background(), req); !errors.Is(err, llm.ErrRequestRejected) {
			t.Fatalf("err=%v", err)
		}
		if len(cap.bodies) != 1 {
			t.Fatalf("requests: %d", len(cap.bodies))
		}
	})

	t.Run("rejection of a control that was not sent is not retried", func(t *testing.T) {
		cap := &captured{}
		srv := newServer(t, cap,
			errResp(http.StatusBadRequest, "invalid_request_error", noAdaptive),
			errResp(http.StatusBadRequest, "invalid_request_error", noAdaptive))
		c, err := NewClient(Options{BaseURL: srv.URL, APIKey: "k", Thinking: "off"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Complete(context.Background(), req); !errors.Is(err, llm.ErrRequestRejected) {
			t.Fatalf("err=%v", err)
		}
		if len(cap.bodies) != 1 {
			t.Fatalf("requests: %d", len(cap.bodies))
		}
	})
}

// TestReasoningEffortSetting checks that the request's reasoning effort (Hive
// settings.reasoning_effort / compact_reasoning_effort) drives
// output_config.effort on anthropic-loop, ahead of ADJUTANT_ANTHROPIC_EFFORT.
func TestReasoningEffortSetting(t *testing.T) {
	cases := []struct {
		name, opt, req string
		wantEffort     any
		wantThinking   any
	}{
		{"env effort only", "high", "", "high", "adaptive"},
		{"request wins", "high", "low", "low", "adaptive"},
		{"xhigh passes", "", "xhigh", "xhigh", "adaptive"},
		{"minimal maps to low", "", "minimal", "low", "adaptive"},
		{"none turns thinking off", "high", "none", nil, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cap := &captured{}
			srv := newServer(t, cap, streamResp(textStream("ok")))
			c, err := NewClient(Options{BaseURL: srv.URL, APIKey: "k", Effort: tc.opt})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := c.Complete(context.Background(), llm.ChatRequest{
				Model: "claude-test", Messages: []llm.Message{{Role: "user", Content: "hi"}}, ReasoningEffort: tc.req,
			}); err != nil {
				t.Fatal(err)
			}
			b := cap.bodies[0]
			oc, _ := b["output_config"].(map[string]any)
			th, _ := b["thinking"].(map[string]any)
			if oc["effort"] != tc.wantEffort || th["type"] != tc.wantThinking {
				t.Fatalf("output_config=%v thinking=%v", b["output_config"], b["thinking"])
			}
		})
	}
}
