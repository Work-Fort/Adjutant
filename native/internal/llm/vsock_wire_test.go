// SPDX-License-Identifier: Apache-2.0

package llm_test

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/llm"
	"github.com/Work-Fort/Adjutant/native/internal/network"
)

// wireTools are the loop's inline function tools.
var wireTools = []llm.Tool{{Type: "function", Function: llm.ToolFunction{Name: "bash", Description: "run", Parameters: map[string]any{"type": "object"}}}}

// wireRequests are the requests of a vsock run, as the loop builds them: turn
// 1, turn 2 after a tool result (its history holds provider-specific opaque
// data that must not go over vsock), and a compaction request.
func wireRequests() []struct {
	name string
	req  llm.ChatRequest
} {
	system := llm.Message{Role: "system", Content: "sys"}
	user := llm.Message{Role: "user", Content: "hello"}
	assistant := llm.Message{
		Role:         "assistant",
		Content:      "running",
		ExtraContent: json.RawMessage(`{"google":{"thought_signature":"OPAQUE-MSG"}}`),
		Native: llm.NativeItems(
			`{"type":"reasoning","id":"rs_OPAQUE","encrypted_content":"OPAQUE-REASONING","summary":[]}`,
			`{"type":"function_call","id":"fc_OPAQUE","call_id":"call_1","name":"bash","arguments":"{}"}`,
		),
		ToolCalls: []llm.ToolCall{{
			ID: "call_1", Type: "function", Function: llm.FunctionCall{Name: "bash", Arguments: `{"command":"ls"}`},
			ExtraContent: json.RawMessage(`{"google":{"thought_signature":"OPAQUE-CALL"}}`),
		}},
	}
	tool := llm.Message{Role: "tool", ToolCallID: "call_1", Content: "file.txt"}
	turn := func(cap int, msgs ...llm.Message) llm.ChatRequest {
		return llm.ChatRequest{Model: "m", Messages: msgs, Tools: wireTools, ToolChoice: "auto", MaxOutputTokens: cap}
	}
	return []struct {
		name string
		req  llm.ChatRequest
	}{
		{"turn 1", turn(1000, system, user)},
		{"turn 2", turn(1000, system, user, assistant, tool)},
		{"compaction", turn(500, system, user, assistant, tool, llm.Message{Role: "user", Content: "summarize"})},
	}
}

// checkNoOpaque fails if body carries provider-specific opaque data or the
// extra_body marker.
func checkNoOpaque(t *testing.T, name string, body []byte) {
	t.Helper()
	for _, bad := range []string{"OPAQUE", "extra_content", "x_extra_marker"} {
		if strings.Contains(string(body), bad) {
			t.Errorf("%s: body holds %q: %s", name, bad, body)
		}
	}
}

func TestOpenAILoopWireOverVsock(t *testing.T) {
	stub := newVsockStub(t, func(c net.Conn) {
		writeResponse(c, "application/json", `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"done"}}],"usage":{"prompt_tokens":1,"total_tokens":2}}`)
	})
	c, err := llm.NewClient("vsock://2:5000/v1", "", config.TLSConfig{})
	if err != nil {
		t.Fatal(err)
	}
	c.SetExtraBody(map[string]json.RawMessage{"x_extra_marker": json.RawMessage(`true`)})
	reqs := wireRequests()
	for _, r := range reqs {
		if _, err := c.Complete(context.Background(), r.req); err != nil {
			t.Fatalf("%s: %v", r.name, err)
		}
	}
	seen, bodies := stub.requests(), stub.bodies
	if len(seen) != len(reqs) {
		t.Fatalf("%d requests; want %d", len(seen), len(reqs))
	}
	allowed := []string{"model", "messages", "tools", "tool_choice", "stream", "stream_options", "max_tokens", "max_completion_tokens"}
	for i, r := range reqs {
		if want := (seenRequest{http.MethodPost, "/v1/chat/completions", network.VsockHost, ""}); seen[i] != want {
			t.Errorf("%s: request %+v", r.name, seen[i])
		}
		checkNoOpaque(t, r.name, bodies[i])
		var body map[string]json.RawMessage
		if err := json.Unmarshal(bodies[i], &body); err != nil {
			t.Fatalf("%s: %v", r.name, err)
		}
		for k := range body {
			if !slices.Contains(allowed, k) {
				t.Errorf("%s: unexpected field %q", r.name, k)
			}
		}
		var limit int
		for _, k := range []string{"max_tokens", "max_completion_tokens"} {
			if v, ok := body[k]; ok {
				_ = json.Unmarshal(v, &limit)
			}
		}
		if limit != r.req.MaxOutputTokens {
			t.Errorf("%s: output cap %d; want %d", r.name, limit, r.req.MaxOutputTokens)
		}
		var tools []struct {
			Type     string `json:"type"`
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		}
		_ = json.Unmarshal(body["tools"], &tools)
		if len(tools) != 1 || tools[0].Type != "function" || tools[0].Function.Name != "bash" {
			t.Errorf("%s: tools %s", r.name, body["tools"])
		}
	}
}

