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
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/config"
)

// dispatchB is a dispatch profile for the Claude account acct-b.
const dispatchB = `{"account":"acct-b","account_kind":"claude-acp","runtime":"adjutant-acp","harness":"claude-agent-acp","provider":"anthropic","model":"opus-b","credential_ref":"acct-b","profile_revision":9}`

// dispatchWorker is a worker with the dispatch profile dispatch. Its Hive
// agent record and profile are for adjutant-native, which this runner refuses
// (ADJUTANT_EXPECTED_RUNTIME=acp). Only acct-b has a sign-in; acct-c is
// mounted without one. The hook also writes the account metadata to metaLog.
func dispatchWorker(t *testing.T, mode, dispatch string, env map[string]string) (h workerHarness, metaLog string) {
	t.Helper()
	hive := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/agents/me/provisioning" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `{"agent":{"id":"a1","name":"widget-dev","runtime":"openai"},`+
			`"base_prompts":[{"id":"bp_1","name":"rules","content":"Hive base prompt marker."}],`+
			`"profile":{"account":"hive-acct","runtime":"adjutant-native","harness":"openai-loop","provider":"openai-compatible","model":"hive-model","credential_ref":"hive-key"}}`)
	}))
	t.Cleanup(hive.Close)
	share := t.TempDir()
	for _, dir := range []string{"acct-b", "acct-c"} {
		if err := os.Mkdir(filepath.Join(share, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(share, "acct-b", ".credentials.json"), []byte(`{"claudeAiOauth":{"accessToken":"SHARED-TOKEN-b"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	all := map[string]string{
		"HIVE_URL":                     hive.URL,
		"HIVE_TOKEN":                   "",
		"ADJUTANT_EXPECTED_RUNTIME":    "acp",
		"ADJUTANT_HIVE_RETRY_ATTEMPTS": "1",
		"ADJUTANT_HIVE_RETRY_INTERVAL": "10ms",
		"ADJUTANT_AUTH_SHARE_DIR":      share,
		"ADJUTANT_ACCOUNT":             "stale-env-account",
		"ALLOT_ACCOUNT":                "allot-b",
		"FAKE_ACP_MODELS":              "1",
		config.DispatchProfileEnv:      dispatch,
	}
	for k, v := range env {
		all[k] = v
	}
	h = newWorkerHarness(t, mode, all)
	metaLog = filepath.Join(h.root, "meta.log")
	hook := filepath.Join(h.root, "hook")
	script := "#!/usr/bin/env bash\necho \"$ADJUTANT_HOOK_EVENT $ADJUTANT_TURN_STATUS $ADJUTANT_AGENT_NAME\" >> " + shellQuote(h.hookLog) + "\n" +
		"echo \"$ADJUTANT_ACCOUNT|$ADJUTANT_PROVIDER|$ADJUTANT_MODEL|$ALLOT_ACCOUNT|$ALLOT_PROVIDER\" >> " + shellQuote(metaLog) + "\n"
	if err := os.WriteFile(hook, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return h, metaLog
}

func TestWorkerDispatchProfileReplacesHiveProfile(t *testing.T) {
	h, metaLog := dispatchWorker(t, "ok", dispatchB, nil)
	code, prompts, logs := runWorkerE2E(t, h)
	if code != 0 || len(prompts) != 1 || !strings.Contains(lastLine(logs), handedInLog) {
		t.Fatalf("exit code %d with %d prompts; log:\n%s", code, len(prompts), logs)
	}
	// Prompts and memory still come from Hive, whatever its runtime.
	if !strings.Contains(prompts[0], "Hive base prompt marker.") {
		t.Errorf("the prompt lacks the Hive base prompt: %s", prompts[0])
	}
	if got := strings.TrimSpace(readLog(t, metaLog)); got != "acct-b|anthropic|opus-b|allot-b|" {
		t.Errorf("hook metadata %q", got)
	}
	if !strings.Contains(logs, "using the dispatch profile (account=acct-b") || strings.Contains(logs, "hive-acct") || strings.Contains(logs, "SHARED-TOKEN") {
		t.Errorf("log:\n%s", logs)
	}
	creds, err := os.ReadFile(filepath.Join(h.root, "state", "claude", ".credentials.json"))
	if err != nil || !strings.Contains(string(creds), "SHARED-TOKEN-b") {
		t.Errorf("the agent did not get acct-b's sign-in: %q, %v", creds, err)
	}
}

func TestWorkerDispatchProfileWithoutHive(t *testing.T) {
	h, metaLog := dispatchWorker(t, "ok", dispatchB, map[string]string{"HIVE_URL": ""})
	requireWorker(t, h, 0, 1, "ok", handedInLog)
	if got := strings.TrimSpace(readLog(t, metaLog)); got != "acct-b|anthropic|opus-b|allot-b|" {
		t.Errorf("hook metadata %q", got)
	}
}

// The dispatch profile's allot_account / allot_provider replace the inherited
// ALLOT_* in the hook, while ADJUTANT_ACCOUNT keeps the Hive account.
func TestWorkerDispatchProfileAllotSlugs(t *testing.T) {
	profile := strings.Replace(dispatchB, `"account":"acct-b",`, `"account":"acct-b","allot_account":"allot-slug-b","allot_provider":"anthropic-max",`, 1)
	h, metaLog := dispatchWorker(t, "ok", profile, map[string]string{"ALLOT_PROVIDER": "stale-provider"})
	if code, prompts, logs := runWorkerE2E(t, h); code != 0 || len(prompts) != 1 {
		t.Fatalf("exit code %d with %d prompts; log:\n%s", code, len(prompts), logs)
	}
	if got := strings.TrimSpace(readLog(t, metaLog)); got != "acct-b|anthropic|opus-b|allot-slug-b|anthropic-max" {
		t.Errorf("hook metadata %q", got)
	}
}

// Without the dispatch profile, the same Hive record is refused.
func TestWorkerWithoutDispatchProfileKeepsRuntimeCheck(t *testing.T) {
	h, _ := dispatchWorker(t, "ok", "", nil)
	requireWorker(t, h, 2, 0, "", "")
}

func TestWorkerDispatchProfileFailsClosed(t *testing.T) {
	setSignInWait(t, 50*time.Millisecond)
	for _, tc := range []struct {
		name, profile string
		code          int
		log           string
	}{
		{"invalid JSON", `{"account":`, 2, "dispatch profile cannot be used"},
		{"empty", `{}`, 2, "dispatch profile cannot be used"},
		{"wrong runtime", strings.Replace(dispatchB, `"adjutant-acp"`, `"adjutant-native"`, 1), 2, "dispatch profile cannot be used"},
		{"bad credential_ref", strings.Replace(dispatchB, `"credential_ref":"acct-b"`, `"credential_ref":"../acct-b"`, 1), 2, "dispatch profile cannot be used"},
		{"unknown harness", strings.Replace(dispatchB, `"claude-agent-acp"`, `"nope"`, 1), 2, "dispatch profile cannot be used"},
		{"missing sign-in", strings.Replace(dispatchB, `"credential_ref":"acct-b"`, `"credential_ref":"acct-c"`, 1), 77, noSignInLog},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _ := dispatchWorker(t, "ok", tc.profile, nil)
			requireWorker(t, h, tc.code, 0, "", tc.log)
			if n := readLog(t, h.promptLog+".sessions"); n != "" {
				t.Errorf("the agent was started: %q", n)
			}
		})
	}
}

func TestWorkerDispatchProfileLimitReached(t *testing.T) {
	h, _ := dispatchWorker(t, "ok", dispatchB, map[string]string{"FAKE_ACP_LIMITED_FROM": "1"})
	requireWorker(t, h, 80, 0, "", limitLog)
}

func TestDispatchProfileOnlyForWorkers(t *testing.T) {
	t.Setenv("FLOW_WORK_ITEM_ID", "")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if p, err := dispatchProfile(cfg, func(string) string { return `{"account":` }); p != nil || err != nil {
		t.Fatalf("persistent agent: %+v, %v", p, err)
	}
	cfg.FlowWorkItemID = "wi_1"
	if p, err := dispatchProfile(cfg, func(string) string { return dispatchB }); err != nil || p.Account != "acct-b" {
		t.Fatalf("worker: %+v, %v", p, err)
	}
}

func lastLine(logs string) string {
	logs = strings.TrimSpace(logs)
	return logs[strings.LastIndexByte(logs, '\n')+1:]
}
