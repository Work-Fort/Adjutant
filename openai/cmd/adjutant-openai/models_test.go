// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Work-Fort/Adjutant/openai/internal/config"
)

// TestModelsRoundRereadsKeyFile: with a file-backed key, every discovery round
// sends the key the file holds now, so `models --interval` survives a rotation
// of the keeper's access token.
func TestModelsRoundRereadsKeyFile(t *testing.T) {
	for _, harness := range []string{"", config.HarnessAnthropicLoop} {
		t.Run("harness="+harness, func(t *testing.T) {
			var mu sync.Mutex
			var seen []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
				if key == "" {
					key = r.Header.Get("X-Api-Key")
				}
				mu.Lock()
				seen = append(seen, key)
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				if harness == config.HarnessAnthropicLoop {
					_, _ = io.WriteString(w, `{"data":[{"id":"m-1","type":"model","display_name":"M","created_at":"2026-01-01T00:00:00Z"}],"has_more":false,"first_id":"m-1","last_id":"m-1"}`)
					return
				}
				_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"m-1","object":"model"}]}`)
			}))
			defer srv.Close()

			keyFile := filepath.Join(t.TempDir(), "access-token")
			if err := os.WriteFile(keyFile, []byte("token-a\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg := config.Config{
				Harness:             harness,
				OpenAIBaseURL:       srv.URL,
				OpenAIAPIKey:        "token-a",
				OpenAIAPIKeyFile:    keyFile,
				AnthropicAuthScheme: "bearer",
			}
			round := func() {
				t.Helper()
				if err := modelsRound(context.Background(), cfg, "", false, false, 0, io.Discard); err != nil {
					t.Fatalf("round: %v", err)
				}
			}
			round()
			if err := os.WriteFile(keyFile, []byte("token-b\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			round()
			if err := os.Remove(keyFile); err != nil {
				t.Fatal(err)
			}
			if err := modelsRound(context.Background(), cfg, "", false, false, 0, io.Discard); err == nil {
				t.Error("a missing key file was not refused")
			}

			mu.Lock()
			defer mu.Unlock()
			if len(seen) != 2 || seen[0] != "token-a" || seen[1] != "token-b" {
				t.Errorf("keys sent %q, want [token-a token-b]", seen)
			}
		})
	}
}

// TestModelsChatGPTPlan: `models --push` with provider openai-chatgpt reads the
// plan's models[] list, pushes no default settings (the provider refuses them
// in a profile) and never lists models with an API key in the token file.
func TestModelsChatGPTPlan(t *testing.T) {
	var listed int
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		listed++
		_, _ = io.WriteString(w, `{"models":[{"slug":"gpt-5.5","display_name":"GPT-5.5","visibility":"list","context_window":272000,"max_output_tokens":128000},{"slug":"hidden","visibility":"hide"}]}`)
	}))
	defer llmSrv.Close()
	var pushed string
	hiveSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut || r.URL.Path != "/v1/catalog/accounts/chatgpt-plan/models" {
			t.Errorf("hive request %s %s", r.Method, r.URL.Path)
		}
		b, _ := io.ReadAll(r.Body)
		pushed = string(b)
	}))
	defer hiveSrv.Close()

	keyFile := filepath.Join(t.TempDir(), "chatgpt-plan")
	if err := os.WriteFile(keyFile, []byte("plan-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{
		Provider:         config.ProviderOpenAIChatGPT,
		Harness:          config.HarnessResponsesLoop,
		PlanUsage:        true,
		OpenAIBaseURL:    llmSrv.URL, // the test server; Finalize pins the real one
		OpenAIAPIKeyFile: keyFile,
		HiveURL:          hiveSrv.URL,
	}
	if err := modelsRound(context.Background(), cfg, "chatgpt-plan", true, true, 0, io.Discard); err != nil {
		t.Fatal(err)
	}
	if want := `{"models":[{"id":"gpt-5.5","display_name":"GPT-5.5","context_window":272000}]}`; pushed != want {
		t.Fatalf("pushed %s, want %s", pushed, want)
	}
	if err := os.WriteFile(keyFile, []byte("sk-proj-x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := modelsRound(context.Background(), cfg, "chatgpt-plan", false, false, 0, io.Discard); err == nil || listed != 1 {
		t.Fatalf("API key: err=%v after %d list(s)", err, listed)
	}
}
