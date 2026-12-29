// SPDX-License-Identifier: Apache-2.0

package loop

import (
	"context"
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/native/internal/llm"
)

func TestReconfigureKeepsHistory(t *testing.T) {
	var oldModels, newModels []string
	oldClient := fakeCompleter{fn: func(_ context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
		oldModels = append(oldModels, req.Model)
		return llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: "one"}, Usage: llm.Usage{PromptTokens: 900}}, nil
	}}
	var seen []llm.Message
	newClient := fakeCompleter{fn: func(_ context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
		newModels = append(newModels, req.Model)
		seen = req.Messages
		return llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: "two"}}, nil
	}}
	cfg := testConfig()
	cfg.ContextWindow = 100000
	r := NewRunner(oldClient, "old-model", "system", cfg, nil, nil)
	if _, err := r.HandleBurst(context.Background(), "first"); err != nil {
		t.Fatal(err)
	}
	next := cfg
	next.ReasoningEffort = "high"
	r.Reconfigure(newClient, "new-model", next, []string{"ADJUTANT_PROVIDER=anthropic"})
	if r.lastPromptTokens != 0 {
		t.Errorf("lastPromptTokens = %d after Reconfigure", r.lastPromptTokens)
	}
	if out := r.runBash(context.Background(), `{"command":"echo $ADJUTANT_PROVIDER"}`); !strings.Contains(out, "anthropic") {
		t.Errorf("bash env not updated: %q", out)
	}
	reply, err := r.HandleBurst(context.Background(), "second")
	if err != nil || reply != "two" {
		t.Fatalf("reply %q, err %v", reply, err)
	}
	if len(oldModels) != 1 || oldModels[0] != "old-model" || len(newModels) != 1 || newModels[0] != "new-model" {
		t.Fatalf("models old=%v new=%v", oldModels, newModels)
	}
	// system, first, one, second
	if len(seen) != 4 || seen[1].Content != "first" || seen[2].Content != "one" || seen[3].Content != "second" {
		t.Fatalf("history not kept: %+v", seen)
	}
}

func TestSetBashEnvReplacesTheEnvironment(t *testing.T) {
	cfg := testConfig()
	cfg.Workspace = t.TempDir()
	r := NewRunner(fakeCompleter{}, "m", "system", cfg, []string{"HIVE_EXAMPLE_VALUE=value"}, nil)
	if out := r.runBash(context.Background(), `{"command":"echo ref=$HIVE_EXAMPLE_VALUE"}`); !strings.Contains(out, "ref=value") {
		t.Fatalf("bash env missing the variable: %q", out)
	}
	r.SetBashEnv([]string{"OTHER=1"})
	if out := r.runBash(context.Background(), `{"command":"echo ref=$HIVE_EXAMPLE_VALUE"}`); strings.Contains(out, "ref=value") {
		t.Fatalf("bash env still has the variable: %q", out)
	}
}

// The handoff writer proof never reaches bash, even as an explicit value.
func TestBashNeverGetsTheHandoffProof(t *testing.T) {
	cfg := testConfig()
	cfg.Workspace = t.TempDir()
	r := NewRunner(fakeCompleter{}, "m", "system", cfg, []string{"HIVE_HANDOFF_CONTEXT_REF=proof"}, nil)
	if out := r.runBash(context.Background(), `{"command":"echo ref=${HIVE_HANDOFF_CONTEXT_REF-unset}"}`); !strings.Contains(out, "ref=unset") {
		t.Fatalf("bash saw the proof: %q", out)
	}
}
