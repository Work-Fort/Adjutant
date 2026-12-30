// SPDX-License-Identifier: Apache-2.0

package anthropic

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/native/internal/llm"
)

func compactionStream() string {
	return sse(
		`{"type":"message_start","message":{"id":"msg_c","type":"message","role":"assistant","model":"claude-test","content":[],"stop_reason":null,"usage":{"input_tokens":30,"output_tokens":1}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"compaction","content":"","encrypted_content":"","signature":null}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"compaction_delta","content":"summary of earlier turns","encrypted_content":"enc-1"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"continuing"}}`,
		`{"type":"content_block_stop","index":1}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":7,"iterations":[{"type":"compaction","input_tokens":180000,"output_tokens":900,"cache_read_input_tokens":0,"cache_creation_input_tokens":0},{"type":"message","input_tokens":30,"output_tokens":7,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}]}}`,
		`{"type":"message_stop"}`,
	)
}

func compactingRequest(trigger int) llm.ChatRequest {
	return llm.ChatRequest{
		Model:                "claude-test",
		ServerCompactTrigger: trigger,
		Messages: []llm.Message{
			{Role: "system", Content: "sys"},
			{Role: "user", Content: "hello"},
		},
	}
}

func TestServerCompactionRequestAndResponse(t *testing.T) {
	cap := &captured{}
	srv := newServer(t, cap, streamResp(compactionStream()), streamResp(textStream("next")))
	c, err := NewClient(Options{BaseURL: srv.URL, APIKey: "k", ServerCompaction: true, PromptCache: true})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Complete(context.Background(), compactingRequest(120000))
	if err != nil {
		t.Fatal(err)
	}
	if got := cap.headers[0].Get("anthropic-beta"); !strings.Contains(got, "compact-2026-01-12") {
		t.Fatalf("anthropic-beta = %q", got)
	}
	cm, _ := json.Marshal(cap.bodies[0]["context_management"])
	if want := `{"edits":[{"trigger":{"type":"input_tokens","value":120000},"type":"compact_20260112"}]}`; string(cm) != want {
		t.Fatalf("context_management = %s, want %s", cm, want)
	}
	if cap.bodies[0]["system"] == nil || cap.bodies[0]["stream"] != true {
		t.Fatalf("beta body lost the stable params: %v", cap.bodies[0])
	}
	if !resp.Compacted || resp.Message.Content != "continuing" {
		t.Fatalf("compacted=%v content=%q", resp.Compacted, resp.Message.Content)
	}
	u := resp.Usage
	if u.PromptTokens != 30 || u.CompletionTokens != 7 || u.CompactionPromptTokens != 180000 || u.CompactionCompletionTokens != 900 || u.TotalTokens != 180937 {
		t.Fatalf("usage = %+v", u)
	}

	// The compaction block goes back verbatim, through the beta endpoint, also
	// for a request without a trigger (a handoff summary).
	next := llm.ChatRequest{Model: "claude-test", Messages: []llm.Message{
		{Role: "system", Content: "sys"},
		resp.Message,
		{Role: "user", Content: "go on"},
	}}
	if _, err := c.Complete(context.Background(), next); err != nil {
		t.Fatal(err)
	}
	if got := cap.headers[1].Get("anthropic-beta"); !strings.Contains(got, "compact-2026-01-12") {
		t.Fatalf("second request anthropic-beta = %q", got)
	}
	if _, ok := cap.bodies[1]["context_management"]; ok {
		t.Fatal("context_management sent without a trigger")
	}
	msgs, _ := json.Marshal(cap.bodies[1]["messages"])
	for _, want := range []string{`"type":"compaction"`, `"encrypted_content":"enc-1"`, `"content":"summary of earlier turns"`} {
		if !strings.Contains(string(msgs), want) {
			t.Fatalf("messages lack %s: %s", want, msgs)
		}
	}
}

func TestServerCompactionOffOrSmallTriggerUsesStableEndpoint(t *testing.T) {
	for name, tc := range map[string]struct {
		enabled bool
		trigger int
	}{
		"disabled":      {false, 120000},
		"small trigger": {true, llm.MinServerCompactTrigger - 1},
		"no trigger":    {true, 0},
	} {
		t.Run(name, func(t *testing.T) {
			cap := &captured{}
			srv := newServer(t, cap, streamResp(textStream("ok")))
			c, _ := NewClient(Options{BaseURL: srv.URL, APIKey: "k", ServerCompaction: tc.enabled})
			if _, err := c.Complete(context.Background(), compactingRequest(tc.trigger)); err != nil {
				t.Fatal(err)
			}
			if got := cap.headers[0].Get("anthropic-beta"); got != "" {
				t.Fatalf("anthropic-beta = %q", got)
			}
			if _, ok := cap.bodies[0]["context_management"]; ok {
				t.Fatal("context_management sent")
			}
		})
	}
}

func TestServerCompactionRejectedFallsBack(t *testing.T) {
	cap := &captured{}
	srv := newServer(t, cap,
		errResp(http.StatusBadRequest, "invalid_request_error", "context_management: compact_20260112 is not supported on this model"),
		streamResp(textStream("ok")))
	c, _ := NewClient(Options{BaseURL: srv.URL, APIKey: "k", ServerCompaction: true})
	if !c.ServerCompaction("claude-test") {
		t.Fatal("ServerCompaction false before a rejection")
	}
	if _, err := c.Complete(context.Background(), compactingRequest(120000)); err != nil {
		t.Fatal(err)
	}
	if _, ok := cap.bodies[1]["context_management"]; ok {
		t.Fatal("retry still asked for compaction")
	}
	if c.ServerCompaction("claude-test") {
		t.Fatal("ServerCompaction still true after the model rejected it")
	}
	if !c.ServerCompaction("claude-other") {
		t.Fatal("rejection leaked to another model")
	}
}
