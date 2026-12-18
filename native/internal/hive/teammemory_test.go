// SPDX-License-Identifier: Apache-2.0

package hive

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/config"
)

// fetchBody serves body as the provisioning response and returns it decoded.
func fetchBody(t *testing.T, body string) ProvisioningResponse {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	got, err := FetchProvisioning(context.Background(), srv.URL, "tok", config.TLSConfig{}, 1, time.Millisecond, "RT")
	if err != nil {
		t.Fatalf("FetchProvisioning: %v", err)
	}
	return got
}

func assertInOrder(t *testing.T, out string, wants ...string) {
	t.Helper()
	last := -1
	for _, want := range wants {
		idx := strings.Index(out, want)
		if idx < 0 {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
		if idx <= last {
			t.Fatalf("%q out of order in:\n%s", want, out)
		}
		last = idx
	}
}

func TestTeamMemoryDecodesAndRendersBetweenRolesAndAgentMemory(t *testing.T) {
	resp := fetchBody(t, `{"agent":{"name":"lead","runtime":"RT"},
		"roles":[{"priority":0,"chain":[{"role":"dev","documents":[{"ID":"r1","Title":"Rules","Content":"Test first."}]}]}],
		"memory":[{"ID":"m1","Kind":"memory","Title":"Mine","Content":"Private note.","AgentID":"agent-1","UpdatedAt":"2026-12-14T08:00:00Z"}],
		"team_memory":[
			{"ID":"t2","Kind":"team_memory","Title":"Zulu","Content":" Newest. ","TeamID":"team-1","AuthorID":"agent-1","UpdatedBy":"agent-2","UpdatedAt":"2026-12-15T10:30:00+02:00"},
			{"ID":"t1","Kind":"team_memory","Title":"Alpha","Content":"Older.","TeamID":"team-1","AuthorID":"agent-3","UpdatedBy":"agent-3","UpdatedAt":"2026-12-13T08:00:00Z"}]}`)
	if len(resp.TeamMemory) != 2 || resp.TeamMemory[0].TeamID != "team-1" {
		t.Fatalf("unexpected team memory: %+v", resp.TeamMemory)
	}

	out := FormatProvisioning(resp, MemoryBudget{})
	assertInOrder(t, out,
		"## Role Instructions",
		"## Team Memory\n\n### Zulu (t2)\n\n**Author:** agent-1 | **Updated:** 2026-12-15T08:30:00Z | **Updated by:** agent-2\n\nNewest.",
		"### Alpha (t1)\n\n**Author:** agent-3 | **Updated:** 2026-12-13T08:00:00Z\n\nOlder.",
		// Agent memory has no author and renders as before.
		"## Agent Memory\n\n### Mine (m1)\n\nPrivate note.",
	)
}

func TestTeamMemoryAbsentNullOrEmptyRendersNothing(t *testing.T) {
	const want = "## Agent Memory\n\n### Mine (m1)\n\nNote."
	for name, field := range map[string]string{
		"absent": ``,
		"null":   `,"team_memory":null`,
		"empty":  `,"team_memory":[]`,
		"blank":  `,"team_memory":[{"ID":"t1","Title":" ","Content":" ","AuthorID":"agent-1"}]`,
	} {
		t.Run(name, func(t *testing.T) {
			resp := fetchBody(t, `{"agent":{"name":"lead","runtime":"RT"},"memory":[{"ID":"m1","Title":"Mine","Content":"Note."}]`+field+`}`)
			if out := FormatProvisioning(resp, MemoryBudget{Agent: 16384, Team: 8192}); out != want {
				t.Fatalf("got:\n%s\nwant:\n%s", out, want)
			}
		})
	}
}

func TestTeamMemoryBudgetIsSeparateAndListsOverflow(t *testing.T) {
	big := strings.Repeat("x", 300)
	resp := ProvisioningResponse{
		TeamMemory: []Document{
			{ID: "t1", Title: "Small", Content: "Fits.", AuthorID: "agent-1"},
			{ID: "t2", Title: "Big", Content: big, AuthorID: "agent-1"},
		},
		Memory: []Document{{ID: "m1", Title: "Mine", Content: strings.Repeat("y", 300)}},
	}
	const teamOverflow = "### Additional Memory\n- Big (id: t2) — run `hive memory get t2`"

	out := FormatProvisioning(resp, MemoryBudget{Agent: 1000, Team: 100})
	assertInOrder(t, out, "## Team Memory", "### Small (t1)", teamOverflow, "## Agent Memory", "### Mine (m1)", "yyy")
	if strings.Contains(out, big) {
		t.Fatalf("overflow body should not be inlined:\n%s", out)
	}

	// Exhausting the agent budget leaves team memory alone, and <= 0 is unlimited.
	for _, unlimited := range []int{0, -1} {
		out = FormatProvisioning(resp, MemoryBudget{Agent: 10, Team: unlimited})
		assertInOrder(t, out, "## Team Memory", big, "## Agent Memory", "run `hive memory get m1`")
		if strings.Contains(out, "hive memory get t2") {
			t.Fatalf("unlimited team memory should not overflow:\n%s", out)
		}
	}
}

func TestTeamPromptsSortAfterSystemPrompts(t *testing.T) {
	// Hive offsets team prompt priorities above every system prompt. The names
	// sort the other way round, so only the priority can give this order.
	resp := fetchBody(t, `{"agent":{"name":"lead","runtime":"RT"},"base_prompts":[
		{"id":"tp_b","name":"a-team-second","priority":1000005,"content":"Team two."},
		{"id":"tp_a","name":"b-team-first","priority":1000000,"content":"Team one."},
		{"id":"bp_lead","name":"y-system-lead","priority":100,"content":"System two."},
		{"id":"bp_global","name":"z-system-global","priority":0,"content":"System one."}]}`)
	assertInOrder(t, FormatProvisioning(resp, MemoryBudget{}), "System one.", "System two.", "Team one.", "Team two.")
}
