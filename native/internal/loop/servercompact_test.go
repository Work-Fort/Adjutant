// SPDX-License-Identifier: Apache-2.0

package loop

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/native/internal/llm"
)

// serverCompactor is a Completer whose provider compacts on its side. It
// turns compaction off when fn returns ErrServerCompactionUnsupported, as the
// Anthropic client does.
type serverCompactor struct {
	fn       func(ctx context.Context, req llm.ChatRequest) (llm.ChatResponse, error)
	disabled bool
	requests []llm.ChatRequest
}

func (s *serverCompactor) ServerCompaction(string) bool { return !s.disabled }

func (s *serverCompactor) Complete(ctx context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
	cp := req
	cp.Messages = append([]llm.Message(nil), req.Messages...)
	s.requests = append(s.requests, cp)
	if s.fn == nil {
		return llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: "ok"}}, nil
	}
	resp, err := s.fn(ctx, req)
	if errors.Is(err, llm.ErrServerCompactionUnsupported) {
		s.disabled = true
	}
	return resp, err
}

func serverCompactConfigRunner(client Completer) *Runner {
	cfg := testConfig()
	cfg.ContextWindow = 200000
	return NewRunner(client, "claude-test", "sys", cfg, nil, nil)
}

func overThreshold(r *Runner) {
	r.history = append(r.history,
		llm.Message{Role: "user", Content: strings.Repeat("x", 4*160000)},
		llm.Message{Role: "assistant", Content: "ok"},
	)
}

func TestServerCompactionTriggerAndHistory(t *testing.T) {
	client := &serverCompactor{fn: func(context.Context, llm.ChatRequest) (llm.ChatResponse, error) {
		return llm.ChatResponse{
			Message:                 llm.Message{Role: "assistant", Content: "after compaction"},
			Usage:                   llm.Usage{PromptTokens: 1040, CompletionTokens: 905, TotalTokens: 1945, Reported: true},
			ContextPromptTokens:     40,
			ContextCompletionTokens: 5,
			Compacted:               true,
		}, nil
	}}
	r := serverCompactConfigRunner(client)
	overThreshold(r) // the loop must not summarize itself
	refreshed := 0
	r.SetAuthorizationRefresher(func(context.Context) (Authorization, error) {
		refreshed++
		return Authorization{SystemPrompt: "sys v2"}, nil
	})
	out, err := r.HandleBurst(context.Background(), "next")
	if err != nil {
		t.Fatal(err)
	}
	if out != "after compaction" || len(client.requests) != 1 {
		t.Fatalf("out=%q requests=%d (no own summary request expected)", out, len(client.requests))
	}
	if got := client.requests[0].ServerCompactTrigger; got != 150000 {
		t.Fatalf("ServerCompactTrigger = %d, want context_window x compact_threshold = 150000", got)
	}
	if refreshed != 1 || client.requests[0].Messages[0].Content != "sys v2" {
		t.Fatalf("authorization refreshed %d times, system %q", refreshed, client.requests[0].Messages[0].Content)
	}
	h := r.History()
	if len(h) != 2 || h[0].Content != "sys v2" || h[1].Content != "after compaction" {
		t.Fatalf("history after server compaction = %+v", h)
	}
	// (a) Billing keeps the compaction step; the context size does not.
	if u := r.LastTurnUsage(); u.PromptTokens != 1040 || u.CompletionTokens != 905 {
		t.Fatalf("turn usage = %+v", u)
	}
	if r.lastPromptTokens != 40 {
		t.Fatalf("lastPromptTokens = %d, want the context size 40", r.lastPromptTokens)
	}
	// The measured context is the last message iteration's input + output.
	if r.measured.tokens != 45 {
		t.Fatalf("measured tokens = %d, want 40 + 5", r.measured.tokens)
	}
}

// (c) A response without a valid compaction leaves the history intact.
func TestServerCompactionNoCompactionKeepsHistory(t *testing.T) {
	client := &serverCompactor{fn: func(context.Context, llm.ChatRequest) (llm.ChatResponse, error) {
		return llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: "plain"}, Usage: llm.Usage{PromptTokens: 100}}, nil
	}}
	r := serverCompactConfigRunner(client)
	r.history = append(r.history, llm.Message{Role: "user", Content: "a"}, llm.Message{Role: "assistant", Content: "b"})
	if _, err := r.HandleBurst(context.Background(), "c"); err != nil {
		t.Fatal(err)
	}
	if h := r.History(); len(h) != 5 || h[1].Content != "a" || h[4].Content != "plain" {
		t.Fatalf("history = %+v", h)
	}
}

