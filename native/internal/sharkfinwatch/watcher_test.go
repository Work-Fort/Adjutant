// SPDX-License-Identifier: Apache-2.0

package sharkfinwatch

import (
	"context"
	"crypto/tls"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	commonv1 "github.com/Work-Fort/Proto/gen/go/workfort/common/v1"
	"github.com/Work-Fort/Proto/wire"
	"github.com/coder/websocket"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/llm"
	"github.com/Work-Fort/Adjutant/native/internal/loop"
	"github.com/Work-Fort/Adjutant/native/internal/sharedhost"
)

var key = sharedhost.SessionKey{FortID: "fort-a", AgentID: "agent"}

// fakeSharkfin serves /notifications/subscribe: with ?since it first sends the
// later messages, then the live frames.
type fakeSharkfin struct {
	*httptest.Server

	mu       sync.Mutex
	messages map[int64][]byte
	requests []*http.Request
	conns    map[*websocket.Conn]bool
	refuse   int // status for the next connections, 0: none
}

func newFakeSharkfin(t *testing.T) *fakeSharkfin {
	t.Helper()
	f := &fakeSharkfin{messages: map[int64][]byte{}, conns: map[*websocket.Conn]bool{}}
	f.Server = httptest.NewServer(f)
	t.Cleanup(f.Close)
	return f
}

func (f *fakeSharkfin) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.requests = append(f.requests, r)
	refuse := f.refuse
	f.mu.Unlock()
	if refuse != 0 || r.URL.Path != "/notifications/subscribe" {
		w.WriteHeader(max(refuse, 404))
		return
	}
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	f.mu.Lock()
	if since, err := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64); err == nil {
		var ids []int64
		for id := range f.messages {
			if id > since {
				ids = append(ids, id)
			}
		}
		slices.Sort(ids)
		for _, id := range ids {
			_ = conn.Write(r.Context(), websocket.MessageText, f.messages[id])
		}
	}
	f.conns[conn] = true
	f.mu.Unlock()
	<-conn.CloseRead(context.Background()).Done()
	f.mu.Lock()
	delete(f.conns, conn)
	f.mu.Unlock()
}

// send sends a frame to the open connections.
func (f *fakeSharkfin) send(t *testing.T, frame []byte) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sendLocked(t, frame)
}

func (f *fakeSharkfin) sendLocked(t *testing.T, frame []byte) {
	t.Helper()
	for conn := range f.conns {
		if err := conn.Write(t.Context(), websocket.MessageText, frame); err != nil {
			t.Error(err)
		}
	}
}

func (f *fakeSharkfin) post(t *testing.T, id int64, body string) {
	t.Helper()
	metadata, _ := structpb.NewStruct(map[string]any{"seq": id + 100})
	frame, err := wire.Marshal(&commonv1.Notification{
		Id: strconv.FormatInt(id, 10), Channel: "dev", ChannelType: "channel", From: "kim", FromType: "user",
		Body: body, SentAt: timestamppb.New(time.Unix(id, 0)), Metadata: metadata,
	})
	if err != nil {
		t.Fatal(err)
	}
	// At once, so that a new connection gets it either replayed or live.
	f.mu.Lock()
	defer f.mu.Unlock()
	f.messages[id] = frame
	f.sendLocked(t, frame)
}

// drop cuts the open connections and refuses new ones with status (0: none).
func (f *fakeSharkfin) drop(status int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refuse = status
	for conn := range f.conns {
		_ = conn.CloseNow()
		delete(f.conns, conn)
	}
}

func (f *fakeSharkfin) lastRequest() *http.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests[len(f.requests)-1]
}

func (f *fakeSharkfin) open() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.conns)
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out: %s", what)
		}
	}
}

// commandTrap makes every command that is started by name leave a trace, and
// checks at the end that none was.
func commandTrap(t *testing.T) {
	t.Helper()
	dir, trace := t.TempDir(), filepath.Join(t.TempDir(), "started")
	for _, name := range []string{"sharkfin", "bash", "sh", "git", "combine", "nexus", "hive"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\necho "+name+" >>'"+trace+"'\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
	t.Cleanup(func() {
		if got, err := os.ReadFile(trace); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("commands were started: %q, %v", got, err)
		}
	})
}

