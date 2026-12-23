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

func TestLimitsCancel(t *testing.T) {
	l := StartLimits(t.Context(), time.Hour)
	l.Cancel()
	if !errors.Is(l.Work.Err(), context.Canceled) || !errors.Is(l.Warn.Err(), context.Canceled) {
		t.Fatalf("work %v, warn %v", l.Work.Err(), l.Warn.Err())
	}
}
