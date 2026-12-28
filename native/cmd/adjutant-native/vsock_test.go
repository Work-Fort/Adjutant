// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// isolatedVsockEnv sets a standalone vsock run and clears what the worker
// running the tests may have set.
func isolatedVsockEnv(t *testing.T) string {
	t.Helper()
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		upper := strings.ToUpper(name)
		if strings.HasPrefix(upper, "FLOW_") || strings.HasPrefix(upper, "HIVE_") || strings.HasPrefix(upper, "SHARKFIN_") ||
			strings.HasSuffix(upper, "_PROXY") || strings.HasPrefix(upper, "ADJUTANT_") {
			t.Setenv(name, "")
		}
	}
	t.Setenv("ADJUTANT_OPENAI_BASE_URL", "vsock://2:65000/v1")
	t.Setenv("ADJUTANT_OPENAI_MODEL", "eval-model")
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
