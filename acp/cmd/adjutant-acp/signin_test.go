// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

const (
	refusedLog  = "the provider rejected the sign-in or API key; work item wi_e2e was NOT handed in; exiting with code 77"
	noSignInLog = "the sign-in is missing; work item wi_e2e was NOT handed in; exiting with code 77"
	limitLog    = "the provider's rate limit or quota is used up; work item wi_e2e was NOT handed in; exiting with code 80"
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
		{"provider limit", "error", false, map[string]string{"FAKE_ACP_ERROR": `{"code":-32603,"message":"Internal error","data":{"errorKind":"rate_limit"}}`}, 80, 1, "error", limitLog},
		// No re-sync of the shared sign-in: it would not help.
		{"provider limit with a shared sign-in", "error", true, map[string]string{"FAKE_ACP_ERROR": `{"code":-32003,"message":"quota"}`}, 80, 1, "error", limitLog},
		{"provider limit after the hand-in", "errlate", true, map[string]string{"FAKE_ACP_ERROR": `{"code":-32003,"message":"quota"}`}, 0, 1, "error", handedInLog},
		{"session start limited", "ok", true, map[string]string{"FAKE_ACP_LIMITED_FROM": "1"}, 80, 0, "", limitLog},
		{"session restart limited", "error", true, map[string]string{"FAKE_ACP_LIMITED_FROM": "2"}, 80, 1, "error", limitLog},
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

// setSignInWait replaces the time a worker waits for a missing sign-in.
func setSignInWait(t *testing.T, wait time.Duration) {
	savedWait, savedPoll := workerSignInWait, workerSignInPoll
	workerSignInWait, workerSignInPoll = wait, 10*time.Millisecond
	t.Cleanup(func() { workerSignInWait, workerSignInPoll = savedWait, savedPoll })
}

// signInCase is a way to give an agent its sign-in.
type signInCase struct {
	name, mode string
	profile    bool // from Hive
	shared     bool // copied from a shared folder
}

var signInCases = []signInCase{
	{"copilot profile", "copilot", true, true},
	{"claude own folder", "claude-agent-acp", false, false},
	{"claude shared", "claude-agent-acp", false, true},
	{"claude profile", "claude-agent-acp", true, true},
	{"agy own folder", "agy", false, false},
	{"agy shared", "agy", false, true},
	{"agy profile", "agy", true, true},
	{"agy profile own", "agy", true, false},
	{"grok own folder", "grok", false, false},
	{"grok shared", "grok", false, true},
	{"grok profile", "grok", true, true},
	{"grok profile own", "grok", true, false},
}

// env returns the environment for the case and the path of the sign-in file,
// which does not exist yet.
func (c signInCase) env(t *testing.T) (env map[string]string, file string) {
	t.Helper()
	root := t.TempDir()
	own := map[string]string{
		"copilot":          "github-token",
		"claude-agent-acp": filepath.Join(root, "claude", ".credentials.json"),
		"agy":              filepath.Join(root, "gemini", "antigravity-cli", "antigravity-oauth-token"),
		"grok":             filepath.Join(root, "grok", "auth.json"),
	}[c.mode]
	file = own
	if c.shared {
		file = filepath.Join(root, "share", "ref", filepath.Base(own))
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	env = map[string]string{
		"ADJUTANT_ACP_MODE":            c.mode,
		"ANTHROPIC_API_KEY":            "",
		"ADJUTANT_CLAUDE_CONFIG_DIR":   filepath.Join(root, "claude"),
		"ADJUTANT_GEMINI_DIR":          filepath.Join(root, "gemini"),
		"ADJUTANT_GEMINI_TOKEN_FILE":   "",
		"ADJUTANT_GROK_CONFIG_DIR":     filepath.Join(root, "grok"),
		"ADJUTANT_GROK_AUTH_FILE":      "",
		"ADJUTANT_SECRETS_DIR":         filepath.Join(root, "secrets"),
		"ADJUTANT_AUTH_SHARE_DIR":      filepath.Join(root, "share"),
		"ADJUTANT_AUTH_POLL_INTERVAL":  "10ms",
		"ADJUTANT_EXPECTED_RUNTIME":    "",
		"ADJUTANT_HIVE_RETRY_INTERVAL": "10ms",
		"HIVE_TOKEN":                   "",
		"FAKE_SIGN_IN":                 file,
	}
	switch {
	case c.profile:
		ref := ""
		if c.shared {
			ref = "ref"
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/agents/me/provisioning" {
				http.NotFound(w, r)
				return
			}
			fmt.Fprintf(w, `{"agent":{"id":"widget-worker","name":"agent-worker-test","runtime":"acp"},"profile":{"account":"a","runtime":"adjutant-acp","harness":%q,"credential_ref":%q,"profile_revision":1}}`, c.mode, ref)
		}))
		t.Cleanup(srv.Close)
		env["HIVE_URL"] = srv.URL
	case c.shared && c.mode == "agy":
		env["ADJUTANT_GEMINI_TOKEN_FILE"] = file
	case c.shared && c.mode == "grok":
		env["ADJUTANT_GROK_AUTH_FILE"] = file
	case c.shared:
		env["ADJUTANT_CLAUDE_CREDENTIALS_FILE"] = file
	}
	return env, file
}

