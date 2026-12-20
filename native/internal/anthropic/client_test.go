// SPDX-License-Identifier: Apache-2.0

package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	sdk "github.com/anthropics/anthropic-sdk-go"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/llm"
	"github.com/Work-Fort/Adjutant/native/internal/loop"
)

func sse(events ...string) string {
	var b strings.Builder
	for _, e := range events {
		var probe struct {
			Type string `json:"type"`
		}
		_ = json.Unmarshal([]byte(e), &probe)
		fmt.Fprintf(&b, "event: %s\ndata: %s\n\n", probe.Type, e)
	}
	return b.String()
}

func toolUseStream() string {
	return sse(
		`{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-test","content":[],"stop_reason":null,"usage":{"input_tokens":10,"cache_read_input_tokens":90,"cache_creation_input_tokens":5,"output_tokens":1}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"plan: list files"}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig-abc"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_1","name":"bash","input":{}}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"command\":"}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"\"ls\"}"}}`,
		`{"type":"content_block_stop","index":1}`,
		`{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":20}}`,
		`{"type":"message_stop"}`,
	)
}

func textStream(text string) string {
	return sse(
		`{"type":"message_start","message":{"id":"msg_2","type":"message","role":"assistant","model":"claude-test","content":[],"stop_reason":null,"usage":{"input_tokens":3,"output_tokens":1}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"`+text+`"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":4}}`,
		`{"type":"message_stop"}`,
	)
}

type captured struct {
	mu      sync.Mutex
	bodies  []map[string]any
	headers []http.Header
}

func newServer(t *testing.T, cap *captured, responses ...func(w http.ResponseWriter)) *httptest.Server {
	t.Helper()
	var n int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		cap.mu.Lock()
		cap.bodies = append(cap.bodies, body)
		cap.headers = append(cap.headers, r.Header.Clone())
		i := n
		n++
		cap.mu.Unlock()
		if i >= len(responses) {
			t.Errorf("unexpected request %d", i)
			w.WriteHeader(500)
			return
		}
		responses[i](w)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func streamResp(body string) func(w http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, body)
	}
}

func errResp(status int, typ, msg string) func(w http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		fmt.Fprintf(w, `{"type":"error","error":{"type":%q,"message":%q}}`, typ, msg)
	}
}

