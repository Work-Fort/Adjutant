// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/acpclient"
	"github.com/Work-Fort/Adjutant/acp/internal/drain"
	"github.com/Work-Fort/Adjutant/acp/internal/hook"
)

// selfTurnStopper keeps a drained agent idle: a background task that ends
// after the last turn would otherwise start a new one, which the restart could
// cut off at any point.
type selfTurnStopper struct {
	client  *acpclient.Client
	cancel  context.CancelFunc
	done    chan struct{}
	stopped bool // a running turn was stopped; valid after done
	usable  bool // the session is still usable; valid after done
}

// stopSelfTurns cancels pending self-started turns before it returns, and later
// ones until finish is called. onStopped runs for each, after it ended. Without
// a session (nil client) there is nothing to do and it returns nil.
func stopSelfTurns(ctx context.Context, client *acpclient.Client, sessionID string, onStopped func(time.Duration, string)) *selfTurnStopper {
	if client == nil {
		return nil
	}
	watchCtx, cancel := context.WithCancel(ctx)
	s := &selfTurnStopper{client: client, cancel: cancel, done: make(chan struct{}), usable: true}
	cancelled, cancelNow := context.WithCancel(context.Background())
	cancelNow()

	stopPending := func() {
		for s.usable && client.SelfTurnPending() {
			turn, err := client.FollowSelfTurn(cancelled, sessionID, 0)
			status := hook.StatusCancelled
			switch {
			case err == nil && turn.Failed:
				status = hook.StatusError
			case err == nil: // ended by itself before it could be stopped
				status = hook.StatusOK
			case errors.Is(err, acpclient.ErrPromptCancelled):
				s.stopped = true
			default: // it ignored the cancel, or exited
				s.stopped, s.usable = true, false
				_ = client.Close()
			}
			onStopped(turn.Ended.Sub(turn.Started), status)
		}
	}
	stopPending()
	go func() {
		defer close(s.done)
		for s.usable {
			select {
			case <-watchCtx.Done():
				return
			case <-client.SelfTurnStarted():
				stopPending()
			}
		}
	}()
	return s
}

// finish ends the watch. It reports whether a turn was stopped and whether the
// session can still be used.
func (s *selfTurnStopper) finish(ctx context.Context) (stopped, usable bool) {
	if s == nil {
		return false, true
	}
	s.cancel()
	if ctx.Err() != nil {
		_ = s.client.Close() // shutting down: do not wait for a cancel to be answered
	}
	<-s.done
	return s.stopped, s.usable
}

const (
	maxListedTasks   = 20
	maxTaskFieldSize = 200
)

// backgroundTaskNotice extends the handoff prompt: a drain does not wait for
// background tasks, so the note must tell the next session about them.
func backgroundTaskNotice(tasks []acpclient.BackgroundTask) string {
	const rule = "Background tasks are not waited for and will not survive the restart. List every one that is still running in the note, with how to restart it or check its result."
	if len(tasks) == 0 { // none, or the agent does not report them
		return "\n\n[" + rule + "]"
	}
	var b strings.Builder
	b.WriteString("\n\n[" + rule + " Reported as running now:")
	for i, t := range tasks {
		if i == maxListedTasks {
			fmt.Fprintf(&b, "\n- and %d more", len(tasks)-i)
			break
		}
		fmt.Fprintf(&b, "\n- %s (%s)", taskField(t.Name), taskField(t.Type))
		if t.OutputFile != "" {
			b.WriteString(", output: " + taskField(t.OutputFile))
		}
	}
	b.WriteString("]")
	return b.String()
}

// taskReporter is the live session's client, and whether its agent reports
// background tasks at all.
type taskReporter struct {
	client  *acpclient.Client
	reports bool
}

// liveClient is the client of the current session (nil without one). The turn
// loop replaces it; the control socket and event hooks read it concurrently.
var liveClient atomic.Pointer[taskReporter]

// runningBackgroundTasks lists the running background tasks for the drain
// status. It is not known without a session or from an agent that does not
// report them. It never blocks and does not call the drain Controller.
func runningBackgroundTasks() ([]drain.Task, bool) {
	r := liveClient.Load()
	if r == nil || !r.reports {
		return nil, false
	}
	tasks := r.client.BackgroundTasks()
	out := make([]drain.Task, 0, min(len(tasks), drain.MaxListedTasks))
	for i, t := range tasks {
		if i == drain.MaxListedTasks {
			// Only the number matters beyond the list.
			out = append(out, make([]drain.Task, len(tasks)-i)...)
			break
		}
		out = append(out, drain.Task{Type: taskField(t.Type), Name: taskField(t.Name)})
	}
	return out, true
}

// taskField makes s a single line of bounded length.
func taskField(s string) string {
	r := []rune(strings.Join(strings.Fields(s), " "))
	if len(r) > maxTaskFieldSize {
		return string(r[:maxTaskFieldSize]) + "..."
	}
	return string(r)
}
