// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"
)

// DefaultStallAfter is how long the watch must keep failing before the loop
// reports it stalled.
const DefaultStallAfter = time.Minute

// watchRetryDelay is the pause after a failed watch.
var watchRetryDelay = 2 * time.Second

// maxDuplicateDelay bounds the pause after watches that return only duplicates.
const maxDuplicateDelay = 30 * time.Second

// maxStallDetail bounds the error text in a stall report.
const maxStallDetail = 300

// WatchHealth receives the health of the watch loop. Either callback may be
// nil. They are called one at a time and must not block.
type WatchHealth struct {
	// StallAfter is how long every watch must fail before Stalled is called
	// (default DefaultStallAfter).
	StallAfter time.Duration
	// Stalled is called after each failed watch once the watch has failed for
	// StallAfter in a row. It is also called, at once and on each change,
	// when the watch state file does not keep up with the delivered messages.
	Stalled func(detail string)
	// Recovered is called once after Stalled, when a watch returned messages
	// or has run StallAfter without failing, and the state file is not behind.
	Recovered func()
}

// stallTracker turns watch results into WatchHealth calls.
type stallTracker struct {
	h WatchHealth

	mu           sync.Mutex
	failingSince time.Time // zero = the last watch did not fail
	stalled      bool      // the watch failed for StallAfter
	stuck        string    // why the state file is behind, "" = it is not
}

func newStallTracker(h WatchHealth) *stallTracker {
	if h.StallAfter <= 0 {
		h.StallAfter = DefaultStallAfter
	}
	return &stallTracker{h: h}
}

// running is called when a watch starts. The returned stop must be called
// when it ends: a watch that runs StallAfter is connected.
func (s *stallTracker) running() (stop func()) {
	t := time.AfterFunc(s.h.StallAfter, s.ok)
	return func() { t.Stop() }
}

func (s *stallTracker) ok() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failingSince = time.Time{}
	if !s.stalled {
		return
	}
	s.stalled = false
	if s.stuck != "" {
		s.report(s.stuck) // replaces the watch error
	} else if s.h.Recovered != nil {
		s.h.Recovered()
	}
}

// stateStuck reports that the state file is behind. ok does not clear this.
func (s *stallTracker) stateStuck(detail string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stuck = detail
	s.report(detail)
}

// stateSaved is called when the state file caught up after stateStuck.
func (s *stallTracker) stateSaved() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stuck = ""
	if !s.stalled && s.h.Recovered != nil {
		s.h.Recovered()
	}
}

func (s *stallTracker) report(detail string) {
	if s.h.Stalled != nil {
		s.h.Stalled(detail)
	}
}

func (s *stallTracker) failed(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	if s.failingSince.IsZero() {
		s.failingSince = now
	}
	if now.Sub(s.failingSince) < s.h.StallAfter {
		return
	}
	s.stalled = true
	msg := err.Error()
	if len(msg) > maxStallDetail {
		msg = msg[:maxStallDetail] + "..."
	}
	s.report(fmt.Sprintf("sharkfin watch failing since %s: %s",
		s.failingSince.UTC().Format(time.RFC3339), msg))
}

// StartWatchLoop runs `sharkfin watch --once` sequentially until ctx is
// cancelled, pushing each burst into inbox and invoking onBurst (if non-nil) immediately upon arrival.
// Messages received before a watch error or cancellation are still delivered.
// onExit (if non-nil) is called each time a watch ended, before onBurst.
// health learns when the watch keeps failing and when it works again.
//
// Each message and reaction is delivered once, even if sharkfin cannot save its
// cursor in stateDir. health learns of that too.
func StartWatchLoop(
	ctx context.Context,
	sharkfinBin string,
	burstWindow time.Duration,
	stateDir string,
	inbox *BurstInbox,
	onBurst func(string),
	onExit func(),
	health WatchHealth,
	logf func(string, ...any),
) {
	stalls := newStallTracker(health)
	guard := newCursorGuard(stateDir, stalls, logf)
	duplicateDelay := watchRetryDelay
	pause := func(d time.Duration) {
		select {
		case <-ctx.Done():
		case <-time.After(d):
		}
	}
	for ctx.Err() == nil {
		stopTimer := stalls.running()
		d, err := waitOnce(ctx, sharkfinBin, burstWindow, stateDir, guard.since(), &guard.seen)
		stopTimer()
		if err == nil {
			stalls.ok()
		}
		if onExit != nil {
			onExit()
		}
		delivered := strings.TrimSpace(d.text) != ""
		if delivered {
			if inbox != nil {
				inbox.Push(d.text)
			}
			if onBurst != nil {
				onBurst(d.text)
			}
		}
		if guard.check(d) || delivered {
			duplicateDelay = watchRetryDelay
		}
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			stalls.failed(err)
			if logf != nil {
				logf("sharkfin: watch error: %v", err)
			}
			pause(watchRetryDelay)
		} else if !delivered && d.duplicates > 0 {
			// --since does not skip reactions: sharkfin returns them at once
			// until it can save its cursor.
			pause(duplicateDelay)
			duplicateDelay = min(2*duplicateDelay, maxDuplicateDelay)
		}
	}
}

// IsUrgentHumanMention reports whether burst contains a human message or card press
// in #human-needed or directly mentioning @agentName or @handle.
func IsUrgentHumanMention(burst, agentName, handle string) bool {
	for _, line := range strings.Split(burst, "\n") {
		sender := senderHeader.FindStringSubmatch(line)
		if sender == nil || sender[3] != "user" {
			continue
		}
		if sender[1] == "#human-needed" || sender[2] == "#human-needed" {
			return true
		}
		if hasMention(line, agentName) || (handle != "" && hasMention(line, handle)) {
			return true
		}
	}
	return false
}

func hasMention(text, target string) bool {
	target = strings.TrimSpace(target)
	if target == "" {
		return false
	}
	needle := "@" + target
	pos := 0
	for {
		idx := strings.Index(text[pos:], needle)
		if idx < 0 {
			return false
		}
		start := pos + idx
		end := start + len(needle)
		if start > 0 && isIdentChar(text[start-1]) {
			pos = end
			continue
		}
		if end == len(text) || !isIdentChar(text[end]) {
			return true
		}
		pos = end
	}
}

func isIdentChar(c byte) bool {
	return (c >= 'a' && c <= 'z') ||
		(c >= 'A' && c <= 'Z') ||
		(c >= '0' && c <= '9') ||
		c == '-' ||
		c == '_'
}
