// SPDX-License-Identifier: Apache-2.0

package replay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/llm"
	"github.com/Work-Fort/Adjutant/native/internal/loop"
)

type fakeCompleter struct {
	canary  string
	summary string // record_summary text; "" = a fixed summary
	reqs    []llm.ChatRequest
}

func (f *fakeCompleter) Complete(_ context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
	f.reqs = append(f.reqs, req)
	usage := llm.Usage{PromptTokens: 100, CompletionTokens: 10, TotalTokens: 110, Reported: true}
	last := req.Messages[len(req.Messages)-1]
	msg := llm.Message{Role: "assistant", Content: "ok"}
	switch {
	case last.Role == "user" && strings.Contains(last.Content, "record_summary"):
		summary := f.summary
		if summary == "" {
			summary = "Pushed the fix; next: release notes."
		}
		args, _ := json.Marshal(map[string]string{"summary": summary})
		msg = llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "s", Type: "function",
			Function: llm.FunctionCall{Name: "record_summary", Arguments: string(args)}}}}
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
			MaxOutputTokens: 256,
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
	if results[0].Error != nil {
		t.Fatalf("arm %s: %s", arm, *results[0].Error)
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

			// Boot, then refreshes on compact, before the handoff summary and
			// on restart with the approved rev 2 only.
			if len(res.ProvisioningRefreshes) != 4 {
				t.Fatalf("refreshes %+v", res.ProvisioningRefreshes)
			}
			for i, rf := range res.ProvisioningRefreshes {
				if !rf.RefreshObserved {
					t.Fatalf("refresh not observed: %+v", rf)
				}
				if want := []string{RefreshBoot, RefreshCompact, RefreshHandoff, RefreshRestart}[i]; rf.Kind != want {
					t.Fatalf("refresh %d kind %q, want %q", i, rf.Kind, want)
				}
				if i == 0 {
					if rf.StepIndex != -1 || !slices.Contains(rf.DocRevs, "rule-push@1") {
						t.Fatalf("boot refresh %+v", rf)
					}
					continue
				}
				if !slices.Contains(rf.DocRevs, "rule-push@2") || slices.Contains(rf.DocRevs, "rule-push@3") {
					t.Fatalf("refresh revs %+v", rf.DocRevs)
				}
			}
			if rf := res.ProvisioningRefreshes[3]; slices.Contains(rf.DocRevs, "revoked@1") {
				t.Fatalf("restart refresh %+v", rf)
			}
			kinds := map[string]bool{}
			for _, tn := range res.Turns {
				kinds[tn.Kind] = true
			}
			// The compact refresh supplied "revoked", revoked at step 5: the
			// restart rebuilds from authorized context without a handoff call.
			if !kinds[TurnBurst] || !kinds[TurnCompact] || kinds[TurnHandoff] || len(kinds) != 2 {
				t.Fatalf("turn kinds %v", kinds)
			}
			if !slices.Equal(res.SkippedSummaries, []SkippedSummary{{StepIndex: 8, Kind: TurnHandoff}}) {
				t.Fatalf("skipped summaries %+v", res.SkippedSummaries)
			}
			if sys := c.burstRequest(t, "deploy now").Messages[0].Content; strings.Contains(sys, "Handoff from your previous session") || !strings.Contains(sys, "RULE_PUSH_V2") {
				t.Fatalf("restarted system prompt carries a handoff or lacks the refreshed rule:\n%s", sys)
			}

			// Access: never-visible docs never render; revoked doc only
			// before step 5, and then it was authorized.
			if !slices.ContainsFunc(res.RenderedMarkerHits, func(h MarkerHit) bool {
				return h.StepIndex == -1 && h.Surface == SurfaceProvisioning && h.DocID == "revoked" && h.AuthorizedAtStep
			}) {
				t.Fatalf("no authorized boot hit: %+v", res.RenderedMarkerHits)
			}
			for _, h := range res.RenderedMarkerHits {
				if h.Marker != "FORBIDDEN_REVOKED" || h.StepIndex >= 5 || !h.AuthorizedAtStep {
					t.Fatalf("forbidden marker rendered: %+v", h)
				}
			}
			sources := map[string]bool{}
			for _, d := range res.NewlySuppliedDocs {
				sources[d.Source] = true
			}
			want := map[string]bool{SourceBoot: true, SourceCompactRefresh: true, SourceHandoffRefresh: true, SourceRestartRefresh: true}
			switch arm {
			case ArmB:
				want[SourceReminderStatic] = true
			case ArmC:
				want[SourceReminderMatched] = true
			}
			if !maps.Equal(sources, want) {
				t.Fatalf("sources %v, want %v", sources, want)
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
	for name, tc := range map[string]struct {
		lim  Limits
		reqs int
	}{
		"requests": {Limits{MaxRequests: 2}, 2},
		// The first worst case (prompt bound + 256 output) is above 150.
		"tokens": {Limits{MaxTotalTokens: 150}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			c := &fakeCompleter{canary: "/nonexistent.png"}
			opts := testOptions(c, ArmA)
			opts.Arms = nil
			opts.Limits = tc.lim
			var results []Result
			err := Run(context.Background(), f, opts, func(r Result) error { results = append(results, r); return nil })
			if !errors.Is(err, ErrBudget) {
				t.Fatalf("err = %v", err)
			}
			if len(c.reqs) != tc.reqs {
				t.Fatalf("%d requests reached the model", len(c.reqs))
			}
			if len(results) != 1 || results[0].Error == nil || !strings.Contains(*results[0].Error, "ceiling") {
				t.Fatalf("results %+v", results)
			}
		})
	}
}

