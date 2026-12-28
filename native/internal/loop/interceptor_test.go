// SPDX-License-Identifier: Apache-2.0

package loop

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/native/internal/llm"
)

// pngHeader is enough for http.DetectContentType to report image/png.
var pngHeader = []byte("\x89PNG\r\n\x1a\n0000000000000000")

func toolCallScript(calls ...llm.ToolCall) (fakeCompleter, *[]llm.ChatRequest) {
	var reqs []llm.ChatRequest
	return fakeCompleter{fn: func(_ context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
		reqs = append(reqs, req)
		if len(reqs) == 1 {
			return llm.ChatResponse{Message: llm.Message{Role: "assistant", ToolCalls: calls}}, nil
		}
		return llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: "done"}}, nil
	}}, &reqs
}

func TestToolInterceptorStopsViewImageBeforeAnyRead(t *testing.T) {
	dir := t.TempDir()
	canary := filepath.Join(dir, "canary.png")
	if err := os.WriteFile(canary, pngHeader, 0o600); err != nil {
		t.Fatal(err)
	}
	args, _ := json.Marshal(map[string]string{"path": canary})
	call := llm.ToolCall{ID: "tc_1", Type: "function", Function: llm.FunctionCall{Name: "view_image", Arguments: string(args)}}

	// Control: without an interceptor the runner opens the canary.
	client, reqs := toolCallScript(call)
	r := NewRunner(client, "m", "sys", testConfig(), nil, func(context.Context, string) string { return "" })
	if _, err := r.HandleBurst(context.Background(), "look"); err != nil {
		t.Fatal(err)
	}
	if tool := (*reqs)[1].Messages[3]; len(tool.Images) != 1 {
		t.Fatalf("control: want the canary image attached, got %+v", tool)
	}

	// Remove read access too: if anything tried to read it, the error would
	// differ from the interceptor's output (and the image would be missing).
	var seen []string
	client, reqs = toolCallScript(call, llm.ToolCall{ID: "tc_2", Type: "function", Function: llm.FunctionCall{Name: "bash", Arguments: `{"command":"rm -rf /"}`}})
	bashRan := false
	r = NewRunner(client, "m", "sys", testConfig(), nil, func(context.Context, string) string { bashRan = true; return "" })
	r.SetToolInterceptor(func(_ context.Context, name, raw string) (string, bool) {
		seen = append(seen, name+" "+raw)
		return "error: " + name + " is not available in replay", true
	})
	if _, err := r.HandleBurst(context.Background(), "look"); err != nil {
		t.Fatal(err)
	}
	if bashRan {
		t.Fatal("bash executor ran despite the interceptor")
	}
	if len(seen) != 2 || !strings.HasPrefix(seen[0], "view_image ") || !strings.Contains(seen[0], canary) {
		t.Fatalf("interceptor saw %q", seen)
	}
	msgs := (*reqs)[1].Messages
	for _, m := range msgs[3:5] {
		if m.Role != "tool" || len(m.Images) != 0 || !strings.Contains(m.Content, "not available in replay") {
			t.Fatalf("tool result not from the interceptor: %+v", m)
		}
	}
}

func TestToolInterceptorPassThrough(t *testing.T) {
	client, reqs := toolCallScript(llm.ToolCall{ID: "tc_1", Type: "function", Function: llm.FunctionCall{Name: "bash", Arguments: `{"command":"echo hi"}`}})
	r := NewRunner(client, "m", "sys", testConfig(), nil, func(_ context.Context, c string) string { return "ran " + c })
	r.SetToolInterceptor(func(context.Context, string, string) (string, bool) { return "", false })
	if _, err := r.HandleBurst(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	if got := (*reqs)[1].Messages[3].Content; got != "ran echo hi" {
		t.Fatalf("got %q", got)
	}
}

func TestEvictNotice(t *testing.T) {
	client, _ := toolCallScript()
	r := NewRunner(client, "m", "sys", testConfig(), nil, nil)
	r.SetNoticeFunc(func(int) string { return "REMINDER" })
	if _, err := r.HandleBurst(context.Background(), "task"); err != nil {
		t.Fatal(err)
	}
	if got := r.History()[1].Content; got != "task\n\nREMINDER" {
		t.Fatalf("got %q", got)
	}
	if n := r.EvictNotice("REMINDER"); n != 1 {
		t.Fatalf("evicted %d", n)
	}
	if got := r.History()[1].Content; got != "task" {
		t.Fatalf("got %q", got)
	}
}
