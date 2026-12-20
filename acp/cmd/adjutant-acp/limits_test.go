// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/wrapup"
)

// fakeLimits replaces the time limit of the worker with one that passes when
// the test says so. What has to happen between the warning and the limit can
// then take as long as it needs: the fake agent, flow and hook are processes
// that start slowly on a loaded machine.
type fakeLimits struct {
	started atomic.Int32 // how often a limit was started
	ready   chan struct{}
	start   time.Time
	limit   time.Duration
	passed  atomic.Int64 // of limit
	work    *fakeDeadline
	warning *fakeDeadline
	// onNow, if set, is called when the runner checks whether the warning is
	// due, before it gets the time.
	onNow func()
}

// fakeWorkerLimits makes the next worker use the returned limits.
func fakeWorkerLimits(t *testing.T) *fakeLimits {
	t.Helper()
	f := &fakeLimits{ready: make(chan struct{}), start: time.Now()}
	saved := startLimits
	t.Cleanup(func() { startLimits = saved })
	startLimits = func(ctx context.Context, limit time.Duration) wrapup.Limits {
		warner := wrapup.NewWarner(f.start, limit)
		warner.Now = func() time.Time {
			if f.onNow != nil {
				f.onNow()
			}
			return f.start.Add(time.Duration(f.passed.Load()))
		}
		work := newFakeDeadline(ctx)
		warning := newFakeDeadline(work)
		if f.started.Add(1) == 1 {
			f.limit, f.work, f.warning = limit, work, warning
			close(f.ready)
		}
		return wrapup.Limits{Work: work, Warn: warning, Warner: warner, Cancel: func() { work.end(context.Canceled) }}
	}
	return f
}

// warn lets the warning time pass.
func (f *fakeLimits) warn() {
	f.passed.CompareAndSwap(0, int64(float64(f.limit)*wrapup.WarnShare))
	f.warning.end(context.DeadlineExceeded)
}

// end lets the time limit pass.
func (f *fakeLimits) end() {
	f.passed.Store(int64(f.limit))
	f.work.end(context.DeadlineExceeded)
}

// onPrompt calls each function once the agent has got that many prompts.
func (f *fakeLimits) onPrompt(t *testing.T, h workerHarness, do map[int]func()) {
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	t.Cleanup(func() { cancel(); wg.Wait() })
	wg.Go(func() {
		select {
		case <-ctx.Done():
			return
		case <-f.ready:
		}
		for n := 1; len(do) > 0; {
			if strings.Count(readFile(t, h.promptLog), "\n") >= n {
				if do[n] != nil {
					do[n]()
					delete(do, n)
				}
				n++
				continue
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Millisecond):
			}
		}
	})
}

// fakeDeadline is a context whose deadline passes when end is called. It ends
// with its parent, too.
type fakeDeadline struct {
	context.Context
	done chan struct{}
	mu   sync.Mutex
	err  error
}

func newFakeDeadline(parent context.Context) *fakeDeadline {
	d := &fakeDeadline{Context: parent, done: make(chan struct{})}
	context.AfterFunc(parent, func() { d.end(parent.Err()) })
	return d
}

func (d *fakeDeadline) end(err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.err == nil {
		d.err = err
		close(d.done)
	}
}

func (d *fakeDeadline) Done() <-chan struct{} { return d.done }

func (d *fakeDeadline) Err() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.err
}
