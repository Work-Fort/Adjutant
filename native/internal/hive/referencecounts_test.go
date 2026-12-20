// SPDX-License-Identifier: Apache-2.0

package hive

import (
	"strings"
	"testing"
)

const (
	refOrg     = "150 reference documents are not shown here. Find them with `hive memory search \"<words>\" --level org`, then `hive memory get <id>`."
	refTeam    = "2 reference documents are not shown here. Find them with `hive memory search \"<words>\" --level team`, then `hive memory get <id>`."
	refProject = "1 reference document is not shown here. Find it with `hive memory search \"<words>\" --level project`, then `hive memory get <id>`."
	refAgent   = "3 reference documents are not shown here. Find them with `hive memory search \"<words>\" --level agent --owner ag_1`, then `hive memory get <id>`."
)

func TestReferenceCountsMissingNullOrZeroChangeNothing(t *testing.T) {
	const want = "## Project Memory (adjutant)\n\n### Proj (p1)\n\nProject note.\n\n## Agent Memory\n\n### Mine (m1)\n\nNote."
	for name, field := range map[string]string{
		"missing":     ``,
		"null":        `,"reference_counts":null`,
		"empty":       `,"reference_counts":{}`,
		"zero":        `,"reference_counts":{"org":0,"team":0,"project":0,"memory":0}`,
		"null levels": `,"reference_counts":{"org":null,"team":null,"project":null,"memory":null}`,
		"unknown key": `,"reference_counts":{"org":0,"galaxy":{"n":7}}`,
	} {
		t.Run(name, func(t *testing.T) {
			resp := fetchBody(t, `{"agent":{"name":"lead","runtime":"RT","project":"adjutant"},
				"project_memory":[{"ID":"p1","Title":"Proj","Content":"Project note."}],
				"memory":[{"ID":"m1","Title":"Mine","Content":"Note."}]`+field+`}`)
			if out := FormatProvisioning(resp, MemoryBudget{}); out != want {
				t.Fatalf("got:\n%s\nwant:\n%s", out, want)
			}
		})
	}
}

func TestReferenceCountsRenderForLevelsWithoutDocuments(t *testing.T) {
	resp := fetchBody(t, `{"agent":{"id":"ag_1","name":"lead","runtime":"RT","project":"adjutant"},
		"reference_counts":{"org":150,"team":2,"project":1,"memory":3,"galaxy":9}}`)
	const want = "## Organization Memory\n\n" + refOrg +
		"\n\n## Team Memory\n\n" + refTeam +
		"\n\n## Project Memory (adjutant)\n\n" + refProject +
		"\n\n## Agent Memory\n\n" + refAgent
	// A budget of one byte must not cut the lines.
	for _, n := range []int{0, 1} {
		if out := FormatProvisioning(resp, MemoryBudget{Org: n, Team: n, Project: n, Agent: n}); out != want {
			t.Fatalf("budget %d: got:\n%s\nwant:\n%s", n, out, want)
		}
	}
}

func TestReferenceCountFollowsDocumentsAndOverflow(t *testing.T) {
	small := Document{ID: "o1", Title: "Small", Content: "Fits."}
	resp := ProvisioningResponse{
		OrgMemory:       []Document{small, {ID: "o2", Title: "Big", Content: strings.Repeat("x", 300)}},
		ReferenceCounts: ReferenceCounts{Org: 150},
	}
	// The budget fits the small document exactly: the line must not use any of it.
	budget := MemoryBudget{Org: len(formatMemoryEntry(small, small.Content))}
	const want = "## Organization Memory\n\n### Small (o1)\n\nFits.\n\n" +
		"### Additional Memory\n- Big (id: o2) — run `hive memory get o2`\n\n" + refOrg
	if out := FormatProvisioning(resp, budget); out != want {
		t.Fatalf("got:\n%s\nwant:\n%s", out, want)
	}
}

func TestReferenceCountWithoutAgentIDHasNoOwner(t *testing.T) {
	out := FormatProvisioning(ProvisioningResponse{ReferenceCounts: ReferenceCounts{Agent: 3}}, MemoryBudget{})
	if !strings.Contains(out, "--level agent`") || strings.Contains(out, "--owner") {
		t.Fatalf("got:\n%s", out)
	}
}
