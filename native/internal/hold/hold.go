// SPDX-License-Identifier: Apache-2.0

// Package hold latches the runner shut and cancels its work when Flow opens a
// hold on the runner's own attempt (part 2 of the runner interrupt).
//
// On a hold the Gate first closes admission, at once and before anything is
// cancelled: the inbox, cron, retries, profile reloads, warmup, background
// starts, tool launches, worker hand-in and requeue all ask the Gate and are
// refused from then on. This does not depend on the watch, a drain, busy
// inference, a grace period or the model.
//
// Then it cancels: every registered canceller (the ACP prompt and session, the
// native stream, the turn) runs at once with a bounded deadline, and every
// tracked process group is stopped and killed together with its descendants,
// also those that moved to a group or session of their own. The control loop
// and health are never touched, and nothing waits for a model summary.
package hold

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	adjutantv1 "github.com/Work-Fort/Proto/gen/go/workfort/adjutant/v1"
	commonv1 "github.com/Work-Fort/Proto/gen/go/workfort/common/v1"
	flowv1 "github.com/Work-Fort/Proto/gen/go/workfort/flow/v1"
	"google.golang.org/protobuf/proto"

	"github.com/Work-Fort/Adjutant/native/internal/holdclient"
)

// DefaultDeadline bounds each cancellation step.
const DefaultDeadline = 5 * time.Second

// ErrLatched is returned for anything asked of a latched Gate.
var ErrLatched = errors.New("hold: admission is closed by a Flow hold")

// Canceller stops one piece of in-flight work. It must return by ctx's deadline.
type Canceller func(ctx context.Context) error

// Gate is the runner's admission latch. The zero value is not usable: use New.
type Gate struct {
	mu        sync.Mutex
	closed    bool
	interrupt *adjutantv1.RunnerInterrupt
	latched   chan struct{}
	released  chan struct{} // closed when a matching release reopens the gate
	unknown   bool          // latched by a corrupt state file: no hold known yet
	store     *Store
	procs     map[int]string // tracked root pid -> name
	cancels   map[uint64]named
	next      uint64

	deadline time.Duration
	logf     func(string, ...any)
}

type named struct {
	name string
	fn   Canceller
}

// Options set up a Gate.
type Options struct {
	// Deadline bounds each canceller and the process kill. DefaultDeadline if 0.
	Deadline time.Duration
	Logf     func(string, ...any)
	// Store keeps the hold across restarts. nil keeps it in memory only.
	Store *Store
}

// New returns an open Gate.
func New(opts Options) *Gate {
	if opts.Deadline <= 0 {
		opts.Deadline = DefaultDeadline
	}
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}
	return &Gate{
		latched:  make(chan struct{}),
		released: make(chan struct{}),
		store:    opts.Store,
		procs:    map[int]string{},
		cancels:  map[uint64]named{},
		deadline: opts.Deadline,
		logf:     opts.Logf,
	}
}

// Admit returns ErrLatched once the gate is latched. what names the work for
// the log.
func (g *Gate) Admit(what string) error {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		g.logf("hold: refused %s: admission is closed", what)
		return ErrLatched
	}
	return nil
}

// Closed reports whether the gate is latched.
func (g *Gate) Closed() bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.closed
}

// Latched is closed once the gate latches. A nil Gate never latches.
func (g *Gate) Latched() <-chan struct{} {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.latched
}

// Interrupt is the hold that latched the gate, or nil.
func (g *Gate) Interrupt() *adjutantv1.RunnerInterrupt {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.interrupt == nil {
		return nil
	}
	return proto.Clone(g.interrupt).(*adjutantv1.RunnerInterrupt)
}

// Start starts cmd in a process group of its own and tracks it until done is
// called (after Wait). It refuses, without starting, once the gate is latched;
// the check and the start are atomic with the latch.
func (g *Gate) Start(cmd *exec.Cmd, name string) (done func(), err error) {
	if g == nil {
		return func() {}, cmd.Start()
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	if !cmd.SysProcAttr.Setsid {
		cmd.SysProcAttr.Setpgid = true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		g.logf("hold: refused to start %s: admission is closed", name)
		return func() {}, ErrLatched
	}
	if err := cmd.Start(); err != nil {
		return func() {}, err
	}
	return g.trackLocked(cmd.Process.Pid, name), nil
}

// Track tracks a process the runner already started (in a group of its own)
// until done is called. Once latched it kills the process at once and returns
// ErrLatched.
func (g *Gate) Track(pid int, name string) (done func(), err error) {
	if g == nil || pid <= 0 {
		return func() {}, nil
	}
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		killTrees(context.Background(), []int{pid}, g.deadline)
		return func() {}, ErrLatched
	}
	defer g.mu.Unlock()
	return g.trackLocked(pid, name), nil
}

