// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// realAgy is where the cluster VMs have the real agy.
const realAgy = "/opt/workfort/tools/bin/agy"

// TestWorkerExitsWith77ForRealAgyRejectingTheSignIn starts the real agy as a
// worker would, with made-up sign-in files that hold no real token. It is
// opt-in (ADJUTANT_TEST_REAL_AGY=1) because it starts the real program, which
// may use the network.
//
// What the real agy answered (2026-12-20) and which rule gave 77:
//   - empty file: the runner's own check; it waits for a sign-in and never
//     starts agy ("the sign-in is missing").
//   - random text, and JSON with guessed fields (also `{}`, with an expiry far
//     in the future): agy answers within a second to session/new with ACP
//     error -32000 "Authentication required" (no error kind); failureReason
//     matches the code (acpAuthRequired). The answer is the same for every
//     file content tried, so agy does not seem to check the file's structure,
//     and these cases do not show how it answers a sign-in that Google refuses:
//     that needs a real, revoked sign-in, which must not be read or copied.
func TestWorkerExitsWith77ForRealAgyRejectingTheSignIn(t *testing.T) {
	if os.Getenv("ADJUTANT_TEST_REAL_AGY") != "1" {
		t.Skip("set ADJUTANT_TEST_REAL_AGY=1 to start the real agy")
	}
	if _, err := exec.LookPath(realAgy); err != nil {
		t.Skip("agy is not installed")
	}
	const answered = "the provider answered: acp session/new error -32000: Authentication required"
	for _, tc := range []struct{ name, token, wantLog string }{
		{"empty file", "", "the sign-in is missing"},
		{"random text", "this is not a token", answered},
		{"json with guessed fields", `{"access_token":"x","refresh_token":"y","expiry":"2020-01-01T00:00:00Z","token_type":"Bearer"}`, answered},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newWorkerHarness(t, "ok", nil)
			gem := filepath.Join(h.root, "gemini")
			if err := os.MkdirAll(filepath.Join(gem, "antigravity-cli"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(gem, "antigravity-cli", "antigravity-oauth-token"), []byte(tc.token), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("HOME", filepath.Join(h.root, "home"))
			t.Setenv("ADJUTANT_WORKER_TIMEOUT", "5s") // an empty file is "no sign-in yet": the worker waits for it
			t.Setenv("ADJUTANT_ACP_MODE", "agy")
			t.Setenv("ADJUTANT_ACP_BIN", realAgy)
			t.Setenv("ADJUTANT_GEMINI_DIR", gem)
			var logs bytes.Buffer
			log.SetOutput(&logs)
			defer log.SetOutput(os.Stderr)
			code := runWithArgs(t, "--work-item", "wi_e2e", "--flow-instance", "ins_e2e")
			if code != 77 || !strings.Contains(logs.String(), tc.wantLog) {
				t.Fatalf("exit code %d, want 77 with %q in the log:\n%s", code, tc.wantLog, logs.String())
			}
		})
	}
}
