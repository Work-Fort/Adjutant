// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Work-Fort/Adjutant/native/internal/catalog"
	"github.com/Work-Fort/Adjutant/native/internal/config"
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
		_, _ = io.WriteString(w, `{"models":[{"slug":"gpt-5.5","display_name":"GPT-5.5","visibility":"list","context_window":272000,"max_context_window":872000,"auto_compact_token_limit":null,"effective_context_window_percent":95,"max_output_tokens":128000},
 {"slug":"large","context_window":500000,"max_context_window":872000,"auto_compact_token_limit":420000},
 {"slug":"unknown","context_window":null,"max_context_window":null,"effective_context_window_percent":null},
 {"slug":"hidden","visibility":"hide"}]}`)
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
	if want := `{"models":[{"id":"gpt-5.5","display_name":"GPT-5.5","context_window":272000,"max_context_window":872000,"effective_context_window_percent":95},{"id":"large","context_window":500000,"max_context_window":872000,"auto_compact_token_limit":420000},{"id":"unknown"}],"complete":true}`; pushed != want {
		t.Fatalf("pushed %s, want %s", pushed, want)
	}
	// A legacy reader still sees numeric defaults, not the ceilings.
	var legacy struct {
		Models []struct {
			Window *int `json:"context_window"`
		} `json:"models"`
	}
	if err := json.Unmarshal([]byte(pushed), &legacy); err != nil || len(legacy.Models) != 3 || legacy.Models[0].Window == nil || *legacy.Models[0].Window != 272000 || legacy.Models[1].Window == nil || *legacy.Models[1].Window != 500000 || legacy.Models[2].Window != nil {
		t.Fatalf("legacy decode: %v, body %s", err, pushed)
	}
	if err := os.WriteFile(keyFile, []byte("sk-proj-x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := modelsRound(context.Background(), cfg, "chatgpt-plan", false, false, 0, io.Discard); err == nil || listed != 1 {
		t.Fatalf("API key: err=%v after %d list(s)", err, listed)
	}
}

// TestModelsPushNonAgentIdentity: `models --push --account` with a Hive
// identity that is not a registered agent (HTTP 403/404 on /v1/agents/me*)
// uses the env config and still pushes; 401 and 5xx still fail.
func TestModelsPushNonAgentIdentity(t *testing.T) {
	for _, tc := range []struct {
		status   int
		wantCode int
	}{
		{http.StatusForbidden, 0},
		{http.StatusNotFound, 0},
		{http.StatusUnauthorized, 1},
		{http.StatusInternalServerError, 1},
	} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			var mu sync.Mutex
			var pushed []string
			var pushBody string
			hive := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/agents/me"):
					http.Error(w, "not an agent", tc.status)
				case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/v1/catalog/accounts/"):
					b, _ := io.ReadAll(r.Body)
					mu.Lock()
					pushed = append(pushed, r.URL.Path)
					pushBody = string(b)
					mu.Unlock()
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{}`)
				default:
					http.NotFound(w, r)
				}
			}))
			defer hive.Close()

			dir := t.TempDir()
			keyFile := filepath.Join(dir, "access-token")
			if err := os.WriteFile(keyFile, []byte("opaque-chatgpt-token\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			for k, v := range map[string]string{
				"HIVE_URL":                     hive.URL,
				"HIVE_TOKEN":                   "catalog-push-token",
				"HIVE_TOKEN_FILE":              "",
				"ADJUTANT_HIVE_RETRY_ATTEMPTS": "1",
				"ADJUTANT_EXPECTED_RUNTIME":    "",
				"ADJUTANT_PROVIDER":            "openai-chatgpt",
				"ADJUTANT_OPENAI_MODEL":        "gpt-5.5",
				"ADJUTANT_OPENAI_API_KEY":      "",
				"ADJUTANT_OPENAI_API_KEY_FILE": keyFile,
				"ADJUTANT_OPENAI_BASE_URL":     "",
				"ADJUTANT_CREDENTIAL_REF":      "",
				"ADJUTANT_HARNESS":             "",
				"ADJUTANT_ACCOUNT":             "",
				"ADJUTANT_SECRETS_DIR":         dir,
				"ADJUTANT_AUTH_SHARE_DIR":      dir,
				"FLOW_WORK_ITEM_ID":            "",
				config.DispatchProfileEnv:      "",
			} {
				t.Setenv(k, v)
			}

			var seenCfg config.Config
			orig := discoverModelsFn
			discoverModelsFn = func(_ context.Context, cfg config.Config) ([]catalog.Model, bool, error) {
				seenCfg = cfg
				return []catalog.Model{{ID: "gpt-5.5"}}, true, nil
			}
			defer func() { discoverModelsFn = orig }()

			var out strings.Builder
			code := runModels([]string{"--push", "--account", "chatgpt-plan"}, &out)
			if code != tc.wantCode {
				t.Fatalf("exit code %d, want %d", code, tc.wantCode)
			}
			mu.Lock()
			defer mu.Unlock()
			if tc.wantCode != 0 {
				if len(pushed) != 0 {
					t.Fatalf("pushed despite HTTP %d: %v", tc.status, pushed)
				}
				return
			}
			if seenCfg.Provider != config.ProviderOpenAIChatGPT || seenCfg.OpenAIAPIKeyFile != keyFile {
				t.Fatalf("discovery cfg: provider=%q key file=%q", seenCfg.Provider, seenCfg.OpenAIAPIKeyFile)
			}
			if strings.TrimSpace(out.String()) != "gpt-5.5" {
				t.Fatalf("stdout = %q", out.String())
			}
			if len(pushed) != 1 || pushed[0] != "/v1/catalog/accounts/chatgpt-plan/models" || !strings.Contains(pushBody, "gpt-5.5") {
				t.Fatalf("pushed %v body %s", pushed, pushBody)
			}
		})
	}
}
