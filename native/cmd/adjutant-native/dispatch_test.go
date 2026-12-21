// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/native/internal/config"
)

// dispatchHive serves a provisioning whose agent record and profile are for
// another runtime, with a base prompt.
func dispatchHive(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/agents/me/provisioning" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `{"agent":{"id":"a1","name":"widget-dev","runtime":"acp"},`+
			`"base_prompts":[{"id":"bp_1","name":"rules","content":"Hive base prompt marker."}],`+
			`"profile":{"account":"hive-acct","runtime":"adjutant-acp","harness":"claude-agent-acp","provider":"anthropic","model":"hive-model","credential_ref":"hive-key"}}`)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// dispatchEnv is the env of a worker with a dispatch profile for account b.
// The hook logs the account metadata it gets.
func dispatchEnv(t *testing.T, profile string) (env map[string]string, hookLog string) {
	t.Helper()
	dir := t.TempDir()
	secrets := filepath.Join(dir, "secrets")
	if err := os.Mkdir(secrets, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(secrets, "key-b"), []byte("sk-dispatched\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	hookLog = filepath.Join(dir, "meta.log")
	hook := filepath.Join(dir, "hook")
	script := "#!/usr/bin/env bash\necho \"$ADJUTANT_ACCOUNT|$ADJUTANT_PROVIDER|$ADJUTANT_MODEL|$ALLOT_ACCOUNT|$ADJUTANT_TURN_STATUS\" >> '" + hookLog + "'\n"
	if err := os.WriteFile(hook, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return map[string]string{
		"HIVE_URL":                     dispatchHive(t).URL,
		"HIVE_TOKEN":                   "",
		"ADJUTANT_HIVE_RETRY_ATTEMPTS": "1",
		"ADJUTANT_EXPECTED_RUNTIME":    "",
		"ADJUTANT_SECRETS_DIR":         secrets,
		"ADJUTANT_PROVIDER":            "openai-compatible",
		"ADJUTANT_ACCOUNT":             "stale-env-account",
		"ADJUTANT_OPENAI_API_KEY":      "",
		"ADJUTANT_OPENAI_API_KEY_FILE": "",
		"ADJUTANT_CREDENTIAL_REF":      "",
		"ALLOT_ACCOUNT":                "allot-b",
		"ADJUTANT_PROMPT_DONE_HOOK":    hook,
		config.DispatchProfileEnv:      profile,
	}, hookLog
}

const dispatchB = `{"account":"acct-b","account_kind":"openai-compatible","runtime":"adjutant-native","harness":"openai-loop","provider":"openai-compatible","model":"model-b","credential_ref":"key-b","profile_revision":9}`

func TestDispatchProfileReplacesHiveProfile(t *testing.T) {
	for _, profile := range []string{dispatchB, strings.Replace(dispatchB, `"adjutant-native"`, `"openai"`, 1)} {
		env, hookLog := dispatchEnv(t, profile)
		w, code, _, logs := runItemWorker(t, env, handInOn(1))
		if code != 0 || len(w.prompts) != 1 {
			t.Fatalf("exit code %d after %d turns; log:\n%s", code, len(w.prompts), logs)
		}
		if w.auth != "Bearer sk-dispatched" {
			t.Errorf("the worker did not use the dispatch profile's key (auth set: %t)", w.auth != "")
		}
		// Prompts and memory still come from Hive, whatever its runtime.
		if !strings.Contains(w.systems[0], "Hive base prompt marker.") || !strings.Contains(w.systems[0], "Agent identity: widget-dev") {
			t.Errorf("system prompt lacks the Hive provisioning:\n%s", w.systems[0])
		}
		if got := strings.TrimSpace(readFile(t, hookLog)); got != "acct-b|openai-compatible|model-b|allot-b|ok" {
			t.Errorf("hook metadata %q", got)
		}
		if strings.Contains(logs, "sk-dispatched") || strings.Contains(logs, "account=hive-acct") {
			t.Errorf("log:\n%s", logs)
		}
	}
}

// The dispatch profile's allot_account / allot_provider replace the inherited
// ALLOT_* in the hook, while ADJUTANT_ACCOUNT keeps the Hive account.
func TestDispatchProfileAllotSlugs(t *testing.T) {
	profile := strings.Replace(dispatchB, `"account":"acct-b",`, `"account":"acct-b","allot_account":"allot-slug-b","allot_provider":"openai-team",`, 1)
	env, hookLog := dispatchEnv(t, profile)
	env["ALLOT_PROVIDER"] = "stale-provider"
	hook := env["ADJUTANT_PROMPT_DONE_HOOK"]
	script := "#!/usr/bin/env bash\necho \"$ADJUTANT_ACCOUNT|$ALLOT_ACCOUNT|$ALLOT_PROVIDER\" >> '" + hookLog + "'\n"
	if err := os.WriteFile(hook, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	_, code, _, logs := runItemWorker(t, env, handInOn(1))
	if code != 0 {
		t.Fatalf("exit code %d; log:\n%s", code, logs)
	}
	if got := strings.TrimSpace(readFile(t, hookLog)); got != "acct-b|allot-slug-b|openai-team" {
		t.Errorf("hook metadata %q", got)
	}
}

func TestDispatchProfileWithoutHive(t *testing.T) {
	env, hookLog := dispatchEnv(t, dispatchB)
	env["HIVE_URL"] = ""
	w, code, _, logs := runItemWorker(t, env, handInOn(1))
	if code != 0 || w.auth != "Bearer sk-dispatched" {
		t.Fatalf("exit code %d, auth set %t; log:\n%s", code, w.auth != "", logs)
	}
	if got := strings.TrimSpace(readFile(t, hookLog)); !strings.HasPrefix(got, "acct-b|openai-compatible|model-b|") {
		t.Errorf("hook metadata %q", got)
	}
}

func TestDispatchProfileFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name, profile string
		code          int
	}{
		{"invalid JSON", `{"account":`, 2},
		{"empty", `{}`, 2},
		{"wrong runtime", strings.Replace(dispatchB, `"adjutant-native"`, `"adjutant-acp"`, 1), 2},
		{"bad credential_ref", strings.Replace(dispatchB, `"key-b"`, `"../key-b"`, 1), 2},
		{"bad provider", strings.Replace(dispatchB, `"provider":"openai-compatible"`, `"provider":"nope"`, 1), 2},
		{"missing secret", strings.Replace(dispatchB, `"key-b"`, `"key-c"`, 1), 77},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, _ := dispatchEnv(t, tc.profile)
			w, code, _, logs := runItemWorker(t, env, handInOn(1))
			if code != tc.code || len(w.prompts) != 0 {
				t.Fatalf("exit code %d after %d turns, want %d; log:\n%s", code, len(w.prompts), tc.code, logs)
			}
			if !strings.Contains(logs, "dispatch profile cannot be used") || strings.Contains(logs, "sk-dispatched") {
				t.Errorf("log:\n%s", logs)
			}
		})
	}
}

