// SPDX-License-Identifier: Apache-2.0

package anthropic_test

import (
	"context"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	sdk "github.com/anthropics/anthropic-sdk-go"

	"github.com/Work-Fort/Adjutant/native/internal/anthropic"
	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/llm"
	"github.com/Work-Fort/Adjutant/native/internal/loop"
)

// smokeFiller pads the system prompt past the minimum cacheable prefix of
// every current model (4096 tokens at most), so prompt caching is exercised.
var smokeFiller = strings.Repeat("Reference note: this paragraph only pads the system prompt for the prompt-cache test and carries no instructions. ", 400)

// TestAnthropicLiveSmoke runs the anthropic-loop harness against the real
// Messages API: a multi-step bash task with thinking (signed thinking blocks
// replayed in history), prompt-cache accounting, a view_image call, a
// compaction and a follow-up turn. It runs once with the main model
// (ADJUTANT_ANTHROPIC_SMOKE_MODEL, else ADJUTANT_NATIVE_MODEL /
// ADJUTANT_ANTHROPIC_MODEL, else claude-haiku-5-5; adaptive
// thinking) and once with a model without adaptive thinking or effort
// (ADJUTANT_ANTHROPIC_SMOKE_LEGACY_MODEL, default claude-haiku-4-5-20251001,
// "none" skips it), where the client must fall back to budgeted thinking.
// It only runs via `mise run native:smoke-anthropic`; plain `go test` never
// touches the network.
func TestAnthropicLiveSmoke(t *testing.T) {
	if os.Getenv("ADJUTANT_ANTHROPIC_SMOKE") != "1" {
		t.Skip("live Anthropic smoke test disabled (run `mise run native:smoke-anthropic`)")
	}
	model := envOr("ADJUTANT_ANTHROPIC_SMOKE_MODEL", envOr("ADJUTANT_NATIVE_MODEL", envOr("ADJUTANT_ANTHROPIC_MODEL", "claude-haiku-5-5")))
	legacy := envOr("ADJUTANT_ANTHROPIC_SMOKE_LEGACY_MODEL", "claude-haiku-4-5-20251001")
	t.Run("adaptive/"+model, func(t *testing.T) { runAnthropicSmoke(t, model, "high") })
	if legacy != "none" {
		// ADJUTANT_ANTHROPIC_EFFORT is set too: the model rejects it, and the
		// client must drop it along with adaptive thinking.
		t.Run("legacy/"+legacy, func(t *testing.T) { runAnthropicSmoke(t, legacy, "medium") })
	}
}

func envOr(name, def string) string {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		return v
	}
	return def
}

func runAnthropicSmoke(t *testing.T, model, effort string) {
	ws := t.TempDir()
	t.Setenv("ADJUTANT_PROVIDER", config.ProviderAnthropic)
	t.Setenv("ADJUTANT_HARNESS", config.HarnessAnthropicLoop)
	t.Setenv("ADJUTANT_NATIVE_MODEL", model)
	t.Setenv("ADJUTANT_WORKSPACE", ws)
	t.Setenv("ADJUTANT_ANTHROPIC_EFFORT", effort)
	t.Setenv("HIVE_URL", "")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Finalize(); err != nil {
		t.Fatal(err)
	}
	c, err := anthropic.NewClient(anthropic.Options{
		BaseURL: cfg.OpenAIBaseURL, APIKey: cfg.OpenAIAPIKey, AuthScheme: cfg.AnthropicAuthScheme, TLS: cfg.OpenAITLS,
		MaxTokens: cfg.AnthropicMaxTokens, Thinking: cfg.AnthropicThinking, Effort: cfg.AnthropicEffort,
		PromptCache: cfg.AnthropicPromptCache, MaxRetries: cfg.LLMMaxRetries, ExtraBody: cfg.ExtraBody,
	})
	if err != nil {
		t.Fatal(err)
	}
	writeRedPNG(t, filepath.Join(ws, "swatch.png"))

	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()
	r := loop.NewRunner(c, model, "You are a test agent. Use the bash tool to run commands and the view_image tool to look at images.\n\n"+smokeFiller, cfg, nil, nil)
	responses, cachedMax := 0, 0
	r.SetResponseFunc(func(resp llm.ChatResponse) {
		responses++
		cached := 0
		if resp.Usage.CachedTokens != nil {
			cached = *resp.Usage.CachedTokens
		}
		cachedMax = max(cachedMax, cached)
		t.Logf("response %d: %d tool call(s), finish=%s input_tokens=%d cached_input_tokens=%d output_tokens=%d",
			responses, len(resp.Message.ToolCalls), resp.FinishReason, resp.Usage.PromptTokens, cached, resp.Usage.CompletionTokens)
	})

	// 1. Multi-step bash task with thinking; each step replays the signed
	// thinking blocks of the previous assistant turns.
	out, err := r.HandleBurst(ctx, "Run `echo $((6*7)) > n.txt`. In a separate, later tool call run `cat n.txt`. Then reply with the number it printed.")
	if err != nil || !strings.Contains(out, "42") {
		t.Fatalf("bash task: out=%q err=%v", out, err)
	}
	if responses < 3 {
		t.Errorf("expected at least 3 responses, got %d", responses)
	}
	signed := signedThinkingBlocks(r.History())
	t.Logf("signed thinking blocks in history: %d", signed)
	if signed == 0 {
		t.Errorf("expected at least one signed thinking block in history")
	}

	// 2. Prompt cache: later steps read the cached system prompt and tools.
	if cachedMax == 0 {
		t.Errorf("expected cached_input_tokens > 0 on a later request")
	}

	// 3. view_image against the real Messages API.
	out, err = r.HandleBurst(ctx, "Use the view_image tool to open swatch.png, then reply with the single colour that fills it.")
	if err != nil || !strings.Contains(strings.ToLower(out), "red") {
		t.Fatalf("view_image: out=%q err=%v", out, err)
	}
	if !llm.HasImages(r.History()) {
		t.Errorf("the image left the history: the provider refused it")
	}

	// 4. Compaction and a follow-up turn.
	if err := r.Compact(ctx); err != nil {
		t.Fatalf("compaction: %v", err)
	}
	out, err = r.HandleBurst(ctx, "Which number was in n.txt? Reply with the number only.")
	if err != nil || !strings.Contains(out, "42") {
		t.Fatalf("after compaction: out=%q err=%v", out, err)
	}
}

func signedThinkingBlocks(history []llm.Message) int {
	n := 0
	for _, m := range history {
		blocks, _ := m.Native.([]sdk.ContentBlockParamUnion)
		for _, b := range blocks {
			if b.OfThinking != nil && b.OfThinking.Signature != "" {
				n++
			}
		}
	}
	return n
}

func writeRedPNG(t *testing.T, path string) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 64, 64))
	for y := 0; y < 64; y++ {
		for x := 0; x < 64; x++ {
			img.Set(x, y, color.RGBA{R: 220, A: 255})
		}
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := png.Encode(f, img); err != nil {
		t.Fatal(err)
	}
}
