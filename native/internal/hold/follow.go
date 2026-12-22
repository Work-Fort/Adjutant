// SPDX-License-Identifier: Apache-2.0

package hold

import (
	"context"
	"time"

	adjutantv1 "github.com/Work-Fort/Proto/gen/go/workfort/adjutant/v1"
	commonv1 "github.com/Work-Fort/Proto/gen/go/workfort/common/v1"

	"github.com/Work-Fort/Adjutant/native/internal/holdclient"
)

// FollowOptions set up Start.
type FollowOptions struct {
	// Getenv reads the runner's environment (os.Getenv).
	Getenv func(string) string
	Logf   func(string, ...any)
	// OnLatch, if set, receives the report of each latch after it was
	// reported to Flow.
	OnLatch func(*adjutantv1.RunnerInterrupt, Report)
	// MinBackoff and MaxBackoff bound the waits after errors of the hold
	// client and the acks; AckAttempts bounds the tries of one ack. Zero keeps
	// the holdclient defaults (tests shorten them).
	MinBackoff, MaxBackoff time.Duration
	AckAttempts            int
}

// Follower follows the holds of this runner in Flow, latches the Gate on
// them and reports the runner's control status (RunnerControlStatus) back to
// Flow: accepted, holding once admission is closed, then quiesced or partial
// with the count of local cancels not confirmed, and released after the
// release.
type Follower struct {
	gate    *Gate
	client  *holdclient.Client
	rep     *holdclient.Reporter
	handle  func(context.Context, holdclient.Event)
	onLatch func(*adjutantv1.RunnerInterrupt, Report)
	done    chan struct{}
}

// Follow starts the Flow hold client and its status reporter from the
// environment and latches g on a hold of the runner's own attempt, until ctx
// ends. It returns false, after logging why, when holds are off.
func Follow(ctx context.Context, g *Gate, getenv func(string) string, logf func(string, ...any), onLatch func(*adjutantv1.RunnerInterrupt, Report)) bool {
	return Start(ctx, g, FollowOptions{Getenv: getenv, Logf: logf, OnLatch: onLatch}) != nil
}

// Start is Follow with options; it returns nil when holds are off. The
// follower stops when ctx ends; Wait waits for that.
func Start(ctx context.Context, g *Gate, opts FollowOptions) *Follower {
	logf := opts.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}
	cfg, err := holdclient.ConfigFromEnv(opts.Getenv)
	if err != nil {
		logf("holds: off: %s", err.Error())
		return nil
	}
	f := &Follower{gate: g, onLatch: opts.OnLatch, done: make(chan struct{})}
	cfg.Deliver, cfg.Logf = f.Deliver, logf
	cfg.MinBackoff, cfg.MaxBackoff = opts.MinBackoff, opts.MaxBackoff
	if f.client, err = holdclient.New(cfg); err != nil {
		logf("holds: off: %s", err.Error())
		return nil
	}
	f.rep, err = holdclient.NewReporter(holdclient.ReporterConfig{
		Ack: f.client, Attempt: cfg.Attempt, AckAttempts: opts.AckAttempts,
		MinBackoff: opts.MinBackoff, MaxBackoff: opts.MaxBackoff, Logf: logf,
	})
	if err != nil {
		logf("holds: off: %s", err.Error())
		return nil
	}
	f.handle = g.Handler(cfg.Attempt, f.latched)
	// A hold stored before a restart: follow its release straight away.
	f.client.Resume(g.Held())
	go func() {
		defer close(f.done)
		defer f.rep.Close()
		_ = f.client.Run(ctx)
	}()
	return f
}

// Wait waits until the follower stopped (its ctx ended).
func (f *Follower) Wait() { <-f.done }

// Attempt is the runner's own attempt (a copy).
func (f *Follower) Attempt() *commonv1.AgentAttempt { return f.client.Attempt() }

// Reporter is the follower's status reporter.
func (f *Follower) Reporter() *holdclient.Reporter { return f.rep }

// Deliver handles one hold or release from the hold client. A hold latches
// the Gate only when the Reporter accepts it (a new hold or a newer
// generation) or the Gate holds it already from before a restart; holding is
// reported as soon as admission is closed, before the cancels end.
func (f *Follower) Deliver(ctx context.Context, ev holdclient.Event) {
	switch {
	case ev.Kind == holdclient.KindHold && ev.Interrupt != nil:
		in := ev.Interrupt
		_, latch := f.rep.Interrupt(in)
		if !latch && !f.heldAfterRestart(in) {
			return
		}
		id, gen := in.GetHoldId(), in.GetGeneration()
		// Cancellers run once admission is closed: report holding from there.
		remove, _ := f.gate.OnCancel("report holding", func(context.Context) error {
			f.rep.Holding(id, gen)
			return nil
		})
		f.handle(ctx, ev)
		remove()
	case ev.Kind == holdclient.KindRelease && ev.Release != nil:
		f.rep.Release(ev.Release)
		f.handle(ctx, ev)
	}
}

// latched reports the outcome of a latch: quiesced when every local cancel
// was confirmed, partial with the count still unconfirmed otherwise.
func (f *Follower) latched(in *adjutantv1.RunnerInterrupt, rep Report) {
	if rep.Partial() {
		f.rep.Partial(in.GetHoldId(), in.GetGeneration(), holdclient.ReasonCleanupTimeout,
			len(rep.Failed)+len(rep.Survivors))
	} else {
		f.rep.Quiesced(in.GetHoldId(), in.GetGeneration())
	}
	if f.onLatch != nil {
		f.onLatch(in, rep)
	}
}

// heldAfterRestart: a hold the Gate restored at boot, which a fresh Reporter
// refuses for the old attempt; the Gate decides (by hold_id).
func (f *Follower) heldAfterRestart(in *adjutantv1.RunnerInterrupt) bool {
	h := f.gate.Held()
	return h != nil && h.GetHoldId() == in.GetHoldId()
}

// Turn runs one turn that a hold cancels, as the runners do. While latched it
// runs nothing and waits for ctx or the release (ErrReleased), so the control
// loop never spins.
func (g *Gate) Turn(ctx context.Context, what string, fn func(context.Context) error) error {
	if err := g.Wait(ctx, what); err != nil {
		return err
	}
	if ran, err := g.tryTurn(ctx, what, fn); ran {
		return err
	}
	return g.Wait(ctx, what)
}

// TryTurn runs fn as one turn the hold cancels; latched, it runs nothing and
// returns ErrLatched at once.
func (g *Gate) TryTurn(ctx context.Context, what string, fn func(context.Context) error) error {
	_, err := g.tryTurn(ctx, what, fn)
	return err
}

// tryTurn reports whether fn ran, with its error, or ErrLatched.
func (g *Gate) tryTurn(ctx context.Context, what string, fn func(context.Context) error) (bool, error) {
	turnCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	remove, err := g.OnCancel(what, func(context.Context) error { cancel(); return nil })
	defer remove()
	if err != nil {
		return false, err
	}
	return true, fn(turnCtx)
}
