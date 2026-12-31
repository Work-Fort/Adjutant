// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Modes of a fake pause; "" is running.
const (
	afterTurn = "AGENT_PAUSE_MODE_AFTER_TURN"
	immediate = "AGENT_PAUSE_MODE_IMMEDIATE"
)

// fakePause is the agent's pause state in the fake Hive.
type fakePause struct {
	mode               string
	revision, lastStop uint64
	seen               uint64        // the newest revision that the runner has, from its polls
	changed            chan struct{} // closed at the next change
}

func (p *fakePause) body() map[string]any {
	out := map[string]any{"revision": strconv.FormatUint(p.revision, 10), "last_stop_revision": strconv.FormatUint(p.lastStop, 10)}
	if p.mode != "" {
		out["paused"], out["mode"] = true, p.mode
	}
	return out
}

// setPause makes the changes in modes at once: a watching runner sees only the
// last state.
func (f *handoffHive) setPause(modes ...string) {
	f.set(func() {
		if f.pause == nil {
			f.pause = &fakePause{changed: make(chan struct{})}
		}
		for _, mode := range modes {
			f.pause.revision++
			f.pause.mode = mode
			if mode == immediate {
				f.pause.lastStop = f.pause.revision
			}
		}
		close(f.pause.changed)
		f.pause.changed = make(chan struct{})
	})
}

func (f *handoffHive) watchPause(w http.ResponseWriter, r *http.Request) {
	after, err := strconv.ParseUint(r.URL.Query().Get("after_revision"), 10, 64)
	if err != nil {
		http.Error(w, "after_revision", http.StatusBadRequest)
		return
	}
	for {
		f.mu.Lock()
		if f.pause == nil {
			f.mu.Unlock()
			http.NotFound(w, r)
			return
		}
		f.pause.seen = max(f.pause.seen, after)
		body, revision, changed := f.pause.body(), f.pause.revision, f.pause.changed
		f.mu.Unlock()
		if revision > after {
			_ = json.NewEncoder(w).Encode(body)
			return
		}
		select {
		case <-changed:
		case <-r.Context().Done():
			return
		}
	}
}

// waitRevision waits until the runner took the fake Hive's current state.
func (h *daemonHarness) waitRevision(hive *handoffHive) {
	h.t.Helper()
	h.waitFor("the pause state", func() (ok bool) {
		hive.set(func() { ok = hive.pause.seen == hive.pause.revision })
		return ok
	})
}

// pauseDaemon is handoffDaemon without any Flow. The name of the test makes the
// paths of the sockets too long for its own folder.
func pauseDaemon(t *testing.T) (*daemonHarness, *handoffHive) {
	t.Helper()
	dir, err := os.MkdirTemp("", "pause")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	h, hive, _ := handoffDaemon(t, map[string]string{
		"FLOW_HOLD_TARGET":      "",
		"ADJUTANT_DRAIN_SOCKET": filepath.Join(dir, "drain.sock"),
		"ADJUTANT_TOOLS_SOCKET": filepath.Join(dir, "tools.sock"),
	})
	if os.Getenv("FLOW_URL") != "" {
		t.Fatal("FLOW_URL is set")
	}
	return h, hive
}

// requireQuiet fails if the agent gets another prompt than the first n.
func (h *daemonHarness) requireQuiet(n int) {
	h.t.Helper()
	time.Sleep(300 * time.Millisecond)
	if got := len(h.prompts()); got != n {
		h.t.Fatalf("%d prompts while paused, want %d", got, n)
	}
}

func (h *daemonHarness) waitTurns(n int, status string) {
	h.t.Helper()
	h.waitFor("the end of turn "+strconv.Itoa(n), func() bool { return h.turnsDone() >= n })
	lines := strings.Split(strings.TrimSpace(readFile(h.t, h.hookLog)), "\n")
	if got := lines[n-1]; len(lines) != n || got != "prompt_done "+status {
		h.t.Fatalf("turns %q, want %d and the last one %s", lines, n, status)
	}
}

