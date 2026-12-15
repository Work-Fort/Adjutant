// SPDX-License-Identifier: Apache-2.0

package llm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/openai/internal/config"
)

func TestCompleteSSEToolCallReassemblyAndUsage(t *testing.T) {
	var capturedBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		capturedBody = string(raw)

		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, strings.Join([]string{
			`data: {"choices":[{"delta":{"role":"assistant","reasoning_content":"think "}}]}`,
			`data: {"choices":[{"delta":{"reasoning_content":"more","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"ba","arguments":"{\"comm"}}]}}]}`,
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"sh","arguments":"and\":\"echo hi\"}"}}]},"finish_reason":"tool_calls"}]}`,
			`data: {"choices":[],"usage":{"prompt_tokens":120,"completion_tokens":30,"total_tokens":150}}`,
			`data: [DONE]`,
			"",
		}, "\n"))
	}))
	defer srv.Close()

	client, err := NewClient(srv.URL, "secret-key", config.TLSConfig{})
	if err != nil {
		t.Fatal(err)
	}

	resp, err := client.Complete(context.Background(), ChatRequest{
		Model:                 "local-qwen",
		Messages:              []Message{{Role: "user", Content: "hi"}},
		ReasoningBudgetTokens: 0,
	})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}

	if strings.Contains(capturedBody, "reasoning_budget_tokens") {
		t.Fatalf("expected reasoning_budget_tokens omitted when 0, got %s", capturedBody)
	}
	if resp.Message.ReasoningContent != "think more" {
		t.Fatalf("unexpected reasoning content: %q", resp.Message.ReasoningContent)
	}
	if len(resp.Message.ToolCalls) != 1 || resp.Message.ToolCalls[0].Function.Name != "bash" || resp.Message.ToolCalls[0].Function.Arguments != `{"command":"echo hi"}` {
		t.Fatalf("unexpected tool calls: %+v", resp.Message.ToolCalls)
	}
	if resp.Usage.PromptTokens != 120 || resp.FinishReason != "tool_calls" {
		t.Fatalf("unexpected usage/finish: %+v %q", resp.Usage, resp.FinishReason)
	}
}

func TestCompleteJSONFallbackAndOverflowClassification(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req["reasoning_budget_tokens"] == float64(512) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"code":"context_length_exceeded","message":"prompt is too long"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"done"}}],"usage":{"prompt_tokens":10,"total_tokens":15}}`)
	}))
	defer srv.Close()

	client, err := NewClient(srv.URL, "", config.TLSConfig{})
	if err != nil {
		t.Fatal(err)
	}

	resp, err := client.Complete(context.Background(), ChatRequest{Model: "m"})
	if err != nil {
		t.Fatalf("JSON fallback failed: %v", err)
	}
	if resp.Message.Content != "done" || resp.Usage.PromptTokens != 10 {
		t.Fatalf("unexpected JSON response: %+v", resp)
	}

	_, err = client.Complete(context.Background(), ChatRequest{Model: "m", ReasoningBudgetTokens: 512})
	if !errors.Is(err, ErrContextOverflow) {
		t.Fatalf("expected ErrContextOverflow, got %v", err)
	}
}

func TestRefusedAccountClassification(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		want   error // nil: neither
	}{
		{401, `{"error":{"message":"Incorrect API key provided","code":"invalid_api_key"}}`, ErrUnauthorized},
		{401, `no json`, ErrUnauthorized},
		{400, `[{"error":{"code":400,"message":"API key not valid. Please pass a valid API key.","status":"INVALID_ARGUMENT"}}]`, ErrUnauthorized},
		{403, `{"error":{"code":403,"message":"denied","status":"PERMISSION_DENIED"}}`, ErrUnauthorized},
		{402, `{"error":{"message":"Insufficient credits","code":402}}`, ErrNoCredit},
		{403, `{"error":{"message":"your input was flagged","code":403}}`, nil},
		{400, `{"error":{"message":"bad request"}}`, nil},
		{500, `oops`, nil},
	} {
		err := classifyHTTPError(tc.status, tc.body, 0)
		for _, target := range []error{ErrUnauthorized, ErrNoCredit} {
			if got := errors.Is(err, target); got != (target == tc.want) {
				t.Errorf("HTTP %d %s: Is(%v) = %t", tc.status, tc.body, target, got)
			}
		}
	}
}
