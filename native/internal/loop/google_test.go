// SPDX-License-Identifier: Apache-2.0

package loop

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/llm"
)

const sigA = `{"google":{"thought_signature":"SIG_A_opaque=="}}`

// TestGoogleThoughtSignaturesSurviveTurnsAndCompaction drives the runner with a
// real llm.Client against a Gemini-shaped fixture server and asserts the
// thought signature is echoed back unchanged on the next turn and in the
// compaction request, and that empty tool-call ids are synthesized consistently.
func TestGoogleThoughtSignaturesSurviveTurnsAndCompaction(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(raw))
		n := len(bodies)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		switch n {
		case 1: // whole tool call, empty id, with signature
			_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"role":"assistant","content":null,"tool_calls":[{"extra_content":`+sigA+`,"function":{"arguments":"{\"command\":\"echo hi\"}","name":"bash"},"id":"","type":"function"}]},"finish_reason":"tool_calls","index":0}],"usage":{"prompt_tokens":100,"completion_tokens":10,"total_tokens":110}}`+"\n\ndata: [DONE]\n\n")
		case 2: // compaction (forced below) answers with record_summary
			_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"role":"assistant","tool_calls":[{"function":{"arguments":"{\"summary\":\"ran echo\"}","name":"record_summary"},"id":"fc-2","type":"function"}]},"finish_reason":"tool_calls","index":0}],"usage":{"prompt_tokens":120,"completion_tokens":5,"total_tokens":125}}`+"\n\ndata: [DONE]\n\n")
		default:
			_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"role":"assistant","content":"done"},"finish_reason":"stop","index":0}],"usage":{"prompt_tokens":50,"completion_tokens":2,"total_tokens":52}}`+"\n\ndata: [DONE]\n\n")
		}
	}))
	defer srv.Close()

	client, err := llm.NewClient(srv.URL, "k", config.TLSConfig{})
	if err != nil {
		t.Fatal(err)
	}
	client.SetProvider(llm.ProviderGoogle)

	cfg := testConfig()
	cfg.ContextWindow = 1_000_000
	cfg.CompactMaxBytes = 0
	steps := 0
	r := NewRunner(client, "gemini-2.5-flash", "sys", cfg, nil, func(_ context.Context, cmd string) string {
		return "exit_code: 0\nhi"
	})
	// Force a compaction before the second LLM step.
	r.SetSteerFunc(func() string {
		steps++
		if steps == 1 {
			if err := r.Compact(context.Background()); err != nil {
				t.Errorf("compact: %v", err)
			}
		}
		return ""
	})
	reply, err := r.HandleBurst(context.Background(), "say hi")
	if err != nil {
		t.Fatalf("HandleBurst: %v", err)
	}
	if reply != "done" {
		t.Fatalf("reply %q", reply)
	}
	if u := r.LastTurnUsage(); u.TotalTokens != 110+125+52 {
		t.Fatalf("usage not accumulated: %+v", u)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 3 {
		t.Fatalf("expected 3 requests, got %d", len(bodies))
	}
	// Request 2 is the compaction request: history carries the assistant tool
	// call with its signature unchanged and a tool result pointing at the
	// synthesized id.
	var compactReq struct {
		Messages []struct {
			Role       string          `json:"role"`
			ToolCallID string          `json:"tool_call_id"`
			ToolCalls  []llm.ToolCall  `json:"tool_calls"`
			Extra      json.RawMessage `json:"extra_content"`
		} `json:"messages"`
		ReasoningEffort string `json:"reasoning_effort"`
	}
	if err := json.Unmarshal([]byte(bodies[1]), &compactReq); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(bodies[1], `"extra_content":`+sigA) {
		t.Fatalf("signature not echoed in compaction request: %s", bodies[1])
	}
	if compactReq.ReasoningEffort != "low" || strings.Contains(bodies[1], "reasoning_budget_tokens") {
		t.Fatalf("compaction budget not mapped to reasoning_effort=low: %s", bodies[1])
	}
	var callID, resultID string
	for _, m := range compactReq.Messages {
		if m.Role == "assistant" && len(m.ToolCalls) > 0 {
			callID = m.ToolCalls[0].ID
		}
		if m.Role == "tool" {
			resultID = m.ToolCallID
		}
	}
	if callID == "" || callID != resultID {
		t.Fatalf("synthesized id mismatch: call=%q result=%q", callID, resultID)
	}
	if strings.Contains(bodies[0], "reasoning_budget_tokens") || !strings.Contains(bodies[0], `"reasoning_effort":"medium"`) {
		t.Fatalf("normal turn budget not mapped: %s", bodies[0])
	}
}

// TestGoogleThoughtSignatureEchoedOnNextTurn checks the plain multi-turn path
// (no compaction): the follow-up request repeats the signed tool call verbatim.
func TestGoogleThoughtSignatureEchoedOnNextTurn(t *testing.T) {
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(raw))
		w.Header().Set("Content-Type", "application/json")
		if len(bodies) == 1 {
			_, _ = io.WriteString(w, `{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","content":null,"tool_calls":[{"extra_content":`+sigA+`,"function":{"arguments":"{\"command\":\"true\"}","name":"bash"},"id":"fc-1","type":"function"}]}}]}`)
			return
		}
		_, _ = io.WriteString(w, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"ok"}}]}`)
	}))
	defer srv.Close()
	client, err := llm.NewClient(srv.URL, "k", config.TLSConfig{})
	if err != nil {
		t.Fatal(err)
	}
	client.SetProvider(llm.ProviderGoogle)
	cfg := testConfig()
	cfg.ContextWindow = 1_000_000
	r := NewRunner(client, "gemini-2.5-pro", "sys", cfg, nil, func(context.Context, string) string { return "exit_code: 0" })
	if _, err := r.HandleBurst(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	if len(bodies) != 2 || !strings.Contains(bodies[1], `"id":"fc-1","type":"function","function":{"name":"bash","arguments":"{\"command\":\"true\"}"},"extra_content":`+sigA) {
		t.Fatalf("signed tool call not echoed verbatim: %v", bodies)
	}
}