func TestAnthropicLoopToolRoundTrip(t *testing.T) {
	cap := &captured{}
	srv := newServer(t, cap, streamResp(toolUseStream()), streamResp(textStream("done")))
	c, err := NewClient(Options{
		BaseURL:     srv.URL,
		APIKey:      "sk-ant-api-test",
		PromptCache: true,
		ExtraBody: map[string]json.RawMessage{
			"metadata": json.RawMessage(`{"user_id":"adjutant"}`),
			"model":    json.RawMessage(`"evil"`),
			"stream":   json.RawMessage(`false`),
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	var ran []string
	cfg := config.Config{MaxTurns: 5, ContextWindow: 200000, CompactThreshold: 0.9}
	runner := loop.NewRunner(c, "claude-test", "SYSTEM PROMPT", cfg, nil, func(_ context.Context, cmd string) string {
		ran = append(ran, cmd)
		return "exit_code: 0\nfile.txt"
	})
	reply, err := runner.HandleBurst(context.Background(), "list files")
	if err != nil {
		t.Fatal(err)
	}
	if reply != "done" || len(ran) != 1 || ran[0] != "ls" {
		t.Fatalf("reply=%q ran=%v", reply, ran)
	}
	u := runner.LastTurnUsage()
	if u.PromptTokens != 105+3 || u.CompletionTokens != 24 || u.TotalTokens != 132 {
		t.Fatalf("usage: %+v", u)
	}

	if len(cap.bodies) != 2 {
		t.Fatalf("requests: %d", len(cap.bodies))
	}
	h := cap.headers[0]
	if h.Get("X-Api-Key") != "sk-ant-api-test" || h.Get("Authorization") != "" || h.Get("Anthropic-Version") == "" {
		t.Fatalf("headers: %v", h)
	}
	first := cap.bodies[0]
	if first["model"] != "claude-test" || first["stream"] != true {
		t.Fatalf("extra_body overrode reserved keys: model=%v stream=%v", first["model"], first["stream"])
	}
	if md, _ := first["metadata"].(map[string]any); md["user_id"] != "adjutant" {
		t.Fatalf("extra_body not merged: %v", first["metadata"])
	}
	if th, _ := first["thinking"].(map[string]any); th["type"] != "adaptive" {
		t.Fatalf("thinking: %v", first["thinking"])
	}
	if tc, _ := first["tool_choice"].(map[string]any); tc["type"] != "auto" {
		t.Fatalf("tool_choice: %v", first["tool_choice"])
	}
	sys := first["system"].([]any)[0].(map[string]any)
	if sys["text"] != "SYSTEM PROMPT" || sys["cache_control"] == nil {
		t.Fatalf("system: %v", sys)
	}
	tools := first["tools"].([]any)
	if len(tools) != 3 || tools[0].(map[string]any)["name"] != "bash" || tools[0].(map[string]any)["input_schema"] == nil {
		t.Fatalf("tools: %v", tools)
	}

	// Second request replays the thinking block verbatim and folds the tool result.
	msgs := cap.bodies[1]["messages"].([]any)
	if len(msgs) != 3 {
		t.Fatalf("messages: %v", msgs)
	}
	asst := msgs[1].(map[string]any)["content"].([]any)
	think := asst[0].(map[string]any)
	if think["type"] != "thinking" || think["signature"] != "sig-abc" || think["thinking"] != "plan: list files" {
		t.Fatalf("thinking not replayed: %v", think)
	}
	if asst[1].(map[string]any)["type"] != "tool_use" || asst[1].(map[string]any)["id"] != "toolu_1" {
		t.Fatalf("tool_use not replayed: %v", asst[1])
	}
	user := msgs[2].(map[string]any)["content"].([]any)
	res := user[0].(map[string]any)
	if res["type"] != "tool_result" || res["tool_use_id"] != "toolu_1" || res["cache_control"] == nil {
		t.Fatalf("tool_result: %v", res)
	}
	// Breakpoints were not persisted into the earlier (first) user message.
	firstUser := msgs[0].(map[string]any)["content"].([]any)[0].(map[string]any)
	if firstUser["cache_control"] != nil {
		t.Fatalf("stale cache_control on earlier message: %v", firstUser)
	}
}

func TestAnthropicAuthModes(t *testing.T) {
	for _, tc := range []struct {
		name, key, scheme, wantAPIKey, wantAuth string
	}{
		{"keyless", "", "", "", ""},
		{"bearer", "gw-token", "bearer", "", "Bearer gw-token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ANTHROPIC_API_KEY", "must-not-be-used")
			cap := &captured{}
			srv := newServer(t, cap, streamResp(textStream("ok")))
			c, err := NewClient(Options{BaseURL: srv.URL, APIKey: tc.key, AuthScheme: tc.scheme})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := c.Complete(context.Background(), llm.ChatRequest{Model: "m", Messages: []llm.Message{{Role: "user", Content: "hi"}}}); err != nil {
				t.Fatal(err)
			}
			h := cap.headers[0]
			if h.Get("X-Api-Key") != tc.wantAPIKey || h.Get("Authorization") != tc.wantAuth {
				t.Fatalf("x-api-key=%q authorization=%q", h.Get("X-Api-Key"), h.Get("Authorization"))
			}
		})
	}
}

func TestAnthropicErrorMapping(t *testing.T) {
	cap := &captured{}
	srv := newServer(t, cap,
		errResp(400, "invalid_request_error", "prompt is too long: 250000 tokens > 200000 maximum"),
		errResp(429, "rate_limit_error", "slow down"),
		errResp(401, "authentication_error", "invalid x-api-key"),
		errResp(400, "invalid_request_error", "Your credit balance is too low to access the Anthropic API"),
		streamResp(sse(
			`{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"m","content":[],"stop_reason":null,"usage":{"input_tokens":1,"output_tokens":0}}}`,
			`{"type":"message_delta","delta":{"stop_reason":"refusal"},"usage":{"output_tokens":0}}`,
			`{"type":"message_stop"}`,
		)),
	)
	c, err := NewClient(Options{BaseURL: srv.URL, APIKey: "k", MaxRetries: 0})
	if err != nil {
		t.Fatal(err)
	}
	req := llm.ChatRequest{Model: "m", Messages: []llm.Message{{Role: "user", Content: "hi"}}}
	if _, err := c.Complete(context.Background(), req); !errors.Is(err, llm.ErrContextOverflow) {
		t.Fatalf("overflow: %v", err)
	}
	if _, err := c.Complete(context.Background(), req); !errors.Is(err, llm.ErrRateLimited) {
		t.Fatalf("rate limit: %v", err)
	}
	_, err = c.Complete(context.Background(), req)
	if !errors.Is(err, llm.ErrUnauthorized) || errors.Is(err, llm.ErrRateLimited) || strings.Contains(err.Error(), "k\"") {
		t.Fatalf("auth error: %v", err)
	}
	if _, err := c.Complete(context.Background(), req); !errors.Is(err, llm.ErrNoCredit) {
		t.Fatalf("no credit: %v", err)
	}
	if _, err := c.Complete(context.Background(), req); err == nil || !strings.Contains(err.Error(), "refusal") {
		t.Fatalf("refusal: %v", err)
	}
}

func TestConvertMessagesFixups(t *testing.T) {
	// Compaction retry shape: assistant tool_use followed directly by user text.
	sys, msgs := ConvertMessages([]llm.Message{
		{Role: "system", Content: "S"},
		{Role: "user", Content: "u1"},
		{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "t1", Function: llm.FunctionCall{Name: "record_summary", Arguments: `{"summary":"x"}`}}}},
		{Role: "user", Content: "shorter please"},
		{Role: "user", Content: "and another"},
	})
	if sys != "S" || len(msgs) != 3 {
		t.Fatalf("sys=%q msgs=%d", sys, len(msgs))
	}
	last := msgs[2]
	if last.Role != sdk.MessageParamRoleUser || len(last.Content) != 3 || last.Content[0].OfToolResult == nil || last.Content[0].OfToolResult.ToolUseID != "t1" {
		t.Fatalf("placeholder tool_result missing/misplaced: %+v", last.Content)
	}

	// Invalid JSON arguments degrade to an empty object; history starting with
	// an assistant turn gets a leading user turn.
	_, msgs = ConvertMessages([]llm.Message{
		{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "t2", Function: llm.FunctionCall{Name: "bash", Arguments: `{bad`}}}},
		{Role: "tool", ToolCallID: "t2", Content: ""},
	})
	if len(msgs) != 3 || msgs[0].Role != sdk.MessageParamRoleUser {
		t.Fatalf("leading user turn: %+v", msgs)
	}
	raw, _ := json.Marshal(msgs[1].Content[0])
	if !strings.Contains(string(raw), `"input":{}`) {
		t.Fatalf("invalid args not normalized: %s", raw)
	}
}

