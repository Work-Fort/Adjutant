// SPDX-License-Identifier: Apache-2.0

package hive

import (
	"testing"
	"time"
)

// Old bodies are what Hive's hand-written structs write today (PascalCase
// documents, numbers); new ones are what the wire helpers write (int64 as a
// string, default values left out, snake_case keys).

func TestDecodeProvisioningOldAndNewFormat(t *testing.T) {
	old := `{"agent":{"id":"a1","name":"lead","team_id":"t1","runtime":"acp","wakeable":true},
		"roles":[{"priority":1,"chain":[{"role":"dev","documents":[{"ID":"d1","Kind":"role","Title":"T","Content":"C","RoleID":"r1","AgentID":"","CreatedAt":"2026-12-01T00:00:00Z","UpdatedAt":"2026-12-02T00:00:00Z"}]}]}],
		"memory":[],"team_memory":[{"ID":"m1","Kind":"team_memory","Title":"M","Content":"x","TeamID":"t1","AuthorID":"a1","UpdatedBy":"a1","CreatedAt":"0001-01-01T00:00:00Z","UpdatedAt":"2026-12-03T10:00:00.123456789Z"}],
		"base_prompts":[{"id":"b","name":"B","priority":0,"content":"bp"}],
		"reference_counts":{"org":0,"team":2,"project":0,"memory":1},
		"profile":{"account":"acc","runtime":"acp","harness":"claude","model":"m","profile_revision":7,"settings":{"context_window":200000}},
		"handoff":{"agent_id":"a1","content":"note","updated_at":"2026-12-15T06:00:00.5Z"},
		"context_window":200000,"memory_budget_tokens":4000,"memory_tokens":0,"scaffold_dropped":2}`
	new := `{"agent":{"id":"a1","name":"lead","team_id":"t1","runtime":"acp"},
		"roles":[{"priority":1,"chain":[{"role":"dev","documents":[{"id":"d1","kind":"role","title":"T","content":"C","role_id":"r1","created_at":"2026-12-01T00:00:00Z","updated_at":"2026-12-02T00:00:00Z"}]}]}],
		"team_memory":[{"id":"m1","kind":"team_memory","title":"M","content":"x","team_id":"t1","author_id":"a1","updated_by":"a1","updated_at":"2026-12-03T10:00:00.123456789Z"}],
		"base_prompts":[{"id":"b","name":"B","content":"bp"}],
		"reference_counts":{"team":2,"memory":1},
		"profile":{"account":"acc","runtime":"acp","harness":"claude","model":"m","profile_revision":7,"settings":{"context_window":200000}},
		"handoff":{"agent_id":"a1","content":"note","updated_at":"2026-12-15T06:00:00.5Z"},
		"context_window":"200000","memory_budget_tokens":"4000","scaffold_dropped":["a","b"],"wakeable":true}`
	for name, body := range map[string]string{"old": old, "new": new} {
		t.Run(name, func(t *testing.T) {
			p, err := decodeProvisioning([]byte(body))
			if err != nil {
				t.Fatal(err)
			}
			if p.Agent.ID != "a1" || p.Agent.Name != "lead" || p.Agent.TeamID != "t1" || p.Agent.Runtime != "acp" || !p.CanWake() {
				t.Errorf("agent %+v wake=%t", p.Agent, p.CanWake())
			}
			if len(p.Roles) != 1 || p.Roles[0].Priority != 1 || len(p.Roles[0].Chain) != 1 || p.Roles[0].Chain[0].Role != "dev" {
				t.Fatalf("roles %+v", p.Roles)
			}
			d := p.Roles[0].Chain[0].Documents[0]
			if d.ID != "d1" || d.Kind != "role" || d.Title != "T" || d.Content != "C" || d.RoleID != "r1" ||
				!d.UpdatedAt.Equal(time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)) {
				t.Errorf("document %+v", d)
			}
			if len(p.Memory) != 0 || len(p.TeamMemory) != 1 || p.TeamMemory[0].TeamID != "t1" || p.TeamMemory[0].AuthorID != "a1" || p.TeamMemory[0].UpdatedAt.Nanosecond() != 123456789 {
				t.Errorf("memory %+v / %+v", p.Memory, p.TeamMemory)
			}
			if len(p.BasePrompts) != 1 || p.BasePrompts[0].Priority != 0 || p.BasePrompts[0].Content != "bp" {
				t.Errorf("base prompts %+v", p.BasePrompts)
			}
			if p.ReferenceCounts != (ReferenceCounts{Team: 2, Agent: 1}) {
				t.Errorf("reference counts %+v", p.ReferenceCounts)
			}
			if p.Profile == nil || p.Profile.Account != "acc" || p.Profile.ProfileRevision != 7 {
				t.Fatalf("profile %+v", p.Profile)
			}
			if w := p.Profile.Settings.ContextWindow; w != 200000 {
				t.Errorf("profile context window %d (settings %+v)", w, p.Profile.Settings)
			}
			if p.Handoff == nil || p.Handoff.Content != "note" || p.Handoff.UpdatedAt != "2026-12-15T06:00:00.5Z" {
				t.Errorf("handoff %+v", p.Handoff)
			}
			if p.ContextWindow != 200000 || p.MemoryBudgetTokens != 4000 || p.MemoryTokens != 0 || p.ScaffoldDropped != 2 {
				t.Errorf("echo %s", p.LogLine())
			}
		})
	}
}