func (g *Gate) trackLocked(pid int, name string) func() {
	g.procs[pid] = name
	var once sync.Once
	return func() {
		once.Do(func() {
			g.mu.Lock()
			delete(g.procs, pid)
			g.mu.Unlock()
		})
	}
}

// OnCancel registers fn to run when the gate latches, until remove is called.
// Registered on a latched gate, fn runs at once (in the background) and
// ErrLatched is returned.
func (g *Gate) OnCancel(name string, fn Canceller) (remove func(), err error) {
	if g == nil {
		return func() {}, nil
	}
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		go g.runCanceller(context.Background(), named{name, fn})
		return func() {}, ErrLatched
	}
	defer g.mu.Unlock()
	g.next++
	id := g.next
	g.cancels[id] = named{name, fn}
	return func() {
		g.mu.Lock()
		delete(g.cancels, id)
		g.mu.Unlock()
	}, nil
}

// Report is what one Latch did.
type Report struct {
	// Latched is false when the gate was already latched (nothing was redone).
	Latched bool
	// Failed names cancellers that failed or missed their deadline.
	Failed []string
	// Survivors are pids still alive after the kill deadline.
	Survivors []int
	// Restored is set when Restore latched the gate from the stored hold.
	Restored bool
	// Reason is the partial reason, if any (ReasonCorruptState).
	Reason string
}

// Partial reports whether some cleanup did not finish.
func (r Report) Partial() bool { return len(r.Failed) > 0 || len(r.Survivors) > 0 }

// Latch closes admission at once, then runs every canceller together, each
// within the deadline, and then kills the tracked process trees within the
// deadline: at most twice the deadline in all. A second Latch does nothing.
func (g *Gate) Latch(ctx context.Context, in *adjutantv1.RunnerInterrupt) Report {
	g.mu.Lock()
	if g.closed {
		g.adoptLocked(in)
		g.mu.Unlock()
		return Report{}
	}
	// Stored first, before anything acts on the hold: a restart from here on
	// latches again at boot.
	var stateErr error
	if in != nil {
		stateErr = g.store.Save(in)
	}
	g.closed = true
	g.released = make(chan struct{})
	if in != nil {
		g.interrupt = proto.Clone(in).(*adjutantv1.RunnerInterrupt)
	}
	close(g.latched)
	cancels := make([]named, 0, len(g.cancels))
	for _, c := range g.cancels {
		cancels = append(cancels, c)
	}
	g.cancels = map[uint64]named{}
	pids := make([]int, 0, len(g.procs))
	for pid := range g.procs {
		pids = append(pids, pid)
	}
	g.mu.Unlock()
	g.logf("hold: admission closed (hold %s generation %d); cancelling %d task(s) and %d process group(s)",
		in.GetHoldId(), in.GetGeneration(), len(cancels), len(pids))

	// Note the trees now: closing an agent orphans tools that left its
	// process group, and an orphan is no longer a descendant.
	pids = descendants(pids)

	rep := Report{Latched: true}
	if stateErr != nil {
		g.logf("hold: could not store hold %s: %v", in.GetHoldId(), stateErr)
		rep.Failed = append(rep.Failed, "hold state")
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, c := range cancels {
		wg.Go(func() {
			if err := g.runCanceller(ctx, c); err != nil {
				mu.Lock()
				rep.Failed = append(rep.Failed, c.name)
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	// Then what is left of the tools: process groups and descendants.
	rep.Survivors = killTrees(ctx, pids, g.deadline)
	if rep.Partial() {
		g.logf("hold: cleanup partial: %d canceller(s) failed, %d process(es) left", len(rep.Failed), len(rep.Survivors))
	}
	return rep
}

func (g *Gate) runCanceller(ctx context.Context, c named) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), g.deadline)
	defer cancel()
	errc := make(chan error, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				errc <- errors.New("panic")
			}
		}()
		errc <- c.fn(ctx)
	}()
	select {
	case err := <-errc:
		if err != nil {
			g.logf("hold: cancelling %s: %v", c.name, err)
		}
		return err
	case <-ctx.Done():
		g.logf("hold: cancelling %s: missed the %s deadline", c.name, g.deadline)
		return ctx.Err()
	}
}

// Handler returns the hold client's delivery callback. A hold whose attempt
// is own latches the gate, and so does one that the gate already holds by its
// hold_id (stored before a restart, for the old incarnation) or that names the
// hold of a corrupt state file; holds for other attempts are logged and left
// alone. A release reopens the gate only when its hold_id and generation
// match (Release). onLatch, if set, receives the report.
func (g *Gate) Handler(own *commonv1.AgentAttempt, onLatch func(*adjutantv1.RunnerInterrupt, Report)) func(context.Context, holdclient.Event) {
	return func(ctx context.Context, ev holdclient.Event) {
		switch {
		case ev.Kind == holdclient.KindRelease && ev.Release != nil:
			g.Release(ev.Release)
			return
		case ev.Kind != holdclient.KindHold || ev.Interrupt == nil:
			return
		}
		if !proto.Equal(ev.Interrupt.GetAttempt(), own) && !g.holding(ev.Interrupt.GetHoldId()) {
			g.logf("hold: ignored hold %s: not for this attempt", ev.Interrupt.GetHoldId())
			return
		}
		rep := g.Latch(ctx, ev.Interrupt)
		if rep.Latched && onLatch != nil {
			onLatch(ev.Interrupt, rep)
		}
	}
}

