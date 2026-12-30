// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/drain"
	"github.com/Work-Fort/Adjutant/native/internal/llm"
)

type healthStatus struct {
	State    string       `json:"state"`
	Revision int64        `json:"profile_revision"`
	Ready    bool         `json:"ready"`
	Error    string       `json:"error"`
	Healthy  *bool        `json:"healthy"`
	Reason   drain.Reason `json:"unhealthy_reason"`
	Since    time.Time    `json:"unhealthy_since"`
	Detail   string       `json:"unhealthy_detail"`
}

func (h *daemonHarness) health() healthStatus {
	h.t.Helper()
	code, out, errOut := drainCLI("--status", "--json")
	var s healthStatus
	if err := json.Unmarshal([]byte(out), &s); code != 0 || err != nil || s.Healthy == nil {
		h.t.Fatalf("status: code=%d out=%q err=%q", code, out, errOut)
	}
	return s
}

// waitHealth waits for reason ("" = healthy) on an agent that stays ready.
func (h *daemonHarness) waitHealth(reason drain.Reason) healthStatus {
	h.t.Helper()
	h.waitFor("health "+string(reason), func() bool { s := h.health(); return s.Ready && s.Reason == reason })
	return h.requireHealth(reason)
}

func (h *daemonHarness) requireHealth(reason drain.Reason) healthStatus {
	h.t.Helper()
	s := h.health()
	if !s.Ready || s.Error != "" || *s.Healthy != (reason == "") || s.Reason != reason || s.Since.IsZero() != *s.Healthy || (s.Detail == "") != *s.Healthy {
		h.t.Fatalf("status %+v (healthy %t), want ready without error, reason %q", s, *s.Healthy, reason)
	}
	return s
}

// failWith makes every request fail with an HTTP status, or work again if it is 0.
func (h *daemonHarness) failWith(status int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.failCode = status
}

func TestHealthSignIn(t *testing.T) {
	retryEvery(t, 20*time.Millisecond)
	h := startDaemon(t, nil)
	h.requireHealth("")
	h.failWith(http.StatusUnauthorized)
	h.work()
	first := h.waitHealth(drain.ReasonSignIn)
	h.deliver("held.msg", "held")
	h.waitFor("a retry", func() bool { return h.countPrompts("held") > 0 })
	h.hold()
	h.failWith(0)
	// The next retry starts and is held. A request that was already in
	// flight when failWith(0) ran still fails and is not held, so wait for a
	// held request and for every other turn to be done.
	h.waitFor("retry in progress", func() bool {
		return h.heldRequests() > 0 && len(h.prompts()) == h.turnsDone()+1
	})
	if s := h.requireHealth(drain.ReasonSignIn); !s.Since.Equal(first.Since) {
		t.Errorf("since moved from %s to %s", first.Since, s.Since)
	}
	h.release()
	h.waitHealth("")
	h.sigterm(5 * time.Second)
}

func TestHealthAfterThreeFailedPrompts(t *testing.T) {
	for reason, status := range map[drain.Reason]int{
		drain.ReasonPromptFailed: http.StatusInternalServerError,
	} {
		t.Run(string(reason), func(t *testing.T) {
			h := startDaemon(t, nil)
			h.failWith(status)
			h.work()
			h.work()
			h.failWith(0)
			h.hold()
			h.deliver("held.msg", "held")
			h.waitPrompts(3)
			h.requireHealth("") // two failures are not enough
			h.release()
			h.waitFor("held turn", func() bool { return h.turnsDone() == 3 })

			h.failWith(status)
			for range 3 {
				h.work()
			}
			h.waitHealth(reason)
			h.failWith(0)
			h.work()
			h.waitHealth("")
			h.sigterm(5 * time.Second)
		})
	}
}

// A handoff turn that fails, for example because the drain was cancelled, does
// not count.
func TestHealthIgnoresFailedHandoffTurn(t *testing.T) {
	h, _, _ := handoffDaemon(t, nil)
	h.start()
	h.work()
	h.failWith(http.StatusUnauthorized)
	h.drained()
	if h.turnsDone() < 2 {
		t.Fatal("no handoff turn")
	}
	h.requireHealth("")
}

func TestFailureReason(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want drain.Reason
	}{
		{fmt.Errorf("compaction request: %w", llm.ErrUnauthorized), drain.ReasonSignIn},
		{fmt.Errorf("%w after 5 attempts", llm.ErrRateLimited), drain.ReasonProviderLimit},
		{llm.ErrNoCredit, drain.ReasonProviderLimit},
		{llm.ErrContextOverflow, drain.ReasonPromptFailed},
		{errors.New("other"), drain.ReasonPromptFailed},
	} {
		if got := failureReason(tc.err); got != tc.want {
			t.Errorf("%v: %s, want %s", tc.err, got, tc.want)
		}
	}
}
