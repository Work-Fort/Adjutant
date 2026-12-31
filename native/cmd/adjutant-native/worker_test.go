// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestWorkerFetchesItsWorkItem(t *testing.T) {
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	sharkfin := filepath.Join(dir, "sharkfin")
	if err := os.WriteFile(sharkfin, []byte("#!/usr/bin/env bash\necho \"$*\" >> '"+calls+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	boot := filepath.Join(dir, "bootstrap.md")
	if err := os.WriteFile(boot, []byte("Reply on Sharkfin."), 0o600); err != nil {
		t.Fatal(err)
	}
	w, code, stdout, logs := runItemWorker(t, map[string]string{
		"ADJUTANT_SHARKFIN_BIN":    sharkfin,
		"ADJUTANT_SHARKFIN_HANDLE": "dev",
		"ADJUTANT_BOOTSTRAP_FILE":  boot,
		"ADJUTANT_AGENT_NAME":      "worker-test",
	}, func(n int, setStep func(string), w http.ResponseWriter, r *http.Request) {
		time.Sleep(500 * time.Millisecond) // for the state report
		handInOn(1)(n, setStep, w, r)
	})
	if code != 0 || len(w.prompts) != 1 || stdout != "" || !strings.Contains(lastLine(logs), handedIn) {
		t.Fatalf("exit code %d after %d turns, stdout %q; log:\n%s", code, len(w.prompts), stdout, logs)
	}
	for _, want := range []string{"- **Work item:** `wi_1`", "- **Instance:** `ins_1`", "- **Instance name:** `widget-sdlc`", "Build the widget.", "add tests", "trn_df_review"} {
		if !strings.Contains(w.prompts[0], want) {
			t.Errorf("prompt lacks %q:\n%s", want, w.prompts[0])
		}
	}
	if want := "Agent identity: worker-test\n\n" + defaultWorkerBootstrapPrompt; w.systems[0] != want {
		t.Errorf("system prompt %q, want %q", w.systems[0], want)
	}
	if w.auth != "" {
		t.Error("a keyless worker sent a key")
	}
	if got := readFile(t, calls); got != "set-state working --work-item wi_1\n" {
		t.Errorf("sharkfin calls %q", got)
	}
	for _, name := range []string{"pending-burst.json", "retry-messages.json", "handoff-resume.json", "cron"} {
		if _, err := os.Stat(filepath.Join(w.dir, "state", name)); err == nil {
			t.Errorf("the worker left %s", name)
		}
	}
}

func TestWorkerBootstrapPromptIsTheACPOne(t *testing.T) {
	acp, err := os.ReadFile(filepath.Join("..", "..", "..", "acp", "cmd", "adjutant-acp", "main.go"))
	if err != nil {
		t.Skip("the acp module is not here")
	}
	if !strings.Contains(string(acp), "`"+defaultWorkerBootstrapPrompt+"`") {
		t.Error("the worker bootstrap prompts differ")
	}
}

func TestWorkerInstanceOverrideWithoutSharkfin(t *testing.T) {
	w, code, _, logs := runItemWorker(t, map[string]string{
		"FLOW_INSTANCE_ID":      "ins_other",
		"ADJUTANT_SHARKFIN_BIN": filepath.Join(t.TempDir(), "missing"),
	}, handInOn(1))
	if code != 0 || !strings.Contains(lastLine(logs), handedIn) {
		t.Fatalf("exit code %d; log:\n%s", code, logs)
	}
	if !strings.Contains(w.prompts[0], "- **Instance:** `ins_other`") {
		t.Errorf("prompt %s", w.prompts[0])
	}
}

func TestWorkerFetch(t *testing.T) {
	for _, tc := range []struct {
		name         string
		env          map[string]string
		code, turns  int
		calls        int // of flow
		hook, reason string
	}{
		// 3 reads, the history and the instance, and the read after the turn.
		{"retried", map[string]string{"FAKE_FLOW_FAILS": "2"}, 0, 1, 6, "ok\n", handedIn},
		{"unavailable", map[string]string{"FAKE_FLOW_ERROR": "API 503: unavailable"}, 1, 0, 3, "", "fetch work item wi_1 failed"},
		{"refused", map[string]string{"FAKE_FLOW_ERROR": "API 404: not found"}, 1, 0, 1, "", "fetch work item wi_1 failed"},
		{"stopped", map[string]string{"FAKE_FLOW_TERM": "1"}, 0, 0, 1, "", "stopped by a shutdown signal"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, code, _, logs := runItemWorker(t, tc.env, handInOn(1))
			calls := strings.Count(readFile(t, filepath.Join(w.dir, "flow.log")), "\n")
			if code != tc.code || len(w.prompts) != tc.turns || calls != tc.calls {
				t.Errorf("exit code %d after %d turns and %d flow calls, want %d, %d and %d; log:\n%s", code, len(w.prompts), calls, tc.code, tc.turns, tc.calls, logs)
			}
			if !strings.Contains(lastLine(logs), tc.reason) {
				t.Errorf("last log line %q, want %q", lastLine(logs), tc.reason)
			}
			if got := readFile(t, filepath.Join(w.dir, "hook.log")); got != tc.hook {
				t.Errorf("hooks %q, want %q", got, tc.hook)
			}
		})
	}
}