// killTrees stops and kills each root's process group and every descendant
// (with their groups) until none is left or the deadline passes. It returns
// the pids still alive.
func killTrees(ctx context.Context, roots []int, deadline time.Duration) []int {
	if len(roots) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), deadline)
	defer cancel()
	known := map[int]bool{}
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		// Grow the set with descendants: a stopped process cannot fork any more.
		for _, pid := range descendants(roots) {
			known[pid] = true
		}
		roots = roots[:0]
		for pid := range known {
			roots = append(roots, pid)
		}
		alive := []int{}
		for pid := range known {
			if !isAlive(pid) {
				continue
			}
			alive = append(alive, pid)
			_ = syscall.Kill(pid, syscall.SIGSTOP)
		}
		for _, pid := range alive {
			if pg, err := syscall.Getpgid(pid); err == nil && pg > 1 && pg != selfPgid() {
				_ = syscall.Kill(-pg, syscall.SIGKILL)
			}
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
		if len(alive) == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			var left []int
			for _, pid := range alive {
				if isAlive(pid) {
					left = append(left, pid)
				}
			}
			return left
		case <-tick.C:
		}
	}
}

func selfPgid() int { return syscall.Getpgrp() }

// descendants returns roots with every live descendant and every member of
// their process groups, never the runner itself or its group.
func descendants(roots []int) []int {
	self, selfPg := os.Getpid(), selfPgid()
	known := map[int]bool{}
	for _, r := range roots {
		if r > 0 && r != self {
			known[r] = true
		}
	}
	if len(known) == 0 {
		return nil
	}
	procs := scanProcs()
	for changed := true; changed; {
		changed = false
		for _, p := range procs {
			if !known[p.pid] && p.pid != self && (known[p.ppid] || (p.pgid > 1 && p.pgid != selfPg && known[p.pgid])) {
				known[p.pid] = true
				changed = true
			}
		}
	}
	out := make([]int, 0, len(known))
	for pid := range known {
		out = append(out, pid)
	}
	return out
}

type procInfo struct{ pid, ppid, pgid int }

func scanProcs() []procInfo {
	entries, _ := os.ReadDir("/proc")
	out := make([]procInfo, 0, len(entries))
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		state, ppid, pgid, ok := readStat(pid)
		if !ok || state == "Z" || state == "X" {
			continue
		}
		out = append(out, procInfo{pid, ppid, pgid})
	}
	return out
}

func readStat(pid int) (state string, ppid, pgid int, ok bool) {
	b, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return "", 0, 0, false
	}
	s := string(b)
	i := strings.LastIndexByte(s, ')')
	if i < 0 {
		return "", 0, 0, false
	}
	f := strings.Fields(s[i+1:])
	if len(f) < 4 {
		return "", 0, 0, false
	}
	ppid, _ = strconv.Atoi(f[1])
	pgid, _ = strconv.Atoi(f[2])
	return f[0], ppid, pgid, true
}

// isAlive reports whether pid exists and is not a zombie.
func isAlive(pid int) bool {
	state, _, _, ok := readStat(pid)
	return ok && state != "Z" && state != "X"
}

// Follow starts the Flow hold client from the environment (holdclient.FromEnv)
// and latches g on a hold of the runner's own attempt, until ctx ends. It
// returns false, after the client logged why, when holds are off.
func Follow(ctx context.Context, g *Gate, getenv func(string) string, logf func(string, ...any), onLatch func(*adjutantv1.RunnerInterrupt, Report)) bool {
	var handle func(context.Context, holdclient.Event)
	c := holdclient.FromEnv(getenv, func(ctx context.Context, ev holdclient.Event) { handle(ctx, ev) }, logf)
	if c == nil {
		return false
	}
	handle = g.Handler(c.Attempt(), onLatch)
	// A hold stored before a restart: follow its release straight away.
	c.Resume(g.Held())
	go func() { _ = c.Run(ctx) }()
	return true
}

// Refusal is the hand-in refusal of a latched gate, "" while open.
func (g *Gate) Refusal() string {
	if !g.Closed() {
		return ""
	}
	return "a Flow hold closed admission on this runner; wait for Flow to release or stop it"
}