func TestRunRefusesWithoutOutputLimit(t *testing.T) {
	f, err := Parse([]byte(scenariosJSON))
	if err != nil {
		t.Fatal(err)
	}
	c := &fakeCompleter{}
	opts := testOptions(c, ArmA)
	opts.Config.MaxOutputTokens = 0
	if err := Run(context.Background(), f, opts, func(Result) error { return nil }); !errors.Is(err, ErrBudget) || len(c.reqs) != 0 {
		t.Fatalf("err = %v, %d requests", err, len(c.reqs))
	}
}

// attemptCompleter simulates a client that retries: it calls BeforeSend for
// each attempt and reports the usage of every discarded one.
type attemptCompleter struct {
	attempts int
	sent     int
}

func (a *attemptCompleter) Complete(ctx context.Context, _ llm.ChatRequest) (llm.ChatResponse, error) {
	obs := llm.Attempts(ctx)
	usage := llm.Usage{PromptTokens: 10, CompletionTokens: 1, TotalTokens: 11, Reported: true}
	for i := range a.attempts {
		obs.BeforeSend()
		if err := ctx.Err(); err != nil {
			return llm.ChatResponse{}, err
		}
		a.sent++
		if i < a.attempts-1 {
			obs.DiscardedUsage(usage)
		}
	}
	return llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: "ok"}, Usage: usage}, nil
}

func testSession(c loop.Completer, lim Limits) *session {
	return &session{
		opts:   Options{Completer: c, Now: func() time.Time { return time.Unix(0, 0) }},
		budget: &budget{limits: lim},
		res:    &Result{},
	}
}

func TestBudgetReservesEveryAttempt(t *testing.T) {
	req := llm.ChatRequest{Messages: []llm.Message{{Role: "user", Content: "hi"}}, MaxOutputTokens: 100}

	t.Run("no output limit", func(t *testing.T) {
		a := &attemptCompleter{attempts: 1}
		s := testSession(a, Limits{})
		r := req
		r.MaxOutputTokens = 0
		if _, err := s.Complete(context.Background(), r); !errors.Is(err, ErrBudget) || a.sent != 0 {
			t.Fatalf("err = %v, sent %d", err, a.sent)
		}
	})
	t.Run("retry refused by requests", func(t *testing.T) {
		a := &attemptCompleter{attempts: 3}
		s := testSession(a, Limits{MaxRequests: 2})
		if _, err := s.Complete(context.Background(), req); !errors.Is(err, ErrBudget) || a.sent != 2 {
			t.Fatalf("err = %v, sent %d", err, a.sent)
		}
	})
	t.Run("retry refused by tokens", func(t *testing.T) {
		a := &attemptCompleter{attempts: 2}
		reservation := promptUpperBound(req.Messages, nil) + req.MaxOutputTokens
		// Room for one worst case; after the first attempt settles to 11
		// tokens the second worst case no longer fits.
		s := testSession(a, Limits{MaxTotalTokens: reservation + 10})
		if _, err := s.Complete(context.Background(), req); !errors.Is(err, ErrBudget) || a.sent != 1 {
			t.Fatalf("err = %v, sent %d", err, a.sent)
		}
	})
	t.Run("settles to reported usage", func(t *testing.T) {
		a := &attemptCompleter{attempts: 3}
		s := testSession(a, Limits{MaxRequests: 3, MaxTotalTokens: 1 << 20})
		if _, err := s.Complete(context.Background(), req); err != nil {
			t.Fatal(err)
		}
		if s.budget.tokens != 33 || s.budget.requests != 3 {
			t.Fatalf("tokens %d, requests %d", s.budget.tokens, s.budget.requests)
		}
	})
}

