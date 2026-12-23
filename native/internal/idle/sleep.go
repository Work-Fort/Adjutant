// SPDX-License-Identifier: Apache-2.0

package idle

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/drain"
)

// Hold returns the context for ctl.Hold during a sleep drain. It ends once the
// runner is drained, so that the turn loop can exit. A signal on any of wake
// (a message or a wake arrived) cancels the drain instead, and the runner
// carries on. Call end once Hold returned.
func Hold(ctx context.Context, ctl *drain.Controller, logf func(string, ...any), wake ...<-chan struct{}) (holdCtx context.Context, end func()) {
	holdCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	woke := make(chan struct{}, 1)
	var wg sync.WaitGroup
	for _, w := range wake {
		wg.Go(func() {
			select {
			case <-w:
				select {
				case woke <- struct{}{}:
				default:
				}
			case <-done:
			}
		})
	}
	wg.Go(func() {
		defer cancel()
		for {
			changed := ctl.Changed()
			if state, _ := ctl.Status(); state != drain.Draining {
				return // drained: end Hold; running: the drain was cancelled
			}
			select {
			case <-done:
				return
			case <-holdCtx.Done():
				return
			case <-changed:
			case <-woke:
				logf("sleep: a message or wake arrived during the sleep drain; not going to sleep")
				ctl.Cancel()
				return
			}
		}
	})
	return holdCtx, sync.OnceFunc(func() {
		close(done)
		cancel()
		wg.Wait()
	})
}

// FallAsleep decides, after Hold returned, whether the runner goes to sleep
// now. It closes gate first, so that Flow keeps every later wake, and then
// cancels the drain if the drain was cancelled meanwhile or anything arrived
// (pending returns the undelivered messages and reminders). idleFor is how
// long the runner was idle before the drain, for the log.
func FallAsleep(ctl *drain.Controller, gate *Gate, logf func(string, ...any), idleFor time.Duration, pending func() string) bool {
	gate.Close()
	if state, _ := ctl.Status(); state != drain.Drained {
		return false
	}
	if strings.TrimSpace(pending()) != "" {
		logf("sleep: a message or wake arrived during the sleep drain; not going to sleep")
		ctl.Cancel()
		return false
	}
	logf("sleep: going to sleep after %s idle; exiting with code %d", Minutes(idleFor), ExitCode)
	return true
}
