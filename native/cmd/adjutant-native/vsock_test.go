// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/llm"
	"github.com/Work-Fort/Adjutant/native/internal/loop"
)

// isolatedVsockEnv sets a standalone vsock run and clears what the worker
// running the tests may have set.
func isolatedVsockEnv(t *testing.T) string {
	t.Helper()
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if config.VsockEnvForbidden(name) || strings.HasPrefix(strings.ToUpper(name), "ADJUTANT_") {
			t.Setenv(name, "")
		}
	}
	t.Setenv("ADJUTANT_OPENAI_BASE_URL", "vsock://2:65000/v1")
	t.Setenv("ADJUTANT_OPENAI_MODEL", "eval-model")
	t.Setenv("ADJUTANT_MAX_OUTPUT_TOKENS", "4096")
	t.Setenv("ADJUTANT_LLM_MAX_RETRIES", "0")
	t.Setenv("ADJUTANT_WORKSPACE", t.TempDir())
	t.Setenv("ADJUTANT_STATE_DIR", t.TempDir())
	t.Setenv("ADJUTANT_AGENT_NAME", "eval-runner")
	prompt := filepath.Join(t.TempDir(), "prompt.txt")
	if err := os.WriteFile(prompt, []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return prompt
}

func TestVsockRefusedOutsideStandalonePrompt(t *testing.T) {
	prompt := isolatedVsockEnv(t)
	var stdout bytes.Buffer
	for name, args := range map[string][]string{
		"daemon":     nil,
		"check":      {"--check"},
		"models":     {"models"},
		"auth-keepr": {"--auth-keeper"},
		"keeper+pf":  {"--prompt-file", prompt, "--auth-keeper"},
	} {
		if code := run(args, strings.NewReader(""), &stdout); code != 2 {
			t.Errorf("%s: exit %d, want 2", name, code)
		}
	}
	for _, kv := range [][2]string{
		{"FLOW_WORK_ITEM_ID", "wi_1"},
		{"HIVE_URL", "https://hive.invalid"},
		{"ADJUTANT_OPENAI_API_KEY", "sk-test"},
		{"ADJUTANT_NATIVE_API_KEY_FILE", "/dev/null"},
		{"https_proxy", "http://127.0.0.1:9"},
		{"ADJUTANT_PROXY_FILE", "/dev/null"},
		{"ADJUTANT_WEBHOOK_URLS", "https://hook.invalid"},
	} {
		t.Run(kv[0], func(t *testing.T) {
			t.Setenv(kv[0], kv[1])
			if code := run([]string{"--prompt-file", prompt}, strings.NewReader(""), &stdout); code != 2 {
				t.Errorf("exit %d, want 2", code)
			}
		})
	}
}

// TestVsockPromptFileFailsWhenUnreachable runs a standalone prompt against a
// vsock port nobody serves: the run fails at once, with no fallback.
func TestVsockPromptFileFailsWhenUnreachable(t *testing.T) {
	prompt := isolatedVsockEnv(t)
	var stdout bytes.Buffer
	start := time.Now()
	if code := run([]string{"--prompt-file", prompt}, strings.NewReader(""), &stdout); code == 0 {
		t.Fatalf("exit 0 over an unreachable vsock port; output %q", stdout.String())
	}
	if d := time.Since(start); d > 30*time.Second {
		t.Fatalf("took %v", d)
	}
}

// stubVsockCompleter replaces the vsock LLM client for one test.
func stubVsockCompleter(t *testing.T, fn func(config.Config) (loop.Completer, error)) {
	t.Helper()
	old := newVsockCompleter
	newVsockCompleter = fn
	t.Cleanup(func() { newVsockCompleter = old })
}

type replyCompleter struct{ reply string }

func (c replyCompleter) Complete(context.Context, llm.ChatRequest) (llm.ChatResponse, error) {
	return llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: c.reply}, FinishReason: "stop"}, nil
}

// TestVsockRefusedBeforeAnySideEffect sets one forbidden variable at a time:
// the run exits 2 before it reads the prompt file (which does not exist, so
// reading it would exit 1), creates the workspace or state directory, or
// builds an LLM client.
func TestVsockRefusedBeforeAnySideEffect(t *testing.T) {
	isolatedVsockEnv(t)
	root := t.TempDir()
	workspace, state := filepath.Join(root, "workspace"), filepath.Join(root, "state")
	t.Setenv("ADJUTANT_WORKSPACE", workspace)
	t.Setenv("ADJUTANT_STATE_DIR", state)
	missing := filepath.Join(root, "missing-prompt.txt")
	stubVsockCompleter(t, func(config.Config) (loop.Completer, error) {
		t.Error("an LLM client was built")
		return nil, errors.New("refused")
	})
	secretFile := filepath.Join(root, "secret")
	for _, kv := range [][2]string{
		{"HIVE_TOKEN", "hive-token"},
		{"HIVE_TOKEN_FILE", secretFile},
		{"HIVE_CREDENTIALS_FILE", secretFile},
		{"ADJUTANT_GOOGLE_API_KEY", "google-key"},
		{"ADJUTANT_ANTHROPIC_TLS_KEY", secretFile},
		{"ADJUTANT_ANTHROPIC_TLS_CERT", secretFile},
		{"ADJUTANT_GIT_REPO", "https://git.invalid/r.git"},
		{"ADJUTANT_GIT_TOKEN_FILE", secretFile},
		{"ADJUTANT_GIT_SSH_KEY_FILE", secretFile},
		{"GIT_ASKPASS", "/bin/true"},
		{"GITHUB_TOKEN", "gh-token"},
		{"Https_Proxy", "http://127.0.0.1:9"},
		{"No_Proxy", "*"},
		{"NEXUS_DEVICE_ADB", "127.0.0.1:5555"},
		{"NEXUS_DEVICE_SERIAL", "127.0.0.1:41001"},
		{"NEXUS_DEVICE_BROWSER", "127.0.0.1:42001"},
		{"ADJUTANT_PROMPT_DONE_HOOK", "/bin/true"},
		{"ADJUTANT_REMOTE_DEVICES_FILE", secretFile},
	} {
		t.Run(kv[0], func(t *testing.T) {
			t.Setenv(kv[0], kv[1])
			var stdout bytes.Buffer
			if code := run([]string{"--prompt-file", missing}, strings.NewReader(""), &stdout); code != 2 {
				t.Errorf("exit %d, want 2", code)
			}
		})
	}
	for _, dir := range []string{workspace, state} {
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s was touched: %v", dir, err)
		}
	}
}