// (e) A failed refresh sends nothing: over the threshold, below it, and on a
// tool continuation.
func TestServerCompactionFailsClosedOnAuthorization(t *testing.T) {
	t.Run("over threshold", func(t *testing.T) {
		client := &serverCompactor{}
		r := serverCompactConfigRunner(client)
		overThreshold(r)
		before := len(r.History())
		r.SetAuthorizationRefresher(func(context.Context) (Authorization, error) { return Authorization{}, errors.New("hive down") })
		_, err := r.HandleBurst(context.Background(), "next")
		if !errors.Is(err, ErrAuthorizationUnverified) || len(client.requests) != 0 {
			t.Fatalf("err=%v requests=%d, want ErrAuthorizationUnverified before any request", err, len(client.requests))
		}
		if h := r.History(); len(h) != before+1 || h[0].Content != "sys" {
			t.Fatalf("history changed: %d messages", len(h))
		}
	})
	t.Run("below threshold", func(t *testing.T) {
		client := &serverCompactor{}
		r := serverCompactConfigRunner(client)
		r.SetAuthorizationRefresher(func(context.Context) (Authorization, error) { return Authorization{}, errors.New("hive down") })
		if _, err := r.HandleBurst(context.Background(), "hi"); !errors.Is(err, ErrAuthorizationUnverified) || len(client.requests) != 0 {
			t.Fatalf("err=%v requests=%d", err, len(client.requests))
		}
	})
	t.Run("tool continuation", func(t *testing.T) {
		client := &serverCompactor{fn: func(context.Context, llm.ChatRequest) (llm.ChatResponse, error) {
			return llm.ChatResponse{Message: llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "t1", Type: "function", Function: llm.FunctionCall{Name: "bash", Arguments: `{"command":"echo hi"}`}}}}}, nil
		}}
		r := serverCompactConfigRunner(client)
		r.execBash = func(context.Context, string) string { return "hi" }
		calls := 0
		r.SetAuthorizationRefresher(func(context.Context) (Authorization, error) {
			calls++
			if calls > 1 {
				return Authorization{}, errors.New("hive down")
			}
			return Authorization{SystemPrompt: "sys"}, nil
		})
		if _, err := r.HandleBurst(context.Background(), "run it"); !errors.Is(err, ErrAuthorizationUnverified) || len(client.requests) != 1 {
			t.Fatalf("err=%v requests=%d, want 1 (none after the failed refresh)", err, len(client.requests))
		}
	})
	t.Run("standalone without refresher", func(t *testing.T) {
		client := &serverCompactor{}
		r := serverCompactConfigRunner(client)
		if _, err := r.HandleBurst(context.Background(), "hi"); err != nil || len(client.requests) != 1 {
			t.Fatalf("err=%v requests=%d", err, len(client.requests))
		}
	})
}

// (d) A revocation before a compacting request discards the earlier history,
// compaction blocks included, and sends only the fresh prompt and raw input.
func TestServerCompactionRevocationDiscardsCompactionBlocks(t *testing.T) {
	client := &serverCompactor{}
	r := serverCompactConfigRunner(client)
	r.history = append(r.history,
		llm.Message{Role: "user", Content: "old secret"},
		llm.Message{Role: "assistant", Content: "summary", Native: "compaction-block"},
	)
	r.SetAuthorizationRefresher(func(context.Context) (Authorization, error) {
		return Authorization{SystemPrompt: "sys fresh", Revoked: true}, nil
	})
	if _, err := r.HandleBurstWithRawInput(context.Background(), "[context] new", "new"); err != nil {
		t.Fatal(err)
	}
	if len(client.requests) != 1 {
		t.Fatalf("requests = %d", len(client.requests))
	}
	msgs := client.requests[0].Messages
	if msgs[0].Content != "sys fresh" {
		t.Fatalf("system = %q", msgs[0].Content)
	}
	for _, m := range msgs {
		if m.Native != nil || strings.Contains(m.Content, "old secret") || strings.Contains(m.Content, "[context]") {
			t.Fatalf("revoked history sent: %+v", msgs)
		}
	}
	if last := msgs[len(msgs)-1]; last.Content != "new" {
		t.Fatalf("raw input not kept: %+v", msgs)
	}
}