func TestDecodeProvisioningBrokenFieldIsIgnored(t *testing.T) {
	p, err := decodeProvisioning([]byte(`{"agent":{"name":"lead","runtime":["x"]},"context_window":"many","model":"m"}`))
	if err != nil {
		t.Fatal(err)
	}
	if p.Agent.Name != "lead" || p.Agent.Runtime != "" || p.ContextWindow != 0 || p.Model != "m" {
		t.Fatalf("got %+v", p)
	}
	if _, err := decodeProvisioning([]byte(`[]`)); err == nil {
		t.Fatal("want an error for a body that is not an object")
	}
}

func TestDecodeAgentInfoPascalAndSnake(t *testing.T) {
	for _, body := range []string{`{"ID":"a1","Name":"lead","Runtime":"acp","Model":"m","LeaseExpiresAt":"0001-01-01T00:00:00Z"}`, `{"id":"a1","name":"lead","runtime":"acp","model":"m"}`} {
		info, err := decodeAgentInfo([]byte(body))
		if err != nil || info != (AgentInfo{Name: "lead", Runtime: "acp", Model: "m"}) {
			t.Fatalf("%s: %+v %v", body, info, err)
		}
	}
}

func TestDecodeAppliedStatusOldAndNew(t *testing.T) {
	for _, body := range []string{
		`{"agent_id":"a1","applied_profile_revision":7,"applied_runtime":"acp","applied_harness":"","applied_model":"m","applied_at":"2026-12-18T15:00:00Z","profile_revision":8,"in_sync":false}`,
		`{"agent_id":"a1","applied_profile_revision":"7","applied_runtime":"acp","applied_model":"m","applied_at":"2026-12-18T15:00:00Z","profile_revision":"8"}`,
	} {
		s, err := decodeAppliedStatus([]byte(body))
		if err != nil || s.AgentID != "a1" || s.AppliedProfileRevision != 7 || s.ProfileRevision != 8 || s.InSync || s.AppliedAt != "2026-12-18T15:00:00Z" {
			t.Fatalf("%s: %+v %v", body, s, err)
		}
	}
}

func TestDecodeProvisioningNativeProfile(t *testing.T) {
	p, err := decodeProvisioning([]byte(`{"agent":{"name":"lead"},"profile":{"account":"acc","profile_revision":3,"restart_requested_revision":2,
		"model_context":{},"settings":{"context_window":"big","temperature":0.5,"max_output_tokens":8192}}}`))
	if err != nil {
		t.Fatal(err)
	}
	pr := p.Profile
	if pr == nil || pr.ProfileRevision != 3 || pr.RestartRequestedRevision != 2 || pr.ModelContext == nil {
		t.Fatalf("profile %+v", pr)
	}
	if m := pr.ModelContext; m.ContextWindow != nil || m.MaxContextWindow != nil || m.AutoCompactTokenLimit != nil || m.EffectiveContextWindowPercent != nil {
		t.Fatalf("absent limits set: %+v", m)
	}
	// A setting of the wrong type is left out; the others still apply.
	if pr.Settings.ContextWindow != 0 || pr.Settings.Temperature == nil || *pr.Settings.Temperature != 0.5 || string(pr.Settings.MaxOutputTokens) != "8192" {
		t.Fatalf("settings %+v", pr.Settings)
	}
}

func TestDecodeProfileModelContext(t *testing.T) {
	p, err := decodeProvisioning([]byte(`{"agent":{"name":"lead"},"profile":{"model_context":{"context_window":272000,
		"max_context_window":"872000","auto_compact_token_limit":null,"effective_context_window_percent":0}}}`))
	if err != nil {
		t.Fatal(err)
	}
	m := p.Profile.ModelContext
	if m == nil || m.ContextWindow == nil || *m.ContextWindow != 272000 || m.MaxContextWindow == nil || *m.MaxContextWindow != 872000 ||
		m.AutoCompactTokenLimit != nil || m.EffectiveContextWindowPercent == nil || *m.EffectiveContextWindowPercent != 0 {
		t.Fatalf("model context %+v", m)
	}
}
