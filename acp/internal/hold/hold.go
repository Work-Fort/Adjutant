// SPDX-License-Identifier: Apache-2.0

// Package hold latches the runner shut and cancels its work when Flow opens a
// hold on the runner's own attempt (part 2 of the runner interrupt), or when
// Hive pauses all agents (pause.go).
//
// The two sources are independent: admission is closed while either holds, and
// ending one never ends the other, also across restarts.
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
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// DefaultDeadline bounds each cancellation step.
const DefaultDeadline = 5 * time.Second

// ErrLatched is returned for anything asked of a latched Gate.
var ErrLatched = errors.New("hold: admission is closed")

// Kinds of an Attempt.
const (
	AttemptWorker = "worker" // a one-shot worker's spawn attempt
	AttemptAgent  = "agent"  // one incarnation of a persistent runner
)

// Attempt names the run of a runner that a hold is for. The zero value names
// none.
type Attempt struct {
	Kind string // AttemptWorker, AttemptAgent or ""
	// SpawnAttemptID and VMID are set for AttemptWorker.
	SpawnAttemptID string
	VMID           string
	// IncarnationID is set for AttemptAgent.
	IncarnationID string
}

// Interrupt is a hold that latches the gate.
type Interrupt struct {
	HoldID     string
	Generation uint32
	Attempt    Attempt
	Reason     string
}

// ref is the hold's ID and generation, zero for nil.
func (in *Interrupt) ref() (id string, gen uint32) {
	if in == nil {
		return "", 0
	}
	return in.HoldID, in.Generation
}

// Release ends the hold with the same ID and generation.
type Release struct {
	HoldID     string
	Generation uint32
}

// Canceller stops one piece of in-flight work. It must return by ctx's deadline.
type Canceller func(ctx context.Context) error

// Gate is the runner's admission latch. The zero value is not usable: use New.
type Gate struct {
	mu sync.Mutex

	// The Flow hold.
	flowHeld  bool
	interrupt *Interrupt
	unknown   bool // latched by a corrupt state file: no hold known yet

	// The Hive pause (pause.go).
	pause        HivePause
	pauseSeen    bool // pause was delivered or restored
	pauseUnknown bool // latched by a corrupt pause file: no state known yet

	shut    *closure // the last closing of admission, nil before the first
	latched chan struct{}
	store   *Store
	procs   map[uint64]proc
	cancels map[uint64]named
	turns   int // turns running (tryTurn)
	next    uint64

	// cleaning lets one cleanup run at a time.
	cleaning sync.Mutex

	deadline time.Duration
	logf     func(string, ...any)
}

// closure is one period of closed admission.
type closure struct {
	released chan struct{} // closed when admission reopens
	// interrupted is set when work was cancelled in it: what waits is then
	// dropped, not resumed.
	interrupted bool
	// flow is set when a Flow hold was part of it.
	flow bool
}

type named struct {
	name  string
	fn    Canceller
	since uint64 // the Hive revision known when it was registered
}

// proc is a tracked root process.
type proc struct {
	pid   int
	since uint64 // the Hive revision known when it was tracked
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
		store:    opts.Store,
		procs:    map[uint64]proc{},
		cancels:  map[uint64]named{},
		deadline: opts.Deadline,
		logf:     opts.Logf,
	}
}

// closedLocked reports whether a source keeps admission closed.
func (g *Gate) closedLocked() bool {
	return g.flowHeld || g.pause.Paused || g.pauseUnknown
}

// interruptingLocked reports whether a source that cancels work keeps
// admission closed, as opposed to an after-turn pause alone.
func (g *Gate) interruptingLocked() bool {
	return g.flowHeld || g.pauseUnknown || (g.pause.Paused && g.pause.Mode == PauseImmediate)
}

// refusesLocked reports whether work that belongs to a running turn (its
// tools) is refused: an after-turn pause lets a running turn finish.
func (g *Gate) refusesLocked() bool {
	return g.interruptingLocked() || (g.closedLocked() && g.turns == 0)
}

// settleLocked opens or closes admission after a source changed.
func (g *Gate) settleLocked() {
	closed, was := g.closedLocked(), g.shut != nil && !isClosed(g.shut.released)
	switch {
	case closed && !was:
		g.shut = &closure{released: make(chan struct{})}
		close(g.latched)
	case !closed && was:
		g.latched = make(chan struct{})
		close(g.shut.released)
	}
	if g.interruptingLocked() {
		g.shut.interrupted = true
	}
	if g.flowHeld {
		g.shut.flow = true
	}
}

