// SPDX-License-Identifier: Apache-2.0

package loop

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/llm"
)

// authScript is a shared-host session whose tool calls and authorization
// refreshes are logged in the order they happen.
type authScript struct {
	r      *Runner
	reqs   *[]llm.ChatRequest
	events []string
	clock  time.Time
	auth   Authorization
	err    error
	onTool func(n int) // during the nth tool call, from 1
	onAuth func()      // during a refresh
	tools  int
}

func newAuthScript(t *testing.T, calls int) *authScript {
	t.Helper()
	s := &authScript{clock: time.Unix(1000, 0)}
	var tcs []llm.ToolCall
	for i := range calls {
		tcs = append(tcs, toolCall(fmt.Sprint(i+1), "act", nil))
	}
	client, reqs := toolCallScript(tcs...)
	reply := client.fn
	client.fn = func(ctx context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
		s.events = append(s.events, "model")
		return reply(ctx, req)
	}
	s.reqs = reqs
	s.r = NewSharedHostRunner(client, "m", "sys", testConfig(),
		registryWith(t, "act", func(context.Context, string) llm.Message {
			s.tools++
			s.events = append(s.events, "tool")
			if s.onTool != nil {
				s.onTool(s.tools)
			}
			return llm.Message{Content: revokedCanary}
		}),
		func(context.Context) (Authorization, error) {
			s.events = append(s.events, "auth")
			if s.onAuth != nil {
				s.onAuth()
			}
			return s.auth, s.err
		})
	s.r.now = func() time.Time { return s.clock }
	return s
}

func (s *authScript) burst(t *testing.T, want error, events ...string) {
	t.Helper()
	s.events = nil
	if _, err := s.r.HandleBurst(context.Background(), "go"); !errors.Is(err, want) {
		t.Fatalf("err %v, want %v", err, want)
	}
	if !slices.Equal(s.events, events) {
		t.Fatalf("events %v, want %v", s.events, events)
	}
}

func TestSharedHostRefreshesAtBurstStartAndOnInvalidation(t *testing.T) {
	t.Run("invalidation and expiry", func(t *testing.T) {
		s := newAuthScript(t, 6)
		s.onTool = func(n int) {
			switch n {
			case 2: // pushed by a listener on another goroutine
				done := make(chan struct{})
				go func() { defer close(done); s.r.InvalidateAuthorization() }()
				<-done
			case 3:
				s.clock = s.clock.Add(defaultAuthFreshWindow - 1)
			case 4:
				s.clock = s.clock.Add(1)
			}
		}
		s.burst(t, nil, "auth", "model", "tool", "tool", "auth", "tool", "tool", "auth", "tool", "tool", "model")
		// The next burst refreshes again, also within the window.
		s.burst(t, nil, "auth", "model")
	})
	t.Run("window of the caller", func(t *testing.T) {
		s := newAuthScript(t, 3)
		s.r.SetAuthorizationFreshWindow(time.Minute)
		s.onTool = func(int) { s.clock = s.clock.Add(31 * time.Second) }
		s.burst(t, nil, "auth", "model", "tool", "tool", "auth", "tool", "model")
	})
	t.Run("no window", func(t *testing.T) {
		s := newAuthScript(t, 2)
		s.r.SetAuthorizationFreshWindow(0)
		s.burst(t, nil, "auth", "model", "auth", "tool", "auth", "tool", "model")
	})
	t.Run("refreshed by the caller just before", func(t *testing.T) {
		s := newAuthScript(t, 1)
		if _, err := s.r.RefreshAuthorization(context.Background()); err != nil {
			t.Fatal(err)
		}
		s.burst(t, nil, "model", "tool", "model")
		if _, err := s.r.RefreshAuthorization(context.Background()); err != nil {
			t.Fatal(err)
		}
		s.r.InvalidateAuthorization()
		s.burst(t, nil, "auth", "model")
	})
	t.Run("invalidated during a refresh", func(t *testing.T) {
		s := newAuthScript(t, 1)
		s.onAuth = func() { s.onAuth = nil; s.r.InvalidateAuthorization() }
		s.burst(t, nil, "auth", "auth", "model", "tool", "model")
		s.onAuth = s.r.InvalidateAuthorization
		s.burst(t, ErrAuthorizationUnverified, "auth", "auth", "auth")
	})
}

func TestSharedHostDoesNotCallHivePerToolWithinFreshWindow(t *testing.T) {
	s := newAuthScript(t, 10)
	want := append([]string{"auth", "model"}, slices.Repeat([]string{"tool"}, 10)...)
	s.burst(t, nil, append(want, "model")...)
}

