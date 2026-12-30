// SPDX-License-Identifier: Apache-2.0

package auth

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/toolfs"
)

// WaitForReady blocks until sentinelPath exists as a non-empty regular file (or
// returns immediately when sentinelPath is empty). When missing on initial check,
// onPending is invoked once so the caller can log operator login instructions.
func WaitForReady(ctx context.Context, sentinelPath string, pollInterval time.Duration, onPending func()) error {
	if sentinelPath == "" {
		return nil
	}
	if Ready(sentinelPath) {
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
			if Ready(sentinelPath) {
				return nil
			}
		}
	}
}

// Ready reports whether path is a non-empty regular file. After the privilege
// drop, a path the runner may not look at is checked as the tool user.
func Ready(path string) bool {
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrPermission) && toolfs.Split() {
		st, err := toolfs.Stat(path)
		return err == nil && st.Regular && st.Size > 0
	}
	if err != nil {
		return false
	}
	return info.Mode().IsRegular() && info.Size() > 0
}
