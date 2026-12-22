// SPDX-License-Identifier: Apache-2.0

// Package holdrace holds the synthetic race and canary suite for runner holds
// (part 5 of the runner interrupt, wi_7e8b88ac). The suite, in race_test.go,
// drives the real hold.Gate, holdclient.Client and holdclient.Reporter against
// a fake Flow (an httptest server speaking workfort.flow.v1 and
// workfort.adjutant.v1) and a fake Nexus, for workers and persistent agents.
// It never talks to a real Flow or Nexus.
//
// Run it with `mise run hold:race`, which also runs it once more with
// ADJUTANT_HOLD_BROKEN_LATCH=1 (the harness then never latches the gate) and
// fails unless that run fails. See docs/hold-race-suite.md.
//
// The package is the same in adjutant-acp and adjutant-native (checked by
// copy_test.go in adjutant-native).
package holdrace
