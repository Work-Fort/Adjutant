// SPDX-License-Identifier: Apache-2.0

package sharedhost

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/llm"
	"github.com/Work-Fort/Adjutant/native/internal/loop"
)

// toolModel asks for calls tool calls in one reply, then ends the turn.
type toolModel struct {
	*fakeModel
	calls int
}

func (m toolModel) Complete(ctx context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
	resp, err := m.fakeModel.Complete(ctx, req)
	if last := req.Messages[len(req.Messages)-1]; err == nil && last.Role == "user" && resp.Message.Content == "done" {
		resp.Message.Content = ""
		for i := range m.calls {
			resp.Message.ToolCalls = append(resp.Message.ToolCalls, llm.ToolCall{
				ID: string(rune('1' + i)), Type: "function", Function: llm.FunctionCall{Name: "act", Arguments: "{}"},
			})
		}
	}
	return resp, err
}

func TestSharedHostPushInvalidationPropagatesToActiveSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t)
		h := f.host()
		defer closeHost(t, h)

		var mu sync.Mutex
		auths := map[SessionKey]loop.Authorization{}
		refreshes, ran := map[SessionKey]int{}, map[SessionKey]int{}
		// Every first tool call blocks until its session may go on.
		inTool := map[SessionKey]chan struct{}{fortA: make(chan struct{}), fortB: make(chan struct{})}
		goOn := map[SessionKey]chan struct{}{fortA: make(chan struct{}), fortB: make(chan struct{})}
		configure := h.opts.NewSession
		h.opts.NewSession = func(ctx context.Context, key SessionKey) (Session, error) {
			conf, err := configure(ctx, key)
			conf.Client = toolModel{f.models[key], 3}
			conf.Tools = loop.NewToolRegistry()
			if err := conf.Tools.Register(llm.Tool{Function: llm.ToolFunction{Name: "act"}}, func(context.Context, string) llm.Message {
				mu.Lock()
				ran[key]++
				first := ran[key] == 1
				mu.Unlock()
				if first {
					close(inTool[key])
					<-goOn[key]
				}
				return llm.Message{Content: "secret of " + key.FortID}
			}); err != nil {
				return conf, err
			}
			conf.Authorize = func(context.Context) (loop.Authorization, error) {
				mu.Lock()
				defer mu.Unlock()
				refreshes[key]++
				return auths[key], nil
			}
			return conf, err
		}
		for _, key := range []SessionKey{fortA, fortB} {
			if err := f.handoffs.Save(t.Context(), key, "older note"); err != nil {
				t.Fatal(err)
			}
			f.deliver(h, key, "go")
			<-inTool[key]
		}
		mu.Lock()
		before := refreshes[fortA]
		// Both Forts lost something, but only A's was pushed.
		for _, key := range []SessionKey{fortA, fortB} {
			auths[key] = loop.Authorization{SystemPrompt: "new prompt", Revoked: true}
		}
		mu.Unlock()
		start := time.Now()
		h.InvalidateAuthorization(fortA) // not the goroutine of the session
		h.InvalidateAuthorization(SessionKey{FortID: "fort-c", AgentID: "agent"})
		close(goOn[fortA])
		close(goOn[fortB])
		synctest.Wait()

		if time.Since(start) != 0 {
			t.Fatal("the freshness window passed")
		}
		mu.Lock()
		if ran[fortA] != 1 || refreshes[fortA] != before+1 {
			t.Errorf("A ran %d tools and refreshed %d times after the push, want 1 and 1", ran[fortA], refreshes[fortA]-before)
		}
		if ran[fortB] != 3 {
			t.Errorf("B ran %d tools, want 3", ran[fortB])
		}
		mu.Unlock()
		f.wantNote(fortA, "")
		f.wantNote(fortB, "older note")
		if got := len(f.models[fortA].requests()); got != 1 {
			t.Errorf("A sent %d requests, want 1", got)
		}
		f.wantPending(fortA, "go")
		f.wantPending(fortB)

		// The retry of A starts without anything of the revoked conversation.
		time.Sleep(defaultRetryDelay)
		mu.Lock()
		auths[fortA] = loop.Authorization{SystemPrompt: "new prompt"}
		mu.Unlock()
		time.Sleep(4 * defaultRetryDelay)
		synctest.Wait()
		requests := f.models[fortA].requests()
		if len(requests) < 2 {
			t.Fatal("A did not try again")
		}
		for _, req := range requests[1:] {
			if req.Messages[0].Content != "new prompt" {
				t.Errorf("system prompt %q", req.Messages[0].Content)
			}
		}
		if slices.ContainsFunc(requests[1].Messages, func(m llm.Message) bool {
			return strings.Contains(m.Content, "secret") || strings.Contains(m.Content, "older note")
		}) {
			t.Errorf("A's history survived the revocation: %+v", requests[1].Messages)
		}
	})
}

// InvalidateAuthorization may race with wakes, turns and evictions.
func TestSharedHostInvalidationDuringStartAndEviction(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t)
		h := f.host()
		defer closeHost(t, h)
		configure := h.opts.NewSession
		h.opts.NewSession = func(ctx context.Context, key SessionKey) (Session, error) {
			h.InvalidateAuthorization(key) // it has no runner yet
			return configure(ctx, key)
		}
		h.duringEviction = h.InvalidateAuthorization
		stop := make(chan struct{})
		var wg sync.WaitGroup
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				case <-time.After(time.Second):
					h.InvalidateAuthorization(fortA)
				}
			}
		})
		for _, id := range []string{"1", "2", "3"} {
			f.deliver(h, fortA, id)
			sleep()
		}
		close(stop)
		wg.Wait()
		wantStats(t, h, 0, 3)
		f.wantPending(fortA)
		h.InvalidateAuthorization(fortA) // asleep
	})
}
