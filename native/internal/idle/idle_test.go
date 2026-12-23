// SPDX-License-Identifier: Apache-2.0

package idle

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

type clock struct{ now time.Time }

func (c *clock) Now() time.Time      { return c.now }
func (c *clock) add(d time.Duration) { c.now = c.now.Add(d) }
func newTimer(c *clock, logs *[]string) *Timer {
	return &Timer{Now: c.Now, Logf: func(f string, a ...any) { *logs = append(*logs, fmt.Sprintf(f, a...)) }}
}

func TestNever(t *testing.T) {
	if got := Never(false, true, true); got != "" {
		t.Fatalf("eligible runner: %q", got)
	}
	for _, tc := range []struct {
		worker, flow, wakeable bool
		want                   string
	}{
		{true, true, true, "one-shot workers never sleep"},
		{false, false, true, "FLOW_URL is not set"},
		{false, true, false, "wakeable"},
	} {
		if got := Never(tc.worker, tc.flow, tc.wakeable); !strings.Contains(got, tc.want) {
			t.Errorf("%+v: %q", tc, got)
		}
	}
}

func TestTimerSleepsAfterIdleTime(t *testing.T) {
	c := &clock{now: time.Date(2026, 12, 23, 8, 0, 0, 0, time.UTC)}
	var logs []string
	tm := newTimer(c, &logs)
	due, recheck := tm.Observe(Activity{}, 30*time.Minute, "")
	if due || recheck != PollInterval {
		t.Fatalf("start: %t %v", due, recheck)
	}
	c.add(29*time.Minute + 50*time.Second)
	if due, recheck = tm.Observe(Activity{}, 30*time.Minute, ""); due || recheck != 10*time.Second {
		t.Fatalf("almost: %t %v", due, recheck)
	}
	c.add(10 * time.Second)
	if due, _ = tm.Observe(Activity{}, 30*time.Minute, ""); !due {
		t.Fatal("not due after 30m")
	}
	if got := tm.IdleFor(); got != 30*time.Minute {
		t.Fatalf("idle for %v", got)
	}
	if len(logs) != 1 || !strings.Contains(logs[0], "goes to sleep at 2026-12-23T08:30:00Z") {
		t.Fatalf("logs %q", logs)
	}
}

// Each idle breaker resets the idle time.
func TestTimerResetByEachBreaker(t *testing.T) {
	for _, a := range []Activity{
		{Turn: true}, {Queued: true}, {BackgroundTasks: 1}, {SignIn: true}, {UrgentMention: true}, {Draining: true},
	} {
		t.Run(a.Busy(), func(t *testing.T) {
			c := &clock{now: time.Unix(0, 0)}
			var logs []string
			tm := newTimer(c, &logs)
			tm.Observe(Activity{}, time.Minute, "")
			c.add(50 * time.Second)
			if due, recheck := tm.Observe(a, time.Minute, ""); due || recheck != PollInterval {
				t.Fatalf("busy: %t %v", due, recheck)
			}
			if tm.IdleFor() != 0 {
				t.Fatal("still counting while busy")
			}
			c.add(50 * time.Second)
			if due, _ := tm.Observe(Activity{}, time.Minute, ""); due {
				t.Fatal("the busy time counted as idle")
			}
			c.add(time.Minute)
			if due, _ := tm.Observe(Activity{}, time.Minute, ""); !due {
				t.Fatal("not due a minute after the reset")
			}
			if len(logs) != 2 {
				t.Fatalf("counting starts logged %d times: %q", len(logs), logs)
			}
		})
	}
	// Busy (a turn, seen by the loop) resets the same way.
	c := &clock{now: time.Unix(0, 0)}
	tm := &Timer{Now: c.Now}
	tm.Observe(Activity{}, time.Minute, "")
	c.add(59 * time.Second)
	tm.Busy()
	c.add(30 * time.Second)
	if due, _ := tm.Observe(Activity{}, time.Minute, ""); due {
		t.Fatal("Busy did not reset")
	}
}

func TestTimerOffOrNever(t *testing.T) {
	c := &clock{now: time.Unix(0, 0)}
	var logs []string
	tm := newTimer(c, &logs)
	for range 3 {
		c.add(time.Hour)
		if due, recheck := tm.Observe(Activity{}, 0, ""); due || recheck != 0 {
			t.Fatal("off")
		}
	}
	if len(logs) != 0 {
		t.Fatalf("off logs %q", logs)
	}
	for range 3 {
		c.add(time.Hour)
		if due, recheck := tm.Observe(Activity{}, time.Minute, Never(false, false, true)); due || recheck != 0 {
			t.Fatal("never")
		}
	}
	if len(logs) != 1 || !strings.Contains(logs[0], "never sleeps: FLOW_URL is not set") {
		t.Fatalf("logged once: %q", logs)
	}
	tm.Observe(Activity{}, time.Minute, Never(false, true, false))
	if len(logs) != 2 {
		t.Fatalf("a new reason is logged: %q", logs)
	}
}

func TestMinutes(t *testing.T) {
	for d, want := range map[time.Duration]string{
		time.Second: "1 minute", time.Minute: "1 minute", 30 * time.Minute: "30 minutes", 0: "0 minutes",
	} {
		if got := Minutes(d); got != want {
			t.Errorf("%v: %q", d, got)
		}
	}
}

type fakeDrain struct{ active bool }

func (f *fakeDrain) Active() bool { return f.active }

func TestGate(t *testing.T) {
	d := &fakeDrain{}
	g := &Gate{Drain: d}
	if g.Active() {
		t.Fatal("running")
	}
	ch := g.Changed()
	g.Open()
	select {
	case <-ch:
	default:
		t.Fatal("Open is no change")
	}
	d.active = true
	if g.Active() {
		t.Fatal("open during a sleep drain")
	}
	ch = g.Changed()
	g.Close()
	select {
	case <-ch:
	default:
		t.Fatal("Close is no change")
	}
	if !g.Active() {
		t.Fatal("closed during a drain")
	}
	ch = g.Changed()
	g.Close() // again: no change
	select {
	case <-ch:
		t.Fatal("a second Close is a change")
	default:
	}
	g.Notify()
	select {
	case <-ch:
	default:
		t.Fatal("Notify is a change")
	}
}