func TestSharedHostRevocationDiscardsHistoryAndBlocksNextTool(t *testing.T) {
	for _, tc := range []struct {
		name  string
		after int // tools that ran before the revocation
	}{{"between reply and dispatch", 0}, {"between tools", 1}} {
		t.Run(tc.name, func(t *testing.T) {
			a, b := newAuthScript(t, 3), newAuthScript(t, 3)
			revoke := func() {
				a.auth = Authorization{SystemPrompt: "sys " + newPolicy, Revoked: true}
				a.r.InvalidateAuthorization()
			}
			events := []string{"auth", "model", "auth"}
			if tc.after == 0 {
				a.r.SetResponseFunc(func(llm.ChatResponse) { revoke() })
			} else {
				a.onTool = func(int) { revoke() }
				events = []string{"auth", "model", "tool", "auth"}
			}
			// A's whole burst happens while B is in the middle of its own.
			b.onTool = func(n int) {
				if n == 1 {
					a.burst(t, ErrAuthorizationRevoked, events...)
				}
			}
			b.burst(t, nil, "auth", "model", "tool", "tool", "tool", "model")

			if a.tools != tc.after || len(*a.reqs) != 1 {
				t.Fatalf("A ran %d tools, sent %d requests", a.tools, len(*a.reqs))
			}
			if h := a.r.History(); len(h) != 2 || h[0].Content != "sys "+newPolicy || h[1].Content != revokedNotice {
				t.Fatalf("A's history %+v", h)
			}
			if h := b.r.History(); len(h) != 7 || h[0].Content != "sys" || h[1].Content != "go" || h[5].Content != revokedCanary {
				t.Fatalf("B's history %+v", h)
			}
		})
	}
}

// A burst that cannot be authorized at its start sends nothing, and its input
// is left to the caller to send again.
func TestSharedHostBurstStartFailsClosed(t *testing.T) {
	s := newAuthScript(t, 1)
	s.err = errors.New("hive is unreachable")
	s.burst(t, ErrAuthorizationUnverified, "auth")
	s.r.Withdraw()
	if h := s.r.History(); len(h) != 1 || h[0].Content != "sys" {
		t.Fatalf("history %+v", h)
	}

	s.err, s.auth = nil, Authorization{SystemPrompt: "new", Revoked: true}
	s.burst(t, ErrAuthorizationRevoked, "auth")
	s.r.Withdraw()
	if h := s.r.History(); len(h) != 2 || h[0].Content != "new" || h[1].Content != revokedNotice {
		t.Fatalf("history %+v", h)
	}

	s.auth = Authorization{}
	s.burst(t, nil, "auth", "model", "tool", "model")
}

// A refresh can replace the tools in the middle of a turn: a call that the
// model made before finds the new ones, and the conversation goes on.
func TestSharedHostAuthorizationReplacesTools(t *testing.T) {
	s := newAuthScript(t, 2)
	next := registryWith(t, "other", func(context.Context, string) llm.Message { return llm.Message{Content: "other ran"} })
	s.onTool = func(int) {
		s.auth = Authorization{Tools: next}
		s.r.InvalidateAuthorization()
	}
	s.burst(t, nil, "auth", "model", "tool", "auth", "model")
	if err := next.Register(typedTool("late"), func(context.Context, string) llm.Message { return llm.Message{} }); err != nil {
		t.Fatal(err)
	}
	reqs := *s.reqs
	if got, want := toolNames(reqs[0].Tools), []string{"save_handoff", "record_summary", "act"}; !slices.Equal(got, want) {
		t.Errorf("first advertised %v, want %v", got, want)
	}
	if got, want := toolNames(reqs[1].Tools), []string{"save_handoff", "record_summary", "other"}; !slices.Equal(got, want) {
		t.Errorf("then advertised %v, want %v", got, want)
	}
	results := reqs[1].Messages[3:]
	if results[0].Content != revokedCanary || results[1].Content != `error: unknown tool "act"` {
		t.Errorf("results %+v", results)
	}
	if got := s.r.runToolCall(t.Context(), toolCall("x", "late", nil)).Content; got != `error: unknown tool "late"` {
		t.Errorf("the session shares the registry of the refresher: %q", got)
	}

	// The same tools again cost no token measurement, and nil keeps them.
	s.r.lastPromptTokens = 123
	s.auth = Authorization{Tools: s.r.registry}
	for range 2 {
		if _, err := s.r.RefreshAuthorization(t.Context()); err != nil {
			t.Fatal(err)
		}
		s.auth = Authorization{}
	}
	if s.r.lastPromptTokens != 123 || len(s.r.registry.tools) != 3 {
		t.Errorf("measured %d tokens, %d tools", s.r.lastPromptTokens, len(s.r.registry.tools))
	}
	// A failed refresh changes nothing.
	s.auth, s.err = Authorization{Tools: NewToolRegistry()}, errors.New("Hive is away")
	if _, err := s.r.RefreshAuthorization(t.Context()); err == nil || len(s.r.registry.tools) != 3 {
		t.Errorf("err %v, %d tools", err, len(s.r.registry.tools))
	}
}
