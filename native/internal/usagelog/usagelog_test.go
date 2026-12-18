// SPDX-License-Identifier: Apache-2.0

package usagelog

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/llm"
)

func TestAppend(t *testing.T) {
	state := t.TempDir()
	l := New(state, "openai-compatible", "acct", "m", t.Errorf)
	l.base.SessionID = "s"
	// Already January in UTC.
	now := time.Date(2026, 12, 31, 23, 30, 0, 0, time.FixedZone("", -3600))
	l.now = func() time.Time { return now }
	cached, reasoning := 0, 4
	l.Append(llm.ChatResponse{ID: "r1", Usage: llm.Usage{PromptTokens: 10, CompletionTokens: 5, CachedTokens: &cached, ReasoningTokens: &reasoning, Reported: true}})
	l.base.Account = ""
	l.Append(llm.ChatResponse{})

	path := filepath.Join(state, "usage", "2027-01.jsonl")
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"time":"2027-01-01T00:30:00Z","response_id":"r1","session_id":"s","provider":"openai-compatible","account":"acct","model":"m","input_tokens":10,"cached_input_tokens":0,"output_tokens":5,"reasoning_tokens":4}
{"time":"2027-01-01T00:30:00Z","session_id":"s","provider":"openai-compatible","model":"m"}
`
	if string(got) != want {
		t.Errorf("got %s\nwant %s", got, want)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("mode %v, err %v", info.Mode(), err)
	}
}

func TestWriteErrorIsLogged(t *testing.T) {
	state := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(state, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	logged := ""
	New(state, "p", "", "m", func(format string, _ ...any) { logged = format }).Append(llm.ChatResponse{})
	if !strings.Contains(logged, "not recorded") {
		t.Errorf("logged %q", logged)
	}
}

func TestRetarget(t *testing.T) {
	state := t.TempDir()
	l := New(state, "openai-compatible", "acct", "m", t.Errorf)
	session := l.SessionID()
	l.Retarget("anthropic", "other", "m2")
	if l.SessionID() != session || l.base.Provider != "anthropic" || l.base.Account != "other" || l.base.Model != "m2" {
		t.Fatalf("base = %+v", l.base)
	}
}
