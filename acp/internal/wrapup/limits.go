// SPDX-License-Identifier: Apache-2.0

package wrapup

import (
	"context"
	"time"
)

// Limits are the time limit of a worker and the warning before it.
type Limits struct {
	Work   context.Context // ends at the time limit
	Warn   context.Context // ends when the warning is due, at the latest with Work
	Warner *Warner
	Cancel context.CancelFunc // releases both contexts
}

// StartLimits starts the time limit of a worker now. Without one (0), both
// contexts end only with ctx or Cancel.
func StartLimits(ctx context.Context, limit time.Duration) Limits {
	start := time.Now()
	warner := NewWarner(start, limit)
	if limit <= 0 {
		work, cancel := context.WithCancel(ctx)
		return Limits{Work: work, Warn: work, Warner: warner, Cancel: cancel}
	}
	work, cancel := context.WithDeadline(ctx, start.Add(limit))
	warn, cancelWarn := context.WithDeadline(work, warner.At())
	return Limits{Work: work, Warn: warn, Warner: warner, Cancel: func() {
		cancelWarn()
		cancel()
	}}
}
