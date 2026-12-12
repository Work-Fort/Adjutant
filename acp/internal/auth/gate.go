// SPDX-License-Identifier: GPL-3.0-or-later

package auth

import (
	"context"
	"os"
	"time"
)

// WaitForReady blocks until sentinelPath exists as a non-empty regular file (or
// returns immediately when sentinelPath is empty). When missing on initial check,
// onPending is invoked once so the caller can log operator login instructions.
func WaitForReady(ctx context.Context, sentinelPath string, pollInterval time.Duration, onPending func()) error {
	if sentinelPath == "" {
		return nil
	}
	if isReady(sentinelPath) {
		return nil
	}
	if onPending != nil {
		onPending()
	}
	if pollInterval <= 0 {
		pollInterval = 5 * time.Second
	}

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if isReady(sentinelPath) {
				return nil
			}
		}
	}
}

func isReady(path string) bool {
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	return info.Mode().IsRegular() && info.Size() > 0
}
