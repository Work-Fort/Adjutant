// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeHive serves /v1/agents/me/provisioning with the given profile JSON and
// records catalog pushes.
func fakeHive(t *testing.T, profile string, pushes *[]string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/agents/me/provisioning":
			fmt.Fprintf(w, `{"agent":{"id":"a1","name":"lead-x","runtime":"openai"},"roles":[],"memory":[],"profile":%s}`, profile)
		case strings.HasPrefix(r.URL.Path, "/v1/catalog/accounts/") && r.Method == http.MethodPut:
			b, _ := io.ReadAll(r.Body)
			*pushes = append(*pushes, r.URL.Path+" "+string(b))
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func baseEnv(t *testing.T, hiveURL string) {
	t.Helper()
	for _, k := range []string{"ADJUTANT_PROVIDER", "ADJUTANT_OPENAI_BASE_URL", "ADJUTANT_OPENAI_MODEL", "ADJUTANT_OPENAI_API_KEY", "ADJUTANT_OPENAI_API_KEY_FILE", "ADJUTANT_CREDENTIAL_REF", "ADJUTANT_LOCAL_MODE", "ADJUTANT_ACCOUNT"} {
		t.Setenv(k, "")
	}
	t.Setenv("HIVE_URL", hiveURL)
	t.Setenv("HIVE_TOKEN", "")
	t.Setenv("ADJUTANT_HIVE_RETRY_ATTEMPTS", "1")
	t.Setenv("ADJUTANT_WORKSPACE", t.TempDir())
	t.Setenv("ADJUTANT_STATE_DIR", t.TempDir())
	t.Setenv("ADJUTANT_BOOTSTRAP_FILE", "")
	t.Setenv("ADJUTANT_PROMPT_DONE_HOOK", "none")
}

func TestHiveProfileSelectsAnthropicLoop(t *testing.T) {
	var seenKey, seenModel string
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			http.NotFound(w, r)
			return
		}
		seenKey = r.Header.Get("X-Api-Key")
		var body map[string]any
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		seenModel, _ = body["model"].(string)
		w.Header().Set("Content-Type", "text/event-stream")
		for _, e := range []string{
			`{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"x","content":[],"stop_reason":null,"usage":{"input_tokens":1,"output_tokens":1}}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"native-ok"}}`,
			`{"type":"content_block_stop","index":0}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}`,
			`{"type":"message_stop"}`,
		} {
			var p struct{ Type string }
			_ = json.Unmarshal([]byte(e), &p)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", p.Type, e)
		}
	}))
	defer llmSrv.Close()

	secrets := t.TempDir()
	if err := os.WriteFile(filepath.Join(secrets, "anthropic-api-key"), []byte("sk-ant-api-xyz\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var pushes []string
	hive := fakeHive(t, fmt.Sprintf(`{"account":"anthropic-main","account_kind":"anthropic-api","runtime":"adjutant-native","harness":"anthropic-loop","provider":"anthropic","model":"claude-opus-5-5","base_url":%q,"credential_ref":"anthropic-api-key","settings":{"context_window":200000},"profile_revision":3}`, llmSrv.URL), &pushes)
	baseEnv(t, hive.URL)
	t.Setenv("ADJUTANT_SECRETS_DIR", secrets)

	var stdout bytes.Buffer
	if code := run([]string{"--prompt-file", "-"}, strings.NewReader("hello"), &stdout); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if strings.TrimSpace(stdout.String()) != "native-ok" || seenKey != "sk-ant-api-xyz" || seenModel != "claude-opus-5-5" {
		t.Fatalf("stdout=%q key=%v model=%q", stdout.String(), seenKey != "", seenModel)
	}
}

func TestHiveProfileForOtherRuntimeExitsTwo(t *testing.T) {
	var pushes []string
	hive := fakeHive(t, `{"runtime":"adjutant-acp","harness":"claude-agent-acp","provider":"anthropic","model":"m"}`, &pushes)
	baseEnv(t, hive.URL)
	var stdout bytes.Buffer
	if code := run([]string{"--prompt-file", "-"}, strings.NewReader("hi"), &stdout); code != 2 {
		t.Fatalf("expected exit 2, got %d", code)
	}
}

func TestModelsCLIListAndPush(t *testing.T) {
	var auth string
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"data":[{"id":"qwen3:8b"},{"id":"llama3.3","context_length":131072},{"id":"bad id"}]}`))
	}))
	defer llmSrv.Close()

	var pushes []string
	hive := fakeHive(t, fmt.Sprintf(`{"account":"gpu-box","account_kind":"openai-compatible","runtime":"adjutant-native","harness":"openai-loop","provider":"openai-compatible","model":"qwen3:8b","base_url":%q}`, llmSrv.URL+"/v1"), &pushes)
	baseEnv(t, hive.URL)

	var stdout bytes.Buffer
	if code := run([]string{"models", "--push"}, strings.NewReader(""), &stdout); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if stdout.String() != "llama3.3\nqwen3:8b\n" || auth != "" {
		t.Fatalf("stdout=%q auth=%q", stdout.String(), auth)
	}
	if len(pushes) != 1 || !strings.HasPrefix(pushes[0], "/v1/catalog/accounts/gpu-box/models ") ||
		strings.Contains(pushes[0], llmSrv.URL) || strings.Contains(pushes[0], "base_url") || strings.Contains(pushes[0], "bad id") ||
		!strings.Contains(pushes[0], `{"id":"llama3.3","context_window":131072},{"id":"qwen3:8b"}`) {
		t.Fatalf("pushes: %v", pushes)
	}

	// --push without HIVE_URL is a usage error; listing works without Hive or a model.
	baseEnv(t, "")
	t.Setenv("ADJUTANT_OPENAI_BASE_URL", llmSrv.URL+"/v1")
	stdout.Reset()
	if code := run([]string{"models", "--push", "--account", "gpu-box"}, strings.NewReader(""), &stdout); code != 2 {
		t.Fatalf("push without hive: exit %d", code)
	}
	stdout.Reset()
	if code := run([]string{"models", "--json"}, strings.NewReader(""), &stdout); code != 0 || !strings.Contains(stdout.String(), `"id":"llama3.3","context_window":131072`) {
		t.Fatalf("json list: %q", stdout.String())
	}
	if code := run([]string{"models", "--interval", "5s"}, strings.NewReader(""), &stdout); code != 2 {
		t.Fatalf("short interval must be refused")
	}
}
