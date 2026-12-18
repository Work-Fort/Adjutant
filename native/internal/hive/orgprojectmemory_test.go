// SPDX-License-Identifier: Apache-2.0

package hive

import (
	"strings"
	"testing"
)

func TestOrgAndProjectMemoryDecodeAndRenderBroadestFirst(t *testing.T) {
	resp := fetchBody(t, `{"agent":{"name":"lead","runtime":"RT","project":"adjutant"},
		"roles":[{"priority":0,"chain":[{"role":"dev","documents":[{"ID":"r1","Title":"Rules","Content":"Test first."}]}]}],
		"memory":[{"ID":"m1","Kind":"memory","Title":"Mine","Content":"Private note."}],
		"team_memory":[{"ID":"t1","Kind":"team_memory","Title":"Team","Content":"Team note.","TeamID":"team-1","AuthorID":"agent-1"}],
		"org_memory":[
			{"ID":"o2","Kind":"org_memory","Title":"Newest Org","Content":"Org two.","AuthorID":"agent-2","UpdatedAt":"2026-12-16T08:00:00Z"},
			{"ID":"o1","Kind":"org_memory","Title":"Older Org","Content":"Org one."}],
		"project_memory":[{"ID":"p1","Kind":"project_memory","Title":"Proj","Content":"Project note.","ProjectID":"prj-1","AuthorID":"agent-3","UpdatedBy":"agent-4","UpdatedAt":"2026-12-15T08:00:00Z"}]}`)
	if resp.Agent.Project != "adjutant" {
		t.Fatalf("unexpected agent project: %q", resp.Agent.Project)
	}
	if len(resp.OrgMemory) != 2 || resp.OrgMemory[0].Kind != "org_memory" || resp.OrgMemory[0].AuthorID != "agent-2" {
		t.Fatalf("unexpected org memory: %+v", resp.OrgMemory)
	}
	if len(resp.ProjectMemory) != 1 || resp.ProjectMemory[0].ProjectID != "prj-1" || resp.ProjectMemory[0].Kind != "project_memory" {
		t.Fatalf("unexpected project memory: %+v", resp.ProjectMemory)
	}

	out := FormatProvisioning(resp, MemoryBudget{})
	assertInOrder(t, out,
		"## Role Instructions",
		"## Organization Memory\n\n### Newest Org (o2)\n\n**Author:** agent-2 | **Updated:** 2026-12-16T08:00:00Z\n\nOrg two.",
		"### Older Org (o1)\n\nOrg one.",
		"## Team Memory\n\n### Team (t1)",
		"## Project Memory (adjutant)\n\n### Proj (p1)\n\n**Author:** agent-3 | **Updated:** 2026-12-15T08:00:00Z | **Updated by:** agent-4\n\nProject note.",
		"## Agent Memory\n\n### Mine (m1)\n\nPrivate note.",
	)
}

func TestProjectMemoryHeadingWithoutAgentProject(t *testing.T) {
	resp := fetchBody(t, `{"agent":{"name":"lead","runtime":"RT"},
		"project_memory":[{"ID":"p1","Kind":"project_memory","Title":"Proj","Content":"Project note.","ProjectID":"prj-1"}]}`)
	const want = "## Project Memory\n\n### Proj (p1)\n\nProject note."
	if out := FormatProvisioning(resp, MemoryBudget{}); out != want {
		t.Fatalf("got:\n%s\nwant:\n%s", out, want)
	}
	resp.Agent.Project = "  "
	if out := FormatProvisioning(resp, MemoryBudget{}); out != want {
		t.Fatalf("blank project: got:\n%s\nwant:\n%s", out, want)
	}
}

func TestOrgAndProjectMemoryAbsentNullOrEmptyRendersNothing(t *testing.T) {
	const want = "## Agent Memory\n\n### Mine (m1)\n\nNote."
	for name, field := range map[string]string{
		"absent": ``,
		"null":   `,"org_memory":null,"project_memory":null`,
		"empty":  `,"org_memory":[],"project_memory":[]`,
		"blank":  `,"org_memory":[{"ID":"o1","Title":" ","Content":" "}],"project_memory":[{"ID":"p1","Title":"","Content":" ","ProjectID":"prj-1"}]`,
	} {
		t.Run(name, func(t *testing.T) {
			resp := fetchBody(t, `{"agent":{"name":"lead","runtime":"RT","project":"adjutant"},"memory":[{"ID":"m1","Title":"Mine","Content":"Note."}]`+field+`}`)
			out := FormatProvisioning(resp, MemoryBudget{Org: 8192, Team: 8192, Project: 8192, Agent: 16384})
			if out != want {
				t.Fatalf("got:\n%s\nwant:\n%s", out, want)
			}
		})
	}
}

func TestMemoryBudgetsAreIndependentPerLevel(t *testing.T) {
	big := func(c string) string { return strings.Repeat(c, 300) }
	resp := ProvisioningResponse{
		Agent: AgentIdentity{Project: "adjutant"},
		OrgMemory: []Document{
			{ID: "o1", Title: "OrgSmall", Content: "Fits."},
			{ID: "o2", Title: "OrgBig", Content: big("o")},
		},
		TeamMemory: []Document{{ID: "t1", Title: "TeamBig", Content: big("t")}},
		ProjectMemory: []Document{
			{ID: "p1", Title: "ProjSmall", Content: "Fits."},
			{ID: "p2", Title: "ProjBig", Content: big("p")},
		},
		Memory: []Document{{ID: "m1", Title: "Mine", Content: big("m")}},
	}

	// Tight org and project caps overflow only those sections.
	out := FormatProvisioning(resp, MemoryBudget{Org: 100, Team: 1000, Project: 100, Agent: 1000})
	assertInOrder(t, out,
		"## Organization Memory", "### OrgSmall (o1)", "- OrgBig (id: o2) — run `hive memory get o2`",
		"## Team Memory", big("t"),
		"## Project Memory (adjutant)", "### ProjSmall (p1)", "- ProjBig (id: p2) — run `hive memory get p2`",
		"## Agent Memory", big("m"),
	)
	if strings.Contains(out, big("o")) || strings.Contains(out, big("p")) {
		t.Fatalf("overflow bodies should not be inlined:\n%s", out)
	}

	// Exhausting team and agent budgets leaves org and project memory alone,
	// and <= 0 is unlimited.
	for _, unlimited := range []int{0, -1} {
		out = FormatProvisioning(resp, MemoryBudget{Org: unlimited, Team: 10, Project: unlimited, Agent: 10})
		assertInOrder(t, out,
			"## Organization Memory", big("o"),
			"## Team Memory", "run `hive memory get t1`",
			"## Project Memory (adjutant)", big("p"),
			"## Agent Memory", "run `hive memory get m1`",
		)
		if strings.Contains(out, "hive memory get o2") || strings.Contains(out, "hive memory get p2") {
			t.Fatalf("unlimited org/project memory should not overflow:\n%s", out)
		}
	}
}
