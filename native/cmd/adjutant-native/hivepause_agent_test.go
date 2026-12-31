// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
)

// The parts of hivepause_test.go that depend on the runtime.

// stoppedStatus is the status of a turn that an emergency stop cancelled.
const stoppedStatus = "cancelled"

// workerUntilHandIn makes the next launch a Flow worker, whose item stays at its
// step until handIn is called.
func (h *daemonHarness) workerUntilHandIn() (handIn func()) {
	h.t.Helper()
	flow := filepath.Join(h.t.TempDir(), "flow")
	if err := os.WriteFile(flow, []byte(`#!/usr/bin/env bash
[ "$3 $4" = "items get" ] || exit 1
step=stp_df_in_progress
[ ! -e "$0.handed-in" ] || step=stp_df_local_review
echo '{"id":"wi_1","current_step_id":"'"$step"'"}'
`), 0o755); err != nil {
		h.t.Fatal(err)
	}
	h.t.Setenv("FLOW_WORK_ITEM_ID", "wi_1")
	h.t.Setenv("ADJUTANT_FLOW_BIN", flow)
	return func() {
		if err := os.WriteFile(flow+".handed-in", nil, 0o600); err != nil {
			h.t.Fatal(err)
		}
	}
}
