// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"sync"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/wrapup"
)

// stopSaver saves the work left in the workspace when a worker is stopped
// (SIGTERM/SIGINT) before its hand-in, as the runner does at the time limit,
// but without a last turn. Its context is not the cancelled one of the worker,
// and Timeout bounds all of it. Run does it once; a concurrent call waits for
// the first, and a second signal does not cut it short (the end of the VM
// does).
type stopSaver struct {
	Timeout time.Duration // 0: off
	NoGit   bool          // nothing to save: no git repository
	// HandedIn tells whether the item was handed in; then nothing is saved.
	// If it cannot tell, the work is saved.
	HandedIn func(context.Context) (bool, error)
	// Prepare stops whatever could still change the workspace.
	Prepare func()
	// Save saves the workspace within ctx and timeout.
	Save func(ctx context.Context, timeout time.Duration) wrapup.Result
	Note func(string) // logs and records the record line
	// Pending tells quickly whether there is anything to save (nil: maybe).
	Pending func() bool
	Logf    func(string, ...any)

	once sync.Once
}

// Grace is how long the record may wait for Run after the signal: 0 if there
// is nothing to save, so that the record is out at once, as it is after most
// hand-ins.
func (s *stopSaver) Grace() time.Duration {
	if s == nil || s.NoGit || s.Timeout <= 0 || s.Pending != nil && !s.Pending() {
		return 0
	}
	return s.Timeout + 5*time.Second
}

// Run saves the workspace once.
func (s *stopSaver) Run() {
	if s == nil {
		return
	}
	s.once.Do(s.run)
}

func (s *stopSaver) run() {
	if s.NoGit || s.Timeout <= 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), s.Timeout)
	defer cancel()
	deadline, _ := ctx.Deadline()
	if s.HandedIn != nil {
		// The check takes at most a third of the time, so the save keeps most.
		checkCtx, cancelCheck := context.WithTimeout(ctx, s.Timeout/3)
		handedIn, err := s.HandedIn(checkCtx)
		cancelCheck()
		switch {
		case err == nil && handedIn:
			s.Logf("stopped after the hand-in; the runner saves nothing")
			return
		case err != nil:
			s.Logf("stopped, and it cannot tell whether the item was handed in (%v); saving the work that is left", err)
		}
	}
	if s.Prepare != nil {
		s.Prepare()
	}
	left := time.Until(deadline)
	if left <= 0 {
		left = time.Millisecond
	}
	s.Logf("stopped before the hand-in; saving the work that is left (at most %s)", left.Round(time.Millisecond))
	res := s.Save(ctx, left)
	if res.Clean {
		s.Logf("nothing unpushed to save")
	}
	s.Note(res.RecordLine()) // the report says what happened, also when nothing was saved
}
