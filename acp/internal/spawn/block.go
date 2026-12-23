// SPDX-License-Identifier: Apache-2.0

package spawn

import (
	"errors"
	"sync/atomic"
)

// ErrIsolation is wrapped by the error of every Tool command once the runner
// failed to drop privileges or the self-check failed (design wi_b3fc4cb1 §3:
// fail closed, no tool spawns).
var ErrIsolation = errors.New("isolation_setup_failed: tools are not started")

var blocked atomic.Pointer[error]

// Block makes every later Tool command fail to start with an error wrapping
// ErrIsolation. Runner helpers are not affected, so the runner can still
// report the failure to Flow.
func Block(cause error) {
	err := errors.Join(ErrIsolation, cause)
	blocked.Store(&err)
}

// Blocked returns the error set by Block, or nil.
func Blocked() error {
	if p := blocked.Load(); p != nil {
		return *p
	}
	return nil
}

// unblockForTest clears Block (tests only).
func unblockForTest() { blocked.Store(nil) }
