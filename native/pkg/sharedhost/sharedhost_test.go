// SPDX-License-Identifier: Apache-2.0

package sharedhost_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/native/pkg/sharedhost"
)

var (
	fortA = sharedhost.SessionKey{FortID: "fort-a", AgentID: "agent"}
	fortB = sharedhost.SessionKey{FortID: "fort-b", AgentID: "agent"}
)

// readOnlyDisk leaves the process no directory to write to, and checks at the
// end that nothing was written.
func readOnlyDisk(t *testing.T) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "disk") // before TMPDIR changes
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	for _, name := range []string{"HOME", "TMPDIR", "XDG_STATE_HOME", "XDG_CACHE_HOME", "XDG_CONFIG_HOME", "ADJUTANT_STATE_DIR", "ADJUTANT_SHAREDHOST_STATE_DIR"} {
		t.Setenv(name, dir)
	}
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	snapshot := func() map[string]string {
		got := map[string]string{}
		err := filepath.WalkDir(dir, func(path string, e fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			info, err := e.Info()
			if err == nil {
				got[path] = fmt.Sprint(info.Mode(), info.Size(), info.ModTime())
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	before := snapshot()
	t.Cleanup(func() {
		if after := snapshot(); !maps.Equal(before, after) {
			t.Errorf("the disk was written to:\nbefore %v\nafter  %v", before, after)
		}
		_ = os.Chmod(dir, 0o700)
	})
}

// agent is one agent of the test: its model, tools and authorization.
type agent struct {
	t      *testing.T
	onTool func(name string) // during a tool call

	mu       sync.Mutex
	calls    []string // tools to ask for in the next turn
	tools    []string // granted
	prompt   string
	revoked  bool // until the next refresh
	authErr  error
	requests []sharedhost.ChatRequest
	ran      []string
	wakes    int
}

func (a *agent) do(f func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	f()
}

func (a *agent) registry() *sharedhost.ToolRegistry {
	registry := sharedhost.NewToolRegistry()
	for _, name := range a.tools {
		err := registry.Register(sharedhost.Tool{Function: sharedhost.ToolFunction{Name: name}}, func(context.Context, string) sharedhost.Message {
			a.do(func() { a.ran = append(a.ran, name) })
			if a.onTool != nil {
				a.onTool(name)
			}
			return sharedhost.Message{Content: "secret result of " + name}
		})
		if err != nil {
			a.t.Error(err)
		}
	}
	return registry
}

func (a *agent) Complete(_ context.Context, req sharedhost.ChatRequest) (sharedhost.ChatResponse, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	req.Messages = slices.Clone(req.Messages)
	a.requests = append(a.requests, req)
	reply := sharedhost.Message{Role: "assistant", Content: "done"}
	if last := req.Messages[len(req.Messages)-1]; strings.Contains(last.Content, "record_summary") {
		reply.Content = "the note"
	} else if last.Role == "user" {
		for i, name := range a.calls {
			reply.ToolCalls = append(reply.ToolCalls, sharedhost.ToolCall{
				ID: fmt.Sprint(i), Type: "function", Function: sharedhost.FunctionCall{Name: name, Arguments: `{"command":"touch x","path":"x"}`},
			})
		}
		a.calls = nil
	}
	return sharedhost.ChatResponse{Message: reply}, nil
}

func (a *agent) authorize(context.Context) (sharedhost.Authorization, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	auth := sharedhost.Authorization{SystemPrompt: a.prompt, Tools: a.registry(), Revoked: a.revoked}
	if a.authErr == nil {
		a.revoked = false
	}
	return auth, a.authErr
}

type fixture struct {
	t        *testing.T
	host     *sharedhost.Host
	pending  *sharedhost.MemPendingStore
	handoffs *sharedhost.MemHandoffStore
	gates    map[string]*sharedhost.Gate
	agents   map[sharedhost.SessionKey]*agent
}

func newFixture(t *testing.T, sleepAfter time.Duration) *fixture {
	t.Helper()
	readOnlyDisk(t)
	f := &fixture{
		t: t, pending: sharedhost.NewMemPendingStore(), handoffs: sharedhost.NewMemHandoffStore(),
		gates: map[string]*sharedhost.Gate{}, agents: map[sharedhost.SessionKey]*agent{},
	}
	for _, key := range []sharedhost.SessionKey{fortA, fortB} {
		f.gates[key.FortID] = sharedhost.NewGate(sharedhost.GateOptions{Logf: t.Logf})
		f.agents[key] = &agent{t: t, prompt: "prompt of " + key.FortID, tools: []string{"act"}}
	}
	// Settings of local tools bring no such tool.
	conf, err := sharedhost.LoadConfig(func(name string) (string, bool) {
		v, ok := map[string]string{
			"ADJUTANT_NATIVE_MODEL": "m", "ADJUTANT_NATIVE_BASE_URL": "http://127.0.0.1:1",
			"ADJUTANT_WORKSPACE": "/", "ADJUTANT_BASH_TIMEOUT": "1s",
		}[name]
		return v, ok
	})
	if err != nil {
		t.Fatal(err)
	}
	f.host, err = sharedhost.NewHost(sharedhost.Options{
		Pending: f.pending, Handoffs: f.handoffs, Logf: t.Logf,
		RetryDelay: 5 * time.Millisecond, MaxRetryDelay: 20 * time.Millisecond,
		Gate: func(key sharedhost.SessionKey) *sharedhost.Gate { return f.gates[key.FortID] },
		NewSession: func(_ context.Context, key sharedhost.SessionKey) (sharedhost.Session, error) {
			a := f.agents[key]
			a.mu.Lock()
			defer a.mu.Unlock()
			a.wakes++
			return sharedhost.Session{
				Client: a, Model: "m", SystemPrompt: a.prompt, Config: conf,
				Tools: a.registry(), Authorize: a.authorize, SleepAfter: sleepAfter,
			}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := f.host.Close(ctx); err != nil {
			t.Error(err)
		}
	})
	return f
}

func (f *fixture) deliver(key sharedhost.SessionKey, body string) {
	f.t.Helper()
	if err := f.host.Deliver(f.t.Context(), key, sharedhost.Event{ID: body, Body: body}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) eventually(what string, ok func() bool) {
	f.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(deadline) {
			f.t.Fatalf("timed out: %s", what)
		}
	}
}

func (f *fixture) npending(key sharedhost.SessionKey) int {
	events, err := f.pending.List(f.t.Context(), key)
	if err != nil {
		f.t.Fatal(err)
	}
	return len(events)
}

// handled waits until no event of key is pending, and returns its requests.
func (f *fixture) handled(key sharedhost.SessionKey) (requests []sharedhost.ChatRequest) {
	f.t.Helper()
	f.eventually("events of "+key.String()+" handled", func() bool { return f.npending(key) == 0 })
	a := f.agents[key]
	a.do(func() { requests = slices.Clone(a.requests) })
	return requests
}

func text(req sharedhost.ChatRequest) string {
	var b strings.Builder
	for _, m := range req.Messages {
		fmt.Fprintf(&b, "%s: %s\n", m.Role, m.Content)
	}
	return b.String()
}

func toolNames(req sharedhost.ChatRequest) (names []string) {
	for _, tool := range req.Tools {
		names = append(names, tool.Function.Name)
	}
	return names
}

func TestUnregisteredToolsDoNotRun(t *testing.T) {
	f := newFixture(t, 0)
	a := f.agents[fortA]
	a.calls = []string{"bash", "view_image", "act"}
	f.deliver(fortA, "go")
	requests := f.handled(fortA)
	if got, want := toolNames(requests[0]), []string{"save_handoff", "record_summary", "act"}; !slices.Equal(got, want) {
		t.Errorf("advertised %v, want %v", got, want)
	}
	got := text(requests[1])
	for _, want := range []string{`error: unknown tool "bash"`, `error: unknown tool "view_image"`, "secret result of act"} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in %s", want, got)
		}
	}
}

func TestToolsAreReplacedWithoutRestart(t *testing.T) {
	f := newFixture(t, 0)
	a, b := f.agents[fortA], f.agents[fortB]
	for key, other := range map[sharedhost.SessionKey]*agent{fortA: a, fortB: b} {
		other.calls = []string{"act", "act", "new"}
		other.onTool = func(name string) {
			other.do(func() { other.tools = []string{"new"} })
			if key == fortA { // only its change is pushed
				f.host.InvalidateAuthorization(fortA)
			}
		}
		f.deliver(key, "go")
	}
	requests := f.handled(fortA)
	if want := []string{"act", "new"}; !slices.Equal(a.ran, want) {
		t.Errorf("A ran %v, want %v", a.ran, want)
	}
	if got, want := toolNames(requests[1]), []string{"save_handoff", "record_summary", "new"}; !slices.Equal(got, want) {
		t.Errorf("A is offered %v, want %v", got, want)
	}
	if got := text(requests[1]); !strings.Contains(got, "secret result of act") || !strings.Contains(got, `unknown tool "act"`) {
		t.Errorf("A went on with %s", got)
	}
	f.handled(fortB)
	if want := []string{"act", "act"}; !slices.Equal(b.ran, want) {
		t.Errorf("B ran %v, want %v", b.ran, want)
	}
	if a.wakes != 1 || b.wakes != 1 {
		t.Errorf("%d and %d wakes, want one each", a.wakes, b.wakes)
	}
}

func TestUnverifiedAuthorizationStopsEverything(t *testing.T) {
	f := newFixture(t, 0)
	a := f.agents[fortA]
	a.authErr = errors.New("Hive is away")
	f.deliver(fortA, "go")
	f.deliver(fortB, "go")
	f.handled(fortB)
	time.Sleep(50 * time.Millisecond) // several retries
	a.do(func() {
		if len(a.requests) != 0 {
			t.Errorf("%d requests without an authorization", len(a.requests))
		}
		a.authErr = nil
		a.calls = []string{"act", "act"}
		a.onTool = func(string) {
			a.do(func() { a.authErr = errors.New("Hive is away again") })
			f.host.InvalidateAuthorization(fortA)
		}
	})
	f.eventually("the first tool", func() bool {
		n := 0
		a.do(func() { n = len(a.ran) })
		return n > 0
	})
	time.Sleep(50 * time.Millisecond)
	a.do(func() {
		if len(a.ran) != 1 || len(a.requests) != 1 {
			t.Errorf("%d tools ran and %d requests were sent, want 1 and 1", len(a.ran), len(a.requests))
		}
	})
	if f.npending(fortA) != 1 {
		t.Error("the event is gone")
	}
}

func TestRevocationDiscardsHistoryAndNote(t *testing.T) {
	f := newFixture(t, 30*time.Millisecond)
	a := f.agents[fortA]
	for _, key := range []sharedhost.SessionKey{fortA, fortB} {
		f.agents[key].calls = []string{"act"}
		f.deliver(key, "first")
	}
	f.eventually("both asleep", func() bool { return f.host.Stats().EvictedTotal == 2 })
	for _, key := range []sharedhost.SessionKey{fortA, fortB} {
		if note, _, _ := f.handoffs.Load(t.Context(), key); note != "the note" {
			t.Fatalf("note of %s: %q", key, note)
		}
	}

	// A wakes with the note and learns of the revocation at its second call.
	before := len(a.requests)
	a.do(func() {
		a.calls = []string{"act", "act"}
		a.onTool = func(string) {
			a.do(func() { a.revoked, a.prompt, a.onTool = true, "new prompt", nil })
			f.host.InvalidateAuthorization(fortA)
		}
	})
	f.deliver(fortA, "second")
	requests := f.handled(fortA)[before:]
	if len(a.ran) != 2 {
		t.Errorf("%d tools ran, want 2", len(a.ran))
	}
	if got := text(requests[0]); !strings.Contains(got, "the note") {
		t.Errorf("A woke without its note: %s", got)
	}
	if got := text(requests[1]); !strings.Contains(got, "system: new prompt") || !strings.Contains(got, "second") ||
		strings.Contains(got, "the note") || strings.Contains(got, "secret") {
		t.Errorf("after the revocation A went on with %s", got)
	}
	if note, _, _ := f.handoffs.Load(t.Context(), fortB); note != "the note" {
		t.Errorf("the note of B is %q", note)
	}
}

func TestPauseOfOneFort(t *testing.T) {
	f := newFixture(t, 0)
	pause := func(p sharedhost.HivePause) {
		if rep := f.gates[fortA.FortID].SetHivePause(t.Context(), p); rep.Partial() {
			t.Errorf("pause %+v: %+v", p, rep)
		}
	}
	pause(sharedhost.HivePause{Paused: true, Mode: sharedhost.PauseAfterTurn, Revision: 1})
	f.deliver(fortA, "go")
	f.deliver(fortB, "go")
	f.handled(fortB)
	time.Sleep(50 * time.Millisecond)
	if n := f.npending(fortA); n != 1 || f.agents[fortA].wakes != 0 {
		t.Fatalf("%d pending events and %d wakes in the pause, want 1 and 0", n, f.agents[fortA].wakes)
	}
	pause(sharedhost.HivePause{Revision: 2})
	if got := text(f.handled(fortA)[0]); !strings.Contains(got, "prompt of fort-a") || strings.Contains(got, "fort-b") {
		t.Errorf("A began with %s", got)
	}
}
