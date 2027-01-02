// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// rotationCases are the agents with a mounted credential file.
var rotationCases = []signInCase{
	{"claude shared", "claude-agent-acp", false, true},
	{"claude profile", "claude-agent-acp", true, true},
	{"agy shared", "agy", false, true},
	{"copilot profile", "copilot", true, true},
	{"grok shared", "grok", false, true},
	{"grok profile", "grok", true, true},
}

// newRotationHarness returns a worker whose agent accepts only the sign-in
// "fresh". Its credential file holds "stale", and is replaced with rotateTo
// ("": never) shortly after the first refusal.
func newRotationHarness(t *testing.T, tc signInCase, wait, rotateTo string) workerHarness {
	t.Helper()
	setSignInWait(t, workerSignInWait) // looks often
	env, file := tc.env(t)
	if err := os.WriteFile(file, []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	env["FAKE_SIGN_IN_COPY"] = map[string]string{
		"claude-agent-acp": filepath.Join(env["ADJUTANT_CLAUDE_CONFIG_DIR"], ".credentials.json"),
		"agy":              filepath.Join(env["ADJUTANT_GEMINI_DIR"], "antigravity-cli", "antigravity-oauth-token"),
		"grok":             filepath.Join(env["ADJUTANT_GROK_CONFIG_DIR"], "auth.json"),
	}[tc.mode]
	env["ADJUTANT_WORKER_AUTH_RETRY_WAIT"] = wait
	h := newWorkerHarness(t, "rotate", env)
	if rotateTo != "" {
		rotateAfter(t, h.hookLog, file, rotateTo)
	}
	return h
}

// rotateAfter replaces file with content shortly after the worker wrote log.
func rotateAfter(t *testing.T, log, file, content string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(10 * time.Millisecond):
			}
			if _, err := os.Stat(log); err == nil {
				break
			}
		}
		time.Sleep(200 * time.Millisecond) // into the wait
		if err := os.WriteFile(file+".new", []byte(content), 0o600); err != nil {
			t.Error(err)
		}
		if err := os.Rename(file+".new", file); err != nil {
			t.Error(err)
		}
	}()
	t.Cleanup(func() { cancel(); <-done })
}

func (h workerHarness) requireTokens(t *testing.T, want string) {
	t.Helper()
	if got := strings.Join(strings.Fields(readLog(t, h.promptLog+".tokens")), " "); got != want {
		t.Errorf("the agent used the sign-ins %q, want %q", got, want)
	}
}

func TestWorkerAuthRefusalRetriesOnCredentialRotation(t *testing.T) {
	for _, tc := range rotationCases {
		t.Run(tc.name, func(t *testing.T) {
			h := newRotationHarness(t, tc, "20s", "fresh")
			requireWorker(t, h, 0, 2, "error ok", handedInLog)
			h.requireTokens(t, "stale fresh")
		})
	}
	// Refused when starting the session. With a profile, that is before the
	// worker fetches its item.
	for _, tc := range rotationCases[:2] {
		t.Run(tc.name+"/session start", func(t *testing.T) {
			env, file := tc.env(t)
			putSignIn(t, file)
			setSignInWait(t, workerSignInWait)
			env["FAKE_ACP_REFUSED_STARTS"] = "1"
			env["ADJUTANT_WORKER_AUTH_RETRY_WAIT"] = "20s"
			h := newWorkerHarness(t, "ok", env)
			rotateAfter(t, h.promptLog+".sessions", file, `{"token":"fresh-token"}`)
			requireWorker(t, h, 0, 1, "ok", handedInLog)
		})
	}
}

func TestWorkerAuthRefusalExits77WhenCredentialUnchanged(t *testing.T) {
	for _, tc := range rotationCases {
		t.Run(tc.name, func(t *testing.T) {
			h := newRotationHarness(t, tc, "150ms", "")
			requireWorker(t, h, 77, 1, "error", refusedLog)
			h.requireTokens(t, "stale")
		})
	}
	t.Run("session start", func(t *testing.T) {
		h := newWorkerHarness(t, "ok", sharedSignIn(t, map[string]string{
			"FAKE_ACP_REFUSED_STARTS": "9", "ADJUTANT_WORKER_AUTH_RETRY_WAIT": "150ms",
		}))
		requireWorker(t, h, 77, 0, "", refusedLog)
		if n := strings.Count(readLog(t, h.promptLog+".sessions"), "x"); n != 1 {
			t.Errorf("%d session starts, want 1", n)
		}
	})
	// Without a file there is nothing to wait for.
	t.Run("inline API key", func(t *testing.T) {
		h := newWorkerHarness(t, "error", map[string]string{"ADJUTANT_WORKER_AUTH_RETRY_WAIT": "1h"})
		requireWorker(t, h, 77, 1, "error", refusedLog)
	})
}

func TestWorkerAuthRefusalExits77WhenRotatedCredentialStillRejected(t *testing.T) {
	for _, tc := range rotationCases {
		t.Run(tc.name, func(t *testing.T) {
			h := newRotationHarness(t, tc, "20s", "rejected-too")
			requireWorker(t, h, 77, 2, "error error", refusedLog)
			h.requireTokens(t, "stale rejected-too")
		})
	}
}
