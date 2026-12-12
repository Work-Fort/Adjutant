// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestPromptFileOneShotExecutionAndStdin(t *testing.T) {
	var seenSystem string
	var seenUser string
	var turnCount atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read request: %v", err)
		}
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		if len(req.Messages) >= 2 {
			seenSystem = req.Messages[0].Content
			seenUser = req.Messages[1].Content
		}

		n := turnCount.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"bash","arguments":"{\"command\":\"printf ok > result.txt\"}"}}]}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"done-one-shot"}}]}`))
	}))
	defer srv.Close()

	workDir := t.TempDir()
	stateDir := t.TempDir()
	promptPath := filepath.Join(t.TempDir(), "prompt.txt")
	if err := os.WriteFile(promptPath, []byte("Create result.txt\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("ADJUTANT_OPENAI_BASE_URL", srv.URL)
	t.Setenv("ADJUTANT_OPENAI_MODEL", "eval-model")
	t.Setenv("ADJUTANT_WORKSPACE", workDir)
	t.Setenv("ADJUTANT_STATE_DIR", stateDir)
	t.Setenv("ADJUTANT_AGENT_NAME", "eval-runner")
	t.Setenv("ADJUTANT_BOOTSTRAP_FILE", "")
	t.Setenv("HIVE_URL", "")

	var stdout bytes.Buffer
	code := run([]string{"--prompt-file", promptPath}, strings.NewReader(""), &stdout)
	if code != 0 {
		t.Fatalf("expected exit 0, got %d", code)
	}
	if strings.TrimSpace(stdout.String()) != "done-one-shot" {
		t.Fatalf("expected stdout done-one-shot, got %q", stdout.String())
	}
	if seenUser != "Create result.txt" {
		t.Fatalf("expected user prompt, got %q", seenUser)
	}
	if !strings.Contains(seenSystem, "headless mode") || strings.Contains(seenSystem, "sharkfin send") {
		t.Fatalf("expected headless bootstrap prompt without sharkfin instructions, got %q", seenSystem)
	}
	data, err := os.ReadFile(filepath.Join(workDir, "result.txt"))
	if err != nil || string(data) != "ok" {
		t.Fatalf("expected bash tool artifact result.txt='ok', err=%v content=%q", err, string(data))
	}

	// Verify stdin ('-') and explicit ADJUTANT_BOOTSTRAP_FILE override.
	customBoot := filepath.Join(t.TempDir(), "boot.md")
	if err := os.WriteFile(customBoot, []byte("Custom eval rules."), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ADJUTANT_BOOTSTRAP_FILE", customBoot)
	turnCount.Store(0)
	stdout.Reset()
	code = run([]string{"--prompt-file=-"}, strings.NewReader("Run stdin task"), &stdout)
	if code != 0 {
		t.Fatalf("expected exit 0 on stdin, got %d", code)
	}
	if !strings.Contains(seenSystem, "Custom eval rules.") {
		t.Fatalf("expected explicit ADJUTANT_BOOTSTRAP_FILE override, got %q", seenSystem)
	}
	if seenUser != "Run stdin task" {
		t.Fatalf("expected stdin prompt, got %q", seenUser)
	}
}

func TestPromptFileErrors(t *testing.T) {
	var stdout bytes.Buffer
	if code := run([]string{"--prompt-file", filepath.Join(t.TempDir(), "missing.txt")}, strings.NewReader(""), &stdout); code != 1 {
		t.Fatalf("expected exit 1 for missing prompt file, got %d", code)
	}
	if code := run([]string{"--prompt-file", "-"}, strings.NewReader("   \n"), &stdout); code != 1 {
		t.Fatalf("expected exit 1 for empty stdin prompt, got %d", code)
	}
	if code := run([]string{"extra-arg"}, strings.NewReader(""), &stdout); code != 2 {
		t.Fatalf("expected exit 2 for positional args, got %d", code)
	}
}