func TestServerCompactionUnsupportedDowngrade(t *testing.T) {
	unsupported := fmt.Errorf("%w: 400 not supported", llm.ErrServerCompactionUnsupported)
	t.Run("rebuilds without compaction after a fresh refresh", func(t *testing.T) {
		n := 0
		client := &serverCompactor{}
		client.fn = func(context.Context, llm.ChatRequest) (llm.ChatResponse, error) {
			n++
			if n == 1 {
				return llm.ChatResponse{}, unsupported
			}
			return llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: "ok"}}, nil
		}
		r := serverCompactConfigRunner(client)
		refreshed := 0
		r.SetAuthorizationRefresher(func(context.Context) (Authorization, error) {
			refreshed++
			return Authorization{SystemPrompt: fmt.Sprintf("sys v%d", refreshed)}, nil
		})
		if _, err := r.HandleBurst(context.Background(), "hi"); err != nil {
			t.Fatal(err)
		}
		if len(client.requests) != 2 || refreshed != 2 {
			t.Fatalf("requests=%d refreshed=%d", len(client.requests), refreshed)
		}
		if got := client.requests[1]; got.ServerCompactTrigger != 0 || got.Messages[0].Content != "sys v2" {
			t.Fatalf("retry trigger=%d system=%q", got.ServerCompactTrigger, got.Messages[0].Content)
		}
	})
	t.Run("over threshold compacts itself first", func(t *testing.T) {
		n := 0
		client := &serverCompactor{}
		client.fn = func(_ context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
			n++
			if n == 1 {
				return llm.ChatResponse{}, unsupported
			}
			if len(req.Tools) == 1 && req.Tools[0].Function.Name == "record_summary" {
				return llm.ChatResponse{Message: llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "s", Type: "function", Function: llm.FunctionCall{Name: "record_summary", Arguments: `{"summary":"short"}`}}}}}, nil
			}
			return llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: "ok"}}, nil
		}
		r := serverCompactConfigRunner(client)
		overThreshold(r)
		r.SetAuthorizationRefresher(func(context.Context) (Authorization, error) { return Authorization{SystemPrompt: "sys"}, nil })
		if _, err := r.HandleBurst(context.Background(), "hi"); err != nil {
			t.Fatal(err)
		}
		last := client.requests[len(client.requests)-1]
		for _, m := range last.Messages {
			if len(m.Content) > 100000 {
				t.Fatal("downgrade replayed the over-threshold history")
			}
		}
		if last.ServerCompactTrigger != 0 {
			t.Fatalf("trigger = %d", last.ServerCompactTrigger)
		}
	})
	// (f) Authorization lost between the rejected attempt and the downgrade.
	t.Run("auth loss sends no second request", func(t *testing.T) {
		client := &serverCompactor{fn: func(context.Context, llm.ChatRequest) (llm.ChatResponse, error) {
			return llm.ChatResponse{}, unsupported
		}}
		r := serverCompactConfigRunner(client)
		calls := 0
		r.SetAuthorizationRefresher(func(context.Context) (Authorization, error) {
			calls++
			if calls > 1 {
				return Authorization{}, errors.New("hive down")
			}
			return Authorization{SystemPrompt: "sys"}, nil
		})
		_, err := r.HandleBurst(context.Background(), "hi")
		if !errors.Is(err, ErrAuthorizationUnverified) || len(client.requests) != 1 {
			t.Fatalf("err=%v requests=%d, want 1", err, len(client.requests))
		}
	})
	t.Run("at most one downgrade", func(t *testing.T) {
		client := &serverCompactor{fn: func(context.Context, llm.ChatRequest) (llm.ChatResponse, error) {
			return llm.ChatResponse{}, unsupported
		}}
		client.fn = func(context.Context, llm.ChatRequest) (llm.ChatResponse, error) {
			client.disabled = false // a client that never learns
			return llm.ChatResponse{}, unsupported
		}
		r := serverCompactConfigRunner(client)
		if _, err := r.HandleBurst(context.Background(), "hi"); !errors.Is(err, llm.ErrServerCompactionUnsupported) || len(client.requests) != 2 {
			t.Fatalf("err=%v requests=%d, want 2", err, len(client.requests))
		}
	})
}

