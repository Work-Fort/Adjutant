// SPDX-License-Identifier: Apache-2.0

package holdrace_test

import (
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	adjutantv1 "github.com/Work-Fort/Proto/gen/go/workfort/adjutant/v1"
	commonv1 "github.com/Work-Fort/Proto/gen/go/workfort/common/v1"
	flowv1 "github.com/Work-Fort/Proto/gen/go/workfort/flow/v1"
	"github.com/Work-Fort/Proto/wire"
	"google.golang.org/protobuf/proto"

	"github.com/Work-Fort/Adjutant/native/internal/hold"
	"github.com/Work-Fort/Adjutant/native/internal/holdclient"
)

const flowToken = "synthetic-test-token"

// gateDeadline bounds each cancel step of the harness gate.
const gateDeadline = 300 * time.Millisecond

// Flow's view of a hold, from the runner's acks.
const (
	viewPausedUnconfirmed = "paused_unconfirmed"
	viewPaused            = "paused"
	viewReleased          = "released"
)

// kind is one runner kind: a worker or a persistent agent.
type kind struct {
	name   string
	target holdclient.Target
	// env is the kind's own runner environment. Workers keep their attempt
	// across a runner restart (same spawn and VM); agents get a fresh one.
	env map[string]string
	vm  string
}

var kinds = []kind{
	{
		name:   "worker",
		target: holdclient.Target{Kind: "worker", ID: "wi_race"},
		env:    map[string]string{holdclient.EnvSpawnAttemptID: "spa_race", holdclient.EnvVMID: "vm_race"},
		vm:     "vm_race",
	},
	{
		name:   "agent",
		target: holdclient.Target{Kind: "agent", ID: "adjutant-race"},
		vm:     "vm_agent",
	},
}

func eachKind(t *testing.T, fn func(t *testing.T, k kind)) {
	for _, k := range kinds {
		t.Run(k.name, func(t *testing.T) { fn(t, k) })
	}
}

// eventually fails t unless cond holds within 5s.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for: %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// ---- fake Flow ----

// fakeFlow serves the hold endpoints of #adjutant#1486 with the generated
// workfort.flow.v1 and workfort.adjutant.v1 types.
type fakeFlow struct {
	t   *testing.T
	srv *httptest.Server

	mu      sync.Mutex
	holds   map[string]*flowv1.Hold
	active  map[string]string // target -> hold id
	served  map[string]*flowv1.Hold
	acks    []*adjutantv1.RunnerControlStatus
	changed chan struct{}
	next    int
	// redirect, when set, answers hold polls with a redirect there.
	redirect string

	down       atomic.Bool // every request fails with 503
	acksDown   atomic.Bool // runner-status posts fail with 503
	failed     atomic.Int64
	unauthed   atomic.Int64
	holdPolls  atomic.Int64
	otherCalls atomic.Int64
}

