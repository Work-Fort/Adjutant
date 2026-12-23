// SPDX-License-Identifier: Apache-2.0

package main

import (
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/wrapup"
)

// A turn of a persistent agent that runs past its budget is stopped to warn
// the agent, stopped again at the budget, and gets a last turn. Its messages
// are not kept for a retry.
func TestTurnBudgetWarnsThenWrapsUp(t *testing.T) {
	h := startDaemon(t, map[string]string{"ADJUTANT_TURN_BUDGET": "1s", "ADJUTANT_TURN_WRAPUP": "1s"})
	h.hold()
	h.deliver("1.msg", "long-task")
	h.waitPrompts(3)
	prompts := h.prompts()
	if !strings.Contains(prompts[0], "long-task") {
		t.Fatalf("first prompt %q", prompts[0])
	}
	if !strings.Contains(prompts[1], "left of this turn's budget; the turn is stopped at ") || strings.Contains(prompts[1], "long-task") {
		t.Fatalf("warning prompt %q", prompts[1])
	}
	if !strings.Contains(prompts[2], wrapup.TurnWrapupPrompt) {
		t.Fatalf("last prompt %q", prompts[2])
	}
	h.waitFor("the end of the turn", func() bool { return h.turnsDone() == 1 })
	h.release()
	h.requireNothingLeft()
	time.Sleep(300 * time.Millisecond)
	if n := len(h.prompts()); n != 3 {
		t.Fatalf("%d prompts, want no retry of the stopped turn", n)
	}
	if got := readFile(t, h.hookLog); !strings.Contains(got, "prompt_done ok") {
		t.Errorf("hook log %q", got)
	}
	h.sigterm(5 * time.Second)
}

// Without a budget a long turn is left alone.
func TestNoTurnBudget(t *testing.T) {
	h := startDaemon(t, nil)
	h.hold()
	h.deliver("1.msg", "long-task")
	h.waitPrompts(1)
	time.Sleep(1500 * time.Millisecond)
	if n := len(h.prompts()); n != 1 {
		t.Fatalf("%d prompts without a turn budget", n)
	}
	h.release()
	h.waitFor("the end of the turn", func() bool { return h.turnsDone() == 1 })
	h.sigterm(5 * time.Second)
}
