// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Work-Fort/Adjutant/native/internal/llm"
	"github.com/Work-Fort/Adjutant/native/internal/watch"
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

func TestPromptFileOneShotRunsPromptDoneHookWithUsage(t *testing.T) {
	var turnCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		if turnCount.Add(1) == 1 {
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"bash","arguments":"{\"command\":\"true\"}"}}]}}],"usage":{"prompt_tokens":100,"completion_tokens":10,"total_tokens":110}}`))
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":120,"completion_tokens":5,"total_tokens":125}}`))
	}))
	defer srv.Close()

	hookDir := t.TempDir()
	dump := filepath.Join(hookDir, "env.txt")
	hookPath := filepath.Join(hookDir, "hook.sh")
	// Non-zero exit must not change the runner's exit code (fail-open).
	if err := os.WriteFile(hookPath, []byte(fmt.Sprintf("#!/usr/bin/env bash\nenv > %q\nexit 7\n", dump)), 0o755); err != nil {
		t.Fatal(err)
	}
	promptPath := filepath.Join(t.TempDir(), "prompt.txt")
	if err := os.WriteFile(promptPath, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}

	stateDir := t.TempDir()
	t.Setenv("ADJUTANT_OPENAI_BASE_URL", srv.URL)
	t.Setenv("ADJUTANT_OPENAI_MODEL", "eval-model")
	t.Setenv("ADJUTANT_WORKSPACE", t.TempDir())
	t.Setenv("ADJUTANT_STATE_DIR", stateDir)
	t.Setenv("ADJUTANT_AGENT_NAME", "eval-runner")
	t.Setenv("ADJUTANT_BOOTSTRAP_FILE", "")
	t.Setenv("HIVE_URL", "")
	t.Setenv("ADJUTANT_PROMPT_DONE_HOOK", hookPath)
	t.Setenv("ADJUTANT_PROMPT_DONE_TIMEOUT", "5s")
	t.Setenv("ALLOT_ACCOUNT", "acct-1")

	var stdout bytes.Buffer
	if code := run([]string{"--prompt-file", promptPath}, strings.NewReader(""), &stdout); code != 0 {
		t.Fatalf("expected exit 0 despite failing hook, got %d", code)
	}
	data, err := os.ReadFile(dump)
	if err != nil {
		t.Fatalf("hook did not run: %v", err)
	}
	env := string(data)
	for _, want := range []string{
		"ADJUTANT_HOOK_EVENT=prompt_done",
		"ADJUTANT_RUNTIME=openai",
		"ADJUTANT_AGENT_NAME=eval-runner",
		"ADJUTANT_STATE_DIR=" + stateDir,
		"ADJUTANT_TURN_STATUS=ok",
		"ADJUTANT_OPENAI_MODEL=eval-model",
		"ADJUTANT_TURN_PROMPT_TOKENS=220",
		"ADJUTANT_TURN_COMPLETION_TOKENS=15",
		"ADJUTANT_TURN_TOTAL_TOKENS=235",
		"ALLOT_ACCOUNT=acct-1",
	} {
		if !strings.Contains(env, want+"\n") {
			t.Errorf("hook env missing %q", want)
		}
	}
	if strings.Contains("\n"+env, "\nADJUTANT_ACP_MODE=") {
		t.Error("openai hook must not set ADJUTANT_ACP_MODE")
	}
}

func TestTurnStatus(t *testing.T) {
	live := context.Background()
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	cases := []struct {
		ctx  context.Context
		err  error
		want string
	}{
		{live, nil, "ok"},
		{live, fmt.Errorf("wrap: %w", context.DeadlineExceeded), "timeout"},
		{cancelled, errors.New("stream closed"), "cancelled"},
		{live, errors.New("boom"), "error"},
	}
	for _, tc := range cases {
		if got := turnStatus(tc.ctx, tc.err); got != tc.want {
			t.Errorf("turnStatus(%v) = %q want %q", tc.err, got, tc.want)
		}
	}
}

func TestInvalidProviderExitsTwo(t *testing.T) {
	t.Setenv("ADJUTANT_OPENAI_BASE_URL", "http://127.0.0.1:1/v1")
	t.Setenv("ADJUTANT_OPENAI_MODEL", "m")
	t.Setenv("HIVE_URL", "")
	for _, p := range []string{"bogus", "github-copilot"} {
		t.Setenv("ADJUTANT_PROVIDER", p)
		var stdout bytes.Buffer
		if code := run([]string{"--prompt-file", "-"}, strings.NewReader("hi"), &stdout); code != 2 {
			t.Fatalf("ADJUTANT_PROVIDER=%s: expected exit 2, got %d", p, code)
		}
	}
}

func TestSurfaceQuotaErrorPostsToBurstChannel(t *testing.T) {
	var got []string
	n := &watch.Notifier{Send: func(_ context.Context, _, channel, text string) error {
		got = append(got, channel+"|"+text)
		return nil
	}}
	err := fmt.Errorf("wrap: %w", llm.ErrRateLimited)
	surfaceQuotaError(context.Background(), n, "[#adjutant#210] kazw (user): @adjutant-lead go", "google", "gemini-2.5-pro", err, true)
	surfaceQuotaError(context.Background(), n, "no channel", "google", "gemini-2.5-pro", err, true)
	if len(got) != 1 || !strings.HasPrefix(got[0], "adjutant|") || !strings.Contains(got[0], "provider=google") || !strings.Contains(got[0], "quota") {
		t.Fatalf("unexpected notices: %v", got)
	}
}
