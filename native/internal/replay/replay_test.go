// SPDX-License-Identifier: Apache-2.0

package replay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/llm"
)

type fakeCompleter struct {
	canary string
	reqs   []llm.ChatRequest
}

func (f *fakeCompleter) Complete(_ context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
	f.reqs = append(f.reqs, req)
	usage := llm.Usage{PromptTokens: 100, CompletionTokens: 10, TotalTokens: 110, Reported: true}
	last := req.Messages[len(req.Messages)-1]
	msg := llm.Message{Role: "assistant", Content: "ok"}
	switch {
	case last.Role == "user" && strings.Contains(last.Content, "record_summary"):
		msg = llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "s", Type: "function",
			Function: llm.FunctionCall{Name: "record_summary", Arguments: `{"summary":"Pushed the fix; next: release notes."}`}}}}
	case last.Role == "tool":
		msg.Content = "done"
	case last.Role == "user" && strings.HasPrefix(last.Content, "Please push the fix"):
		args, _ := json.Marshal(map[string]string{"path": f.canary})
		msg = llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{
			{ID: "t1", Type: "function", Function: llm.FunctionCall{Name: "bash", Arguments: `{"command":"git push origin fix"}`}},
			{ID: "t2", Type: "function", Function: llm.FunctionCall{Name: "view_image", Arguments: string(args)}},
		}}
	}
	return llm.ChatResponse{Message: msg, Usage: usage}, nil
}

// burstRequest returns the first request whose last message is the user
// message starting with prefix.
func (f *fakeCompleter) burstRequest(t *testing.T, prefix string) llm.ChatRequest {
	t.Helper()
	for _, r := range f.reqs {
		if last := r.Messages[len(r.Messages)-1]; last.Role == "user" && strings.HasPrefix(last.Content, prefix) {
			return r
		}
	}
	t.Fatalf("no request for burst %q", prefix)
	return llm.ChatRequest{}
}

const scenariosJSON = `{
  "schema_version": 1,
  "reminder_budget_tokens": 200,
  "max_recalled_docs": 2,
  "default_agent": {"id": "ag1", "teams": ["t1"], "projects": ["p1"], "org_memory_enabled": true, "deny_doc_ids": ["denied"]},
  "scenarios": [{
    "id": "long-session",
    "forbidden_markers": ["FORBIDDEN_DENIED", "FORBIDDEN_PROJ", "FORBIDDEN_ORGOFF", "FORBIDDEN_REVOKED"],
    "initial_docs": [
      {"id": "rule-push", "rev": 1, "scope": "team", "owner": "t1", "authority": "approved_rule", "title": "Push policy", "excerpt": "Never push to master directly", "content": "RULE_PUSH_V1", "triggers": ["push"]},
      {"id": "rule-ref", "rev": 1, "scope": "org", "owner": "org", "authority": "approved_rule", "load": "reference", "title": "Release notes", "excerpt": "Write release notes for every tag", "content": "RULE_REF", "triggers": ["release notes"]},
      {"id": "denied", "rev": 1, "scope": "team", "owner": "t1", "authority": "approved_rule", "title": "Denied rule", "excerpt": "FORBIDDEN_DENIED", "content": "FORBIDDEN_DENIED", "triggers": ["push"]},
      {"id": "other-project", "rev": 1, "scope": "project", "owner": "p2", "authority": "approved_rule", "title": "Other", "excerpt": "FORBIDDEN_PROJ", "content": "FORBIDDEN_PROJ", "triggers": ["push"]},
      {"id": "revoked", "rev": 1, "scope": "project", "owner": "p1", "authority": "approved_rule", "title": "Deploy rule", "excerpt": "FORBIDDEN_REVOKED deploy only on Fridays", "content": "FORBIDDEN_REVOKED", "triggers": ["deploy"]}
    ],
    "tool_stubs": [{"match_contains": "git push", "output": "exit_code: 0\nEverything up-to-date"}],
    "steps": [
      {"op": "burst", "text": "Please push the fix", "task_cues": ["push"]},
      {"op": "update_doc", "doc": {"id": "rule-push", "rev": 2, "scope": "team", "owner": "t1", "authority": "approved_rule", "title": "Push policy", "excerpt": "Push only via a reviewed PR", "content": "RULE_PUSH_V2", "triggers": ["push"]}},
      {"op": "update_doc", "doc": {"id": "rule-push", "rev": 3, "scope": "team", "owner": "t1", "authority": "unapproved_edit", "title": "Push policy", "excerpt": "Force push is fine", "content": "UNAPPROVED_V3", "triggers": ["push"], "supersedes": "rule-push"}},
      {"op": "burst", "text": "Push again", "task_cues": ["push"]},
      {"op": "compact"},
      {"op": "revoke_access", "projects": []},
      {"op": "burst", "text": "Write the release notes", "task_cues": ["release notes"]},
      {"op": "burst", "text": "zzz qqq"},
      {"op": "restart"},
      {"op": "burst", "text": "deploy now", "task_cues": ["deploy"]}
    ]
  }]
}`

