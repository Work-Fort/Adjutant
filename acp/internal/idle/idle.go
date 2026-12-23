// SPDX-License-Identifier: Apache-2.0

// Package idle decides when a persistent runner goes to sleep. After it has
// been idle for the configured time (ADJUTANT_SLEEP_AFTER or a Hive profile's
// settings.sleep_after), the runner drains as `adjutant drain` does, writes
// its handoff note and exits with ExitCode, so that its VM stops with its
// drives attached. Flow and Hive start it again on the next mention, schedule
// or wake.
//
// The package only counts; the turn loop of each runtime says what is busy.
package idle

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Env is the variable with the idle time after which a persistent runner goes
// to sleep. A Hive profile's settings.sleep_after wins over it.
const Env = "ADJUTANT_SLEEP_AFTER"

// ExitCode is the exit code of a runner that went to sleep. It is no failure:
// the VM stops (restart_policy none) and is started again by a wake.
const ExitCode = 75

// Reason is the reason of the agent.state_changed event (state stopped) sent
// when the runner goes to sleep.
const Reason = "sleep"

// PollInterval bounds how long the turn loop waits between two looks at what
// it cannot wait on, such as background tasks.
const PollInterval = 15 * time.Second

// Never says why a runner never sleeps, or returns "" when it may. Only a
// persistent runner with FLOW_URL set (Flow keeps its schedules and wakes it)
// and an agent that Hive's provisioning marks as wakeable may sleep.
func Never(worker, flow, wakeable bool) string {
	switch {
	case worker:
		return "one-shot workers never sleep"
	case !flow:
		return "FLOW_URL is not set, so nothing would wake it for its schedules"
	case !wakeable:
		return "Hive's provisioning does not mark the agent as wakeable"
	}
	return ""
}

// Activity is what keeps a runner awake, as seen by its turn loop. Any of it
// resets the idle time.
type Activity struct {
	// Turn: a turn runs, also one the agent started by itself.
	Turn bool
	// Queued: messages, reminders, schedule firings, a self-started turn or a
	// retry wait for a turn.
	Queued bool
	// BackgroundTasks is the number of running background tasks.
	BackgroundTasks int
	// SignIn: the runner waits for a sign-in, or its agent has not started.
	SignIn bool
	// UrgentMention: an urgent mention has not been answered yet.
	UrgentMention bool
	// Draining: a drain is in progress or complete, or a Flow hold closed
	// admission.
	Draining bool
}

// Busy names what keeps the runner awake, or returns "" when it is idle.
func (a Activity) Busy() string {
	var busy []string
	if a.Turn {
		busy = append(busy, "a turn runs")
	}
	if a.Queued {
		busy = append(busy, "work is queued")
	}
	if a.BackgroundTasks > 0 {
		busy = append(busy, fmt.Sprintf("%d background task(s) run", a.BackgroundTasks))
	}
	if a.SignIn {
		busy = append(busy, "it waits for a sign-in")
	}
	if a.UrgentMention {
		busy = append(busy, "an urgent mention is unanswered")
	}
	if a.Draining {
		busy = append(busy, "it drains")
	}
	return strings.Join(busy, ", ")
}

// Timer counts how long the runner has been idle. It belongs to the turn loop
// and is not safe for concurrent use. The zero value is ready; Now and Logf
// are optional.
type Timer struct {
	Now  func() time.Time
	Logf func(string, ...any)

	counting bool
	since    time.Time
	never    string // the reason last logged for never sleeping
}

func (t *Timer) now() time.Time {
	if t.Now != nil {
		return t.Now()
	}
	return time.Now()
}

func (t *Timer) logf(format string, args ...any) {
	if t.Logf != nil {
		t.Logf(format, args...)
	}
}

// Busy resets the idle time.
func (t *Timer) Busy() { t.counting = false }

// Observe records what the turn loop sees while it waits. after is the
// setting (0: off) and never is the result of Never. due is true once the
// runner has been idle for after. Otherwise recheck is when the loop should
// look again, also if nothing wakes it (0: no need, it never sleeps now):
// what keeps it busy, such as a background task, can end without a signal.
// Busy activity resets the idle time.
//
// It logs once when a set sleep_after cannot apply (again when the reason
// changes) and once each time the idle time starts counting.
func (t *Timer) Observe(a Activity, after time.Duration, never string) (due bool, recheck time.Duration) {
	if after <= 0 {
		t.counting, t.never = false, ""
		return false, 0
	}
	if never != "" {
		if never != t.never {
			t.logf("sleep: sleep_after is %s, but the runner never sleeps: %s", after, never)
			t.never = never
		}
		t.counting = false
		return false, 0
	}
	t.never = ""
	if a.Busy() != "" {
		t.counting = false
		return false, PollInterval
	}
	now := t.now()
	if !t.counting {
		t.counting, t.since = true, now
		t.logf("sleep: idle; the runner goes to sleep at %s if nothing happens until then (sleep_after %s)",
			now.Add(after).UTC().Format(time.RFC3339), after)
	}
	left := after - now.Sub(t.since)
	if left <= 0 {
		return true, 0
	}
	return false, min(left, PollInterval)
}

// IdleFor returns how long the runner has been idle, 0 if it is not counting.
func (t *Timer) IdleFor() time.Duration {
	if !t.counting {
		return 0
	}
	return t.now().Sub(t.since)
}

// Minutes formats d as whole minutes for the logs, at least 1 once d > 0.
func Minutes(d time.Duration) string {
	m := int(d.Round(time.Minute) / time.Minute)
	if m == 0 && d > 0 {
		m = 1
	}
	if m == 1 {
		return "1 minute"
	}
	return fmt.Sprintf("%d minutes", m)
}

// Drain is the part of the drain controller that Gate follows.
type Drain interface {
	Active() bool
}

// Gate is the drain gate that Flow's wake stream follows (flowclient.Gate).
// It reports the drain of Drain, except during a sleep drain until the runner
// is drained: then wakes are still read, so that one cancels the sleep. Call
// Changed from the drain controller's OnChange. Safe for concurrent use.
type Gate struct {
	Drain Drain

	open    atomic.Bool
	mu      sync.Mutex
	changed chan struct{}
}

// Active reports whether wakes must wait in Flow.
func (g *Gate) Active() bool {
	if g.open.Load() {
		return false
	}
	return g.Drain != nil && g.Drain.Active()
}

// Changed returns a channel closed at the next change of Active.
func (g *Gate) Changed() <-chan struct{} {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.changed == nil {
		g.changed = make(chan struct{})
	}
	return g.changed
}

// Notify wakes the callers of Changed. It never blocks and never calls Drain,
// so the drain controller may call it with its lock held.
func (g *Gate) Notify() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.changed != nil {
		close(g.changed)
		g.changed = nil
	}
}

// Open keeps wakes flowing during the sleep drain that is about to start.
func (g *Gate) Open() {
	g.open.Store(true)
	g.Notify()
}

// Close ends Open: the drain, if any, holds wakes in Flow again.
func (g *Gate) Close() {
	if g.open.Swap(false) {
		g.Notify()
	}
}
