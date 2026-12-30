// SPDX-License-Identifier: Apache-2.0

package spawn

import (
	"errors"
	"sync/atomic"
)

// ErrIsolation is wrapped by the error of every command once the runner
// failed to drop privileges or the self-check failed (design wi_b3fc4cb1 §3:
// fail closed, no child starts).
var ErrIsolation = errors.New("isolation_setup_failed: no program is started")

var blocked atomic.Pointer[error]

// Block makes every later Tool and Runner command fail to start with an error
// wrapping ErrIsolation: after a failed drop the process may still be root or have
// only part of its new identity, so it must not start anything, not even to report
// the failure.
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