func newFakeFlow(t *testing.T) *fakeFlow {
	f := &fakeFlow{
		t: t, holds: map[string]*flowv1.Hold{}, active: map[string]string{},
		served: map[string]*flowv1.Hold{}, changed: make(chan struct{}),
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeFlow) notifyLocked() {
	close(f.changed)
	f.changed = make(chan struct{})
}

// wait waits a little for a change, so long-polls do not spin.
func (f *fakeFlow) wait(r *http.Request) {
	f.mu.Lock()
	ch := f.changed
	f.mu.Unlock()
	select {
	case <-ch:
	case <-r.Context().Done():
	case <-time.After(50 * time.Millisecond):
	}
}

func (f *fakeFlow) write(w http.ResponseWriter, m proto.Message) {
	b, err := wire.Marshal(m)
	if err != nil {
		f.t.Errorf("fake flow: marshal: %v", err)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(b)
}

// unreachable fails a long-poll that was already waiting when Flow went
// down: an outage drops requests in flight too.
func (f *fakeFlow) unreachable(w http.ResponseWriter) bool {
	if !f.down.Load() {
		return false
	}
	f.failed.Add(1)
	w.WriteHeader(http.StatusServiceUnavailable)
	return true
}

func (f *fakeFlow) serve(w http.ResponseWriter, r *http.Request) {
	if f.down.Load() {
		f.failed.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+flowToken {
		f.unauthed.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	path := r.URL.Path
	switch {
	case r.Method == http.MethodGet && path == "/v1/holds":
		f.holdPolls.Add(1)
		f.mu.Lock()
		redirect := f.redirect
		f.mu.Unlock()
		if redirect != "" {
			http.Redirect(w, r, redirect, http.StatusFound)
			return
		}
		target := r.URL.Query().Get("target")
		f.mu.Lock()
		h := f.served[target]
		if h == nil {
			if id := f.active[target]; id != "" {
				h = f.holds[id]
			}
		}
		h = cloneHold(h)
		f.mu.Unlock()
		if h == nil {
			f.wait(r)
			if f.unreachable(w) {
				return
			}
			f.write(w, &flowv1.ActiveHoldResponse{Active: proto.Bool(false)})
			return
		}
		f.write(w, &flowv1.ActiveHoldResponse{Active: proto.Bool(true), Hold: h})
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/v1/holds/"):
		id := strings.TrimPrefix(path, "/v1/holds/")
		f.mu.Lock()
		h := cloneHold(f.holds[id])
		f.mu.Unlock()
		if h == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if h.GetState() != "released" {
			f.wait(r)
			if f.unreachable(w) {
				return
			}
			f.mu.Lock()
			h = cloneHold(f.holds[id])
			f.mu.Unlock()
		}
		f.write(w, h)
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/runner-status"):
		if f.acksDown.Load() {
			f.failed.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		b, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		var st adjutantv1.RunnerControlStatus
		if err := wire.Unmarshal(b, &st); err != nil {
			f.t.Errorf("fake flow: ack is not a RunnerControlStatus: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.acks = append(f.acks, &st)
		f.notifyLocked()
		f.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	default:
		f.otherCalls.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}
}

// open opens a hold on target for attempt.
func (f *fakeFlow) open(target holdclient.Target, attempt *commonv1.AgentAttempt, reason string) *flowv1.Hold {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.next++
	h := &flowv1.Hold{
		HoldId: fmt.Sprintf("hld_race_%d", f.next), Generation: 1, State: "active",
		Target:  &flowv1.HoldTarget{Kind: target.Kind, Id: target.ID},
		Reason:  reason,
		Attempt: proto.Clone(attempt).(*commonv1.AgentAttempt),
	}
	f.holds[h.HoldId] = h
	f.active[target.String()] = h.HoldId
	f.notifyLocked()
	return proto.Clone(h).(*flowv1.Hold)
}

// cloneHold copies h; nil stays nil. Handlers copy what they take from the
// maps under the lock, and writers store fresh copies.
func cloneHold(h *flowv1.Hold) *flowv1.Hold {
	if h == nil {
		return nil
	}
	return proto.Clone(h).(*flowv1.Hold)
}

// serveRaw answers active-hold polls for target with h as given (spoofed or
// misrouted holds), whatever it says.
func (f *fakeFlow) serveRaw(target holdclient.Target, h *flowv1.Hold) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.served[target.String()] = cloneHold(h)
	if h.GetState() != "" {
		f.holds[h.GetHoldId()] = cloneHold(h)
	}
	f.notifyLocked()
}

// setHold replaces a hold's record (for reordered or stale releases).
func (f *fakeFlow) setHold(h *flowv1.Hold) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.holds[h.GetHoldId()] = proto.Clone(h).(*flowv1.Hold)
	f.notifyLocked()
}

// release releases hold id at its current generation.
func (f *fakeFlow) release(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	// A fresh record: a stored hold is never changed, so a handler that took
	// it under the lock can marshal it without one.
	h := cloneHold(f.holds[id])
	h.State = "released"
	f.holds[id] = h
	for t, a := range f.active {
		if a == id {
			delete(f.active, t)
		}
	}
	f.notifyLocked()
}

func (f *fakeFlow) acksFor(id string) []*adjutantv1.RunnerControlStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*adjutantv1.RunnerControlStatus
	for _, a := range f.acks {
		if a.GetHoldId() == id {
			out = append(out, a)
		}
	}
	return out
}

func (f *fakeFlow) allAcks() []*adjutantv1.RunnerControlStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*adjutantv1.RunnerControlStatus(nil), f.acks...)
}

// view is what Flow shows for hold id: paused only once the runner confirmed
// quiesced for the current generation, released once it acked the release.
func (f *fakeFlow) view(id string) string {
	f.mu.Lock()
	gen := f.holds[id].GetGeneration()
	f.mu.Unlock()
	v := viewPausedUnconfirmed
	for _, a := range f.acksFor(id) {
		if a.GetGeneration() != gen {
			continue
		}
		switch a.GetStatus() {
		case holdclient.StatusQuiesced:
			v = viewPaused
		case holdclient.StatusReleased:
			return viewReleased
		}
	}
	return v
}

func (f *fakeFlow) hasAck(id, status string) bool {
	for _, a := range f.acksFor(id) {
		if a.GetStatus() == status {
			return true
		}
	}
	return false
}

// ---- fake Nexus ----

// fakeNexus models the VM level: its pause is Nexus's own and never depends
// on Flow or the runner. ops records remote operations runners sent.
type fakeNexus struct {
	mu     sync.Mutex
	paused map[string]bool
	ops    []string
}

func newFakeNexus() *fakeNexus { return &fakeNexus{paused: map[string]bool{}} }

func (n *fakeNexus) pause(vm string)  { n.mu.Lock(); n.paused[vm] = true; n.mu.Unlock() }
func (n *fakeNexus) resume(vm string) { n.mu.Lock(); delete(n.paused, vm); n.mu.Unlock() }
func (n *fakeNexus) isPaused(vm string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.paused[vm]
}
func (n *fakeNexus) send(op string) { n.mu.Lock(); n.ops = append(n.ops, op); n.mu.Unlock() }
func (n *fakeNexus) sent() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]string(nil), n.ops...)
}

