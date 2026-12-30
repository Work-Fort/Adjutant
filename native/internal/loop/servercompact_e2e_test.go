// SPDX-License-Identifier: Apache-2.0

package loop_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Work-Fort/Adjutant/native/internal/anthropic"
	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/loop"
)

// e2eServer answers each /v1/messages request with the next answer and keeps
// the request bodies.
type e2eServer struct {
	mu     sync.Mutex
	bodies []string
}

func (s *e2eServer) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.bodies)
}

func newE2ERunner(t *testing.T, answers ...func(w http.ResponseWriter)) (*loop.Runner, *e2eServer) {
	t.Helper()
	s := &e2eServer{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.bodies = append(s.bodies, string(raw))
		i := len(s.bodies) - 1
		s.mu.Unlock()
		if i >= len(answers) {
			t.Errorf("unexpected request %d: %s", i+1, raw)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		answers[i](w)
	}))
	t.Cleanup(srv.Close)
	c, err := anthropic.NewClient(anthropic.Options{BaseURL: srv.URL, APIKey: "k", ServerCompaction: true, Thinking: "adaptive", MaxRetries: 2})
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{Workspace: t.TempDir(), Harness: config.HarnessAnthropicLoop, MaxTurns: 5, ContextWindow: 200000, CompactThreshold: 0.75}
	return loop.NewRunner(c, "claude-test", "sys", cfg, nil, nil), s
}

func thinkingRejected(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	_, _ = io.WriteString(w, `{"type":"error","error":{"type":"invalid_request_error","message":"adaptive thinking is not supported on this model"}}`)
}

func textAnswer(text string) func(w http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, sse(
			`{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"claude-test","content":[],"stop_reason":null,"usage":{"input_tokens":3,"output_tokens":1}}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"`+text+`"}}`,
			`{"type":"content_block_stop","index":0}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":4}}`,
			`{"type":"message_stop"}`,
		))
	}
}

// A thinking rejection on a compacting request goes back to the runner, which
// sends again only after a fresh authorization refresh. The wire sees no
// resend when that refresh fails or reports a revocation.
func TestServerCompactionCapabilityRetryEndToEnd(t *testing.T) {
	t.Run("refresh error between attempts", func(t *testing.T) {
		r, s := newE2ERunner(t, thinkingRejected, textAnswer("stale"))
		calls := 0
		r.SetAuthorizationRefresher(func(context.Context) (loop.Authorization, error) {
			calls++
			if calls > 1 {
				return loop.Authorization{}, errors.New("hive down")
			}
			return loop.Authorization{SystemPrompt: "sys"}, nil
		})
		_, err := r.HandleBurst(context.Background(), "hi")
		if !errors.Is(err, loop.ErrAuthorizationUnverified) {
			t.Fatalf("err = %v, want ErrAuthorizationUnverified", err)
		}
		if n := s.count(); n != 1 {
			t.Fatalf("HTTP requests = %d, want 1", n)
		}
		if !strings.Contains(s.bodies[0], "compact_20260112") {
			t.Fatalf("request was not a compacting request: %s", s.bodies[0])
		}
	})
	t.Run("revocation aborts the burst", func(t *testing.T) {
		r, s := newE2ERunner(t, thinkingRejected, textAnswer("stale"))
		calls := 0
		r.SetAuthorizationRefresher(func(context.Context) (loop.Authorization, error) {
			calls++
			return loop.Authorization{SystemPrompt: "sys", Revoked: calls > 1}, nil
		})
		_, err := r.HandleBurstAbortingOnRevocation(context.Background(), "hi")
		if !errors.Is(err, loop.ErrAuthorizationRevoked) {
			t.Fatalf("err = %v, want ErrAuthorizationRevoked", err)
		}
		if n := s.count(); n != 1 {
			t.Fatalf("HTTP requests = %d, want 1", n)
		}
	})
	t.Run("revocation rebuilds from fresh prompt and raw input", func(t *testing.T) {
		r, s := newE2ERunner(t, textAnswer("first"), thinkingRejected, textAnswer("fresh"))
		r.SetAuthorizationRefresher(func(context.Context) (loop.Authorization, error) {
			// Revoke once, on the refresh right after the rejection.
			if s.count() == 2 {
				return loop.Authorization{SystemPrompt: "sys fresh", Revoked: true}, nil
			}
			return loop.Authorization{SystemPrompt: "sys"}, nil
		})
		if _, err := r.HandleBurst(context.Background(), "old secret"); err != nil {
			t.Fatal(err)
		}
		if _, err := r.HandleBurstWithRawInput(context.Background(), "[context] new", "new"); err != nil {
			t.Fatal(err)
		}
		if n := s.count(); n != 3 {
			t.Fatalf("HTTP requests = %d, want 3", n)
		}
		resent := s.bodies[2]
		if !strings.Contains(resent, "sys fresh") || !strings.Contains(resent, `"new"`) {
			t.Fatalf("resend not rebuilt from the fresh prompt and raw input: %s", resent)
		}
		for _, stale := range []string{"old secret", "first", "[context]", `"adaptive"`} {
			if strings.Contains(resent, stale) {
				t.Fatalf("resend carries %q: %s", stale, resent)
			}
		}
	})
}
