// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"
)

// The parts of handoff_test.go that depend on the runtime.

const handoffRuntime = "acp"

var refreshEnv map[string]string

// sent returns prompt i as the agent received it.
func (h *daemonHarness) sent(i int) string {
	var req struct {
		Params struct {
			Prompt []struct{ Text string }
		}
	}
	if err := json.Unmarshal([]byte(h.prompts()[i]), &req); err != nil {
		h.t.Fatal(err)
	}
	return req.Params.Prompt[0].Text
}

func (h *daemonHarness) writeFake(name string, v any) {
	data, err := json.Marshal(v)
	if err == nil {
		err = os.WriteFile(filepath.Join(h.root, name), data, 0o600)
	}
	if err != nil {
		h.t.Fatal(err)
	}
}

// agentSaves makes the agent reply with content as its note to a handoff
// prompt (and try the hive CLI first, which has no writer proof).
func (h *daemonHarness) agentSaves(content string) {
	h.writeFake("agent-note", content)
}

func (h *daemonHarness) fallsBackTo(text string) { h.writeFake("final-text", text) }

func (h *daemonHarness) failTurns(on bool) {
	if on {
		h.writeFake("fail", true)
	} else if err := os.Remove(filepath.Join(h.root, "fail")); err != nil {
		h.t.Fatal(err)
	}
}

// forceRefresh makes the runner open a new session, which refetches
// provisioning, and returns the index of its first prompt.
func (h *daemonHarness) forceRefresh() int {
	h.failTurns(true)
	h.work()
	h.failTurns(false)
	h.work()
	return len(h.prompts()) - 1
}

func (h *daemonHarness) runWorkerTurn() {
	h.t.Setenv("FLOW_WORK_ITEM_ID", "wi_e2e")
	h.t.Setenv("FAKE_FLOW_HANDS_IN", "1") // this fake agent cannot
	exit := make(chan int, 1)
	go func() { exit <- runWithArgs(h.t) }()
	select {
	case code := <-exit:
		if code != 0 {
			h.t.Fatalf("worker exit %d", code)
		}
	case <-time.After(15 * time.Second):
		h.t.Fatal("worker did not finish")
	}
}
