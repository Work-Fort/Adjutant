// SPDX-License-Identifier: Apache-2.0

package llm_test

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/llm"
	"github.com/Work-Fort/Adjutant/native/internal/loop"
)

// TestResponsesLiveSmoke runs a multi-step Bash task, a compaction and another
// turn against the real Responses API. It only runs via `mise run
// openai:smoke-responses`; plain `go test` never touches the network.
func TestResponsesLiveSmoke(t *testing.T) {
	if os.Getenv("ADJUTANT_RESPONSES_SMOKE") != "1" {
		t.Skip("live Responses smoke test disabled (run `mise run openai:smoke-responses`)")
	}
	t.Setenv("ADJUTANT_HARNESS", config.HarnessResponsesLoop)
	t.Setenv("ADJUTANT_WORKSPACE", t.TempDir())
	if os.Getenv("ADJUTANT_OPENAI_BASE_URL") == "" {
		t.Setenv("ADJUTANT_OPENAI_BASE_URL", "https://api.openai.com/v1")
	}
	t.Setenv("HIVE_URL", "")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	c, err := llm.NewResponsesClient(llm.ResponsesOptions{
		BaseURL: cfg.OpenAIBaseURL, APIKey: cfg.OpenAIAPIKey, TLS: cfg.OpenAITLS, Retry: llm.DefaultRetryPolicy(),
		PlanUsage: cfg.PlanUsage, Temperature: cfg.Temperature, TopP: cfg.TopP, ExtraBody: cfg.ExtraBody,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	r := loop.NewRunner(c, cfg.OpenAIModel, "You are a test agent. Use the bash tool to run commands.", cfg, nil, nil)
	responses, encrypted := 0, false
	r.SetResponseFunc(func(resp llm.ChatResponse) {
		responses++
		t.Logf("response %d: %d tool call(s), prompt=%d completion=%d", responses, len(resp.Message.ToolCalls), resp.Usage.PromptTokens, resp.Usage.CompletionTokens)
	})

	out, err := r.HandleBurst(ctx, "Run `echo $((6*7)) > n.txt`. In a separate, later tool call run `cat n.txt`. Then reply with the number it printed.")
	if err != nil || !strings.Contains(out, "42") {
		t.Fatalf("task: out=%q err=%v", out, err)
	}
	if responses < 3 {
		t.Errorf("expected at least 3 responses, got %d", responses)
	}
	for _, m := range r.History() {
		encrypted = encrypted || llm.HasEncryptedReasoning(m)
	}
	t.Logf("encrypted reasoning returned: %v", encrypted)
	if err := r.Compact(ctx); err != nil {
		t.Fatalf("compaction: %v", err)
	}
	out, err = r.HandleBurst(ctx, "Which number was in n.txt? Reply with the number only.")
	if err != nil || !strings.Contains(out, "42") {
		t.Fatalf("after compaction: out=%q err=%v", out, err)
	}
}
