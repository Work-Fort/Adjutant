// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/flowclient/flowtest"
	"github.com/Work-Fort/Adjutant/native/internal/idle"
)

// stateSink collects the agent.state_changed events of the runner.
type stateSink struct {
	mu     sync.Mutex
	states []map[string]any
}

func newStateSink(t *testing.T) (*stateSink, string) {
	t.Helper()
	s := &stateSink{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var ev struct {
			Type string         `json:"type"`
			Data map[string]any `json:"data"`
		}
		if json.Unmarshal(body, &ev) == nil && ev.Type == "agent.state_changed" {
			s.mu.Lock()
			s.states = append(s.states, ev.Data)
			s.mu.Unlock()
		}
	}))
	t.Cleanup(srv.Close)
	return s, srv.URL
}

func (s *stateSink) last() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.states) == 0 {
		return nil
	}
	return s.states[len(s.states)-1]
}

// sleepDaemon is a persistent runner with Flow and a Hive that keeps a wake
// spec, so it may sleep after sleepAfter.
func sleepDaemon(t *testing.T, sleepAfter string, flow, wakeable bool) (*daemonHarness, *handoffHive, *syncBuffer, *stateSink) {
	t.Helper()
	sink, url := newStateSink(t)
	env := map[string]string{
		idle.Env:                  sleepAfter,
		"ADJUTANT_WEBHOOK_URLS":   url,
		"ADJUTANT_WEBHOOK_EVENTS": "agent.state_changed",
	}
	if flow {
		f := flowtest.New(t)
		f.Keepalive = true
		for k, v := range f.Env() {
			env[k] = v
		}
	}
	h, hive, logs := handoffDaemon(t, env)
	hive.set(func() { hive.wakeable = wakeable })
	return h, hive, logs, sink
}

func (h *daemonHarness) waitExit(limit time.Duration) int {
	h.t.Helper()
	select {
	case code := <-h.exit:
		h.exit = nil
		return code
	case <-time.After(limit):
		h.t.Fatalf("runner still up after %s", limit)
		return 0
	}
}

func (h *daemonHarness) requireUp(d time.Duration) {
	h.t.Helper()
	select {
	case code := <-h.exit:
		h.exit = nil
		h.t.Fatalf("runner exited with %d", code)
	case <-time.After(d):
	}
}

func TestSleepAfterIdle(t *testing.T) {
	h, hive, logs, sink := sleepDaemon(t, "2s", true, true)
	h.agentSaves(noteContent)
	h.start()
	h.work()
	if code := h.waitExit(15 * time.Second); code != idle.ExitCode {
		t.Fatalf("exit code %d, want %d", code, idle.ExitCode)
	}
	// It drained as `adjutant drain` does: the handoff turn wrote the note.
	if hive.note() != noteContent {
		t.Fatalf("note %q", hive.note())
	}
	h.requireSent(1, handoffMarker)
	got := sink.last()
	if got["state"] != "stopped" || got["reason"] != idle.Reason || got["previous_state"] != "drained" {
		t.Fatalf("last state event %v", got)
	}
	out := logs.String()
	for _, want := range []string{"sleep: idle; the runner goes to sleep at", "sleep: idle for 1 minute; draining to go to sleep", "sleep: going to sleep after 1 minute idle; exiting with code 75"} {
		if !strings.Contains(out, want) {
			t.Errorf("log lacks %q", want)
		}
	}
	if n := strings.Count(out, "sleep: idle; the runner goes to sleep at"); n != 2 {
		// once after the boot, once after the work turn
		t.Errorf("the timer started counting %d times", n)
	}
}

// A message during the sleep drain cancels it: the runner carries on, answers
// it, and sleeps only after it was idle again.
func TestSleepCancelledByMessage(t *testing.T) {
	h, _, logs, _ := sleepDaemon(t, "2s", true, true)
	h.start()
	h.work()
	h.hold() // the handoff turn of the sleep drain does not end
	h.waitPrompts(2)
	h.requireSent(1, handoffMarker)
	h.deliverFrom("late.msg", "x", 2, "a", "agent", "late-message")
	h.release()
	h.waitFor("the turn with the message", func() bool {
		for _, p := range h.prompts() {
			if strings.Contains(p, "late-message") {
				return true
			}
		}
		return false
	})
	if !strings.Contains(logs.String(), "a message or wake arrived during the sleep drain; not going to sleep") {
		t.Fatal("the cancel was not logged")
	}
	if code := h.waitExit(15 * time.Second); code != idle.ExitCode {
		t.Fatalf("exit code %d", code)
	}
}

func TestNoSleepWithoutFlowOrWakeSpec(t *testing.T) {
	for _, tc := range []struct {
		name           string
		flow, wakeable bool
		why            string
	}{
		{"no FLOW_URL", false, true, "FLOW_URL is not set"},
		{"no wake spec", true, false, "does not mark the agent as wakeable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _, logs, _ := sleepDaemon(t, "200ms", tc.flow, tc.wakeable)
			h.start()
			h.work()
			h.requireUp(time.Second)
			if n := strings.Count(logs.String(), "but the runner never sleeps: "); n != 1 || !strings.Contains(logs.String(), tc.why) {
				t.Fatalf("logged %d times; log:\n%s", n, logs.String())
			}
			h.sigterm(5 * time.Second)
		})
	}
}

// A running background job keeps the runner awake; its end starts a turn, and
// the runner sleeps only after it was idle again.
func TestSleepWaitsForBackgroundJob(t *testing.T) {
	h, _, logs, _ := sleepDaemon(t, "1s", true, true)
	h.start()
	h.startJob("sleep 3")
	h.requireUp(2 * time.Second)
	if code := h.waitExit(20 * time.Second); code != idle.ExitCode {
		t.Fatalf("exit code %d", code)
	}
	if !strings.Contains(strings.Join(h.prompts(), "\n"), jobMarker) {
		t.Fatalf("the job's end was not delivered before the sleep; log:\n%s", logs.String())
	}
}

// Off by default: no sleep, nothing logged.
func TestNoSleepByDefault(t *testing.T) {
	h, _, logs, _ := sleepDaemon(t, "", true, true)
	h.start()
	h.requireUp(500 * time.Millisecond)
	if strings.Contains(logs.String(), "sleep:") {
		t.Fatalf("log:\n%s", logs.String())
	}
	h.sigterm(5 * time.Second)
}
