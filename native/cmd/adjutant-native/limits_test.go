// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/wrapup"
)

// fakeLimits replaces the time limit of the worker with one that passes when
// the test says so, such as while the model answers. What has to happen between
// the warning and the limit can then take as long as it needs: flow, the hook
// and the commands are processes that start slowly on a loaded machine.
type fakeLimits struct {
	started atomic.Int32 // how often a limit was started
	start   time.Time
	limit   time.Duration
	passed  atomic.Int64 // of limit
	work    *fakeDeadline
	warning *fakeDeadline
}

// fakeWorkerLimits makes the next worker use the returned limits.
func fakeWorkerLimits(t *testing.T) *fakeLimits {
	t.Helper()
	f := &fakeLimits{start: time.Now()}
	saved := startLimits
	t.Cleanup(func() { startLimits = saved })
	startLimits = func(ctx context.Context, limit time.Duration) wrapup.Limits {
		warner := wrapup.NewWarner(f.start, limit)
		warner.Now = func() time.Time { return f.start.Add(time.Duration(f.passed.Load())) }
		work := newFakeDeadline(ctx)
		warning := newFakeDeadline(work)
		if f.started.Add(1) == 1 {
			f.limit, f.work, f.warning = limit, work, warning
		}
		return wrapup.Limits{Work: work, Warn: warning, Warner: warner, Cancel: func() { work.end(context.Canceled) }}
	}
	return f
}

// warn lets the warning time pass. Call it once the worker runs.
func (f *fakeLimits) warn() {
	f.passed.CompareAndSwap(0, int64(float64(f.limit)*wrapup.WarnShare))
	f.warning.end(context.DeadlineExceeded)
}

// end lets the time limit pass. Call it once the worker runs.
func (f *fakeLimits) end() {
	f.passed.Store(int64(f.limit))
	f.work.end(context.DeadlineExceeded)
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
