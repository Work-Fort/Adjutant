// SPDX-License-Identifier: Apache-2.0

package sharedhost

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/llm"
	"github.com/Work-Fort/Adjutant/native/internal/loop"
)

// The tests run in synctest bubbles: SleepAfter passes at once, synctest.Wait
// returns when every session is idle or blocked, and a bubble whose goroutines
// do not all end fails the test.

const sleepAfter = 10 * time.Minute

var (
	fortA = SessionKey{FortID: "fort-a", AgentID: "agent"}
	fortB = SessionKey{FortID: "fort-b", AgentID: "agent"} // the same agent ID on purpose
)

// fakeModel answers the requests of one agent, over all its sessions.
type fakeModel struct {
	mu        sync.Mutex
	turns     []llm.ChatRequest
	summaries int
	onTurn    func(ctx context.Context, n int) error // n counts from 1
	onSummary func(ctx context.Context) error
	note      string
}

func (m *fakeModel) Complete(ctx context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
	last := req.Messages[len(req.Messages)-1].Content
	if strings.Contains(last, "record_summary") {
		m.mu.Lock()
		m.summaries++
		hook, note := m.onSummary, m.note
		m.mu.Unlock()
		if hook != nil {
			if err := hook(ctx); err != nil {
				return llm.ChatResponse{}, err
			}
		}
		return llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: note}}, nil
	}
	m.mu.Lock()
	req.Messages = slices.Clone(req.Messages)
	m.turns = append(m.turns, req)
	n, hook := len(m.turns), m.onTurn
	m.mu.Unlock()
	if hook != nil {
		if err := hook(ctx, n); err != nil {
			return llm.ChatResponse{}, err
		}
	}
	return llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: "done"}}, nil
}

// inputs returns the last message of every turn request.
func (m *fakeModel) inputs() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for _, req := range m.turns {
		out = append(out, req.Messages[len(req.Messages)-1].Content)
	}
	return out
}

// requests returns the turn requests.
func (m *fakeModel) requests() []llm.ChatRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.turns)
}

func (m *fakeModel) summaryCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.summaries
}

type fixture struct {
	t        *testing.T
	pending  *FilePendingStore
	handoffs *FileHandoffStore
	models   map[SessionKey]*fakeModel

	mu      sync.Mutex
	auth    loop.Authorization
	authErr error
	wakes   map[SessionKey]int
}

func newFixture(t *testing.T) *fixture {
	dir := t.TempDir()
	return &fixture{
		t:        t,
		pending:  NewFilePendingStore(filepath.Join(dir, "pending")),
		handoffs: NewFileHandoffStore(filepath.Join(dir, "handoff")),
		models:   map[SessionKey]*fakeModel{fortA: {note: "note of A"}, fortB: {note: "note of B"}},
		wakes:    map[SessionKey]int{},
	}
}

func (f *fixture) authorize(context.Context) (loop.Authorization, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.auth, f.authErr
}

func (f *fixture) setAuth(auth loop.Authorization, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.auth, f.authErr = auth, err
}

func (f *fixture) wantWakes(key SessionKey, want int) {
	f.t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.wakes[key] != want {
		f.t.Fatalf("%d wakes of %s, want %d", f.wakes[key], key, want)
	}
}

