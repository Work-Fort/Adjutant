// SPDX-License-Identifier: Apache-2.0

package hive

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/config"
)

func TestFetchProvisioningDecodesBasePromptsAndProvider(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		wantLen int
		wantNil bool
	}{
		{"populated", `{"agent":{"name":"lead","runtime":"RT","provider":"google"},"base_prompts":[{"id":"bp_team_lead_neon","name":"team-lead-neon","priority":10,"content":"Be terse."},{"id":"bp_global_bounded","name":"global-bounded-execution","priority":0,"content":"Stay bounded."}]}`, 2, false},
		{"empty", `{"agent":{"name":"lead","runtime":"RT"},"base_prompts":[]}`, 0, false},
		{"null", `{"agent":{"name":"lead","runtime":"RT"},"base_prompts":null}`, 0, true},
		{"absent", `{"agent":{"name":"lead","runtime":"RT"}}`, 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			got, err := FetchProvisioning(context.Background(), srv.URL, "tok", config.TLSConfig{}, 1, time.Millisecond, "RT")
			if err != nil {
				t.Fatalf("FetchProvisioning: %v", err)
			}
			if len(got.BasePrompts) != tc.wantLen {
				t.Fatalf("len(BasePrompts) = %d, want %d", len(got.BasePrompts), tc.wantLen)
			}
			if tc.wantNil && got.BasePrompts != nil {
				t.Fatalf("expected nil BasePrompts, got %#v", got.BasePrompts)
			}
			if tc.name == "populated" {
				if got.Agent.Provider != "google" {
					t.Fatalf("Provider = %q, want google", got.Agent.Provider)
				}
				want := ProvisioningBasePrompt{ID: "bp_team_lead_neon", Name: "team-lead-neon", Priority: 10, Content: "Be terse."}
				if got.BasePrompts[0] != want {
					t.Fatalf("BasePrompts[0] = %#v, want %#v", got.BasePrompts[0], want)
				}
			}
		})
	}
}

func TestFormatProvisioningBasePromptsFirstSortedAndSkipsBlank(t *testing.T) {
	resp := ProvisioningResponse{
		BasePrompts: []ProvisioningBasePrompt{
			{ID: "bp_team_lead_neon", Name: "team-lead-neon", Priority: 10, Content: "  Neon rules.  "},
			{ID: "bp_blank", Name: "blank", Priority: 1, Content: " \n\t "},
			{ID: "bp_b", Name: "bravo", Priority: 0, Content: "Bravo rules."},
			{ID: "bp_global_bounded", Name: "global-bounded-execution", Priority: 0, Content: "Global rules."},
			{Name: "", ID: "", Priority: 20, Content: "Anonymous rules."},
			{Name: "named-only", Priority: 30, Content: "Named rules."},
		},
		CurrentAssignment: &CurrentAssignment{Role: "lead", Project: "WorkFort"},
		Roles: []ProvisioningRoleGroup{{Chain: []ProvisioningChainEntry{
			{Role: "leaf", Documents: []Document{{Title: "Leaf", Content: "Leaf instructions."}}},
		}}},
		Memory: []Document{{ID: "m1", Title: "Note", Content: "Remember."}},
	}
	out := FormatProvisioning(resp, MemoryBudget{Agent: 16384})

	if !strings.HasPrefix(out, "## Base Prompts\n\n") {
		t.Fatalf("expected Base Prompts section first, got:\n%s", out)
	}
	order := []string{
		"### bravo (bp_b)\n\nBravo rules.",
		"### global-bounded-execution (bp_global_bounded)\n\nGlobal rules.",
		"### team-lead-neon (bp_team_lead_neon)\n\nNeon rules.",
		"### Untitled\n\nAnonymous rules.",
		"### named-only\n\nNamed rules.",
		"## Current Assignment",
		"## Role Instructions",
		"## Agent Memory",
	}
	last := -1
	for _, want := range order {
		idx := strings.Index(out, want)
		if idx < 0 {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
		if idx <= last {
			t.Fatalf("%q out of order in:\n%s", want, out)
		}
		last = idx
	}
	if strings.Contains(out, "blank") {
		t.Fatalf("blank-content base prompt should be skipped:\n%s", out)
	}
	// Input must not be reordered in place.
	if resp.BasePrompts[0].ID != "bp_team_lead_neon" {
		t.Fatal("formatBasePrompts mutated its input")
	}
}

func TestFormatProvisioningOnlyBasePrompts(t *testing.T) {
	out := FormatProvisioning(ProvisioningResponse{BasePrompts: []ProvisioningBasePrompt{
		{ID: "bp_global_bounded", Name: "global-bounded-execution", Content: "Stay bounded."},
	}}, MemoryBudget{Agent: 16384})
	if out != "## Base Prompts\n\n### global-bounded-execution (bp_global_bounded)\n\nStay bounded." {
		t.Fatalf("unexpected output:\n%q", out)
	}
	if got := FormatProvisioning(ProvisioningResponse{BasePrompts: []ProvisioningBasePrompt{{Name: "x", Content: "  "}}}, MemoryBudget{Agent: 16384}); got != "" {
		t.Fatalf("expected empty output when all base prompts are blank, got %q", got)
	}
}

func TestFetchProvisioningAcceptsAnyExpectedRuntime(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"agent":{"name":"lead","runtime":"agy"}}`))
	}))
	defer srv.Close()

	ctx := context.Background()
	if _, err := FetchProvisioning(ctx, srv.URL, "", config.TLSConfig{}, 1, time.Millisecond, "acp", "agy", "antigravity"); err != nil {
		t.Fatalf("expected agy accepted, got %v", err)
	}
	if _, err := FetchProvisioning(ctx, srv.URL, "", config.TLSConfig{}, 1, time.Millisecond); err != nil {
		t.Fatalf("expected no check with no runtimes, got %v", err)
	}
	_, err := FetchProvisioning(ctx, srv.URL, "", config.TLSConfig{}, 1, time.Millisecond, "acp", "claude", "claude-agent-acp")
	if err == nil || !strings.Contains(err.Error(), ErrRuntimeMismatch.Error()) {
		t.Fatalf("expected ErrRuntimeMismatch, got %v", err)
	}
}