// Without a work item, the Hive profile applies.
func TestDispatchProfileIgnoredWithoutWorkItem(t *testing.T) {
	var pushes []string
	hive := fakeHive(t, `{"account":"hive-acct","runtime":"adjutant-native","provider":"openai-compatible","model":"hive-model","base_url":"http://127.0.0.1:9/v1"}`, &pushes)
	baseEnv(t, hive.URL)
	t.Setenv("FLOW_WORK_ITEM_ID", "")
	t.Setenv(config.DispatchProfileEnv, `{"account":`) // would fail a worker
	cfg, _, code := resolveConfig(t.Context(), configExitCode, false)
	if code != 0 || cfg.Account != "hive-acct" || cfg.OpenAIModel != "hive-model" || cfg.Dispatched {
		t.Fatalf("code %d, account %q, model %q, dispatched %t", code, cfg.Account, cfg.OpenAIModel, cfg.Dispatched)
	}
}

func TestDispatchMemoryWindow(t *testing.T) {
	profile := strings.TrimSuffix(dispatchB, "}") + `,"settings":{"context_window":400000}}`
	env, _ := dispatchEnv(t, profile)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/agents/me/provisioning" {
			http.NotFound(w, r)
			return
		}
		marker := "initial"
		if r.URL.RawQuery == "context_window=400000&model=model-b" {
			marker = "dispatch memory"
		}
		fmt.Fprintf(w, `{"agent":{"name":"widget-dev","runtime":"acp"},"model":"hive-model","context_window":272000,"base_prompts":[{"id":"bp_1","name":"rules","content":%q}]}`, marker)
	}))
	defer srv.Close()
	env["HIVE_URL"] = srv.URL
	w, code, _, _ := runItemWorker(t, env, handInOn(1))
	if code != 0 || len(w.systems) != 1 || !strings.Contains(w.systems[0], "dispatch memory") {
		t.Fatal("worker did not load memory for the dispatch model and window")
	}
}
