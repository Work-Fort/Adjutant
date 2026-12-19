// SPDX-License-Identifier: Apache-2.0

package main

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/acp/internal/hive"
)

func fakeHive(t *testing.T, runtime string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/agents/me/provisioning" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"agent":{"name":"agent-worker-test","runtime":"` + runtime + `"},"base_prompts":[{"id":"bp_global_bounded","name":"global-bounded-execution","priority":0,"content":"Stay bounded."}]}`))
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestWorkerModeHydratesBasePromptsWithModeRuntime(t *testing.T) {
	// claude-agent-acp mode with no explicit ADJUTANT_EXPECTED_RUNTIME accepts "claude".
	h := newWorkerHarness(t, "ok", map[string]string{"HIVE_URL": fakeHive(t, "claude"), "ADJUTANT_EXPECTED_RUNTIME": ""})
	if code := runWithArgs(t, "--work-item", "wi_e2e"); code != 0 {
		t.Fatalf("exit code %d, want 0", code)
	}
	prompts := readLog(t, h.promptLog)
	for _, want := range []string{"## Base Prompts", "### global-bounded-execution (bp_global_bounded)", "Stay bounded.", "one-shot ephemeral WorkFort worker"} {
		if !strings.Contains(prompts, want) {
			t.Errorf("worker prompt missing %q", want)
		}
	}
}

func TestHiveRuntimeMismatchExitsTwo(t *testing.T) {
	// Harness runs ADJUTANT_ACP_MODE=claude-agent-acp.
	cases := []struct{ name, explicit, runtime string }{
		{"openai rejected by default", "", "openai"},
		{"agy rejected in claude mode", "", "agy"},
		{"explicit acp rejects claude", "acp", "claude"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newWorkerHarness(t, "ok", map[string]string{"HIVE_URL": fakeHive(t, tc.runtime), "ADJUTANT_EXPECTED_RUNTIME": tc.explicit})
			if code := runWithArgs(t, "--work-item", "wi_e2e"); code != 2 {
				t.Fatalf("exit code %d, want 2", code)
			}
			if readLog(t, h.promptLog) != "" {
				t.Fatal("no ACP turn expected on runtime mismatch")
			}
		})
	}
}

func TestComposePromptsReflectRefreshedProvisioning(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.md")
	before := hive.ProvisioningResponse{BasePrompts: []hive.ProvisioningBasePrompt{{ID: "bp_a", Name: "a", Content: "Old rule."}},
		TeamMemory: []hive.Document{{ID: "t1", Title: "T", Content: "Old team note."}}}
	after := hive.ProvisioningResponse{BasePrompts: []hive.ProvisioningBasePrompt{{ID: "bp_a", Name: "a", Content: "New rule."}},
		TeamMemory: []hive.Document{{ID: "t1", Title: "T", Content: "New team note."}}}

	for name, compose := range map[string]func(hive.ProvisioningResponse) string{
		"bootstrap": func(p hive.ProvisioningResponse) string {
			return composeBootstrapPrompt(missing, "agent-x", p, hive.MemoryBudget{Agent: 16384, Team: 8192})
		},
		"worker": func(p hive.ProvisioningResponse) string {
			return composeWorkerBootstrapPrompt(false, "agent-x", p, hive.MemoryBudget{Agent: 16384, Team: 8192})
		},
	} {
		old, refreshed := compose(before), compose(after)
		if !strings.Contains(old, "---\n\n## Base Prompts\n\n### a (bp_a)\n\nOld rule.") {
			t.Fatalf("%s: initial prompt missing base prompts:\n%s", name, old)
		}
		if !strings.Contains(refreshed, "New rule.") || !strings.Contains(refreshed, "New team note.") || strings.Contains(refreshed, "Old ") {
			t.Fatalf("%s: refreshed prompt did not pick up changed base prompts and team memory:\n%s", name, refreshed)
		}
	}
}