// requireNew checks what prompt i, and not an earlier one, gave the agent.
func (h *daemonHarness) requireNew(i int, want, not string) {
	h.t.Helper()
	h.waitPrompts(i + 1)
	if h.newIn(i, want) == 0 || h.newIn(i, not) != 0 {
		h.t.Fatalf("prompt %d has to have %q and not %q:\n%s", i, want, not, h.prompts()[i])
	}
}

// Pauses come from Hive alone: neither runner has a FLOW_URL.
func TestEmbeddedFortNoFlowAndEphemeralWorkerStopResume(t *testing.T) {
	t.Run("persistent agent", func(t *testing.T) {
		h, hive := pauseDaemon(t)
		hive.setPause("")
		h.start()
		h.work()

		// After the turn: the running one finishes, the next one waits.
		h.hold()
		h.deliver("one.msg", "burst-one")
		h.waitPrompts(2)
		hive.setPause(afterTurn)
		h.waitRevision(hive)
		h.requireQuiet(2)
		if h.turnsDone() != 1 {
			t.Fatal("an after-turn pause ended the running turn")
		}
		h.release()
		h.waitTurns(2, "ok")
		h.deliver("two.msg", "burst-two")
		h.requireQuiet(2)
		hive.setPause("")
		h.requireNew(2, "burst-two", "burst-one")
		h.waitTurns(3, "ok")

		// Emergency stop: the running turn is cancelled and not resumed.
		h.hold()
		h.deliver("three.msg", "burst-three")
		h.waitPrompts(4)
		hive.setPause(immediate)
		h.waitTurns(4, stoppedStatus)
		h.release()
		h.deliver("four.msg", "burst-four")
		h.requireQuiet(4)
		hive.setPause("")
		h.requireNew(4, "burst-four", "burst-three")
		h.waitTurns(5, "ok")

		// A stop and its resume between two polls: the runner sees only that it
		// runs, and still cancels the turn from before the stop.
		h.hold()
		h.deliver("five.msg", "burst-five")
		h.waitPrompts(6)
		hive.setPause(immediate, "")
		h.waitTurns(6, stoppedStatus)
		h.release()
		h.deliver("six.msg", "burst-six")
		h.requireNew(6, "burst-six", "burst-five")
		h.waitTurns(7, "ok")

		// A stop while the agent is idle cancels no turn.
		hive.setPause(immediate)
		h.waitRevision(hive)
		hive.setPause("")
		h.waitRevision(hive)
		h.deliver("idle.msg", "burst-idle")
		h.requireNew(7, "burst-idle", "burst-six")
		h.waitTurns(8, "ok")
		h.sigterm(5 * time.Second)

		// A pause that began while the runner was down latches at boot.
		hive.setPause(immediate)
		h.launch()
		h.waitRevision(hive)
		h.deliver("seven.msg", "burst-seven")
		h.requireQuiet(8)
		hive.setPause("")
		h.requireNew(8, "burst-seven", "burst-idle")
		h.waitTurns(9, "ok")
		h.sigterm(5 * time.Second)
	})

	t.Run("ephemeral worker", func(t *testing.T) {
		h, hive := pauseDaemon(t)
		handIn := h.workerUntilHandIn()
		hive.setPause(immediate)
		h.hold()
		h.launch()
		h.waitRevision(hive)
		h.requireQuiet(0) // paused before it booted: no session, no turn
		hive.setPause("")
		h.waitPrompts(1)

		hive.setPause(afterTurn)
		h.waitRevision(hive)
		h.requireQuiet(1)
		h.release()
		h.waitTurns(1, "ok")
		h.requireQuiet(1)
		h.hold()
		hive.setPause("")
		h.waitPrompts(2)

		hive.setPause(immediate)
		h.waitTurns(2, stoppedStatus)
		h.requireQuiet(2)
		select {
		case code := <-h.exit:
			h.exit = nil
			t.Fatalf("the worker exited with %d on the emergency stop", code)
		default:
		}
		h.release()
		h.hold()
		hive.setPause("")
		h.requireNew(2, "All work was stopped by an emergency stop", "\x00")
		handIn()
		h.release()
		code := <-h.exit
		h.exit = nil
		if code != 0 || len(h.prompts()) != 3 {
			t.Fatalf("exit code %d after %d prompts", code, len(h.prompts()))
		}
	})
}
