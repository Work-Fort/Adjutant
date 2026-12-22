// SPDX-License-Identifier: Apache-2.0

package holdrace_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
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

	"github.com/Work-Fort/Adjutant/native/internal/flowclient"
	"github.com/Work-Fort/Adjutant/native/internal/hold"
	"github.com/Work-Fort/Adjutant/native/internal/holdclient"
)

// EnvBrokenLatch makes the harness runner skip the latch (it still reports
// holding and quiesced, as a lying runner would). The suite must fail with it.
const EnvBrokenLatch = "ADJUTANT_HOLD_BROKEN_LATCH"

func brokenLatch() bool { return os.Getenv(EnvBrokenLatch) == "1" }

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
	// attempt returns the attempt of a new incarnation. Workers keep theirs
	// across a runner restart (same spawn and VM); agents get a fresh one.
	attempt func(prev *commonv1.AgentAttempt) *commonv1.AgentAttempt
	vm      string
}

var kinds = []kind{
	{
		name:   "worker",
		target: holdclient.Target{Kind: "worker", ID: "wi_race"},
		attempt: func(prev *commonv1.AgentAttempt) *commonv1.AgentAttempt {
			if prev != nil {
				return prev
			}
			return holdclient.WorkerAttempt("spa_race", "vm_race")
		},
		vm: "vm_race",
	},
	{
		name:   "agent",
		target: holdclient.Target{Kind: "agent", ID: "adjutant-race"},
		attempt: func(*commonv1.AgentAttempt) *commonv1.AgentAttempt {
			return holdclient.AgentAttempt(holdclient.NewIncarnationID())
		},
		vm: "vm_agent",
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
		f.mu.Unlock()
		if h == nil {
			f.wait(r)
			f.write(w, &flowv1.ActiveHoldResponse{Active: proto.Bool(false)})
			return
		}
		f.write(w, &flowv1.ActiveHoldResponse{Active: proto.Bool(true), Hold: h})
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/v1/holds/"):
		id := strings.TrimPrefix(path, "/v1/holds/")
		f.mu.Lock()
		h := f.holds[id]
		f.mu.Unlock()
		if h == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if h.GetState() != "released" {
			f.wait(r)
			f.mu.Lock()
			h = f.holds[id]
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

// serveRaw answers active-hold polls for target with h as given (spoofed or
// misrouted holds), whatever it says.
func (f *fakeFlow) serveRaw(target holdclient.Target, h *flowv1.Hold) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.served[target.String()] = h
	if h.GetState() != "" {
		f.holds[h.GetHoldId()] = h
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
	h := f.holds[id]
	h.State = "released"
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

// runner wires the real Gate, hold client and Reporter as the runner does: a
// hold is latched only when the Reporter accepts it (a new hold or a newer
// generation), holding is reported once admission is closed, then quiesced
// or partial from the latch report.
type runner struct {
	t        *testing.T
	k        kind
	attempt  *commonv1.AgentAttempt
	stateDir string
	gate     *hold.Gate
	client   *holdclient.Client
	rep      *holdclient.Reporter
	handle   func(context.Context, holdclient.Event)
	restored hold.Report
	stop     context.CancelFunc
	done     chan struct{}
}

func startRunner(t *testing.T, f *fakeFlow, k kind, stateDir string, prev *commonv1.AgentAttempt) *runner {
	t.Helper()
	r := &runner{t: t, k: k, attempt: k.attempt(prev), stateDir: stateDir, done: make(chan struct{})}
	logf := func(format string, args ...any) { t.Logf("["+k.name+"] "+format, args...) }
	r.gate = hold.New(hold.Options{
		Deadline: gateDeadline, Logf: logf,
		Store: hold.NewStore(stateDir + "/" + hold.StateFile),
	})
	r.restored = r.gate.Restore()
	c, err := holdclient.New(holdclient.Config{
		Flow:   flowclient.Config{URL: f.srv.URL, Token: flowToken},
		Target: k.target, Attempt: r.attempt, Deliver: r.deliver, Logf: logf,
		MinBackoff: 10 * time.Millisecond, MaxBackoff: 50 * time.Millisecond,
		HTTPClient: f.srv.Client(),
	})
	if err != nil {
		t.Fatalf("hold client: %v", err)
	}
	r.client = c
	r.rep, err = holdclient.NewReporter(holdclient.ReporterConfig{
		Ack: c, Attempt: r.attempt, AckAttempts: 50,
		MinBackoff: 5 * time.Millisecond, MaxBackoff: 20 * time.Millisecond, Logf: logf,
	})
	if err != nil {
		t.Fatalf("reporter: %v", err)
	}
	r.handle = r.gate.Handler(r.attempt, func(in *adjutantv1.RunnerInterrupt, rep hold.Report) {
		if rep.Partial() {
			r.rep.Partial(in.GetHoldId(), in.GetGeneration(), holdclient.ReasonCleanupTimeout,
				len(rep.Failed)+len(rep.Survivors))
			return
		}
		r.rep.Quiesced(in.GetHoldId(), in.GetGeneration())
	})
	c.Resume(r.gate.Held())
	ctx, cancel := context.WithCancel(context.Background())
	r.stop = cancel
	go func() {
		defer close(r.done)
		_ = c.Run(ctx)
	}()
	t.Cleanup(r.shutdown)
	return r
}

// shutdown stops the runner (a restart or the end of the test). The hold
// state stays in the state directory.
func (r *runner) shutdown() {
	r.stop()
	<-r.done
	r.rep.Close()
}

func (r *runner) deliver(ctx context.Context, ev holdclient.Event) {
	switch {
	case ev.Kind == holdclient.KindHold && ev.Interrupt != nil:
		in := ev.Interrupt
		_, latch := r.rep.Interrupt(in)
		if !latch && !r.heldAfterRestart(in) {
			return
		}
		if brokenLatch() {
			// The broken latch: report as if latched, never close admission.
			r.rep.Holding(in.GetHoldId(), in.GetGeneration())
			r.rep.Quiesced(in.GetHoldId(), in.GetGeneration())
			return
		}
		id, gen := in.GetHoldId(), in.GetGeneration()
		remove, _ := r.gate.OnCancel("report holding", func(context.Context) error {
			r.rep.Holding(id, gen)
			return nil
		})
		r.handle(ctx, ev)
		remove()
	case ev.Kind == holdclient.KindRelease && ev.Release != nil:
		r.rep.Release(ev.Release)
		r.handle(ctx, ev)
	}
}

// heldAfterRestart: a hold the gate restored at boot, which a fresh Reporter
// refuses for the old attempt; the gate decides (by hold_id).
func (r *runner) heldAfterRestart(in *adjutantv1.RunnerInterrupt) bool {
	h := r.gate.Held()
	return h != nil && h.GetHoldId() == in.GetHoldId()
}

// turn runs one model turn that a hold cancels, as holdTurn does: refused
// while latched, cancelled by the latch.
func (r *runner) turn(body func(ctx context.Context) error) (<-chan error, error) {
	if err := r.gate.Admit("turn"); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	remove, err := r.gate.OnCancel("turn", func(context.Context) error { cancel(); return nil })
	if err != nil {
		cancel()
		return nil, err
	}
	out := make(chan error, 1)
	go func() {
		defer cancel()
		defer remove()
		out <- body(ctx)
	}()
	return out, nil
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
