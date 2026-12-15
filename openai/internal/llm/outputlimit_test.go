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

const okCompletion = `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`

// limitServer records request bodies; reject answers 400 when it returns a message.
func limitServer(t *testing.T, reject func(map[string]any) string) (*Client, *[]map[string]any) {
	t.Helper()
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		bodies = append(bodies, body)
		w.Header().Set("Content-Type", "application/json")
		if msg := reject(body); msg != "" {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": msg}})
			return
		}
		_, _ = io.WriteString(w, okCompletion)
	}))
	t.Cleanup(srv.Close)
	c, err := NewClient(srv.URL, "", config.TLSConfig{})
	if err != nil {
		t.Fatal(err)
	}
	c.SetRetryPolicy(RetryPolicy{})
	return c, &bodies
}

func accept(map[string]any) string { return "" }

func TestOutputLimitField(t *testing.T) {
	cases := []struct {
		name          string
		limit         int
		completion    bool
		extra         map[string]json.RawMessage
		maxTokens     any
		maxCompletion any
	}{
		{"unset sends neither", 0, false, nil, nil, nil},
		{"unset sends neither on OpenAI", 0, true, nil, nil, nil},
		{"max_tokens by default", 8192, false, nil, 8192.0, nil},
		{"max_completion_tokens on OpenAI", 8192, true, nil, nil, 8192.0},
		{"extra_body max_tokens wins", 8192, true, map[string]json.RawMessage{"max_tokens": json.RawMessage("100")}, 100.0, nil},
		{"extra_body max_completion_tokens wins", 8192, false, map[string]json.RawMessage{"max_completion_tokens": json.RawMessage("100")}, nil, 100.0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, bodies := limitServer(t, accept)
			c.useMaxCompletionTokens.Store(tc.completion)
			c.SetExtraBody(tc.extra)
			if _, err := c.Complete(context.Background(), ChatRequest{Model: "m", MaxOutputTokens: tc.limit}); err != nil {
				t.Fatal(err)
			}
			b := (*bodies)[0]
			if b["max_tokens"] != tc.maxTokens || b["max_completion_tokens"] != tc.maxCompletion {
				t.Fatalf("body: %v", b)
			}
		})
	}
}

func TestRequiresMaxCompletionTokens(t *testing.T) {
	for url, want := range map[string]bool{
		"https://api.openai.com/v1":               true,
		"https://eu.api.openai.com/v1":            true,
		"https://x.openai.azure.com/openai/v1":    true,
		"https://api.novita.ai/openai":            false,
		"https://openrouter.ai/api/v1":            false,
		"http://gpu-box:11434/v1":                 false,
		"https://api.openai.com.example.test/v1":  false,
		"https://generativelanguage.example.test": false,
	} {
		if got := requiresMaxCompletionTokens(url); got != want {
			t.Errorf("%s: %v, want %v", url, got, want)
		}
	}
}

func TestOutputLimitSwitchesFieldWhenRejected(t *testing.T) {
	c, bodies := limitServer(t, func(b map[string]any) string {
		if b["max_tokens"] != nil {
			return "Unsupported parameter: 'max_tokens' is not supported with this model. Use 'max_completion_tokens' instead."
		}
		return ""
	})
	for range 2 {
		if _, err := c.Complete(context.Background(), ChatRequest{Model: "m", MaxOutputTokens: 50}); err != nil {
			t.Fatal(err)
		}
	}
	// Rejected once, resent, then remembered.
	if len(*bodies) != 3 || (*bodies)[1]["max_completion_tokens"] != 50.0 || (*bodies)[2]["max_completion_tokens"] != 50.0 {
		t.Fatalf("bodies: %v", *bodies)
	}

	c, bodies = limitServer(t, func(map[string]any) string { return "bad request" })
	if _, err := c.Complete(context.Background(), ChatRequest{Model: "m", MaxOutputTokens: 50}); err == nil || len(*bodies) != 1 {
		t.Fatalf("unrelated 400 must not be resent: err=%v requests=%d", err, len(*bodies))
	}
}
