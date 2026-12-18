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
