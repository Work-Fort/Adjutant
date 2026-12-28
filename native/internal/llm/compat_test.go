// SPDX-License-Identifier: Apache-2.0

package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/native/internal/config"
)

func novitaFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "novita", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// sseServer serves fixture as SSE and records each request body.
func sseServer(t *testing.T, fixture string, bodies *[]string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		*bodies = append(*bodies, string(raw))
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, fixture)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func requestMessages(t *testing.T, body string) []map[string]any {
	t.Helper()
	var req struct {
		Messages []map[string]any `json:"messages"`
	}
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		t.Fatalf("decode request: %v", err)
	}
	return req.Messages
}

// Kimi K2 thinking (Novita / Moonshot) requires the assistant message of a
// tool-call turn, including reasoning_content, to be sent back unchanged.
func TestKimiReasoningContentRoundTripWhenEchoEnabled(t *testing.T) {
	var bodies []string
	srv := sseServer(t, novitaFixture(t, "kimi_k2_thinking_tool_call.sse"), &bodies)
	c, err := NewClient(srv.URL, "k", config.TLSConfig{})
	if err != nil {
		t.Fatal(err)
	}
	c.SetEchoReasoningContent(true)

	history := []Message{{Role: "user", Content: "which branch?"}}
	resp, err := c.Complete(context.Background(), ChatRequest{Model: "moonshotai/kimi-k2-thinking", Messages: history})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Message.ReasoningContent != "The user wants the branch. I should run git status." {
		t.Fatalf("reasoning = %q", resp.Message.ReasoningContent)
	}
	if len(resp.Message.ToolCalls) != 1 || resp.Message.ToolCalls[0].ID != "functions.bash:0" ||
		resp.Message.ToolCalls[0].Function.Arguments != `{"command":"git status"}` {
		t.Fatalf("tool calls = %+v", resp.Message.ToolCalls)
	}

	history = append(history, resp.Message, Message{Role: "tool", ToolCallID: "functions.bash:0", Content: "On branch master"})
	if _, err := c.Complete(context.Background(), ChatRequest{Model: "moonshotai/kimi-k2-thinking", Messages: history}); err != nil {
		t.Fatal(err)
	}
	msgs := requestMessages(t, bodies[1])
	if len(msgs) != 3 {
		t.Fatalf("messages = %v", msgs)
	}
	asst := msgs[1]
	if asst["role"] != "assistant" || asst["reasoning_content"] != resp.Message.ReasoningContent {
		t.Fatalf("assistant tool-call turn must echo reasoning_content: %v", asst)
	}
	calls, _ := asst["tool_calls"].([]any)
	if len(calls) != 1 || calls[0].(map[string]any)["id"] != "functions.bash:0" {
		t.Fatalf("assistant tool_calls not echoed: %v", asst)
	}
	if msgs[2]["tool_call_id"] != "functions.bash:0" {
		t.Fatalf("tool result id mismatch: %v", msgs[2])
	}
}

// Chat Completions requires content in a tool message, even if it is empty. An
// assistant message with only tool calls leaves it out.
func TestEmptyContentSentOnlyForToolMessages(t *testing.T) {
	for _, echo := range []bool{false, true} {
		var bodies []string
		srv := sseServer(t, novitaFixture(t, "kimi_k2_thinking_tool_call.sse"), &bodies)
		c, err := NewClient(srv.URL, "k", config.TLSConfig{})
		if err != nil {
			t.Fatal(err)
		}
		c.SetEchoReasoningContent(echo)
		// The extra body makes the client encode the request a second time.
		c.SetExtraBody(map[string]json.RawMessage{"top_k": json.RawMessage("1")})
		if _, err := c.Complete(context.Background(), ChatRequest{Model: "m", Messages: []Message{
			{Role: "user", Content: "hi"},
			{Role: "assistant", ReasoningContent: "thoughts", ToolCalls: []ToolCall{{ID: "c1", Type: "function", Function: FunctionCall{Name: "bash", Arguments: "{}"}}}},
			{Role: "tool", ToolCallID: "c1"},
		}}); err != nil {
			t.Fatal(err)
		}
		msgs := requestMessages(t, bodies[0])
		if content, ok := msgs[1]["content"]; ok {
			t.Errorf("echo=%v: assistant message has content %v", echo, content)
		}
		if want := map[string]any{"role": "tool", "tool_call_id": "c1", "content": ""}; !reflect.DeepEqual(msgs[2], want) {
			t.Errorf("echo=%v: tool message = %v, want %v", echo, msgs[2], want)
		}
	}
}

func TestResponsesSendsEmptyToolOutput(t *testing.T) {
	got, err := json.Marshal(responsesInput([]Message{{Role: "tool", ToolCallID: "c1"}}, true))
	if err != nil {
		t.Fatal(err)
	}
	if want := `[{"type":"function_call_output","call_id":"c1","output":""}]`; string(got) != want {
		t.Errorf("input = %s, want %s", got, want)
	}
}