func (f *fixture) host() *Host {
	f.t.Helper()
	h, err := NewHost(Options{
		Pending:  f.pending,
		Handoffs: f.handoffs,
		Logf:     f.t.Logf,
		NewSession: func(_ context.Context, key SessionKey) (Session, error) {
			f.mu.Lock()
			f.wakes[key]++
			f.mu.Unlock()
			return Session{
				Client:       f.models[key],
				Model:        "m",
				SystemPrompt: "sys " + key.FortID,
				Config:       config.Config{ContextWindow: 100000, CompactThreshold: 0.75, MaxTurns: 5},
				Authorize:    f.authorize,
				SleepAfter:   sleepAfter,
			}, nil
		},
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return h
}

func (f *fixture) deliver(h *Host, key SessionKey, id string) {
	f.t.Helper()
	if err := h.Deliver(context.Background(), key, Event{ID: id, Body: "body " + id, CreatedAt: time.Now()}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) wantPending(key SessionKey, want ...string) {
	f.t.Helper()
	// Another store on the same directory: what counts is what is on disk.
	events, err := NewFilePendingStore(f.pending.dir).List(context.Background(), key)
	if err != nil {
		f.t.Fatal(err)
	}
	var ids []string
	for _, e := range events {
		ids = append(ids, e.ID)
	}
	if !slices.Equal(ids, want) {
		f.t.Fatalf("pending of %s: %v, want %v", key, ids, want)
	}
}

func (f *fixture) wantNote(key SessionKey, want string) {
	f.t.Helper()
	note, _, err := f.handoffs.Load(context.Background(), key)
	if err != nil || note != want {
		f.t.Fatalf("note of %s: %q, %v; want %q", key, note, err, want)
	}
}

func (f *fixture) wantInputs(key SessionKey, want ...string) {
	f.t.Helper()
	if got := f.models[key].inputs(); !slices.Equal(got, want) {
		f.t.Fatalf("turns of %s: %q, want %q", key, got, want)
	}
}

func wantStats(t *testing.T, h *Host, active int, evicted int64) {
	t.Helper()
	if got := h.Stats(); got.ActiveSessions != active || got.EvictedTotal != evicted {
		t.Fatalf("stats %+v, want %d active, %d evicted", got, active, evicted)
	}
}

func closeHost(t *testing.T, h *Host) {
	t.Helper()
	if err := h.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// sleep lets the idle time pass and waits until nothing moves any more.
func sleep() {
	time.Sleep(sleepAfter + time.Second)
	synctest.Wait()
}

func withNote(note, body string) string {
	return resumePrompt + "\n\n<handoff_note>\n" + note + "\n</handoff_note>\n\n" + body
}

func TestWakeDuringEvictionSurvivesRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t)
		h1 := f.host()
		evicting, resume := make(chan struct{}), make(chan struct{})
		h1.duringEviction = func(SessionKey) { close(evicting); <-resume }
		f.deliver(h1, fortA, "first")
		<-evicting // after the first turn, SleepAfter and FallAsleep

		f.wantInputs(fortA, "body first")
		f.deliver(h1, fortA, "wake")
		f.deliver(h1, fortA, "wake") // delivered twice
		closed := make(chan struct{})
		go func() { defer close(closed); closeHost(t, h1) }()
		<-h1.ctx.Done()
		close(resume)
		<-closed
		f.wantInputs(fortA, "body first") // host 1 ran no other turn
		f.wantPending(fortA, "wake")
		f.wantNote(fortA, "note of A")
		if err := h1.Deliver(t.Context(), fortA, Event{ID: "x", Body: "x"}); !errors.Is(err, ErrClosed) {
			t.Fatalf("deliver to a closed host: %v", err)
		}

		f.pending, f.handoffs = NewFilePendingStore(f.pending.dir), NewFileHandoffStore(f.handoffs.dir)
		h2 := f.host()
		defer closeHost(t, h2)
		if err := h2.ResumePending(t.Context()); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		f.wantInputs(fortA, "body first", withNote("note of A", "body wake"))
		if msgs := f.models[fortA].requests()[1].Messages; len(msgs) != 2 {
			t.Fatalf("the resumed session has history of the evicted one: %+v", msgs)
		}
		f.wantPending(fortA)
		wantStats(t, h2, 1, 0)
		sleep()
		wantStats(t, h2, 0, 1)
		f.wantInputs(fortA, "body first", withNote("note of A", "body wake"))
	})
}

