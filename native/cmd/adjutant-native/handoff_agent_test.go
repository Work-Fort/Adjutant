// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
)

// The parts of handoff_test.go that depend on the runtime.

const handoffRuntime = "openai"

// refreshEnv makes the history exceed the compaction threshold at once.
var refreshEnv = map[string]string{"ADJUTANT_COMPACT_THRESHOLD": "0.0001"}

// sent returns the system prompt and the last message of request i.
func (h *daemonHarness) sent(i int) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.systems[i] + "\n" + h.seen[i]
}

func (h *daemonHarness) agentSaves(content string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.agentNote = content
}

func (h *daemonHarness) fallsBackTo(text string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.summary = text
}

func (h *daemonHarness) failTurns(on bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.fail = on
}

// forceRefresh runs a turn that compacts first, which refetches provisioning,
// and returns the index of the request after it.
func (h *daemonHarness) forceRefresh() int {
	h.fallsBackTo("compacted")
	h.work()
	return len(h.prompts()) - 1
}

// becomeWorker makes the next start a Flow worker. Its item is handed in after
// the first turn.
func (h *daemonHarness) becomeWorker() {
	h.t.Helper()
	dir := h.t.TempDir()
	flow := filepath.Join(dir, "flow")
	if err := os.WriteFile(flow, []byte(`#!/usr/bin/env bash
[ "$3 $4" = "items get" ] || exit 1
echo x >> "$0.reads"
step=stp_df_in_progress
[ "$(wc -l < "$0.reads")" -eq 1 ] || step=stp_df_local_review
echo '{"id":"wi_1","current_step_id":"'"$step"'"}'
`), 0o755); err != nil {
		h.t.Fatal(err)
	}
	h.t.Setenv("FLOW_WORK_ITEM_ID", "wi_1")
	h.t.Setenv("ADJUTANT_FLOW_BIN", flow)
}

func (h *daemonHarness) runWorkerTurn() {
	h.t.Helper()
	h.becomeWorker()
	h.launch()
	code := <-h.exit
	h.exit = nil
	if code != 0 || len(h.prompts()) != 1 {
		h.t.Fatalf("exit code %d after %d prompts", code, len(h.prompts()))
	}
}
