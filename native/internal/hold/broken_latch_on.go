// SPDX-License-Identifier: Apache-2.0

//go:build holdbrokenlatch

package hold

// brokenLatch breaks Latch on purpose: it never closes admission. Test-only
// (go test -tags holdbrokenlatch); the race suite must fail with it.
const brokenLatch = true