// Endpoints such as DeepSeek's deepseek-reasoner reject reasoning_content in
// requests with HTTP 400, so the echo is opt-in and off by default.
func TestReasoningContentNotSentByDefault(t *testing.T) {
	var bodies []string
	srv := sseServer(t, novitaFixture(t, "kimi_k2_thinking_tool_call.sse"), &bodies)
	c, err := NewClient(srv.URL, "k", config.TLSConfig{})
	if err != nil {
		t.Fatal(err)
	}
	history := []Message{
		{Role: "user", Content: "hi"},
		{Role: "assistant", ReasoningContent: "secret thoughts", ToolCalls: []ToolCall{{ID: "c1", Type: "function", Function: FunctionCall{Name: "bash", Arguments: "{}"}}}},
		{Role: "tool", ToolCallID: "c1", Content: "ok"},
	}
	if _, err := c.Complete(context.Background(), ChatRequest{Model: "m", Messages: history}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(bodies[0], "reasoning_content") {
		t.Fatalf("reasoning_content must not be sent by default: %s", bodies[0])
	}
	if history[1].ReasoningContent != "secret thoughts" {
		t.Fatal("caller history must not be mutated")
	}
}

// Whole tool calls arriving in separate chunks with the same index and empty
// ids are distinct calls; OpenAI-style fragments after them still merge.
func TestWholeToolCallsSameIndexEmptyIDsNotMerged(t *testing.T) {
	var bodies []string
	srv := sseServer(t, novitaFixture(t, "whole_calls_same_index_no_ids.sse"), &bodies)
	c, err := NewClient(srv.URL, "k", config.TLSConfig{})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Complete(context.Background(), ChatRequest{Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	var args []string
	ids := map[string]bool{}
	for _, tc := range resp.Message.ToolCalls {
		args = append(args, tc.Function.Arguments)
		if tc.Function.Name != "bash" || tc.ID == "" {
			t.Fatalf("bad call %+v", tc)
		}
		ids[tc.ID] = true
	}
	want := []string{`{"command":"ls"}`, `{"command":"pwd"}`, `{"command":"git status"}`}
	if !reflect.DeepEqual(args, want) {
		t.Fatalf("args = %q, want %q", args, want)
	}
	if len(ids) != 3 {
		t.Fatalf("synthesized ids must be unique: %v", ids)
	}
}

func TestSynthesizedToolCallIDsAreRandom(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 200; i++ {
		msg := Message{ToolCalls: []ToolCall{{Function: FunctionCall{Name: "bash"}}}}
		fillToolCallIDs(&msg)
		id := msg.ToolCalls[0].ID
		if !strings.HasPrefix(id, "call_adj_") || len(id) != len("call_adj_")+24 {
			t.Fatalf("unexpected id %q", id)
		}
		if seen[id] {
			t.Fatalf("duplicate id %q across restarts", id)
		}
		seen[id] = true
	}
}

func TestSanitizeGoogleSchemaCombinesOneOfAnyOfAndFlattensAllOf(t *testing.T) {
	in := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"v": map[string]any{
				"anyOf": []any{map[string]any{"type": "string"}},
				"oneOf": []any{map[string]any{"type": "integer"}, map[string]any{"type": "boolean"}},
			},
		},
		"required": []any{"v"},
		"allOf": []any{
			map[string]any{
				"properties": map[string]any{
					"v":    map[string]any{"type": "number"}, // parent wins
					"name": map[string]any{"type": "string", "format": "email"},
				},
				"required":    []any{"name", "v"},
				"description": "merged member",
			},
			map[string]any{"oneOf": []any{map[string]any{"required": []any{"name"}}}},
		},
	}
	out := SanitizeGoogleSchema(in).(map[string]any)
	b, _ := json.Marshal(out)
	s := string(b)
	for _, bad := range []string{"allOf", "oneOf", `"email"`} {
		if strings.Contains(s, bad) {
			t.Fatalf("schema still contains %s: %s", bad, s)
		}
	}
	props := out["properties"].(map[string]any)
	v := props["v"].(map[string]any)
	wantV := []any{
		map[string]any{"type": "string"},
		map[string]any{"type": "integer"},
		map[string]any{"type": "boolean"},
	}
	if !reflect.DeepEqual(v["anyOf"], wantV) {
		t.Fatalf("oneOf/anyOf not combined: %v", v["anyOf"])
	}
	if _, ok := props["name"]; !ok {
		t.Fatalf("allOf properties not merged: %s", s)
	}
	if !reflect.DeepEqual(out["required"], []any{"v", "name"}) {
		t.Fatalf("required = %v", out["required"])
	}
	if out["description"] != "merged member" {
		t.Fatalf("description = %v", out["description"])
	}
	if !reflect.DeepEqual(out["anyOf"], []any{map[string]any{"required": []any{"name"}}}) {
		t.Fatalf("allOf member anyOf not carried: %v", out["anyOf"])
	}
}
