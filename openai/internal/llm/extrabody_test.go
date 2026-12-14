// SPDX-License-Identifier: Apache-2.0

package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Work-Fort/Adjutant/openai/internal/config"
)

func TestExtraBodyAndSamplingMergedKeyless(t *testing.T) {
	var body map[string]any
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		auth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
	}))
	defer srv.Close()

	c, err := NewClient(srv.URL, "", config.TLSConfig{})
	if err != nil {
		t.Fatal(err)
	}
	temp := 0.3
	c.SetSampling(&temp, nil)
	c.SetExtraBody(map[string]json.RawMessage{
		"chat_template_kwargs": json.RawMessage(`{"enable_thinking":false}`),
		"model":                json.RawMessage(`"evil"`),
		"messages":             json.RawMessage(`[]`),
		"tools":                json.RawMessage(`[]`),
		"stream":               json.RawMessage(`false`),
	})
	resp, err := c.Complete(context.Background(), ChatRequest{
		Model:    "real-model",
		Messages: []Message{{Role: "user", Content: "hi"}},
		Tools:    []Tool{{Type: "function", Function: ToolFunction{Name: "bash", Parameters: map[string]any{"type": "object"}}}},
	})
	if err != nil || resp.Message.Content != "ok" {
		t.Fatalf("resp=%+v err=%v", resp, err)
	}
	if auth != "" {
		t.Fatalf("keyless client sent Authorization header")
	}
	if body["model"] != "real-model" || body["stream"] != true || len(body["messages"].([]any)) != 1 || len(body["tools"].([]any)) != 1 {
		t.Fatalf("reserved keys overridden: %v", body)
	}
	if kw, _ := body["chat_template_kwargs"].(map[string]any); kw["enable_thinking"] != false {
		t.Fatalf("extra_body not merged: %v", body)
	}
	if body["temperature"] != 0.3 || body["top_p"] != nil {
		t.Fatalf("sampling: temperature=%v top_p=%v", body["temperature"], body["top_p"])
	}
}
