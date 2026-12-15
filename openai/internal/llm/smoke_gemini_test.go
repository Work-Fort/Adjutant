// SPDX-License-Identifier: Apache-2.0

package llm

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/openai/internal/config"
)

// TestGeminiLiveSmoke performs a real 2-turn tool-call round trip against the
// Gemini OpenAI-compatible endpoint. It only runs via `mise run
// openai:smoke-gemini` (ADJUTANT_GEMINI_SMOKE=1) with ADJUTANT_GOOGLE_API_KEY_FILE
// set; plain `go test` never touches the network.
func TestGeminiLiveSmoke(t *testing.T) {
	keyFile := os.Getenv("ADJUTANT_GOOGLE_API_KEY_FILE")
	if os.Getenv("ADJUTANT_GEMINI_SMOKE") != "1" || keyFile == "" {
		t.Skip("live Gemini smoke test disabled (run `mise run openai:smoke-gemini` with ADJUTANT_GOOGLE_API_KEY_FILE set)")
	}
	key, err := config.ReadSecretFile(keyFile)
	if err != nil {
		t.Fatal(err)
	}
	model := os.Getenv("ADJUTANT_OPENAI_MODEL")
	if model == "" {
		model = "gemini-3.5-flash-lite"
	}
	base := os.Getenv("ADJUTANT_OPENAI_BASE_URL")
	if base == "" {
		base = GoogleOpenAIBaseURL
	}
	c, err := NewClient(base, key, config.TLSConfig{})
	if err != nil {
		t.Fatal(err)
	}
	c.SetProvider(ProviderGoogle)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	tools := []Tool{{
		Type: "function",
		Function: ToolFunction{
			Name:        "bash",
			Description: "Execute a bash command and return its output.",
			Parameters: map[string]any{
				"$schema":              "http://json-schema.org/draft-07/schema#",
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"command": map[string]any{"type": "string", "description": "Shell command"},
				},
				"required": []string{"command"},
			},
		},
	}}
	history := []Message{
		{Role: "system", Content: "You are a test agent. Always use the bash tool when asked to run a command."},
		{Role: "user", Content: "Run the command `echo adjutant-smoke` with the bash tool, then tell me exactly what it printed."},
	}

	resp1, err := c.Complete(ctx, ChatRequest{Model: model, Messages: history, Tools: tools, ToolChoice: "auto", ReasoningBudgetTokens: 1024})
	if err != nil {
		t.Fatalf("turn 1: %v", err)
	}
	if len(resp1.Message.ToolCalls) == 0 {
		t.Fatalf("turn 1: expected a tool call, got content %q", resp1.Message.Content)
	}
	t.Logf("turn 1: %d tool call(s), signature present=%v, usage=%+v", len(resp1.Message.ToolCalls), len(resp1.Message.ToolCalls[0].ExtraContent) > 0, resp1.Usage)
	history = append(history, resp1.Message)
	for _, tc := range resp1.Message.ToolCalls {
		history = append(history, Message{Role: "tool", ToolCallID: tc.ID, Content: "exit_code: 0\nadjutant-smoke"})
	}

	resp2, err := c.Complete(ctx, ChatRequest{Model: model, Messages: history, Tools: tools, ToolChoice: "auto", ReasoningBudgetTokens: 1024})
	if err != nil {
		t.Fatalf("turn 2 (thought signature round trip): %v", err)
	}
	if !strings.Contains(resp2.Message.Content, "adjutant-smoke") {
		t.Fatalf("turn 2: expected answer to mention adjutant-smoke, got %q", resp2.Message.Content)
	}
	if resp2.Usage.TotalTokens == 0 {
		t.Errorf("turn 2: expected stream usage (include_usage), got %+v", resp2.Usage)
	}
	t.Logf("turn 2: %q usage=%+v", resp2.Message.Content, resp2.Usage)
}