func isClosed(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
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
	if g.closedLocked() {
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
	return g.closedLocked()
}

// Interrupting reports whether the gate is latched by a source that cancels
// work, as opposed to an after-turn pause alone.
func (g *Gate) Interrupting() bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.interruptingLocked()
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

// Interrupt is the Flow hold that latched the gate, or nil.
func (g *Gate) Interrupt() *Interrupt {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.interrupt == nil {
		return nil
	}
	in := *g.interrupt
	return &in
}

// Start starts cmd in a process group of its own and tracks it until done is
// called (after Wait). It refuses, without starting, once the gate is latched;
// the check and the start are atomic with the latch. In an after-turn pause a
// running turn may still start its tools.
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
	if g.refusesLocked() {
		g.logf("hold: refused to start %s: admission is closed", name)
		return func() {}, ErrLatched
	}
	if err := cmd.Start(); err != nil {
		return func() {}, err
	}
	return g.trackLocked(cmd.Process.Pid), nil
}

// Track tracks a process the runner already started (in a group of its own)
// until done is called. Once latched it kills the process at once and returns
// ErrLatched, except for a running turn in an after-turn pause.
func (g *Gate) Track(pid int, name string) (done func(), err error) {
	if g == nil || pid <= 0 {
		return func() {}, nil
	}
	g.mu.Lock()
	if g.refusesLocked() {
		g.mu.Unlock()
		g.logf("hold: stopping %s: admission is closed", name)
		killTrees(context.Background(), []int{pid}, g.deadline)
		return func() {}, ErrLatched
	}
	defer g.mu.Unlock()
	return g.trackLocked(pid), nil
}

func (g *Gate) trackLocked(pid int) func() {
	g.next++
	id := g.next
	g.procs[id] = proc{pid, g.pause.Revision}
	return func() {
		g.mu.Lock()
		delete(g.procs, id)
		g.mu.Unlock()
	}
}

// OnCancel registers fn to run when the gate latches (an after-turn pause runs
// none), until remove is called. Registered on a latched gate, fn runs at once
// (in the background) and ErrLatched is returned, except for a running turn in
// an after-turn pause. A canceller that failed runs again if another source
// interrupts the runner before it is removed.
func (g *Gate) OnCancel(name string, fn Canceller) (remove func(), err error) {
	if g == nil {
		return func() {}, nil
	}
	g.mu.Lock()
	if g.refusesLocked() {
		g.mu.Unlock()
		go g.runCanceller(context.Background(), named{name: name, fn: fn})
		return func() {}, ErrLatched
	}
	defer g.mu.Unlock()
	return g.registerLocked(name, fn), nil
}

func (g *Gate) registerLocked(name string, fn Canceller) (remove func()) {
	g.next++
	id := g.next
	g.cancels[id] = named{name, fn, g.pause.Revision}
	return func() {
		g.mu.Lock()
		delete(g.cancels, id)
		g.mu.Unlock()
	}
}