// ---- runner harness ----

// runner is one runner process: the real Gate restored from its state
// directory and the production hold.Start wiring (hold client, Reporter,
// delivery), configured from a fake environment pointing at the fake Flow.
// Nothing here rebuilds that wiring.
type runner struct {
	t        *testing.T
	k        kind
	attempt  *commonv1.AgentAttempt
	stateDir string
	gate     *hold.Gate
	fol      *hold.Follower
	rep      *holdclient.Reporter
	restored hold.Report
	stop     context.CancelFunc
}

func startRunner(t *testing.T, f *fakeFlow, k kind, stateDir string) *runner {
	t.Helper()
	r := &runner{t: t, k: k, stateDir: stateDir}
	logf := func(format string, args ...any) { t.Logf("["+k.name+"] "+format, args...) }
	r.gate = hold.New(hold.Options{
		Deadline: gateDeadline, Logf: logf,
		Store: hold.NewStore(stateDir + "/" + hold.StateFile),
	})
	r.restored = r.gate.Restore()
	env := map[string]string{
		"FLOW_URL":           f.srv.URL,
		"FLOW_TOKEN":         flowToken,
		holdclient.EnvTarget: k.target.String(),
	}
	maps.Copy(env, k.env)
	ctx, cancel := context.WithCancel(context.Background())
	r.stop = cancel
	r.fol = hold.Start(ctx, r.gate, hold.FollowOptions{
		Getenv: func(key string) string { return env[key] }, Logf: logf,
		MinBackoff: 5 * time.Millisecond, MaxBackoff: 50 * time.Millisecond, AckAttempts: 50,
	})
	if r.fol == nil {
		cancel()
		t.Fatal("holds are off for the fake environment")
	}
	r.attempt, r.rep = r.fol.Attempt(), r.fol.Reporter()
	t.Cleanup(r.shutdown)
	return r
}

// shutdown stops the runner (a restart or the end of the test). The hold
// state stays in the state directory.
func (r *runner) shutdown() {
	r.stop()
	r.fol.Wait()
}

// deliver hands one control to the runner's production delivery.
func (r *runner) deliver(ctx context.Context, ev holdclient.Event) { r.fol.Deliver(ctx, ev) }

// turn starts one model turn through the Gate's turn helper the runners use:
// refused at once while latched, cancelled by the latch.
func (r *runner) turn(body func(ctx context.Context) error) (<-chan error, error) {
	started := make(chan struct{})
	out := make(chan error, 1)
	go func() {
		out <- r.gate.TryTurn(context.Background(), "turn", func(ctx context.Context) error {
			close(started)
			return body(ctx)
		})
	}()
	select {
	case <-started:
		return out, nil
	case err := <-out:
		select {
		case <-started: // it ran and already ended
			done := make(chan error, 1)
			done <- err
			return done, nil
		default:
			return nil, err
		}
	}
}

// waitLatched waits for admission to close on the runner.
func (r *runner) waitLatched(t *testing.T) {
	t.Helper()
	eventually(t, r.k.name+" runner latched", r.gate.Closed)
}

func storeHolds(stateDir string) bool {
	st, err := hold.NewStore(stateDir + "/" + hold.StateFile).Load()
	return err == nil && st != nil
}