// adoptLocked takes in as the hold of an already latched gate when it differs
// from the one known (a corrupt state file, or a new generation), and stores
// it, so that its release reopens the gate.
func (g *Gate) adoptLocked(in *adjutantv1.RunnerInterrupt) {
	if in == nil || in.GetHoldId() == "" {
		return
	}
	cur := g.interrupt
	if !g.unknown && cur != nil && cur.GetHoldId() == in.GetHoldId() && cur.GetGeneration() >= in.GetGeneration() {
		return
	}
	if err := g.store.Save(in); err != nil {
		g.logf("hold: could not store hold %s: %v", in.GetHoldId(), err)
	}
	g.interrupt = proto.Clone(in).(*adjutantv1.RunnerInterrupt)
	g.unknown = false
	g.logf("hold: latched gate now held by hold %s generation %d", in.GetHoldId(), in.GetGeneration())
}

// Restore latches the gate at boot, before anything is admitted, when the
// store holds a hold, whatever attempt it was for: a restart (a new
// incarnation) does not end a hold. A state file that cannot be read latches
// as held too, with the report partial; the next hold Flow delivers becomes
// its hold. Without a stored hold the gate stays open.
func (g *Gate) Restore() Report {
	st, err := g.store.Load()
	if st == nil && err == nil {
		return Report{}
	}
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return Report{}
	}
	g.closed = true
	g.released = make(chan struct{})
	rep := Report{Latched: true, Restored: true}
	if err != nil {
		g.unknown = true
		rep.Failed = []string{"hold state"}
		rep.Reason = ReasonCorruptState
		g.logf("hold: %s: %v; holding until Flow names the hold and releases it", g.store.Path(), err)
	} else {
		g.interrupt = &adjutantv1.RunnerInterrupt{
			HoldId: st.GetHoldId(), Generation: st.GetGeneration(), Attempt: st.GetAttempt(),
		}
		g.logf("hold: stored hold %s generation %d latched at boot", st.GetHoldId(), st.GetGeneration())
	}
	close(g.latched)
	g.mu.Unlock()
	return rep
}

// Release reopens a latched gate for a release whose hold_id and generation
// match the hold, whatever its attempt (a restarted runner is a new
// incarnation). Anything else is ignored. It clears the stored hold. The
// interrupted turn is never resumed: waiters get ErrReleased and the next
// start is fresh.
func (g *Gate) Release(rel *adjutantv1.RunnerRelease) bool {
	if g == nil || rel == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	cur := g.interrupt
	switch {
	case !g.closed:
		return false
	case g.unknown || cur == nil:
		g.logf("hold: ignored release of %s generation %d: the hold is not known", rel.GetHoldId(), rel.GetGeneration())
		return false
	case rel.GetHoldId() != cur.GetHoldId() || rel.GetGeneration() != cur.GetGeneration():
		g.logf("hold: ignored release of %s generation %d: holding %s generation %d",
			rel.GetHoldId(), rel.GetGeneration(), cur.GetHoldId(), cur.GetGeneration())
		return false
	}
	if err := g.store.Clear(); err != nil {
		// A restart latches again; Flow's release then reopens it again.
		g.logf("hold: could not clear the stored hold: %v", err)
	}
	g.closed = false
	g.interrupt = nil
	g.latched = make(chan struct{})
	close(g.released)
	g.logf("hold: released hold %s generation %d; admission is open", rel.GetHoldId(), rel.GetGeneration())
	return true
}

// ErrReleased is returned by Wait when a release reopened the gate: what was
// waiting is dropped, never resumed.
var ErrReleased = errors.New("hold: released; the interrupted work is not resumed")

// Wait returns nil while admission is open. Latched, it waits until ctx ends
// (its error) or a release reopens the gate (ErrReleased). Timeouts, drains
// and reloads end only the wait, never the hold.
func (g *Gate) Wait(ctx context.Context, what string) error {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	closed, released := g.closed, g.released
	g.mu.Unlock()
	if !closed {
		return nil
	}
	g.logf("hold: %s waits for the release", what)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-released:
		return ErrReleased
	}
}

// Released is closed once a release reopens the gate latched now.
func (g *Gate) Released() <-chan struct{} {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.released
}

// Held is the hold that latched the gate, for the hold client to follow its
// release after a restart; nil when open or the hold is not known.
func (g *Gate) Held() *flowv1.Hold {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.closed || g.unknown || g.interrupt == nil {
		return nil
	}
	return &flowv1.Hold{
		HoldId:     g.interrupt.GetHoldId(),
		Generation: g.interrupt.GetGeneration(),
		Attempt:    proto.Clone(g.interrupt.GetAttempt()).(*commonv1.AgentAttempt),
	}
}

// holding reports whether the gate is latched by hold id, or by a hold not
// known yet.
func (g *Gate) holding(id string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.closed && (g.unknown || g.interrupt.GetHoldId() == id)
}
