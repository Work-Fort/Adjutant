// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/acpclient"
	"github.com/Work-Fort/Adjutant/acp/internal/drain"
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

// setFake makes session/new ("broken") or prompts ("fail") fail with rpcErr,
// or work again if it is "".
func (h *daemonHarness) setFake(name, rpcErr string) {
	h.t.Helper()
	path := filepath.Join(h.root, name)
	if rpcErr == "" {
		if err := os.Remove(path); err != nil {
			h.t.Fatal(err)
		}
		return
	}
	if err := os.WriteFile(path+".new", []byte(rpcErr), 0o600); err != nil {
		h.t.Fatal(err)
	}
	if err := os.Rename(path+".new", path); err != nil {
		h.t.Fatal(err)
	}
}

const (
	authError   = `{"code":-32000,"message":"Authentication required: key sk-ant-LEAK"}`
	quotaError  = `{"code":-32003,"message":"You have hit your weekly limit","data":{"errorKind":"rate_limit"}}`
	promptError = `{"code":-32603,"message":"Internal error"}`
)

func TestHealthSignIn(t *testing.T) {
	retryEvery(t, 20*time.Millisecond)
	h := startDaemon(t, nil)
	h.waitHealth("")
	h.setFake("fail", authError)
	h.work()
	first := h.waitHealth(drain.ReasonSignIn)
	if strings.Contains(first.Detail, "LEAK") || !strings.Contains(first.Detail, "Authentication required") {
		t.Errorf("detail %q", first.Detail)
	}

	// The next session starts, but only the completed turn counts.
	h.hold()
	h.setFake("fail", "")
	time.Sleep(300 * time.Millisecond) // the next retry starts and is held
	if len(h.prompts()) != h.turnsDone()+1 {
		t.Fatal("no retry in progress")
	}
	if s := h.requireHealth(drain.ReasonSignIn); !s.Since.Equal(first.Since) {
		t.Errorf("since moved from %s to %s", first.Since, s.Since)
	}
	h.release()
	h.waitHealth("")
	h.sigterm(5 * time.Second)
}

func TestHealthAfterThreeFailedPrompts(t *testing.T) {
	for reason, rpcErr := range map[drain.Reason]string{
		drain.ReasonPromptFailed: promptError,
	} {
		t.Run(string(reason), func(t *testing.T) {
			h := startDaemon(t, map[string]string{"ADJUTANT_PREEMPT_GRACE": "0s"})
			h.waitHealth("")
			h.setFake("fail", rpcErr)
			h.work()
			h.work()

			// A turn cut off by an urgent mention does not count. The second
			// prompt is sent after the first was dealt with.
			h.setFake("fail", "")
			h.hold()
			h.deliver("held.msg", "[#x#1] a (agent): held")
			h.waitPrompts(3)
			h.deliver("urgent.msg", "[#x#2] kazw (user): @tester urgent-now")
			h.waitPrompts(4)
			h.requireHealth("")

			// Nor does it reset: the turn after it is cut off as well, then a
			// third one fails.
			h.setFake("fail", rpcErr)
			h.deliver("urgent2.msg", "[#x#3] kazw (user): @tester urgent-again")
			h.waitHealth(reason)

			h.release()
			h.setFake("fail", "")
			h.work()
			h.waitHealth("")
			h.sigterm(5 * time.Second)
		})
	}
}

func TestHealthIdleTimeouts(t *testing.T) {
	h := startDaemon(t, map[string]string{"ADJUTANT_IDLE_TURN_TIMEOUT": "200ms"})
	h.waitHealth("")
	h.hold()
	for range 3 {
		h.work()
	}
	if s := h.waitHealth(drain.ReasonPromptFailed); !strings.Contains(s.Detail, "idle timeout") {
		t.Errorf("detail %q", s.Detail)
	}
}

func TestHealthLaterSessionStartFails(t *testing.T) {
	h := startDaemon(t, nil)
	h.waitHealth("")
	h.setFake("fail", promptError)
	h.work() // ends the session
	h.setFake("fail", "")
	h.setFake("broken", promptError)
	h.deliver("1.msg", "[#x#1] a (agent): patient")
	h.waitHealth(drain.ReasonStartFailed)

	h.setFake("broken", "")
	h.hold()
	h.deliver("2.msg", "[#x#1] a (agent): next") // ends the wait for a retry
	h.waitPrompts(2)
	h.requireHealth(drain.ReasonStartFailed)
	h.release()
	h.waitHealth("")
	h.sigterm(5 * time.Second)
}

func TestHealthFirstStart(t *testing.T) {
	for reason, rpcErr := range map[drain.Reason]string{
		drain.ReasonStartFailed: promptError,
		drain.ReasonSignIn:      authError,
	} {
		t.Run(string(reason), func(t *testing.T) {
			h := newDaemon(t, nil)
			h.setFake("broken", rpcErr)
			h.start()
			h.waitFor("failed start", func() bool { return h.health().Error != "" })
			if s := h.health(); s.Ready || *s.Healthy || s.Reason != reason || s.Detail != s.Error {
				t.Fatalf("status %+v", s)
			}
			h.setFake("broken", "")
			h.hold()
			h.deliver("1.msg", "[#x#1] a (agent): hello")
			h.waitPrompts(1) // the agent is ready, no turn has completed yet
			h.requireHealth("")
		})
	}
}