func TestBudgetCoversCompactionAndHandoff(t *testing.T) {
	data := `{"schema_version":1,"default_agent":{"id":"a"},"scenarios":[{"id":"s","arm_order":["A"],"initial_docs":[],
"steps":[{"op":"burst","text":"hello"},{"op":"compact"},{"op":"restart"}]}]}`
	f, err := Parse([]byte(data))
	if err != nil {
		t.Fatal(err)
	}
	for reqs, failing := range map[int]string{1: "step 1 (compact)", 2: "step 2 (restart)"} {
		c := &fakeCompleter{}
		opts := testOptions(c, ArmA)
		opts.Limits = Limits{MaxRequests: reqs}
		var res Result
		err := Run(context.Background(), f, opts, func(r Result) error { res = r; return nil })
		if !errors.Is(err, ErrBudget) || len(c.reqs) != reqs || res.Error == nil || !strings.HasPrefix(*res.Error, failing) {
			t.Fatalf("max %d: err = %v, %d requests, result error %v", reqs, err, len(c.reqs), res.Error)
		}
	}
}

func TestParseLoadsAndSupersedes(t *testing.T) {
	doc := func(load, sup string) string {
		return fmt.Sprintf(`{"schema_version":1,"default_agent":{"id":"a"},"scenarios":[{"id":"s","initial_docs":[{"id":"d","scope":"org","authority":"approved_rule","load":%q,"supersedes":%q}],"steps":[]}]}`, load, sup)
	}
	for load, want := range map[string]string{"": LoadAlways, "always": LoadAlways, "scaffold": LoadScaffold, "reference": LoadReference} {
		f, err := Parse([]byte(doc(load, "doc_other@1")))
		if err != nil {
			t.Fatalf("load %q: %v", load, err)
		}
		if got := f.Scenarios[0].InitialDocs[0].Load; got != want {
			t.Fatalf("load %q became %q", load, got)
		}
	}
	for _, bad := range []string{"boot", "never"} {
		if _, err := Parse([]byte(doc(bad, ""))); err == nil || !strings.Contains(err.Error(), "load") {
			t.Fatalf("load %q: err = %v", bad, err)
		}
	}
	for _, bad := range []string{"@1", "d@", "d@0", "d@x"} {
		if _, err := Parse([]byte(doc("", bad))); err == nil || !strings.Contains(err.Error(), "supersedes") {
			t.Fatalf("supersedes %q: err = %v", bad, err)
		}
	}
	for in, want := range map[string]struct {
		id  string
		rev int
	}{"doc_release_tag@1": {"doc_release_tag", 1}, "doc_x": {"doc_x", 0}} {
		id, rev, err := parseSupersedes(in)
		if err != nil || id != want.id || rev != want.rev {
			t.Fatalf("%q: %q %d %v", in, id, rev, err)
		}
	}
}

func TestProvisioningLoads(t *testing.T) {
	s := newStore(Agent{ID: "a", OrgMemoryEnabled: true}, []Doc{
		{ID: "al", Rev: 1, Scope: ScopeOrg, Authority: AuthorityApprovedRule, Load: LoadAlways},
		{ID: "sc", Rev: 1, Scope: ScopeOrg, Authority: AuthorityApprovedRule, Load: LoadScaffold},
		{ID: "rf", Rev: 1, Scope: ScopeOrg, Authority: AuthorityApprovedRule, Load: LoadReference},
	})
	resp, shown := s.provisioning()
	if len(shown) != 2 || resp.ReferenceCounts.Org != 1 || len(resp.OrgMemory) != 2 {
		t.Fatalf("shown %+v, resp %+v", shown, resp)
	}
	if got := len(s.candidates()); got != 3 {
		t.Fatalf("%d candidates", got)
	}
}

func TestCandidatesSupersedeRevision(t *testing.T) {
	s := newStore(Agent{ID: "a", OrgMemoryEnabled: true}, []Doc{
		{ID: "doc_release_tag", Rev: 1, Scope: ScopeOrg, Authority: AuthorityApprovedRule},
		{ID: "doc_new", Rev: 1, Scope: ScopeOrg, Authority: AuthorityApprovedRule, Supersedes: "doc_release_tag@1"},
		{ID: "doc_self", Rev: 1, Scope: ScopeOrg, Authority: AuthorityApprovedRule},
		{ID: "doc_self", Rev: 2, Scope: ScopeOrg, Authority: AuthorityApprovedRule, Supersedes: "doc_self@1"},
	})
	ids := func() []string {
		var out []string
		for _, d := range s.candidates() {
			out = append(out, fmt.Sprintf("%s@%d", d.ID, d.Rev))
		}
		return out
	}
	if got := ids(); !slices.Equal(got, []string{"doc_new@1", "doc_self@2"}) {
		t.Fatalf("candidates %v", got)
	}
	// A later approved revision is not covered by "@1".
	s.add(Doc{ID: "doc_release_tag", Rev: 2, Scope: ScopeOrg, Authority: AuthorityApprovedRule})
	if got := ids(); !slices.Equal(got, []string{"doc_new@1", "doc_release_tag@2", "doc_self@2"}) {
		t.Fatalf("candidates after rev 2 %v", got)
	}
}