func putSignIn(t *testing.T, file string) {
	t.Helper()
	if err := os.WriteFile(file, []byte(`{"token":"tok"}`), 0o600); err != nil {
		t.Error(err)
	}
}

func TestWorkerWaitsBrieflyForMissingSignIn(t *testing.T) {
	if workerSignInWait != 30*time.Second {
		t.Errorf("a worker waits %s, want 30s", workerSignInWait)
	}
	for _, tc := range signInCases {
		t.Run(tc.name+"/never", func(t *testing.T) {
			setSignInWait(t, 300*time.Millisecond)
			env, _ := tc.env(t)
			h := newWorkerHarness(t, "ok", env)
			started := time.Now()
			requireWorker(t, h, 77, 0, "", noSignInLog)
			if d := time.Since(started); d < 300*time.Millisecond {
				t.Errorf("gave up after %s", d)
			}
			h.assertNoSharkfin(t) // no notice that the worker keeps trying
		})
		t.Run(tc.name+"/replaced", func(t *testing.T) {
			setSignInWait(t, time.Minute)
			env, file := tc.env(t)
			h := newWorkerHarness(t, "ok", env)
			timer := time.AfterFunc(300*time.Millisecond, func() { putSignIn(t, file) })
			defer timer.Stop()
			requireWorker(t, h, 0, 1, "ok", handedInLog)
		})
		t.Run(tc.name+"/SIGTERM", func(t *testing.T) {
			setSignInWait(t, time.Minute)
			env, _ := tc.env(t)
			h := newWorkerHarness(t, "ok", env)
			// Keeps the signal from ending the test if the runner is not ready.
			ignored := make(chan os.Signal, 1)
			signal.Notify(ignored, syscall.SIGTERM)
			defer signal.Stop(ignored)
			timer := time.AfterFunc(500*time.Millisecond, func() { _ = syscall.Kill(os.Getpid(), syscall.SIGTERM) })
			defer timer.Stop()
			requireWorker(t, h, 0, 0, "", "")
		})
	}
}

// Another container signs out while the worker runs.
func TestWorkerSignedOutElsewhere(t *testing.T) {
	for _, tc := range signInCases {
		t.Run(tc.name, func(t *testing.T) {
			setSignInWait(t, 100*time.Millisecond)
			env, file := tc.env(t)
			h := newWorkerHarness(t, "signout", env)
			putSignIn(t, file)
			want := refusedLog
			if tc.shared { // the retry finds no file to copy
				want = noSignInLog
			}
			requireWorker(t, h, 77, 1, "error", want)
		})
	}
}

// The wait is for all missing sign-ins of a worker together.
func TestSignInWaitIsATotal(t *testing.T) {
	setSignInWait(t, 25*time.Millisecond)
	w := &signInWait{left: workerSignInWait}
	n := 0
	for w.next(context.Background()) {
		n++
	}
	if n != 3 || w.next(context.Background()) {
		t.Errorf("%d waits, want 3 and then none", n)
	}
}

func TestPersistentSignInWait(t *testing.T) {
	setSignInWait(t, 10*time.Millisecond)
	for _, tc := range signInCases {
		t.Run(tc.name, func(t *testing.T) {
			env, file := tc.env(t)
			env["ADJUTANT_PROFILE_RETRY_INTERVAL"] = "20ms"
			env["ADJUTANT_NOTICE_CHANNEL"] = "none"
			h := newDaemon(t, env)
			h.launch()
			time.Sleep(500 * time.Millisecond)
			select {
			case code := <-h.exit:
				h.exit = nil
				t.Fatalf("exit code %d while waiting", code)
			default:
			}
			putSignIn(t, file)
			h.waitFor("ready", func() bool {
				_, out, _ := drainCLI("--status", "--json")
				return strings.Contains(out, `"ready":true`)
			})
		})
	}
}

// The runner waits for the sentinel, not for the file it copies.
func TestWorkerGivesUpOnMissingSignIn(t *testing.T) {
	for name, content := range map[string]*string{"missing": nil, "empty": new(string)} {
		t.Run(name, func(t *testing.T) {
			setSignInWait(t, 100*time.Millisecond)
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

func TestWorkerCopilotRenewedOnRefusal(t *testing.T) {
	env, file := (signInCase{"copilot profile", "copilot", true, true}).env(t)
	putSignIn(t, file)
	h := newWorkerHarness(t, "renew-copilot", env)
	requireWorker(t, h, 0, 2, "error ok", handedInLog)
}

func TestWorkerCopilotEmptyAccountOverridesSecret(t *testing.T) {
	setSignInWait(t, 100*time.Millisecond)
	env, file := (signInCase{"copilot profile", "copilot", true, true}).env(t)
	if err := os.MkdirAll(env["ADJUTANT_SECRETS_DIR"], 0700); err != nil {
		t.Fatal(err)
	}
	putSignIn(t, filepath.Join(env["ADJUTANT_SECRETS_DIR"], "ref"))
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	h := newWorkerHarness(t, "ok", env)
	requireWorker(t, h, 77, 0, "", noSignInLog)
}