// While the host stays up, an event during the eviction wakes a fresh session.
func TestWakeDuringEvictionStartsFreshSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t)
		h := f.host()
		defer closeHost(t, h)
		once := sync.OnceFunc(func() { f.deliver(h, fortA, "wake") })
		h.duringEviction = func(SessionKey) { once() }
		f.deliver(h, fortA, "first")
		sleep()
		wantStats(t, h, 1, 1)
		f.wantInputs(fortA, "body first", withNote("note of A", "body wake"))
		f.wantPending(fortA)
		f.wantWakes(fortA, 2)
		sleep()
		wantStats(t, h, 0, 2)
	})
}

func TestSharedHostMessageCancelsSleepDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t)
		h := f.host()
		defer closeHost(t, h)
		draining := make(chan struct{})
		first := true
		f.models[fortA].onSummary = func(ctx context.Context) error {
			if !first {
				return nil
			}
			first = false
			close(draining)
			<-ctx.Done() // only the cancel ends the handoff
			return ctx.Err()
		}
		f.deliver(h, fortA, "first")
		<-draining
		f.deliver(h, fortA, "second")
		synctest.Wait()
		wantStats(t, h, 1, 0)
		f.wantInputs(fortA, "body first", "body second")
		if msgs := f.models[fortA].requests()[1].Messages; len(msgs) != 4 {
			t.Fatalf("the conversation did not go on: %+v", msgs)
		}
		f.wantPending(fortA)
		f.wantNote(fortA, "")
		sleep()
		wantStats(t, h, 0, 1)
		f.wantNote(fortA, "note of A")
	})
}

func TestSharedHostPendingCancelsSleep(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t)
		h := f.host()
		defer closeHost(t, h)
		once := sync.OnceFunc(func() { f.deliver(h, fortA, "late") })
		h.beforeFallAsleep = func(SessionKey) { once() } // drained, not asleep yet
		f.deliver(h, fortA, "first")
		sleep()
		wantStats(t, h, 1, 0)
		f.wantInputs(fortA, "body first", "body late")
		f.wantPending(fortA)
		f.wantWakes(fortA, 1)
		sleep()
		wantStats(t, h, 0, 1)
	})
}

func TestSharedHostMultiFortEvictionIsolation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t)
		if err := f.handoffs.Save(t.Context(), fortB, "older note of B"); err != nil {
			t.Fatal(err)
		}
		h := f.host()
		defer closeHost(t, h)
		release := make(chan struct{})
		f.models[fortB].onTurn = func(ctx context.Context, n int) error {
			if n == 1 {
				<-release // B is in the middle of a turn all the time
			}
			return ctx.Err()
		}
		f.deliver(h, fortB, "b1")
		f.deliver(h, fortB, "b2")
		f.deliver(h, fortA, "a1")
		sleep()
		wantStats(t, h, 1, 1) // A is evicted
		f.deliver(h, fortA, "a2")
		synctest.Wait()
		wantStats(t, h, 2, 1) // and awake again
		sleep()
		wantStats(t, h, 1, 2)
		f.wantInputs(fortA, "body a1", withNote("note of A", "body a2"))
		f.wantNote(fortA, "note of A")
		f.wantNote(fortB, "older note of B")
		if got := len(f.models[fortB].inputs()); got != 1 {
			t.Fatalf("%d turns of B", got)
		}
		events, err := f.pending.List(t.Context(), fortB)
		if err != nil || len(events) != 2 {
			t.Fatalf("pending of B: %v, %v", events, err)
		}

		close(release)
		synctest.Wait()
		f.wantPending(fortB)
		f.wantWakes(fortB, 1)
		for _, req := range f.models[fortB].requests() {
			if req.Messages[0].Content != "sys fort-b" {
				t.Fatalf("system prompt of B: %q", req.Messages[0].Content)
			}
			for _, m := range req.Messages {
				if strings.Contains(m.Content, "body a") || strings.Contains(m.Content, "note of A") {
					t.Fatalf("B saw content of A: %q", m.Content)
				}
			}
		}
		sleep()
		wantStats(t, h, 0, 3)
		f.wantNote(fortB, "note of B")
	})
}

