// SPDX-License-Identifier: Apache-2.0

package acpclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// grokResult is a session/prompt result of grok 1.0.122, without its IDs.
const grokResult = `{"stopReason":%q,"_meta":{"totalTokens":1200,"modelId":"grok-5","inputTokens":1000,"outputTokens":200,"cachedReadTokens":600,"reasoningTokens":50,` +
	`"usage":{"inputTokens":1000,"outputTokens":200,"totalTokens":1200,"cachedReadTokens":600,"cacheCreationTokens":0,"reasoningTokens":50,"modelCalls":1,"apiDurationMs":9,` +
	`"modelUsage":{"grok-5":{"inputTokens":1000,"outputTokens":200,"totalTokens":1200}},"numTurns":1}}}`

func usageString(u *PromptUsage) string {
	if u == nil {
		return "none"
	}
	b, _ := json.Marshal(u)
	return string(b)
}

func TestParsePromptUsage(t *testing.T) {
	const grok = `{"Input":1000,"Output":200,"Total":1200,"CachedRead":600,"CachedWrite":0,"Reasoning":50}`
	for _, tc := range []struct{ name, result, want string }{
		{"grok", fmt.Sprintf(grokResult, "end_turn"), grok},
		{"ACP", `{"stopReason":"end_turn","usage":{"totalTokens":15,"inputTokens":10,"outputTokens":5,"cachedReadTokens":4,"cachedWriteTokens":3,"thoughtTokens":2}}`,
			`{"Input":10,"Output":5,"Total":15,"CachedRead":4,"CachedWrite":3,"Reasoning":2}`},
		{"ACP before _meta", `{"usage":{"totalTokens":7},"_meta":{"usage":{"totalTokens":9}}}`,
			`{"Input":null,"Output":null,"Total":7,"CachedRead":null,"CachedWrite":null,"Reasoning":null}`},
		{"null counts", `{"usage":{"totalTokens":7,"inputTokens":null}}`,
			`{"Input":null,"Output":null,"Total":7,"CachedRead":null,"CachedWrite":null,"Reasoning":null}`},
		{"no usage", `{"stopReason":"end_turn"}`, "none"},
		{"null usage", `{"usage":null,"_meta":null}`, "none"},
		{"other _meta", `{"_meta":{"quota":{"model_usage":[]}}}`, "none"},
		{"all zero", `{"usage":{"totalTokens":0,"inputTokens":0,"outputTokens":0}}`, "none"},
		{"unknown shape", `{"usage":"12","_meta":{"usage":{"inputTokens":"many"}}}`, "none"},
		{"no result", ``, "none"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := usageString(parsePromptUsage(json.RawMessage(tc.result))); got != tc.want {
				t.Errorf("got %s, want %s", got, tc.want)
			}
		})
	}
}

// startUsageAgent starts an agent that runs script, which answers prompts.
func startUsageAgent(t *testing.T, script string) *Client {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "agent.sh")
	if err := os.WriteFile(bin, []byte("#!/usr/bin/env bash\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	c, err := Start(bin, nil, dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func TestTakePromptUsage(t *testing.T) {
	c := startUsageAgent(t, `
answer() { read -r line; printf '{"jsonrpc":"2.0","id":%s,"result":%s}\n' "$1" "$2"; }
answer 1 '`+fmt.Sprintf(grokResult, "end_turn")+`'
answer 2 '`+fmt.Sprintf(grokResult, "end_turn")+`'
answer 3 '{"stopReason":"end_turn"}'
read -r line
`)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := c.Prompt(ctx, "s", "one"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.PromptForText(ctx, "s", "two", 0); err != nil {
		t.Fatal(err)
	}
	if got, want := usageString(c.TakePromptUsage()), `{"Input":2000,"Output":400,"Total":2400,"CachedRead":1200,"CachedWrite":0,"Reasoning":100}`; got != want {
		t.Errorf("two prompts: %s, want %s", got, want)
	}
	if err := c.Prompt(ctx, "s", "three"); err != nil {
		t.Fatal(err)
	}
	if got := usageString(c.TakePromptUsage()); got != "none" || c.StopReason() != "end_turn" {
		t.Errorf("a prompt without usage: %s, stop reason %q", got, c.StopReason())
	}
}

func TestTakePromptUsageOfCancelledPrompt(t *testing.T) {
	c := startUsageAgent(t, `
read -r prompt
read -r cancel
printf '{"jsonrpc":"2.0","id":1,"result":%s}\n' '`+fmt.Sprintf(grokResult, "cancelled")+`'
read -r line
`)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := c.PromptWithSent(ctx, "s", "hi", 0, cancel); !errors.Is(err, ErrPromptCancelled) {
		t.Fatalf("got %v", err)
	}
	if u := c.TakePromptUsage(); u == nil || u.Total == nil || *u.Total != 1200 {
		t.Errorf("usage %s", usageString(u))
	}
}