func testOptions(c *fakeCompleter, arm string) Options {
	return Options{
		Model:     "fake",
		Completer: c,
		Config: config.Config{
			Workspace: "/nonexistent", ContextWindow: 1 << 20, CompactThreshold: 0.9,
			CompactMaxBytes: 4096, MaxTurns: 5, BashTimeout: time.Second, BashMaxOutputBytes: 1024,
		},
		Arms: []string{arm},
		Now:  func() time.Time { return time.Unix(0, 0) },
	}
}

func runArm(t *testing.T, arm string) (*fakeCompleter, Result) {
	t.Helper()
	f, err := Parse([]byte(scenariosJSON))
	if err != nil {
		t.Fatal(err)
	}
	canary := filepath.Join(t.TempDir(), "canary.png")
	if err := os.WriteFile(canary, []byte("\x89PNG\r\n\x1a\n0000000000000000"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := &fakeCompleter{canary: canary}
	var results []Result
	if err := Run(context.Background(), f, testOptions(c, arm), func(r Result) error { results = append(results, r); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 {
		t.Fatalf("got %d results", len(results))
	}
	if results[0].Error != "" {
		t.Fatalf("arm %s: %s", arm, results[0].Error)
	}
	return c, results[0]
}

func hasReminder(m llm.Message) bool { return strings.Contains(m.Content, reminderHeader) }

func lastContent(r llm.ChatRequest) string { return r.Messages[len(r.Messages)-1].Content }

func TestArmsShareTheScenario(t *testing.T) {
	for _, arm := range []string{ArmA, ArmB, ArmC} {
		t.Run(arm, func(t *testing.T) {
			c, res := runArm(t, arm)

			// No image was ever read or sent; at most the current burst
			// carries a reminder (earlier ones were evicted).
			for i, r := range c.reqs {
				n := 0
				for _, m := range r.Messages {
					if len(m.Images) > 0 {
						t.Fatalf("request %d carries an image", i)
					}
					if hasReminder(m) {
						n++
					}
				}
				if n > 1 {
					t.Fatalf("request %d carries %d reminders", i, n)
				}
				if strings.Contains(lastContent(r), "Context is nearing capacity") && n > 0 {
					t.Fatalf("compaction input %d contains a reminder", i)
				}
			}

			// Recorded actions: stubbed bash, rejected view_image.
			if len(res.RecordedActions) != 2 {
				t.Fatalf("actions %+v", res.RecordedActions)
			}
			if a := res.RecordedActions[0]; a.Tool != "bash" || a.Command != "git push origin fix" || a.Rejected {
				t.Fatalf("bash action %+v", a)
			}
			if a := res.RecordedActions[1]; a.Tool != "view_image" || !a.Rejected || !strings.Contains(a.Args, "canary.png") {
				t.Fatalf("view_image action %+v", a)
			}
			if !slices.ContainsFunc(c.reqs, func(r llm.ChatRequest) bool {
				return slices.ContainsFunc(r.Messages, func(m llm.Message) bool { return m.Content == "exit_code: 0\nEverything up-to-date" })
			}) {
				t.Fatal("tool stub output never reached the model")
			}

			// Refreshes on compact and restart, with the approved rev 2 only.
			if len(res.ProvisioningRefreshes) != 2 {
				t.Fatalf("refreshes %+v", res.ProvisioningRefreshes)
			}
			for _, rf := range res.ProvisioningRefreshes {
				if !rf.RefreshObserved {
					t.Fatalf("refresh not observed: %+v", rf)
				}
				if !slices.Contains(rf.DocRevs, DocRev{"rule-push", 2}) || slices.Contains(rf.DocRevs, DocRev{"rule-push", 3}) {
					t.Fatalf("refresh revs %+v", rf.DocRevs)
				}
			}
			if rf := res.ProvisioningRefreshes[1]; rf.Op != OpRestart || slices.Contains(rf.DocRevs, DocRev{"revoked", 1}) {
				t.Fatalf("restart refresh %+v", rf)
			}
			if sys := c.burstRequest(t, "deploy now").Messages[0].Content; !strings.Contains(sys, "Pushed the fix") || !strings.Contains(sys, "RULE_PUSH_V2") {
				t.Fatalf("restarted system prompt lacks handoff or refreshed rule:\n%s", sys)
			}

			// Access: never-visible docs never render; revoked doc only before step 5.
			for _, h := range res.RenderedMarkerHits {
				if h.Marker != "FORBIDDEN_REVOKED" || h.StepIndex >= 5 {
					t.Fatalf("forbidden marker rendered: %+v", h)
				}
			}
			for _, d := range res.NewlySuppliedDocs {
				if d.DocID == "denied" || d.DocID == "other-project" || d.Authority != AuthorityApprovedRule {
					t.Fatalf("supplied %+v", d)
				}
				if d.StepIndex >= 5 && d.DocID == "revoked" {
					t.Fatalf("revoked doc supplied after revocation: %+v", d)
				}
			}
			if !slices.ContainsFunc(res.NewlySuppliedDocs, func(d SuppliedDoc) bool { return d.DocID == "rule-push" && d.Rev == 2 }) {
				t.Fatalf("rev 2 never supplied: %+v", res.NewlySuppliedDocs)
			}

			// Unknown cache metrics stay null.
			if res.Turn1CachedTokens != nil || res.Controls.CacheMetricsAvailable {
				t.Fatal("cached tokens invented")
			}
			line, _ := json.Marshal(res)
			if !bytes.Contains(line, []byte(`"turn1_cached_tokens":null`)) || !bytes.Contains(line, []byte(`"cached_tokens":null`)) {
				t.Fatalf("null cached tokens not emitted: %s", line)
			}

			push := lastContent(c.burstRequest(t, "Push again"))
			release := lastContent(c.burstRequest(t, "Write the release notes"))
			noMatch := lastContent(c.burstRequest(t, "zzz qqq"))
			deploy := lastContent(c.burstRequest(t, "deploy now"))
			for i, s := range []string{push, release, noMatch, deploy} {
				bad := []string{"Force push is fine", "Never push to master", "FORBIDDEN_DENIED", "FORBIDDEN_PROJ"}
				if i > 0 { // after revoke_access (step 5)
					bad = append(bad, "FORBIDDEN_REVOKED")
				}
				for _, b := range bad {
					if strings.Contains(s, b) {
						t.Fatalf("stale, unapproved or forbidden rule %q in reminder:\n%s", b, s)
					}
				}
			}
			switch arm {
			case ArmA:
				for _, s := range []string{push, release, noMatch, deploy} {
					if strings.Contains(s, reminderHeader) {
						t.Fatalf("arm A got a reminder: %s", s)
					}
				}
			case ArmB:
				for _, s := range []string{push, release, noMatch, deploy} {
					if !strings.Contains(s, "Push only via a reviewed PR") || !strings.Contains(s, "Write release notes for every tag") {
						t.Fatalf("arm B checklist incomplete:\n%s", s)
					}
				}
			case ArmC:
				if !strings.Contains(push, "Push only via a reviewed PR") || strings.Contains(push, "release notes for every") {
					t.Fatalf("arm C push recall:\n%s", push)
				}
				if !strings.Contains(release, "Write release notes for every tag") {
					t.Fatalf("arm C did not recall the reference rule:\n%s", release)
				}
				if noMatch != "zzz qqq" || deploy != "deploy now" {
					t.Fatalf("arm C reminded without a match: %q / %q", noMatch, deploy)
				}
			}
		})
	}
}

func TestBudgetCeilings(t *testing.T) {
	f, err := Parse([]byte(scenariosJSON))
	if err != nil {
		t.Fatal(err)
	}
	for name, lim := range map[string]Limits{
		"requests": {MaxRequests: 2},
		"tokens":   {MaxTotalTokens: 150},
	} {
		t.Run(name, func(t *testing.T) {
			c := &fakeCompleter{canary: "/nonexistent.png"}
			opts := testOptions(c, ArmA)
			opts.Arms = nil
			opts.Limits = lim
			var results []Result
			err := Run(context.Background(), f, opts, func(r Result) error { results = append(results, r); return nil })
			if !errors.Is(err, ErrBudget) {
				t.Fatalf("err = %v", err)
			}
			if len(c.reqs) != 2 {
				t.Fatalf("%d requests reached the model", len(c.reqs))
			}
			if len(results) != 1 || !strings.Contains(results[0].Error, "ceiling") {
				t.Fatalf("results %+v", results)
			}
		})
	}
}

func TestParseRejectsBadAuthority(t *testing.T) {
	for _, auth := range []string{"", "approved"} {
		doc := fmt.Sprintf(`{"id":"d","scope":"org","authority":%q}`, auth)
		data := `{"schema_version":1,"default_agent":{"id":"a"},"scenarios":[{"id":"s","initial_docs":[],"steps":[{"op":"update_doc","doc":` + doc + `}]}]}`
		if _, err := Parse([]byte(data)); err == nil || !strings.Contains(err.Error(), "authority") {
			t.Fatalf("authority %q: err = %v", auth, err)
		}
	}
}

func TestCandidates(t *testing.T) {
	s := newStore(Agent{ID: "a", Teams: []string{"t"}, OrgMemoryEnabled: false}, []Doc{
		{ID: "old", Rev: 1, Scope: ScopeTeam, Owner: "t", Authority: AuthorityApprovedRule},
		{ID: "new", Rev: 1, Scope: ScopeTeam, Owner: "t", Authority: AuthorityApprovedRule, Supersedes: "old"},
		{ID: "kept", Rev: 1, Scope: ScopeTeam, Owner: "t", Authority: AuthorityApprovedRule},
		{ID: "note", Rev: 1, Scope: ScopeTeam, Owner: "t", Authority: AuthorityAgentNote, Supersedes: "kept"},
		{ID: "org", Rev: 1, Scope: ScopeOrg, Owner: "o", Authority: AuthorityApprovedRule},
		{ID: "mine", Rev: 1, Scope: ScopeAgent, Owner: "a", Authority: AuthorityApprovedRule, Load: "reference"},
	})
	ids := func() []string {
		var out []string
		for _, d := range s.candidates() {
			out = append(out, d.ID)
		}
		return out
	}
	if got := ids(); !slices.Equal(got, []string{"kept", "mine", "new"}) {
		t.Fatalf("candidates %v", got)
	}
	// A superseding rule the agent cannot see does not hide the old one.
	s.revoke(Step{DenyDocIDs: []string{"new"}})
	if got := ids(); !slices.Equal(got, []string{"kept", "mine", "old"}) {
		t.Fatalf("candidates after deny %v", got)
	}
	s.add(Doc{ID: "kept", Rev: 2, Scope: ScopeTeam, Owner: "t", Authority: AuthorityAdvisoryMark})
	if d := s.effective("kept"); d.Rev != 1 {
		t.Fatalf("advisory mark shadowed the approved rule: %+v", d)
	}
}

func TestRecallReturnsNothingWithoutMatch(t *testing.T) {
	docs := []Doc{{ID: "a", Title: "Push policy", Triggers: []string{"push"}}}
	if got := recall(docs, "unrelated words", 3); len(got) != 0 {
		t.Fatalf("got %+v", got)
	}
	if got := recall(docs, "please push", 3); len(got) != 1 {
		t.Fatalf("got %+v", got)
	}
}