func TestResponsesLoopWireOverVsock(t *testing.T) {
	stub := newVsockStub(t, func(c net.Conn) {
		writeResponse(c, "text/event-stream", completed(finalAnswer))
	})
	c, err := llm.NewResponsesClient(llm.ResponsesOptions{
		BaseURL:   "vsock://2:5000/v1",
		ExtraBody: map[string]json.RawMessage{"x_extra_marker": json.RawMessage(`true`)},
	})
	if err != nil {
		t.Fatal(err)
	}
	reqs := wireRequests()
	for _, r := range reqs {
		if _, err := c.Complete(context.Background(), r.req); err != nil {
			t.Fatalf("%s: %v", r.name, err)
		}
	}
	seen, bodies := stub.requests(), stub.bodies
	if len(seen) != len(reqs) {
		t.Fatalf("%d requests; want %d", len(seen), len(reqs))
	}
	allowed := []string{"model", "input", "tools", "tool_choice", "stream", "store", "max_output_tokens"}
	for i, r := range reqs {
		if want := (seenRequest{http.MethodPost, "/v1/responses", network.VsockHost, ""}); seen[i] != want {
			t.Errorf("%s: request %+v", r.name, seen[i])
		}
		checkNoOpaque(t, r.name, bodies[i])
		var body struct {
			Store           *bool `json:"store"`
			MaxOutputTokens int   `json:"max_output_tokens"`
			Tools           []struct {
				Type string `json:"type"`
				Name string `json:"name"`
			} `json:"tools"`
			Input []struct {
				Type string `json:"type"`
				ID   string `json:"id"`
			} `json:"input"`
		}
		if err := json.Unmarshal(bodies[i], &body); err != nil {
			t.Fatalf("%s: %v", r.name, err)
		}
		var fields map[string]json.RawMessage
		_ = json.Unmarshal(bodies[i], &fields)
		for k := range fields {
			if !slices.Contains(allowed, k) {
				t.Errorf("%s: unexpected field %q", r.name, k)
			}
		}
		if body.Store == nil || *body.Store {
			t.Errorf("%s: store is not false", r.name)
		}
		if body.MaxOutputTokens != r.req.MaxOutputTokens {
			t.Errorf("%s: max_output_tokens %d; want %d", r.name, body.MaxOutputTokens, r.req.MaxOutputTokens)
		}
		if len(body.Tools) != 1 || body.Tools[0].Type != "function" || body.Tools[0].Name != "bash" {
			t.Errorf("%s: tools %+v", r.name, body.Tools)
		}
		for _, item := range body.Input {
			if !slices.Contains([]string{"message", "function_call", "function_call_output"}, item.Type) || item.ID != "" {
				t.Errorf("%s: input item %+v", r.name, item)
			}
		}
	}
	// Turn 2 sends the tool call and its result as structured items.
	if !strings.Contains(string(bodies[1]), `"type":"function_call","call_id":"call_1"`) || !strings.Contains(string(bodies[1]), `"type":"function_call_output"`) {
		t.Errorf("turn 2 input: %s", bodies[1])
	}
}