func newWatcher(t *testing.T, cursors sharedhost.CursorStore) *Watcher {
	t.Helper()
	w, err := New(Options{Cursors: cursors, RetryDelay: 5 * time.Millisecond, MaxRetryDelay: 20 * time.Millisecond, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(w.Close)
	return w
}

func wantCursor(t *testing.T, s sharedhost.CursorStore, want int64) {
	t.Helper()
	eventually(t, "cursor "+strconv.FormatInt(want, 10), func() bool {
		id, _, err := s.Load(t.Context(), key)
		return err == nil && id == want
	})
}

type completer func(llm.ChatRequest) llm.ChatResponse

func (f completer) Complete(_ context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
	return f(req), nil
}

func reply(text string, calls ...llm.ToolCall) llm.ChatResponse {
	return llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: text, ToolCalls: calls}}
}

var sessionConfig = config.Config{ContextWindow: 100000, CompactThreshold: 0.75, MaxTurns: 10}

func TestDirectSharkfinWatcherDeliversWithZeroSubprocesses(t *testing.T) {
	commandTrap(t)
	f := newFakeSharkfin(t)
	dir := t.TempDir()
	cursors := sharedhost.NewFileCursorStore(filepath.Join(dir, "cursor"))
	w := newWatcher(t, cursors)

	var mu sync.Mutex
	var seen []string // the user messages the model got, in order
	host, err := sharedhost.NewHost(sharedhost.Options{
		Pending:      sharedhost.NewFilePendingStore(filepath.Join(dir, "pending")),
		Handoffs:     sharedhost.NewFileHandoffStore(filepath.Join(dir, "handoff")),
		WatcherStats: w.Stats,
		Logf:         t.Logf,
		NewSession: func(context.Context, sharedhost.SessionKey) (sharedhost.Session, error) {
			return sharedhost.Session{
				Client: completer(func(req llm.ChatRequest) llm.ChatResponse {
					mu.Lock()
					defer mu.Unlock()
					seen = append(seen, strings.Split(req.Messages[len(req.Messages)-1].Content, "\n\n")...)
					return reply("done")
				}),
				Model: "m", SystemPrompt: "sys", Config: sessionConfig,
				Authorize: func(context.Context) (loop.Authorization, error) { return loop.Authorization{}, nil },
			}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close(context.Background())
	wantStats := func(connections int) {
		t.Helper()
		eventually(t, strconv.Itoa(connections)+" connections", func() bool {
			stats := host.Stats()
			if stats.WatcherProcesses != 0 {
				t.Fatalf("%d watcher processes", stats.WatcherProcesses)
			}
			return stats.WatcherConnections == connections
		})
	}
	wantSeen := func(want ...string) {
		t.Helper()
		eventually(t, "the model gets "+strings.Join(want, ", "), func() bool {
			mu.Lock()
			defer mu.Unlock()
			return slices.Equal(seen, want)
		})
	}

	wantStats(0)
	sub := Subscription{Key: key, URL: f.URL + "/", Token: func(context.Context) (string, error) { return "tok", nil }}
	if err := w.Watch(t.Context(), host, sub); err != nil {
		t.Fatal(err)
	}
	if err := w.Watch(t.Context(), host, sub); err == nil {
		t.Fatal("a second connection for the same agent was accepted")
	}
	wantStats(1)
	eventually(t, "subscribed", func() bool { return f.open() == 1 })
	if r := f.lastRequest(); r.Header.Get("Authorization") != "Bearer tok" || r.URL.Query().Has("since") || r.URL.Query().Get("full_body") != "true" {
		t.Fatalf("subscribed with %s, headers %v", r.URL, r.Header)
	}

	f.post(t, 7, "one")
	wantSeen("[#dev#107] kim (user): one")
	wantCursor(t, cursors, 7)
	// Frames that are no messages wake nobody and leave the cursor alone.
	for _, frame := range []string{
		`{"type":"reaction","reaction_id":90,"target_id":7,"emoji":"+1","from":"kim","channel":"dev"}`,
		`{"id":"reaction:91","channel":"dev","from":"kim","body":"+1"}`,
		`{"type":"dismiss","channel":"dev","up_to_id":"92"}`,
		`not JSON`,
	} {
		f.send(t, []byte(frame))
	}
	f.post(t, 8, "two")
	wantSeen("[#dev#107] kim (user): one", "[#dev#108] kim (user): two")
	wantCursor(t, cursors, 8)

	// What is posted while the connection is down comes with the reconnect.
	f.drop(http.StatusServiceUnavailable)
	wantStats(0)
	f.post(t, 9, "three")
	f.drop(0)
	wantSeen("[#dev#107] kim (user): one", "[#dev#108] kim (user): two", "[#dev#109] kim (user): three")
	wantStats(1)
	if got := f.lastRequest().URL.Query().Get("since"); got != "8" {
		t.Fatalf("reconnected with since=%q, want 8", got)
	}
	wantCursor(t, cursors, 9)

	w.Close()
	wantStats(0)
	eventually(t, "Sharkfin sees the connection closed", func() bool { return f.open() == 0 })
	if err := w.Watch(t.Context(), host, sub); !errors.Is(err, ErrClosed) {
		t.Fatalf("watch after Close: %v", err)
	}
}

// deliverFunc is a Deliverer.
type deliverFunc func(sharedhost.Event) error

func (f deliverFunc) Deliver(_ context.Context, _ sharedhost.SessionKey, e sharedhost.Event) error {
	return f(e)
}

// The cursor moves only after a message was stored, so one that was not is
// read again, also by the next process.
func TestWatcherDeliversBeforeAdvancingCursor(t *testing.T) {
	f := newFakeSharkfin(t)
	cursors := sharedhost.NewFileCursorStore(t.TempDir())
	if err := cursors.Save(t.Context(), key, 3); err != nil {
		t.Fatal(err)
	}
	f.post(t, 3, "old")
	f.post(t, 5, "new")

	failed := make(chan struct{}, 100)
	w := newWatcher(t, cursors)
	err := w.Watch(t.Context(), deliverFunc(func(sharedhost.Event) error {
		failed <- struct{}{}
		return errors.New("disk full")
	}), Subscription{Key: key, URL: f.URL})
	if err != nil {
		t.Fatal(err)
	}
	<-failed
	<-failed // read again after a reconnect
	w.Close()
	wantCursor(t, cursors, 3)

	events := make(chan sharedhost.Event, 100)
	w = newWatcher(t, cursors)
	err = w.Watch(t.Context(), deliverFunc(func(e sharedhost.Event) error {
		if id, _, _ := cursors.Load(context.Background(), key); id >= 5 && e.ID == "sharkfin:5" {
			t.Error("the cursor moved before the delivery")
		}
		events <- e
		return nil
	}), Subscription{Key: key, URL: f.URL})
	if err != nil {
		t.Fatal(err)
	}
	if e := <-events; e.ID != "sharkfin:5" || e.Body != "[#dev#105] kim (user): new" || !e.CreatedAt.Equal(time.Unix(5, 0)) {
		t.Fatalf("event %+v", e)
	}
	wantCursor(t, cursors, 5)
	// A message that arrives after a later one is delivered as well.
	eventually(t, "subscribed", func() bool { return f.open() == 1 })
	f.post(t, 4, "late")
	if e := <-events; e.ID != "sharkfin:4" {
		t.Fatalf("event %+v", e)
	}
	f.post(t, 6, "next")
	<-events
	wantCursor(t, cursors, 6)
}

// The end of a subscription's context closes its connection only.
func TestWatcherSubscriptionEndsWithItsContext(t *testing.T) {
	f := newFakeSharkfin(t)
	w := newWatcher(t, sharedhost.NewFileCursorStore(t.TempDir()))
	to := deliverFunc(func(sharedhost.Event) error { return nil })
	connections := func(want int) {
		t.Helper()
		eventually(t, strconv.Itoa(want)+" connections", func() bool { _, n := w.Stats(); return n == want })
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	other := sharedhost.SessionKey{FortID: "fort-b", AgentID: key.AgentID}
	if err := errors.Join(w.Watch(ctx, to, Subscription{Key: key, URL: f.URL}), w.Watch(t.Context(), to, Subscription{Key: other, URL: f.URL})); err != nil {
		t.Fatal(err)
	}
	connections(2)
	cancel()
	connections(1)
	eventually(t, "the agent can be watched again", func() bool {
		return w.Watch(t.Context(), to, Subscription{Key: key, URL: f.URL}) == nil
	})
	connections(2)
}

// The upgrade works with a client certificate, on a server that prefers HTTP/2.
func TestWatcherConnectsOverMutualTLS(t *testing.T) {
	f := newFakeSharkfin(t)
	srv := httptest.NewUnstartedServer(f)
	srv.EnableHTTP2 = true
	srv.TLS = &tls.Config{ClientAuth: tls.RequireAnyClientCert}
	srv.StartTLS()
	defer srv.Close()
	conf := srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	conf.Certificates = srv.TLS.Certificates

	w := newWatcher(t, sharedhost.NewFileCursorStore(t.TempDir()))
	events := make(chan sharedhost.Event, 1)
	if err := w.Watch(t.Context(), deliverFunc(func(e sharedhost.Event) error { events <- e; return nil }), Subscription{Key: key, URL: srv.URL, TLS: conf}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "subscribed", func() bool { return f.open() == 1 })
	f.post(t, 1, "hi")
	if e := <-events; e.ID != "sharkfin:1" {
		t.Fatalf("event %+v", e)
	}
	w.Close() // before the server, which waits for its connections
}
