// SPDX-License-Identifier: Apache-2.0

package main

import "time"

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

func (h *daemonHarness) runWorkerTurn() {
	h.t.Setenv("FLOW_WORK_ITEM_ID", "wi_1")
	h.start()
	h.work()
	h.sigterm(5 * time.Second)
}