func TestSharedHostRevocationLeavesNoHandoffNote(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t)
		h := f.host()
		defer closeHost(t, h)
		f.deliver(h, fortA, "a1")
		sleep()
		f.wantNote(fortA, "note of A")
		f.deliver(h, fortA, "a2")
		synctest.Wait()
		f.setAuth(loop.Authorization{SystemPrompt: "new", Revoked: true}, nil)
		sleep()
		wantStats(t, h, 0, 2)
		f.wantNote(fortA, "") // the older note is gone too
		if f.models[fortA].summaryCount() != 1 {
			t.Fatalf("%d summaries: the revoked conversation was sent", f.models[fortA].summaryCount())
		}
	})
}

func TestSharedHostRevokedNoteIsNotLoaded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t)
		if err := f.handoffs.Save(t.Context(), fortA, "revoked note"); err != nil {
			t.Fatal(err)
		}
		f.setAuth(loop.Authorization{SystemPrompt: "new", Revoked: true}, nil)
		h := f.host()
		defer closeHost(t, h)
		f.deliver(h, fortA, "a1")
		synctest.Wait()
		f.wantInputs(fortA, "body a1")
		f.wantNote(fortA, "")
	})
}

// Without verified authorization nothing is written or sent; the session stays
// awake with its conversation and sleeps once the check works again.
func TestSharedHostUnverifiedAuthorizationStaysAwake(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t)
		h := f.host()
		defer closeHost(t, h)
		f.deliver(h, fortA, "a1")
		synctest.Wait()
		f.setAuth(loop.Authorization{}, errors.New("unreachable"))
		sleep()
		wantStats(t, h, 1, 0)
		f.wantNote(fortA, "")
		if f.models[fortA].summaryCount() != 0 {
			t.Fatal("a summary was requested")
		}
		f.setAuth(loop.Authorization{}, nil)
		sleep()
		wantStats(t, h, 0, 1)
		f.wantNote(fortA, "note of A")
	})
}

func TestSharedHostFailedTurnKeepsEventsPending(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t)
		h := f.host()
		defer closeHost(t, h)
		f.models[fortA].onTurn = func(_ context.Context, n int) error {
			if n == 1 {
				return errors.New("model down")
			}
			return nil
		}
		f.deliver(h, fortA, "a1")
		synctest.Wait()
		f.wantPending(fortA, "a1")
		time.Sleep(defaultRetryDelay)
		synctest.Wait()
		f.wantInputs(fortA, "body a1", "body a1")
		f.wantPending(fortA)
	})
}

func TestStatsReportsWatchers(t *testing.T) {
	f := newFixture(t)
	h := f.host()
	defer closeHost(t, h)
	h.opts.WatcherStats = func() (int, int) { return 0, 7 }
	if got, want := h.Stats(), (HostStats{WatcherConnections: 7}); got != want {
		t.Fatalf("stats %+v, want %+v", got, want)
	}
}

func TestDeliverRejectsInvalidEvents(t *testing.T) {
	f := newFixture(t)
	h := f.host()
	defer closeHost(t, h)
	for _, tc := range []struct {
		key   SessionKey
		event Event
	}{
		{SessionKey{AgentID: "a"}, Event{ID: "1", Body: "x"}},
		{SessionKey{FortID: "f"}, Event{ID: "1", Body: "x"}},
		{fortA, Event{Body: "x"}},
		{fortA, Event{ID: "1", Body: " "}},
	} {
		if err := h.Deliver(t.Context(), tc.key, tc.event); err == nil {
			t.Errorf("accepted %+v for %+v", tc.event, tc.key)
		}
	}
	wantStats(t, h, 0, 0)
}