// With shared credentials a failed prompt is tried twice, but counts once.
func TestHealthCountsARetriedPromptOnce(t *testing.T) {
	creds := filepath.Join(t.TempDir(), "creds.json")
	if err := os.WriteFile(creds, []byte(`{"claudeAiOauth":{"accessToken":"x"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	h := startDaemon(t, map[string]string{"ADJUTANT_CLAUDE_CREDENTIALS_FILE": creds, "ANTHROPIC_API_KEY": ""})
	h.waitHealth("")
	h.setFake("fail", promptError)
	h.deliver("1.msg", "[#x#1] a (agent): one")
	h.deliver("2.msg", "[#x#2] a (agent): two")
	h.waitFor("two messages, each tried twice", func() bool { return h.turnsDone() >= 4 })
	h.setFake("fail", "")
	h.hold()
	h.deliver("3.msg", "[#x#3] a (agent): three")
	h.waitPrompts(5)
	h.requireHealth("")
}

// A turn that something else cancelled neither counts nor makes the agent healthy.
func TestHealthTurnCancelledByTheAgent(t *testing.T) {
	retryEvery(t, 20*time.Millisecond)
	h := startDaemon(t, nil)
	h.setFake("fail", authError)
	h.work()
	h.waitHealth(drain.ReasonSignIn)
	h.setFake("stop-reason", "cancelled")
	h.setFake("fail", "")
	h.waitFor("the cancelled retry", func() bool { return strings.Contains(readFile(t, h.hookLog), "ok") })
	h.hold()
	h.deliver("held.msg", "[#x#1] a (agent): held")
	h.waitFor("held prompt", func() bool { return h.countPrompts("held") > 0 }) // the cancelled turn was dealt with
	h.requireHealth(drain.ReasonSignIn)
	h.setFake("stop-reason", "")
	h.release()
	h.waitHealth("")
}

func TestHealthOfSelfStartedTurn(t *testing.T) {
	h := startDaemon(t, map[string]string{"ADJUTANT_IDLE_TURN_TIMEOUT": "400ms"})
	h.work()
	h.setFake("fail", promptError)
	h.work()
	h.work()
	h.setFake("fail", "")
	h.hold() // the prompt that gets a session stalls: the third failure
	h.work()
	h.waitHealth(drain.ReasonPromptFailed)
	h.release()
	h.work()
	h.waitHealth("")
	h.selfTurn() // one stalled self-started turn is one failure
	h.requireHooks("ok", "error", "error", "timeout", "ok", "timeout")
	h.requireHealth("")
}

func TestFailureReason(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want drain.Reason
	}{
		{&acpclient.CallError{Code: -32000, Message: "Authentication required"}, drain.ReasonSignIn},
		{&acpclient.CallError{Code: -32603, Kind: "authentication_failed"}, drain.ReasonSignIn},
		{&acpclient.CallError{Code: -32603, Kind: "unknown", Message: `API Error: 401 {"type":"authentication_error"}`}, drain.ReasonSignIn},
		{&acpclient.CallError{Code: 1, Message: "rpc error: code = Unauthenticated desc = expired"}, drain.ReasonSignIn},
		{&acpclient.CallError{Code: 1, Message: "Not logged in · Please run /login"}, drain.ReasonSignIn},
		// What the real agy answers to a sign-in it cannot use (session/new, no kind).
		{&acpclient.CallError{Code: 1, Message: "Authentication required"}, drain.ReasonSignIn}, // by text alone
		{fmt.Errorf("session/new: %w", &acpclient.CallError{Code: -32000, Message: "Authentication required"}), drain.ReasonSignIn},
		{fmt.Errorf("set model: %w", &acpclient.CallError{Code: -32000}), drain.ReasonSignIn},
		{&acpclient.CallError{Code: -32003, Message: "Quota exceeded"}, drain.ReasonProviderLimit},
		{&acpclient.CallError{Code: -32603, Kind: "overloaded"}, drain.ReasonProviderLimit},
		{&acpclient.CallError{Code: -32603, Kind: "billing_error"}, drain.ReasonProviderLimit},
		{&acpclient.CallError{Code: 1, Message: "RESOURCE_EXHAUSTED: try later"}, drain.ReasonProviderLimit},
		{&acpclient.CallError{Code: 1, Message: "HTTP 429"}, drain.ReasonProviderLimit},
		{&acpclient.CallError{Code: 1, Kind: "invalid_request", Message: "the quota tool is unknown"}, drain.ReasonPromptFailed},
		{&acpclient.CallError{Code: 1, Message: "line 401 of 429"}, drain.ReasonPromptFailed},
		{fmt.Errorf("%w: authentication required", acpclient.ErrIdleTimeout), drain.ReasonPromptFailed},
		{errors.New("acp process exited"), drain.ReasonPromptFailed},
	} {
		if got := failureReason(tc.err, drain.ReasonPromptFailed); got != tc.want {
			t.Errorf("%v: %s, want %s", tc.err, got, tc.want)
		}
	}
}

func TestTurnFailure(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	expired, cancel2 := context.WithTimeout(context.Background(), 0)
	defer cancel2()
	<-expired.Done()
	other := errors.New("other")
	for _, tc := range []struct {
		ctx  context.Context
		err  error
		want string
	}{
		{context.Background(), nil, ""},
		{cancelled, acpclient.ErrPromptCancelled, ""},
		{cancelled, context.Canceled, ""},
		{expired, acpclient.ErrPromptCancelled, "prompt timeout (1h0m0s)"},
		{expired, context.DeadlineExceeded, "prompt timeout (1h0m0s)"},
		{cancelled, acpclient.ErrIdleTimeout, "idle timeout"},
		{cancelled, other, "other"},
	} {
		got := turnFailure(tc.ctx, tc.err, time.Hour)
		if (got == nil) != (tc.want == "") || got != nil && !strings.Contains(got.Error(), tc.want) {
			t.Errorf("%v: got %v, want %q", tc.err, got, tc.want)
		}
	}
}