func TestOwnCompactionWithoutServerCompaction(t *testing.T) {
	for name, client := range map[string]Completer{
		"provider rejected it": &serverCompactor{disabled: true},
		"small window":         &serverCompactor{},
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

// A rejected thinking / effort control on a compacting request is resent by
// the runner only after a fresh refresh and rebuild, at most maxControlRetries
// times; a failed refresh in between sends nothing more.
func TestServerCompactionCapabilityRetry(t *testing.T) {
	rejected := fmt.Errorf("%w: 400 adaptive thinking", llm.ErrCapabilityDowngrade)
	t.Run("refreshes and rebuilds", func(t *testing.T) {
		client := &serverCompactor{}
		client.fn = func(context.Context, llm.ChatRequest) (llm.ChatResponse, error) {
			if len(client.requests) == 1 {
				return llm.ChatResponse{}, rejected
			}
			return llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: "ok"}}, nil
		}
		r := serverCompactConfigRunner(client)
		refreshed := 0
		r.SetAuthorizationRefresher(func(context.Context) (Authorization, error) {
			refreshed++
			return Authorization{SystemPrompt: fmt.Sprintf("sys v%d", refreshed)}, nil
		})
		if _, err := r.HandleBurst(context.Background(), "hi"); err != nil {
			t.Fatal(err)
		}
		if len(client.requests) != 2 || refreshed != 2 || client.requests[1].Messages[0].Content != "sys v2" {
			t.Fatalf("requests=%d refreshed=%d", len(client.requests), refreshed)
		}
	})
	t.Run("refresh error sends nothing more", func(t *testing.T) {
		client := &serverCompactor{fn: func(context.Context, llm.ChatRequest) (llm.ChatResponse, error) { return llm.ChatResponse{}, rejected }}
		r := serverCompactConfigRunner(client)
		calls := 0
		r.SetAuthorizationRefresher(func(context.Context) (Authorization, error) {
			calls++
			if calls > 1 {
				return Authorization{}, errors.New("hive down")
			}
			return Authorization{SystemPrompt: "sys"}, nil
		})
		if _, err := r.HandleBurst(context.Background(), "hi"); !errors.Is(err, ErrAuthorizationUnverified) || len(client.requests) != 1 {
			t.Fatalf("err=%v requests=%d", err, len(client.requests))
		}
	})
	t.Run("revocation sends nothing more", func(t *testing.T) {
		client := &serverCompactor{fn: func(context.Context, llm.ChatRequest) (llm.ChatResponse, error) { return llm.ChatResponse{}, rejected }}
		r := serverCompactConfigRunner(client)
		calls := 0
		r.SetAuthorizationRefresher(func(context.Context) (Authorization, error) {
			calls++
			return Authorization{SystemPrompt: "sys", Revoked: calls > 1}, nil
		})
		if _, err := r.HandleBurstAbortingOnRevocation(context.Background(), "hi"); !errors.Is(err, ErrAuthorizationRevoked) || len(client.requests) != 1 {
			t.Fatalf("err=%v requests=%d", err, len(client.requests))
		}
	})
	t.Run("bounded", func(t *testing.T) {
		client := &serverCompactor{fn: func(context.Context, llm.ChatRequest) (llm.ChatResponse, error) { return llm.ChatResponse{}, rejected }}
		r := serverCompactConfigRunner(client)
		if _, err := r.HandleBurst(context.Background(), "hi"); !errors.Is(err, llm.ErrCapabilityDowngrade) || len(client.requests) != 1+maxControlRetries {
			t.Fatalf("err=%v requests=%d", err, len(client.requests))
		}
	})
}

// The image retry of a compacting request refreshes and rebuilds first; a
// failed refresh sends no second request.
func TestServerCompactionImageRetryRefreshes(t *testing.T) {
	withImage := func(r *Runner) {
		r.history = append(r.history,
			llm.Message{Role: "user", Content: "look"},
			llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "v1", Type: "function", Function: llm.FunctionCall{Name: "view_image", Arguments: `{}`}}}},
			llm.Message{Role: "tool", ToolCallID: "v1", Content: "img", Images: []llm.Image{{MediaType: "image/png", Data: []byte("png")}}},
		)
	}
	rejectImages := func(_ context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
		if llm.HasImages(req.Messages) {
			return llm.ChatResponse{}, fmt.Errorf("%w: 400 bad image", llm.ErrRequestRejected)
		}
		return llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: "ok"}}, nil
	}
	t.Run("rebuilt after refresh", func(t *testing.T) {
		client := &serverCompactor{fn: rejectImages}
		r := serverCompactConfigRunner(client)
		withImage(r)
		refreshed := 0
		r.SetAuthorizationRefresher(func(context.Context) (Authorization, error) {
			refreshed++
			return Authorization{SystemPrompt: fmt.Sprintf("sys v%d", refreshed)}, nil
		})
		if _, err := r.HandleBurst(context.Background(), "go"); err != nil {
			t.Fatal(err)
		}
		if len(client.requests) != 2 || refreshed != 2 {
			t.Fatalf("requests=%d refreshed=%d", len(client.requests), refreshed)
		}
		if got := client.requests[1].Messages[0].Content; got != "sys v2" || llm.HasImages(client.requests[1].Messages) {
			t.Fatalf("retry system=%q images=%v", got, llm.HasImages(client.requests[1].Messages))
		}
	})
	t.Run("refresh error", func(t *testing.T) {
		client := &serverCompactor{fn: rejectImages}
		r := serverCompactConfigRunner(client)
		withImage(r)
		calls := 0
		r.SetAuthorizationRefresher(func(context.Context) (Authorization, error) {
			calls++
			if calls > 1 {
				return Authorization{}, errors.New("hive down")
			}
			return Authorization{SystemPrompt: "sys"}, nil
		})
		if _, err := r.HandleBurst(context.Background(), "go"); !errors.Is(err, ErrAuthorizationUnverified) || len(client.requests) != 1 {
			t.Fatalf("err=%v requests=%d", err, len(client.requests))
		}
	})
}