func TestRateLimitCarriesRetryAfter(t *testing.T) {
	srv := newServer(t, &captured{}, func(w http.ResponseWriter) {
		w.Header().Set("Retry-After", "90")
		errResp(http.StatusTooManyRequests, "rate_limit_error", "slow down")(w)
	})
	c, err := NewClient(Options{BaseURL: srv.URL, APIKey: "k", MaxRetries: 0})
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Complete(context.Background(), llm.ChatRequest{Model: "claude-test", Messages: []llm.Message{{Role: "user", Content: "hi"}}})
	if !errors.Is(err, llm.ErrRateLimited) || llm.RetryAfter(err) != 90*time.Second {
		t.Fatalf("err %v, retry after %s", err, llm.RetryAfter(err))
	}
}

// TestAnthropicKeyFileIsReadBeforeEveryRequest: a key replaced in the file is
// used by the next request without a new client; a missing file is refused.
func TestAnthropicKeyFileIsReadBeforeEveryRequest(t *testing.T) {
	file := filepath.Join(t.TempDir(), "api-key")
	if err := os.WriteFile(file, []byte("key-one\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cap := &captured{}
	srv := newServer(t, cap, streamResp(textStream("ok")), streamResp(textStream("ok")))
	c, err := NewClient(Options{BaseURL: srv.URL, APIKey: "start-key", KeyFile: file})
	if err != nil {
		t.Fatal(err)
	}
	req := llm.ChatRequest{Model: "m", Messages: []llm.Message{{Role: "user", Content: "hi"}}}
	if _, err := c.Complete(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("key-two\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Complete(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if got := []string{cap.headers[0].Get("X-Api-Key"), cap.headers[1].Get("X-Api-Key")}; got[0] != "key-one" || got[1] != "key-two" {
		t.Fatalf("keys sent: %v", got)
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Complete(context.Background(), req); !errors.Is(err, llm.ErrUnauthorized) {
		t.Fatalf("missing key file: %v", err)
	}
}
