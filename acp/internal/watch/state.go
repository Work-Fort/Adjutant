// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"context"
	"errors"
	"sync"
	"time"
)

const (
	stateWorking = "working"
	stateIdle    = "idle"
)

// StateOptions configures a StateReporter. Zero durations mean the defaults.
type StateOptions struct {
	SharkfinBin string
	// WorkItem is sent along with working; may be empty.
	WorkItem string
	// WorkingOnly never reports idle. It is for one-shot workers, which share
	// one identity: the idle of one would hide that another is working.
	WorkingOnly bool
	Logf        func(string, ...any)

	Timeout      time.Duration // of one call (10s)
	CloseTimeout time.Duration // of the last call, in Close (2s)
	IdleDelay    time.Duration // before idle, in case another turn follows (1s)
	ResendDelay  time.Duration // after WatchRestarted (1s)
	RetryDelay   time.Duration // after a failure; doubles up to 10 times this (30s)
}

// StateReporter tells Sharkfin whether the agent is working or idle. One
// goroutine makes all calls, one after the other and always for the latest
// state, so reports arrive in order. No method but Close waits for a call.
// A nil StateReporter does nothing.
type StateReporter struct {
	opts   StateOptions
	wake   chan struct{}
	cancel context.CancelFunc
	done   chan struct{}

	mu       sync.Mutex
	want     string    // "" = nothing to report yet
	notUntil time.Time // when want may be reported
	resendAt time.Time // when the server may have forgotten the state; zero = no
}

// StartStateReporter reports idle, which corrects what a crash left behind,
// and then follows Begin and End until Close.
func StartStateReporter(opts StateOptions) *StateReporter {
	setDefault := func(d *time.Duration, def time.Duration) {
		if *d <= 0 {
			*d = def
		}
	}
	setDefault(&opts.Timeout, 10*time.Second)
	setDefault(&opts.CloseTimeout, 2*time.Second)
	setDefault(&opts.IdleDelay, time.Second)
	setDefault(&opts.ResendDelay, time.Second)
	setDefault(&opts.RetryDelay, 30*time.Second)
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &StateReporter{opts: opts, wake: make(chan struct{}, 1), cancel: cancel, done: make(chan struct{})}
	if !opts.WorkingOnly {
		r.want = stateIdle
	}
	go r.run(ctx)
	return r
}

// Begin notes the start of a turn.
func (r *StateReporter) Begin() {
	if r != nil {
		r.set(func() { r.want, r.notUntil = stateWorking, time.Time{} })
	}
}

// End notes the end of a turn, however it ended.
func (r *StateReporter) End() {
	if r != nil && !r.opts.WorkingOnly {
		r.set(func() { r.want, r.notUntil = stateIdle, time.Now().Add(r.opts.IdleDelay) })
	}
}

// WatchRestarted makes a running turn report working again. Sharkfin forgets
// the state when the last connection of an identity closes, and `sharkfin
// watch --once` closes its connection after every burst.
func (r *StateReporter) WatchRestarted() {
	if r != nil {
		r.set(func() { r.resendAt = time.Now().Add(r.opts.ResendDelay) })
	}
}

// Close stops a call in progress and makes one short attempt to report idle.
func (r *StateReporter) Close() {
	if r != nil {
		r.cancel()
		<-r.done
	}
}

func (r *StateReporter) set(change func()) {
	r.mu.Lock()
	change()
	r.mu.Unlock()
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

func (r *StateReporter) run(ctx context.Context) {
	defer close(r.done)
	var (
		reported string // what the server has; "" = unknown
		failed   string // state of the last call if it failed, else ""
		delay    time.Duration
		retryAt  time.Time
	)
	for ctx.Err() == nil {
		now := time.Now()
		r.mu.Lock()
		if !r.resendAt.IsZero() && !now.Before(r.resendAt) {
			r.resendAt = time.Time{}
			if reported == stateWorking {
				reported = ""
			}
		}
		want, due, resendAt := r.want, r.notUntil, r.resendAt
		r.mu.Unlock()

		if want == failed && retryAt.After(due) {
			due = retryAt
		}
		if want == reported { // only a resend can be left to do
			due = resendAt
		}
		if (want == reported && due.IsZero()) || now.Before(due) {
			var timer <-chan time.Time
			if !due.IsZero() {
				timer = time.After(due.Sub(now))
			}
			select {
			case <-ctx.Done():
			case <-r.wake:
			case <-timer:
			}
			continue
		}

		err := r.send(ctx, want, r.opts.Timeout)
		switch {
		case err == nil:
			if failed != "" {
				r.opts.Logf("sharkfin: reporting the turn state works again")
			}
			reported, failed, delay = want, "", 0
		case ctx.Err() != nil:
			reported = "" // it may have arrived
		case errors.Is(err, errUnsupported):
			r.opts.Logf("sharkfin: turn state is not reported until the next start: %v", err)
			return
		default:
			if failed == "" {
				r.opts.Logf("sharkfin: reporting the turn state failed, will retry: %v", err)
			}
			delay = min(max(2*delay, r.opts.RetryDelay), 10*r.opts.RetryDelay)
			reported, failed, retryAt = "", want, time.Now().Add(delay)
		}
	}
	if !r.opts.WorkingOnly && reported != stateIdle {
		if err := r.send(context.Background(), stateIdle, r.opts.CloseTimeout); err != nil {
			r.opts.Logf("sharkfin: reporting idle at shutdown failed: %v", err)
		}
	}
}

func (r *StateReporter) send(ctx context.Context, state string, timeout time.Duration) error {
	args := []string{"set-state", state}
	if state == stateWorking && r.opts.WorkItem != "" {
		args = append(args, "--work-item", r.opts.WorkItem)
	}
	return runCLI(ctx, r.opts.SharkfinBin, timeout, args...)
}
