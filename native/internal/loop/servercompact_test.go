// SPDX-License-Identifier: Apache-2.0

package loop

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/native/internal/llm"
)

// serverCompactor is a Completer whose provider compacts on its side.
type serverCompactor struct {
	fakeCompleter
	enabled bool
}

func (s serverCompactor) ServerCompaction(string) bool { return s.enabled }

func serverCompactConfigRunner(client Completer) *Runner {
	cfg := testConfig()
	cfg.ContextWindow = 200000
	return NewRunner(client, "claude-test", "sys", cfg, nil, nil)
}

func TestServerCompactionTriggerAndHistory(t *testing.T) {
	var requests []llm.ChatRequest
	client := serverCompactor{enabled: true, fakeCompleter: fakeCompleter{fn: func(_ context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
		cp := req
		cp.Messages = append([]llm.Message(nil), req.Messages...)
		requests = append(requests, cp)
		return llm.ChatResponse{
			Message:   llm.Message{Role: "assistant", Content: "after compaction"},
			Usage:     llm.Usage{PromptTokens: 40, CompletionTokens: 5, TotalTokens: 1045, CompactionPromptTokens: 1000},
			Compacted: true,
		}, nil
	}}}
	r := serverCompactConfigRunner(client)
	// Over the threshold: the loop must not summarize itself.
	r.history = append(r.history,
		llm.Message{Role: "user", Content: strings.Repeat("x", 4*160000)},
		llm.Message{Role: "assistant", Content: "ok"},
	)
	refreshed := 0
	r.SetAuthorizationRefresher(func(context.Context) (Authorization, error) {
		refreshed++
		return Authorization{SystemPrompt: "sys v2"}, nil
	})
	out, err := r.HandleBurst(context.Background(), "next")
	if err != nil {
		t.Fatal(err)
	}
	if out != "after compaction" || len(requests) != 1 {
		t.Fatalf("out=%q requests=%d (no own summary request expected)", out, len(requests))
	}
	if got := requests[0].ServerCompactTrigger; got != 150000 {
		t.Fatalf("ServerCompactTrigger = %d, want context_window x compact_threshold = 150000", got)
	}
	if refreshed != 1 || requests[0].Messages[0].Content != "sys v2" {
		t.Fatalf("authorization refreshed %d times, system %q", refreshed, requests[0].Messages[0].Content)
	}
	h := r.History()
	if len(h) != 2 || h[0].Role != "system" || h[1].Content != "after compaction" {
		t.Fatalf("history after server compaction = %+v", h)
	}
	if u := r.LastTurnUsage(); u.CompactionPromptTokens != 1000 {
		t.Fatalf("turn usage lost the compaction step: %+v", u)
	}
}

func TestServerCompactionFailsClosedOnAuthorization(t *testing.T) {
	calls := 0
	client := serverCompactor{enabled: true, fakeCompleter: fakeCompleter{fn: func(context.Context, llm.ChatRequest) (llm.ChatResponse, error) {
		calls++
		return llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: "x"}}, nil
	}}}
	r := serverCompactConfigRunner(client)
	r.history = append(r.history, llm.Message{Role: "user", Content: strings.Repeat("x", 4*160000)}, llm.Message{Role: "assistant", Content: "ok"})
	r.SetAuthorizationRefresher(func(context.Context) (Authorization, error) {
		return Authorization{}, errors.New("hive down")
	})
	if _, err := r.HandleBurst(context.Background(), "next"); err == nil || calls != 0 {
		t.Fatalf("err=%v calls=%d, want a failure before any request", err, calls)
	}
}

func TestOwnCompactionWithoutServerCompaction(t *testing.T) {
	for name, client := range map[string]Completer{
		"provider rejected it": serverCompactor{enabled: false},
		"small window":         serverCompactor{enabled: true},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := testConfig()
			if name == "provider rejected it" {
				cfg.ContextWindow = 200000
			}
			r := NewRunner(client, "claude-test", "sys", cfg, nil, nil)
			if got := r.serverCompactTrigger(); got != 0 {
				t.Fatalf("serverCompactTrigger = %d, want 0", got)
			}
		})
	}
	if got := serverCompactConfigRunner(fakeCompleter{}).serverCompactTrigger(); got != 0 {
		t.Fatalf("plain completer trigger = %d", got)
	}
}