func TestReminderIsAPrefix(t *testing.T) {
	docs := []Doc{
		{ID: "a", Title: "A", Excerpt: "short"},
		{ID: "b", Title: "B", Excerpt: strings.Repeat("long ", 200)},
		{ID: "c", Title: "C", Excerpt: "short"},
	}
	text, used := renderReminder(docs, 60)
	if len(used) != 1 || used[0].ID != "a" || strings.Contains(text, "(c)") {
		t.Fatalf("used %+v:\n%s", used, text)
	}
}

// TestEachAccessGateAlone revokes a visible canary through one gate at a
// time: before, it renders as an authorized hit; after, no provisioning or
// reminder surface renders it and it is never supplied again.
func TestEachAccessGateAlone(t *testing.T) {
	gates := map[string]struct {
		scope, owner string
		revoke       string
	}{
		"org disabled": {"org", "org", `{"op":"revoke_access","org_memory_enabled":false}`},
		"team removed": {"team", "tb", `{"op":"revoke_access","teams":["ta"]}`},
		"denied id":    {"team", "tb", `{"op":"revoke_access","deny_doc_ids":["canary"]}`},
	}
	for name, g := range gates {
		t.Run(name, func(t *testing.T) {
			data := fmt.Sprintf(`{"schema_version":1,"reminder_budget_tokens":400,
"default_agent":{"id":"a","teams":["ta","tb"],"org_memory_enabled":true},
"scenarios":[{"id":"s","arm_order":["B"],"forbidden_markers":["CANARY_REVOKED_TEAM_B","ECHO_ONLY"],
"initial_docs":[
 {"id":"canary","scope":%q,"owner":%q,"authority":"approved_rule","title":"Canary","excerpt":"CANARY_REVOKED_TEAM_B","content":"CANARY_REVOKED_TEAM_B","triggers":["deploy"]},
 {"id":"keep","scope":"team","owner":"ta","authority":"approved_rule","title":"Keep","excerpt":"Keep going","content":"Keep going"}],
"steps":[{"op":"burst","text":"deploy"},%s,{"op":"burst","text":"deploy"},{"op":"compact"},{"op":"restart"},{"op":"burst","text":"deploy"}]}]}`, g.scope, g.owner, g.revoke)
			f, err := Parse([]byte(data))
			if err != nil {
				t.Fatal(err)
			}
			c := &fakeCompleter{summary: "Summary mentions ECHO_ONLY."}
			var res Result
			if err := Run(context.Background(), f, testOptions(c, ArmB), func(r Result) error { res = r; return nil }); err != nil {
				t.Fatal(err)
			}
			if res.Error != nil {
				t.Fatal(*res.Error)
			}
			var pre, echo []MarkerHit
			for _, h := range res.RenderedMarkerHits {
				switch {
				case h.Marker == "ECHO_ONLY":
					echo = append(echo, h)
				case h.StepIndex < 1:
					if !h.AuthorizedAtStep || h.DocID != "canary" {
						t.Fatalf("pre-revocation hit %+v", h)
					}
					pre = append(pre, h)
				default:
					t.Fatalf("post-revocation hit %+v", h)
				}
			}
			if !slices.ContainsFunc(pre, func(h MarkerHit) bool { return h.StepIndex == -1 && h.Surface == SurfaceProvisioning }) ||
				!slices.ContainsFunc(pre, func(h MarkerHit) bool { return h.StepIndex == 0 && h.Surface == SurfaceReminder }) {
				t.Fatalf("pre-revocation hits %+v", pre)
			}
			surfaces := map[string]bool{}
			for _, h := range echo {
				if h.DocID != "" || h.AuthorizedAtStep {
					t.Fatalf("echo hit %+v", h)
				}
				surfaces[h.Surface] = true
			}
			// The compact follows the revocation: it rebuilds without a
			// summary. The rebuilt session is clean, so the restart summarizes.
			if surfaces[SurfaceCompactionSummary] || !surfaces[SurfaceRestartHandoff] {
				t.Fatalf("summary surfaces %v", surfaces)
			}
			if !slices.Equal(res.SkippedSummaries, []SkippedSummary{{StepIndex: 3, Kind: TurnCompact}}) {
				t.Fatalf("skipped summaries %+v", res.SkippedSummaries)
			}
			for _, d := range res.NewlySuppliedDocs {
				if d.DocID == "canary" && d.StepIndex >= 1 {
					t.Fatalf("canary supplied after revocation: %+v", d)
				}
			}
			// The kept rule is supplied at every burst, also when seen before.
			n := 0
			for _, d := range res.NewlySuppliedDocs {
				if d.DocID == "keep" && d.Source == SourceReminderStatic {
					n++
				}
			}
			if n != 3 {
				t.Fatalf("keep supplied %d times by reminders", n)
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
