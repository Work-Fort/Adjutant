// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"context"
	"strings"
	"sync"
	"time"
)

// BurstInbox buffers non-empty Sharkfin message bursts produced by the single
// background watch loop so bursts are never dropped while a turn is active.
type BurstInbox struct {
	mu     sync.Mutex
	bursts []string
	notify chan struct{}
}

// NewBurstInbox constructs an initialized BurstInbox.
func NewBurstInbox() *BurstInbox {
	return &BurstInbox{
		notify: make(chan struct{}, 1),
	}
}

// Push appends burst and signals Notify without blocking.
func (b *BurstInbox) Push(burst string) {
	if strings.TrimSpace(burst) == "" {
		return
	}
	b.mu.Lock()
	b.bursts = append(b.bursts, burst)
	b.mu.Unlock()

	select {
	case b.notify <- struct{}{}:
	default:
	}
}

// Drain removes and returns all queued bursts joined by newlines, or "".
func (b *BurstInbox) Drain() string {
	b.mu.Lock()
	if len(b.bursts) == 0 {
		b.mu.Unlock()
		return ""
	}
	out := strings.Join(b.bursts, "\n")
	b.bursts = nil
	b.mu.Unlock()
	return out
}

// Notify returns a channel signalled whenever Push appends a burst.
func (b *BurstInbox) Notify() <-chan struct{} {
	return b.notify
}

// StartWatchLoop runs WaitOnce sequentially until ctx is cancelled, pushing each
// burst into inbox and invoking onBurst (if non-nil) immediately upon arrival.
func StartWatchLoop(
	ctx context.Context,
	sharkfinBin string,
	burstWindow time.Duration,
	stateDir string,
	inbox *BurstInbox,
	onBurst func(string),
	logf func(string, ...any),
) {
	for ctx.Err() == nil {
		burst, err := WaitOnce(ctx, sharkfinBin, burstWindow, stateDir)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if logf != nil {
				logf("sharkfin: watch error: %v", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Second):
			}
			continue
		}
		if strings.TrimSpace(burst) == "" {
			continue
		}
		if inbox != nil {
			inbox.Push(burst)
		}
		if onBurst != nil {
			onBurst(burst)
		}
	}
}

// IsUrgentHumanMention reports whether burst contains a human ("(user):") line
// in #human-needed or directly mentioning @agentName or @handle.
func IsUrgentHumanMention(burst, agentName, handle string) bool {
	for _, line := range strings.Split(burst, "\n") {
		idx := strings.Index(line, " (user): ")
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