// TestVsockRunHasNoSideEffects runs a standalone prompt with a stub client:
// it prints the reply and leaves no state, drain socket or Git setup behind.
func TestVsockRunHasNoSideEffects(t *testing.T) {
	prompt := isolatedVsockEnv(t)
	workspace := t.TempDir()
	state := filepath.Join(t.TempDir(), "state")
	t.Setenv("ADJUTANT_WORKSPACE", workspace)
	t.Setenv("ADJUTANT_STATE_DIR", state)
	var got config.Config
	stubVsockCompleter(t, func(cfg config.Config) (loop.Completer, error) {
		got = cfg
		return replyCompleter{reply: "isolated reply"}, nil
	})
	var stdout bytes.Buffer
	if code := run([]string{"--prompt-file", prompt}, strings.NewReader(""), &stdout); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if strings.TrimSpace(stdout.String()) != "isolated reply" {
		t.Fatalf("stdout %q", stdout.String())
	}
	if got.MaxOutputTokens != 4096 {
		t.Fatalf("output cap %d", got.MaxOutputTokens)
	}
	if got.OpenAIBaseURL != "vsock://2:65000/v1" || got.OpenAIAPIKey != "" {
		t.Fatalf("config base URL %q, key set %t", got.OpenAIBaseURL, got.OpenAIAPIKey != "")
	}
	if _, err := os.Stat(state); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the state directory was created: %v", err)
	}
	if entries, _ := os.ReadDir(workspace); len(entries) != 0 {
		t.Errorf("the workspace holds %d entries (Git sync ran?)", len(entries))
	}
}

// TestVsockRequiresOutputCap refuses a vsock run without a positive
// ADJUTANT_MAX_OUTPUT_TOKENS, or with ADJUTANT_EXTRA_BODY, with exit 2.
func TestVsockRequiresOutputCap(t *testing.T) {
	prompt := isolatedVsockEnv(t)
	stubVsockCompleter(t, func(config.Config) (loop.Completer, error) {
		t.Error("an LLM client was built")
		return nil, errors.New("refused")
	})
	for _, kv := range [][2]string{{"ADJUTANT_MAX_OUTPUT_TOKENS", ""}, {"ADJUTANT_MAX_OUTPUT_TOKENS", "0"}, {"ADJUTANT_EXTRA_BODY", `{"foo":1}`}} {
		t.Run(kv[0]+"="+kv[1], func(t *testing.T) {
			t.Setenv(kv[0], kv[1])
			var stdout bytes.Buffer
			if code := run([]string{"--prompt-file", prompt}, strings.NewReader(""), &stdout); code != 2 {
				t.Errorf("exit %d, want 2", code)
			}
		})
	}
}

// TestMaxOutputTokensBelowDefaultOmitsReasoningBudget runs a standalone prompt
// with a cap of 256 and no ADJUTANT_REASONING_BUDGET_TOKENS, and checks the
// HTTP request on the wire: the default budget (4096) must not be on it, and no
// token field may exceed the cap.
func TestMaxOutputTokensBelowDefaultOmitsReasoningBudget(t *testing.T) {
	for harness, want := range map[string]struct{ path, limit, reply string }{
		config.HarnessOpenAILoop: {"/v1/chat/completions", "max_tokens",
			`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"done"}}]}`},
		config.HarnessResponsesLoop: {"/v1/responses", "max_output_tokens",
			`{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}]}]}`},
	} {
		t.Run(harness, func(t *testing.T) {
			prompt := isolatedVsockEnv(t)
			t.Setenv("ADJUTANT_MAX_OUTPUT_TOKENS", "256")
			t.Setenv("ADJUTANT_HARNESS", harness)
			var path string
			var body map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				path = r.URL.Path
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, want.reply)
			}))
			defer srv.Close()
			stubVsockCompleter(t, func(cfg config.Config) (loop.Completer, error) {
				cfg.OpenAIBaseURL = srv.URL + "/v1" // the real client, over TCP
				return newCompleter(cfg)
			})
			var stdout bytes.Buffer
			if code := run([]string{"--prompt-file", prompt}, strings.NewReader(""), &stdout); code != 0 {
				t.Fatalf("exit %d", code)
			}
			if path != want.path || body[want.limit] != 256.0 {
				t.Errorf("%s got %s=%v, want 256", path, want.limit, body[want.limit])
			}
			for k, v := range body {
				if n, ok := v.(float64); ok && n > 256 || strings.Contains(k, "reasoning") {
					t.Errorf("%s = %v in a request capped at 256", k, v)
				}
			}
		})
	}
}
