// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"context"
	"strings"
	"time"
)

// StartWatchLoop runs WaitOnce sequentially until ctx is cancelled, pushing each
// burst into inbox and invoking onBurst (if non-nil) immediately upon arrival.
// Messages received before a watch error or cancellation are still delivered.
// onExit (if non-nil) is called each time a watch ended, before onBurst.
func StartWatchLoop(
	ctx context.Context,
	sharkfinBin string,
	burstWindow time.Duration,
	stateDir string,
	inbox *BurstInbox,
	onBurst func(string),
	onExit func(),
	logf func(string, ...any),
) {
	for ctx.Err() == nil {
		burst, err := WaitOnce(ctx, sharkfinBin, burstWindow, stateDir)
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
			if logf != nil {
				logf("sharkfin: watch error: %v", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Second):
			}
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
