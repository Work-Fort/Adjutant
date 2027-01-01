// SPDX-License-Identifier: Apache-2.0

package wrapup

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

// The tests of the workers replace StartLimits, so its times are checked here,
// with the clock of synctest.
func TestStartLimits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := StartLimits(t.Context(), 10*time.Minute)
		defer l.Cancel()
		check := func(warn, work error, due bool) {
			t.Helper()
			synctest.Wait()
			if !errors.Is(l.Warn.Err(), warn) || !errors.Is(l.Work.Err(), work) || l.Warner.Due() != due {
				t.Fatalf("warn %v, work %v, due %t; want %v, %v, %t", l.Warn.Err(), l.Work.Err(), l.Warner.Due(), warn, work, due)
			}
		}
		time.Sleep(8*time.Minute - 1)
		check(nil, nil, false)
		time.Sleep(1)
		check(context.DeadlineExceeded, nil, true)
		if got, want := l.Warner.Take(), Warning(2*time.Minute)+" "+FinishBy(l.Warner.Deadline()); got != want {
			t.Fatalf("warning %q, want %q", got, want)
		}
		time.Sleep(2*time.Minute - 1)
		check(context.DeadlineExceeded, nil, false)
		time.Sleep(1)
		check(context.DeadlineExceeded, context.DeadlineExceeded, false)
	})
}

// Without a limit nothing ends the worker or warns it, however long it runs.
func TestStartLimitsUnlimited(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		l := StartLimits(ctx, 0)
		defer l.Cancel()
		for _, c := range []context.Context{l.Work, l.Warn} {
			if at, ok := c.Deadline(); ok {
				t.Fatalf("deadline %v", at)
			}
		}
		time.Sleep(1000 * time.Hour)
		synctest.Wait()
		if l.Work.Err() != nil || l.Warn.Err() != nil || l.Warner.Due() || l.Warner.Take() != "" {
			t.Fatalf("work %v, warn %v, due %t", l.Work.Err(), l.Warn.Err(), l.Warner.Due())
		}
		cancel()
		if !errors.Is(l.Work.Err(), context.Canceled) || !errors.Is(l.Warn.Err(), context.Canceled) {
			t.Fatalf("after a shutdown: work %v, warn %v", l.Work.Err(), l.Warn.Err())
		}
	})
}

func TestLimitsCancel(t *testing.T) {
	l := StartLimits(t.Context(), time.Hour)
	l.Cancel()
	if !errors.Is(l.Work.Err(), context.Canceled) || !errors.Is(l.Warn.Err(), context.Canceled) {
		t.Fatalf("work %v, warn %v", l.Work.Err(), l.Warn.Err())
	}
}
