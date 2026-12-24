// SPDX-License-Identifier: Apache-2.0

package hive

import (
	"encoding/json"
	"strings"
	"testing"
)

func memoryProvisioning(disabled bool) ProvisioningResponse {
	return ProvisioningResponse{
		Agent:           AgentIdentity{ID: "agt_1", Project: "keploria"},
		BasePrompts:     []ProvisioningBasePrompt{{ID: "bp_1", Name: "guard", Content: "Be careful."}},
		Roles:           []ProvisioningRoleGroup{{Chain: []ProvisioningChainEntry{{Role: "dev", Documents: []Document{{Title: "Rules", Content: "Do the work."}}}}}},
		OrgMemory:       []Document{{ID: "doc_o", Title: "Org", Content: "org fact"}},
		TeamMemory:      []Document{{ID: "doc_t", Title: "Team", Content: "team fact"}},
		ProjectMemory:   []Document{{ID: "doc_p", Title: "Project", Content: "project fact"}},
		Memory:          []Document{{ID: "doc_a", Title: "Mine", Content: "agent fact"}},
		ReferenceCounts: ReferenceCounts{Org: 1, Team: 2, Project: 3, Agent: 4},
		MemoryDisabled:  disabled,
	}
}

func TestFormatProvisioningMemoryDisabledLeavesMemoryOut(t *testing.T) {
	got := FormatProvisioning(memoryProvisioning(true), MemoryBudget{})
	for _, want := range []string{"## Base Prompts", "Be careful.", "## Role Instructions", "Do the work."} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	for _, unwanted := range []string{"Memory", "fact", "reference document", "hive memory"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("unexpected %q in:\n%s", unwanted, got)
		}
	}
}

func TestFormatProvisioningMemoryEnabledUnchanged(t *testing.T) {
	got := FormatProvisioning(memoryProvisioning(false), MemoryBudget{})
	for _, want := range []string{
		"## Organization Memory", "## Team Memory", "## Project Memory (keploria)", "## Agent Memory",
		"org fact", "team fact", "project fact", "agent fact",
		"1 reference document is not shown here", "4 reference documents are not shown here",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
}

func TestMemoryDisabledDecoding(t *testing.T) {
	for body, want := range map[string]bool{
		`{"memory_disabled": true}`:  true,
		`{"memory_disabled": false}`: false,
		`{}`:                         false,
	} {
		var resp ProvisioningResponse
		if err := json.Unmarshal([]byte(body), &resp); err != nil {
			t.Fatalf("%s: %v", body, err)
		}
		if resp.MemoryDisabled != want {
			t.Errorf("%s: MemoryDisabled = %v, want %v", body, resp.MemoryDisabled, want)
		}
	}
}

func TestStripMemoryGuidance(t *testing.T) {
	in := "# Boot\n\n- Use bash.\n- Use `hive memory get <id>` for overflow.\n- Store rules in Hive memory.\n- Use `hive get-provisioning`."
	want := "# Boot\n\n- Use bash.\n- Use `hive get-provisioning`."
	if got := StripMemoryGuidance(in); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}
