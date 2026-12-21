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

// maxStallDetail bounds the error text in a stall report.
const maxStallDetail = 300

// WatchHealth receives the health of the watch loop. Either callback may be
// nil. They are called one at a time and must not block.
type WatchHealth struct {
	// StallAfter is how long every watch must fail before Stalled is called
	// (default DefaultStallAfter).
	StallAfter time.Duration
	// Stalled is called after each failed watch once the watch has failed for
	// StallAfter in a row.
	Stalled func(detail string)
	// Recovered is called once after Stalled, when a watch returned messages
	// or has run StallAfter without failing.
	Recovered func()
}

// stallTracker turns watch results into WatchHealth calls.
type stallTracker struct {
	h WatchHealth

	mu           sync.Mutex
	failingSince time.Time // zero = the last watch did not fail
	stalled      bool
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
	if s.stalled {
		s.stalled = false
		if s.h.Recovered != nil {
			s.h.Recovered()
		}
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
	if s.h.Stalled != nil {
		msg := err.Error()
		if len(msg) > maxStallDetail {
			msg = msg[:maxStallDetail] + "..."
		}
		s.h.Stalled(fmt.Sprintf("sharkfin watch failing since %s: %s",
			s.failingSince.UTC().Format(time.RFC3339), msg))
	}
}

// StartWatchLoop runs WaitOnce sequentially until ctx is cancelled, pushing each
// burst into inbox and invoking onBurst (if non-nil) immediately upon arrival.
// Messages received before a watch error or cancellation are still delivered.
// onExit (if non-nil) is called each time a watch ended, before onBurst.
// health learns when the watch keeps failing and when it works again.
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
	for ctx.Err() == nil {
		stopTimer := stalls.running()
		burst, err := WaitOnce(ctx, sharkfinBin, burstWindow, stateDir)
		stopTimer()
		if err == nil {
			stalls.ok()
		}
		if onExit != nil {
			onExit()
		}
		if strings.TrimSpace(burst) != "" {
			if inbox != nil {
				inbox.Push(burst)
			}
			if onBurst != nil {
				onBurst(burst)
			}
		}
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			stalls.failed(err)
			if logf != nil {
				logf("sharkfin: watch error: %v", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(watchRetryDelay):
			}
		}
	}
}

// IsUrgentHumanMention reports whether burst contains a human message or card press
// in #human-needed or directly mentioning @agentName or @handle.
func IsUrgentHumanMention(burst, agentName, handle string) bool {
	for _, line := range strings.Split(burst, "\n") {
		idx := strings.Index(line, " (user): ")
		if idx < 0 {
			// Only match the press in the sender header, not a quoted
			// press inside another agent's message.
			header, _, _ := strings.Cut(line, ": ")
			idx = strings.Index(header, " (user) pressed ")
		}
		if idx < 0 {
			continue
		}
		if strings.Contains(line[:idx], "#human-needed ") {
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
