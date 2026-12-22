// SPDX-License-Identifier: Apache-2.0

//go:build !holdbrokenlatch

package hold

// brokenLatch is false in every real build. Only the race suite's
// holdbrokenlatch build sets it, to prove the suite fails on a latch that does
// not close admission.
const brokenLatch = false
