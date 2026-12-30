// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/hive"
	"github.com/Work-Fort/Adjutant/native/internal/llm"
)

// The prompt_done hook gets the agent slug in ADJUTANT_AGENT_NAME (explicit
// ADJUTANT_AGENT_NAME, else Hive's agent ID, else the default) and Hive's
// display name in ADJUTANT_AGENT_DISPLAY_NAME.
func TestPromptDoneAgentSlugAndDisplayName(t *testing.T) {
	hiveProv := hive.ProvisioningResponse{Agent: hive.AgentIdentity{ID: " showrunner-lead ", Name: " ShowRunner Lead "}}
	cases := []struct {
		name        string
		agentEnv    string
		prov        hive.ProvisioningResponse
		wantSlug    string
		wantDisplay string
		wantID      string
	}{
		{"explicit name with Hive", "kazatronics-showrunner", hiveProv, "kazatronics-showrunner", "ShowRunner Lead", "showrunner-lead"},
		{"unset name with Hive", "", hiveProv, "showrunner-lead", "ShowRunner Lead", "showrunner-lead"},
		{"blank name with Hive", "  ", hiveProv, "showrunner-lead", "ShowRunner Lead", "showrunner-lead"},
		{"Hive without ID", "", hive.ProvisioningResponse{Agent: hive.AgentIdentity{Name: "ShowRunner Lead"}}, "adjutant-native", "ShowRunner Lead", ""},
		{"standalone", "", hive.ProvisioningResponse{}, "adjutant-native", "", ""},
		{"standalone explicit name", "eval-runner", hive.ProvisioningResponse{}, "eval-runner", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			dump := filepath.Join(dir, "env.txt")
			hookPath := filepath.Join(dir, "hook.sh")
			if err := os.WriteFile(hookPath, []byte(fmt.Sprintf("#!/usr/bin/env bash\nenv > %q\n", dump)), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("ADJUTANT_AGENT_NAME", "stale")
			t.Setenv("ADJUTANT_AGENT_DISPLAY_NAME", "Stale")
			t.Setenv("ADJUTANT_AGENT_ID", "stale")
			envs := map[string]string{"ADJUTANT_AGENT_NAME": tc.agentEnv, "ADJUTANT_OPENAI_BASE_URL": "http://127.0.0.1:1", "ADJUTANT_OPENAI_MODEL": "m", "ADJUTANT_STATE_DIR": dir, "ADJUTANT_WORKSPACE": dir}
			cfg, err := config.LoadFromEnv(func(k string) string { return envs[k] })
			if err != nil {
				t.Fatal(err)
			}
			cfg.PromptDoneHook, cfg.PromptDoneTimeout, cfg.Workspace = hookPath, 5*time.Second, dir

			agent := resolvePromptDoneAgent(cfg, tc.prov)
			if agent.Slug != tc.wantSlug || agent.DisplayName != tc.wantDisplay || agent.ID != tc.wantID {
				t.Fatalf("resolvePromptDoneAgent = %+v, want slug %q display %q ID %q", agent, tc.wantSlug, tc.wantDisplay, tc.wantID)
			}
			if res := runPromptDone(context.Background(), cfg, "Webhook Name", agent, "m", "", llm.Usage{}, time.Second, nil); !res.Ran || res.Err != nil {
				t.Fatalf("unexpected result: %+v", res)
			}
			env := readHookEnv(t, dump)
			if env["ADJUTANT_AGENT_NAME"] != tc.wantSlug {
				t.Errorf("ADJUTANT_AGENT_NAME = %q, want %q", env["ADJUTANT_AGENT_NAME"], tc.wantSlug)
			}
			got, ok := env["ADJUTANT_AGENT_DISPLAY_NAME"]
			if tc.wantDisplay == "" && ok {
				t.Errorf("ADJUTANT_AGENT_DISPLAY_NAME = %q, want it unset", got)
			}
			if tc.wantDisplay != "" && got != tc.wantDisplay {
				t.Errorf("ADJUTANT_AGENT_DISPLAY_NAME = %q, want %q", got, tc.wantDisplay)
			}
			if id, ok := env["ADJUTANT_AGENT_ID"]; id != tc.wantID || ok != (tc.wantID != "") {
				t.Errorf("ADJUTANT_AGENT_ID = %q (set: %v), want %q", id, ok, tc.wantID)
			}
		})
	}
}

func readHookEnv(t *testing.T, path string) map[string]string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("hook did not run: %v", err)
	}
	defer f.Close()
	env := map[string]string{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if k, v, ok := strings.Cut(sc.Text(), "="); ok {
			env[k] = v
		}
	}
	return env
}