func TestWorkerOnAnthropic(t *testing.T) {
	key := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(key, []byte("sk-ant-api-test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	w, code, stdout, logs := runItemWorker(t, map[string]string{
		"ADJUTANT_PROVIDER":               "anthropic",
		"ADJUTANT_ANTHROPIC_API_KEY_FILE": key,
	}, handInOn(2))
	if code != 0 || len(w.prompts) != 2 || stdout != "" || w.auth != "sk-ant-api-test" {
		t.Fatalf("exit code %d after %d turns, stdout %q, key sent: %t; log:\n%s", code, len(w.prompts), stdout, w.auth != "", logs)
	}
	if !strings.Contains(w.systems[0], defaultWorkerBootstrapPrompt) || !strings.Contains(w.prompts[0], "Build the widget.") || !strings.Contains(w.prompts[1], "reminder 1 of 5") {
		t.Errorf("system prompt %q, prompts %q", w.systems[0], w.prompts)
	}
}

func TestWorkerWithHive(t *testing.T) {
	hive := func(t *testing.T, profile string) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/agents/me/pause/watch" {
				http.NotFound(w, r) // a Hive without agent pauses
				return
			}
			if r.URL.Path != "/v1/agents/me/provisioning" {
				t.Errorf("hive request %s %s", r.Method, r.URL.Path)
			}
			fmt.Fprintf(w, `{"agent":{"id":"x-dev","name":"X Dev","runtime":"openai"},"base_prompts":[{"id":"bp","name":"rules","content":"Be brief."}],"handoff":{"content":"old-note"},"profile":%s}`, profile)
		}))
		t.Cleanup(srv.Close)
		return srv.URL
	}
	env := func(url string) map[string]string {
		return map[string]string{
			"HIVE_URL": url, "HIVE_TOKEN": "", "ADJUTANT_EXPECTED_RUNTIME": "", "ADJUTANT_SECRETS_DIR": t.TempDir(),
			"ADJUTANT_HIVE_RETRY_ATTEMPTS": "1", "ADJUTANT_SHARKFIN_BIN": "/nonexistent/sharkfin",
		}
	}

	w, code, _, logs := runItemWorker(t, env(hive(t, "null")), handInOn(1))
	if code != 0 || len(w.systems) != 1 {
		t.Fatalf("exit code %d; log:\n%s", code, logs)
	}
	if got := w.systems[0]; !strings.HasPrefix(got, "Agent identity: X Dev\n\n"+defaultWorkerBootstrapPrompt) || !strings.Contains(got, "Be brief.") || strings.Contains(got, "old-note") {
		t.Errorf("system prompt %q", got)
	}

	for name, tc := range map[string]struct {
		profile string
		code    int
	}{
		"other runtime":  {`{"runtime":"adjutant-acp"}`, 2},
		"missing secret": {`{"runtime":"adjutant-native","provider":"openai-compatible","credential_ref":"nope"}`, 2},
	} {
		w, code, _, logs := runItemWorker(t, env(hive(t, tc.profile)), handInOn(1))
		if code != tc.code || len(w.prompts) != 0 || !strings.Contains(lastLine(logs), "profile error") {
			t.Errorf("%s: exit code %d after %d turns; log:\n%s", name, code, len(w.prompts), logs)
		}
	}

	down := httptest.NewServer(http.NotFoundHandler())
	down.Close()
	if _, code, _, logs := runItemWorker(t, env(down.URL), handInOn(1)); code != 1 || !strings.Contains(lastLine(logs), "hive bootstrap failed") {
		t.Errorf("hive down: exit code %d; log:\n%s", code, logs)
	}

	// SIGTERM while waiting for Hive.
	stopping := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
		<-r.Context().Done()
	}))
	defer stopping.Close()
	if _, code, _, logs := runItemWorker(t, env(stopping.URL), handInOn(1)); code != 0 || !strings.Contains(lastLine(logs), "shutdown signal received") {
		t.Errorf("SIGTERM during the boot: exit code %d; log:\n%s", code, logs)
	}
}

func TestWorkerConfigErrorsExitTwo(t *testing.T) {
	for name, env := range map[string]map[string]string{
		"provider": {"ADJUTANT_PROVIDER": "bogus"},
		"base URL": {"ADJUTANT_OPENAI_BASE_URL": ""},
		"model":    {"ADJUTANT_OPENAI_MODEL": ""},
		"key file": {"ADJUTANT_OPENAI_API_KEY_FILE": "/nonexistent/key"},
	} {
		w, code, _, logs := runItemWorker(t, env, handInOn(1))
		if code != 2 || len(w.prompts) != 0 || logs == "" {
			t.Errorf("%s: exit code %d after %d turns; log:\n%s", name, code, len(w.prompts), logs)
		}
	}
}
