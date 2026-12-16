// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	refusedLog  = "the provider rejected the sign-in or API key; work item wi_e2e was NOT handed in; exiting with code 77"
	noSignInLog = "the sign-in is missing; work item wi_e2e was NOT handed in; exiting with code 77"
)

// sharedSignIn returns env for a shared Claude sign-in, with more added to it.
func sharedSignIn(t *testing.T, more map[string]string) map[string]string {
	t.Helper()
	shared := filepath.Join(t.TempDir(), ".credentials.json")
	if err := os.WriteFile(shared, []byte(`{"claudeAiOauth":{"accessToken":"tok"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"ANTHROPIC_API_KEY": "", "ADJUTANT_CLAUDE_CREDENTIALS_FILE": shared}
	for k, v := range more {
		env[k] = v
	}
	return env
}

func TestWorkerExitCodeOfFailedTurns(t *testing.T) {
	for _, tc := range []struct {
		name, mode string
		shared     bool
		env        map[string]string
		code       int
		prompts    int
		hooks, log string
	}{
		{"API key refused", "error", false, nil, 77, 1, "error", refusedLog},
		{"refused by error kind", "error", false, map[string]string{"FAKE_ACP_ERROR": `{"code":-32603,"message":"Internal error","data":{"errorKind":"authentication_failed"}}`}, 77, 1, "error", refusedLog},
		{"shared sign-in refused twice", "error", true, nil, 77, 2, "error error", refusedLog},
		{"refused after the hand-in", "errlate", false, nil, 0, 1, "error", handedInLog},
		{"shared sign-in refused after the hand-in", "errlate", true, nil, 0, 1, "error", handedInLog},
		{"provider limit", "error", false, map[string]string{"FAKE_ACP_ERROR": `{"code":-32603,"message":"Internal error","data":{"errorKind":"rate_limit"}}`}, 1, 1, "error", "prompt failed; work item wi_e2e was NOT handed in"},
		{"provider limit with a shared sign-in", "error", true, map[string]string{"FAKE_ACP_ERROR": `{"code":-32003,"message":"quota"}`}, 1, 2, "error error", "prompt failed; work item wi_e2e was NOT handed in"},
		{"session refused", "ok", false, map[string]string{"FAKE_ACP_REFUSED_STARTS": "9"}, 77, 0, "", refusedLog},
		{"session refused twice with a shared sign-in", "ok", true, map[string]string{"FAKE_ACP_REFUSED_STARTS": "2"}, 77, 0, "", refusedLog},
		{"session refused once with a shared sign-in", "ok", true, map[string]string{"FAKE_ACP_REFUSED_STARTS": "1"}, 0, 1, "ok", handedInLog},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := tc.env
			if tc.shared {
				env = sharedSignIn(t, env)
			}
			h := newWorkerHarness(t, tc.mode, env)
			requireWorker(t, h, tc.code, tc.prompts, tc.hooks, tc.log)
		})
	}
}

// The runner waits for the sentinel, not for the file it copies.
func TestWorkerGivesUpOnMissingSignIn(t *testing.T) {
	for name, content := range map[string]*string{"missing": nil, "empty": new(string)} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			shared, sentinel := filepath.Join(dir, "shared.json"), filepath.Join(dir, "sentinel")
			if err := os.WriteFile(sentinel, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			if content != nil {
				if err := os.WriteFile(shared, []byte(*content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			requireWorker(t, newWorkerHarness(t, "ok", map[string]string{
				"ANTHROPIC_API_KEY":                "",
				"ADJUTANT_CLAUDE_CREDENTIALS_FILE": shared,
				"ADJUTANT_AUTH_SENTINEL":           sentinel,
			}), 77, 0, "", noSignInLog)
		})
	}
}

// A missing agent is not a missing sign-in.
func TestWorkerMissingAgentExitsOne(t *testing.T) {
	requireWorker(t, newWorkerHarness(t, "ok", map[string]string{"ADJUTANT_ACP_BIN": "/nonexistent/acp"}), 1, 0, "", "missing or not a file")
}

func TestWorkerOnProfileWithRefusedSignIn(t *testing.T) {
	for name, tc := range map[string]struct {
		refused string
		code    int
		want    string
	}{
		"once":  {"1", 0, handedInLog},
		"twice": {"2", 77, refusedLog},
	} {
		t.Run(name, func(t *testing.T) {
			d := newProfileDaemon(t, claudeProfile("", "claude", 3), nil)
			share, hive := os.Getenv("ADJUTANT_AUTH_SHARE_DIR"), os.Getenv("HIVE_URL")
			h := newWorkerHarness(t, "ok", map[string]string{"FAKE_ACP_REFUSED_STARTS": tc.refused})
			t.Setenv("ADJUTANT_AUTH_SHARE_DIR", share)
			t.Setenv("HIVE_URL", hive)
			code := runWithArgs(t, "--work-item", "wi_e2e")
			lines := strings.Split(strings.TrimSpace(d.logs.String()), "\n")
			if last := lines[len(lines)-1]; code != tc.code || !strings.Contains(last, tc.want) {
				t.Fatalf("exit code %d, last log line %q; want %d, %q", code, last, tc.code, tc.want)
			}
			if n := strings.Count(readLog(t, h.promptLog+".sessions"), "x"); n != 2 {
				t.Errorf("%d session starts, want 2", n)
			}
		})
	}
}