// beginTurn registers cancel for one turn, or returns ErrLatched. While a turn
// runs, an after-turn pause admits its tools.
func (g *Gate) beginTurn(name string, cancel func()) (end func(), err error) {
	if g == nil {
		return func() {}, nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closedLocked() {
		return nil, ErrLatched
	}
	remove := g.registerLocked(name, func(context.Context) error { cancel(); return nil })
	g.turns++
	return func() {
		remove()
		g.mu.Lock()
		g.turns--
		g.mu.Unlock()
	}, nil
}

// Report is what one Latch did.
type Report struct {
	// Latched is false when the source already latched the gate (nothing was
	// redone).
	Latched bool
	// Failed names cancellers that failed or missed their deadline.
	Failed []string
	// Survivors are pids still alive after the kill deadline.
	Survivors []int
	// Restored is set when Restore latched the gate from the stored state.
	Restored bool
	// Reason is the partial reason, if any (ReasonCorruptState).
	Reason string
}

// Partial reports whether some cleanup did not finish.
func (r Report) Partial() bool { return len(r.Failed) > 0 || len(r.Survivors) > 0 }

// Latch closes admission at once, then runs every canceller together, each
// within the deadline, and then kills the tracked process trees within the
// deadline: at most twice the deadline in all, after a cleanup that already
// runs. A second Latch does nothing. A Hive pause does not matter to it: a
// hold on a paused runner is stored and cancels what is left.
func (g *Gate) Latch(ctx context.Context, in *Interrupt) Report {
	return g.latch(ctx, in, nil)
}

// latch is Latch; onClosed, if set, runs once the hold is taken and admission
// is closed, before the cancels start; it must not block.
func (g *Gate) latch(ctx context.Context, in *Interrupt, onClosed func()) Report {
	id, gen := in.ref()
	if onClosed == nil {
		onClosed = func() {}
	}
	g.mu.Lock()
	if g.flowHeld {
		g.adoptLocked(in)
		g.mu.Unlock()
		onClosed()
		return Report{}
	}
	// Stored first, before anything acts on the hold: a restart from here on
	// latches again at boot.
	var stateErr error
	if in != nil {
		stateErr = g.store.Save(in)
	}
	// brokenLatch is the test-only broken latch (build tag holdbrokenlatch):
	// it reports latched but never closes admission.
	g.flowHeld = !brokenLatch
	if in != nil {
		held := *in
		g.interrupt = &held
	}
	g.settleLocked()
	work := g.inFlightLocked(0)
	g.mu.Unlock()
	g.logf("hold: admission closed (hold %s generation %d); cancelling %d task(s) and %d process group(s)",
		id, gen, len(work.cancels), len(work.procs))
	onClosed()

	rep := Report{Latched: true}
	if stateErr != nil {
		g.logf("hold: could not store hold %s: %v", id, stateErr)
		rep.Failed = append(rep.Failed, "hold state")
	}
	g.clean(ctx, work, &rep)
	return rep
}

// inFlight names registered cancellers and tracked processes.
type inFlight struct{ cancels, procs []uint64 }

// inFlightLocked is the work in flight: all of it for before 0, else what
// began at a Hive revision older than before.
func (g *Gate) inFlightLocked(before uint64) (w inFlight) {
	for id, c := range g.cancels {
		if before == 0 || c.since < before {
			w.cancels = append(w.cancels, id)
		}
	}
	for id, p := range g.procs {
		if before == 0 || p.since < before {
			w.procs = append(w.procs, id)
		}
	}
	return w
}

// clean cancels and kills what is still left of work and adds the outcome to
// rep. Work that began after work was noted is never touched.
func (g *Gate) clean(ctx context.Context, work inFlight, rep *Report) {
	g.cleaning.Lock()
	defer g.cleaning.Unlock()
	cancels := map[uint64]named{}
	var pids []int
	g.mu.Lock()
	for _, id := range work.cancels {
		if c, ok := g.cancels[id]; ok {
			cancels[id] = c
		}
	}
	for _, id := range work.procs {
		if p, ok := g.procs[id]; ok {
			pids = append(pids, p.pid)
		}
	}
	g.mu.Unlock()

	// Note the trees now: closing an agent orphans tools that left its
	// process group, and an orphan is no longer a descendant.
	pids = descendants(pids)

	var wg sync.WaitGroup
	for id, c := range cancels {
		wg.Go(func() {
			err := g.runCanceller(ctx, c)
			g.mu.Lock()
			defer g.mu.Unlock()
			if err != nil {
				rep.Failed = append(rep.Failed, c.name)
				return
			}
			delete(g.cancels, id)
		})
	}
	wg.Wait()
	// Then what is left of the tools: process groups and descendants.
	rep.Survivors = killTrees(ctx, pids, g.deadline)
	if rep.Partial() {
		g.logf("hold: cleanup partial: %d canceller(s) failed, %d process(es) left", len(rep.Failed), len(rep.Survivors))
	}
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

// Refusal is the hand-in refusal of a latched gate, "" while open.
func (g *Gate) Refusal() string {
	if g == nil {
		return ""
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	switch {
	case g.flowHeld:
		return "a Flow hold closed admission on this runner; wait for Flow to release or stop it"
	case g.closedLocked():
		return "all agents are paused in Hive; end your turn now and continue after they are resumed"
	}
	return ""
}

// adoptLocked takes in as the hold of an already latched gate when it differs
// from the one known (a corrupt state file, or a new generation), and stores
// it, so that its release reopens the gate.
func (g *Gate) adoptLocked(in *Interrupt) {
	if in == nil || in.HoldID == "" {
		return
	}
	cur := g.interrupt
	if !g.unknown && cur != nil && cur.HoldID == in.HoldID && cur.Generation >= in.Generation {
		return
	}
	if err := g.store.Save(in); err != nil {
		g.logf("hold: could not store hold %s: %v", in.HoldID, err)
	}
	held := *in
	g.interrupt = &held
	g.unknown = false
	g.logf("hold: latched gate now held by hold %s generation %d", in.HoldID, in.Generation)
}

// Restore latches the gate at boot, before anything is admitted, when the
// store holds a hold, whatever attempt it was for, or a Hive pause: a restart
// (a new incarnation) ends neither. A state file that cannot be read latches as
// held too, with the report partial; the next hold Flow delivers, or the next
// state Hive delivers, replaces it. With nothing stored the gate stays open.
func (g *Gate) Restore() Report {
	st, err := g.store.Load()
	pause, pauseErr := g.store.LoadPause()
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closedLocked() {
		return Report{}
	}
	var rep Report
	switch {
	case err != nil:
		g.flowHeld, g.unknown = true, true
		rep.Failed = append(rep.Failed, "hold state")
		g.logf("hold: %s: %v; holding until Flow names the hold and releases it", g.store.Path(), err)
	case st != nil:
		g.flowHeld, g.interrupt = true, st
		g.logf("hold: stored hold %s generation %d latched at boot", st.HoldID, st.Generation)
	}
	switch {
	case pauseErr != nil:
		g.pauseUnknown = true
		rep.Failed = append(rep.Failed, "hive pause state")
		g.logf("hold: %s: %v; paused until Hive names the pause state", g.store.PausePath(), pauseErr)
	case pause != nil:
		g.pause, g.pauseSeen = *pause, true
		if pause.Paused {
			g.logf("hold: stored Hive pause (%s, revision %d) latched at boot", pause.Mode, pause.Revision)
		}
	}
	if rep.Partial() {
		rep.Reason = ReasonCorruptState
	}
	g.settleLocked()
	rep.Latched = g.closedLocked()
	rep.Restored = rep.Latched
	return rep
}

// Release ends the Flow hold for a release whose hold_id and generation match
// it, whatever its attempt (a restarted runner is a new incarnation), and
// reports whether it did. Anything else is ignored. It clears the stored hold.
// Admission reopens unless Hive pauses the runner. The interrupted turn is
// never resumed: waiters get ErrReleased and the next start is fresh.
func (g *Gate) Release(rel *Release) bool {
	if g == nil || rel == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	cur := g.interrupt
	switch {
	case !g.flowHeld:
		return false
	case g.unknown || cur == nil:
		g.logf("hold: ignored release of %s generation %d: the hold is not known", rel.HoldID, rel.Generation)
		return false
	case rel.HoldID != cur.HoldID || rel.Generation != cur.Generation:
		g.logf("hold: ignored release of %s generation %d: holding %s generation %d",
			rel.HoldID, rel.Generation, cur.HoldID, cur.Generation)
		return false
	}
	if err := g.store.Clear(); err != nil {
		// A restart latches again; Flow's release then reopens it again.
		g.logf("hold: could not clear the stored hold: %v", err)
	}
	g.flowHeld = false
	g.interrupt = nil
	g.settleLocked()
	g.logf("hold: released hold %s generation %d; %s", rel.HoldID, rel.Generation, g.admissionLocked())
	return true
}

// admissionLocked is the state of admission for the log.
func (g *Gate) admissionLocked() string {
	switch {
	case g.flowHeld:
		return "admission stays closed by a Flow hold"
	case g.closedLocked():
		return "admission stays closed by a Hive pause"
	}
	return "admission is open"
}

// ErrReleased is returned by Wait when a release reopened the gate: what was
// waiting is dropped, never resumed.
var ErrReleased = errors.New("hold: released; the interrupted work is not resumed")

// ErrResumed is the ErrReleased of a gate that only Hive had closed, with an
// emergency stop: no Flow hold took part.
var ErrResumed = fmt.Errorf("%w: agents were resumed in Hive after an emergency stop", ErrReleased)

// ErrInterrupted is in the error of a turn that the gate cancelled.
var ErrInterrupted = errors.New("hold: the turn was cancelled")

// Wait returns nil while admission is open. Latched, it waits until ctx ends
// (its error) or the gate reopens: ErrReleased if a hold closed it, ErrResumed
// (also an ErrReleased) if only an emergency stop did, nil if only an after-turn
// pause did, which interrupted nothing.
// Timeouts, drains and reloads end only the wait, never the hold.
func (g *Gate) Wait(ctx context.Context, what string) error {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	closed, shut := g.closedLocked(), g.shut
	g.mu.Unlock()
	if !closed {
		return nil
	}
	g.logf("hold: %s waits for the release", what)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-shut.released:
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	switch {
	case shut.interrupted && shut.flow:
		return ErrReleased
	case shut.interrupted:
		return ErrResumed
	}
	return nil
}

// Released is closed once the gate latched now reopens. nil, which never is,
// before the first latch.
func (g *Gate) Released() <-chan struct{} {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.shut == nil {
		return nil
	}
	return g.shut.released
}

// Held is the Flow hold that latched the gate, for the hold client to follow its
// release after a restart; nil when open or the hold is not known.
func (g *Gate) Held() *Interrupt {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.flowHeld || g.unknown || g.interrupt == nil {
		return nil
	}
	in := *g.interrupt
	return &in
}

// holding reports whether the gate is latched by Flow hold id, or by one not
// known yet.
func (g *Gate) holding(id string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	held, _ := g.interrupt.ref()
	return g.flowHeld && (g.unknown || held == id)
}
