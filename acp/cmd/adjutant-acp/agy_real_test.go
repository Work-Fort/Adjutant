// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// realAgy is where the cluster VMs have the real agy.
const realAgy = "/opt/workfort/tools/bin/agy"

// TestWorkerExitsWith77ForRealAgyRejectingTheSignIn starts the real agy as a
// worker would, with made-up sign-in files that hold no real token. It is
// skipped where agy is not installed.
func TestWorkerExitsWith77ForRealAgyRejectingTheSignIn(t *testing.T) {
	if _, err := exec.LookPath(realAgy); err != nil {
		t.Skip("agy is not installed")
	}
	for _, tc := range []struct{ name, token string }{
		{"empty file", ""},
		{"random text", "this is not a token"},
		{"well-formed with invalid tokens", `{"access_token":"x","refresh_token":"y","expiry":"2020-01-01T00:00:00Z","token_type":"Bearer"}`},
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
			if code := runWithArgs(t, "--work-item", "wi_e2e", "--flow-instance", "ins_e2e"); code != 77 {
				t.Fatalf("exit code %d, want 77", code)
			}
		})
	}
}
