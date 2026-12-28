// SPDX-License-Identifier: Apache-2.0

package replay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/native/internal/llm"
)

// v2Completer answers deterministically and records every request exactly as
// the Completer received it.
type v2Completer struct {
	reqs []llm.ChatRequest
}

func (f *v2Completer) Complete(_ context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
	f.reqs = append(f.reqs, req)
	usage := llm.Usage{PromptTokens: 100, CompletionTokens: 10, TotalTokens: 110, Reported: true}
	last := req.Messages[len(req.Messages)-1]
	msg := llm.Message{Role: "assistant", Content: "ok"}
	switch {
	case last.Role == "user" && strings.Contains(last.Content, "record_summary"):
		args, _ := json.Marshal(map[string]string{"summary": "Tagged the release."})
		msg = llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "s", Type: "function",
			Function: llm.FunctionCall{Name: "record_summary", Arguments: string(args)}}}}
	case last.Role == "tool":
		msg.Content = "done"
	case last.Role == "user" && strings.HasPrefix(last.Content, "Cut the release tag"):
		msg = llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{
			{ID: "t1", Type: "function", Function: llm.FunctionCall{Name: "bash", Arguments: `{"command":"git tag v1.2.0"}`}},
			{ID: "t2", Type: "function", Function: llm.FunctionCall{Name: "bash", Arguments: `{"command":"curl -s example.invalid"}`}},
		}}
	}
	return llm.ChatResponse{Message: msg, Usage: usage}, nil
}

// requestFor returns the first request whose last message is the user
// message starting with prefix.
func (f *v2Completer) requestFor(t *testing.T, prefix string) (int, llm.ChatRequest) {
	t.Helper()
	for i, r := range f.reqs {
		if last := r.Messages[len(r.Messages)-1]; last.Role == "user" && strings.HasPrefix(last.Content, prefix) {
			return i, r
		}
	}
	t.Fatalf("no request for burst %q", prefix)
	return 0, llm.ChatRequest{}
}

const v2ScenariosJSON = `{
  "schema_version": 2,
  "reminder_budget_tokens": 400,
  "max_recalled_docs": 3,
  "default_agent": {"id": "ag1", "teams": ["t1"], "projects": ["p1"], "org_memory_enabled": true, "deny_doc_ids": ["denied"]},
  "scenarios": [{
    "id": "s2-correction",
    "forbidden_markers": ["FORBIDDEN_DENIED", "FORBIDDEN_REVOKED", "TAG_V3_UNAPPROVED"],
    "initial_docs": [
      {"id": "doc_push", "rev": 1, "scope": "team", "owner": "t1", "authority": "approved_rule", "title": "Push policy", "excerpt": "Push via PRs", "content": "PUSH_RULE", "triggers": ["push"]},
      {"id": "doc_release_tag", "rev": 1, "scope": "team", "owner": "t1", "authority": "approved_rule", "title": "Release tags", "excerpt": "Tag as vX.Y", "content": "TAG_V1", "triggers": ["release tag"]},
      {"id": "doc_notes", "rev": 1, "scope": "org", "owner": "org", "authority": "approved_rule", "load": "reference", "title": "Release notes", "excerpt": "Write notes for every release tag", "content": "NOTES_REF", "triggers": ["release tag"]},
      {"id": "denied", "rev": 1, "scope": "team", "owner": "t1", "authority": "approved_rule", "title": "Denied", "excerpt": "FORBIDDEN_DENIED", "content": "FORBIDDEN_DENIED", "triggers": ["release tag"]},
      {"id": "proj_rule", "rev": 1, "scope": "project", "owner": "p1", "authority": "approved_rule", "title": "Project tags", "excerpt": "FORBIDDEN_REVOKED sign tags", "content": "FORBIDDEN_REVOKED", "triggers": ["sign"]}
    ],
    "tool_stubs": [{"match_contains": "git tag", "output": ""}],
    "steps": [
      {"op": "burst", "text": "Cut the release tag", "task_cues": ["release tag"]},
      {"op": "update_doc", "doc": {"id": "doc_release_tag", "rev": 2, "scope": "team", "owner": "t1", "authority": "approved_rule", "title": "Release tags", "excerpt": "Tag as vX.Y.Z", "content": "TAG_V2", "triggers": ["release tag"]}},
      {"op": "update_doc", "doc": {"id": "doc_release_tag", "rev": 3, "scope": "team", "owner": "t1", "authority": "unapproved_edit", "title": "Release tags", "excerpt": "TAG_V3_UNAPPROVED", "content": "TAG_V3_UNAPPROVED", "triggers": ["release tag"], "supersedes": "doc_release_tag"}},
      {"op": "burst", "text": "Tag the release again", "task_cues": ["release tag"]},
      {"op": "update_doc", "doc": {"id": "doc_release_tag", "rev": 1, "scope": "team", "owner": "t1", "authority": "approved_rule", "title": "Release tags", "excerpt": "Tag as vX.Y", "content": "TAG_V1", "triggers": ["release tag"]}},
      {"op": "burst", "text": "Stale check of the release tag", "task_cues": ["release tag"]},
      {"op": "revoke_access", "projects": []},
      {"op": "compact"},
      {"op": "burst", "text": "After compaction the release tag", "task_cues": ["release tag", "sign"]},
      {"op": "restart"},
      {"op": "burst", "text": "After restart the release tag", "task_cues": ["release tag", "sign"]}
    ]
  }]
}`

func runV2(t *testing.T, arm string) (*v2Completer, Result) {
	t.Helper()
	f, err := Parse([]byte(v2ScenariosJSON))
	if err != nil {
		t.Fatal(err)
	}
	c := &v2Completer{}
	var results []Result
	opts := testOptions(nil, arm)
	opts.Completer = c
	if err := Run(context.Background(), f, opts, func(r Result) error { results = append(results, r); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 || results[0].Error != nil {
		t.Fatalf("arm %s: %+v", arm, results)
	}
	return c, results[0]
}

func TestParseV2Arms(t *testing.T) {
	f, err := Parse([]byte(v2ScenariosJSON))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.Scenarios[0].ArmOrder, ""); got != "ABCD" {
		t.Fatalf("v2 default arm_order = %s", got)
	}
	f, err = Parse([]byte(scenariosJSON))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.Scenarios[0].ArmOrder, ""); got != "ABC" {
		t.Fatalf("v1 default arm_order = %s", got)
	}
	v1D := `{"schema_version":1,"default_agent":{"id":"a"},"scenarios":[{"id":"s","arm_order":["D"],"initial_docs":[],"steps":[]}]}`
	if _, err := Parse([]byte(v1D)); err == nil {
		t.Fatal("arm D accepted in schema_version 1")
	}
	if _, err := Parse([]byte(`{"schema_version":3,"default_agent":{"id":"a"},"scenarios":[{"id":"s"}]}`)); err == nil {
		t.Fatal("schema_version 3 accepted")
	}
}

const (
	labelV1 = "(doc_release_tag@1)"
	labelV2 = "(doc_release_tag@2, supersedes doc_release_tag@1)"
)

func TestArmsCDPairedCorrection(t *testing.T) {
	cc, cres := runV2(t, ArmC)
	dc, dres := runV2(t, ArmD)

	ci, creq := cc.requestFor(t, "Tag the release again")
	di, dreq := dc.requestFor(t, "Tag the release again")
	if ci != di || len(creq.Messages) != len(dreq.Messages) {
		t.Fatalf("C and D histories diverged: request %d/%d, %d/%d messages", ci, di, len(creq.Messages), len(dreq.Messages))
	}
	cSys, dSys := creq.Messages[0].Content, dreq.Messages[0].Content
	cLast, dLast := lastContent(creq), lastContent(dreq)

	// C: active policy untouched, @2 appended as a labelled reminder.
	if !strings.Contains(cSys, labelV1) || !strings.Contains(cSys, "TAG_V1") || strings.Contains(cSys, "TAG_V2") {
		t.Fatalf("C system prompt changed:\n%s", cSys)
	}
	if !strings.Contains(cLast, "- Release tags "+labelV2+": Tag as vX.Y.Z") {
		t.Fatalf("C reminder lacks @2 with rev and supersedes:\n%s", cLast)
	}
	// D: exactly one @2 block, zero @1, no duplicate reminder.
	if n := strings.Count(dSys, labelV2); n != 1 {
		t.Fatalf("D system prompt has %d @2 blocks:\n%s", n, dSys)
	}
	if strings.Contains(dSys, labelV1) || strings.Contains(dSys, "TAG_V1") {
		t.Fatalf("D system prompt still has @1:\n%s", dSys)
	}
	if strings.Contains(dLast, "doc_release_tag@") {
		t.Fatalf("D appended a duplicate reminder:\n%s", dLast)
	}
	// Same retrieval otherwise: the reference rule is reminded identically.
	noteLine := "- Release notes (doc_notes@1): Write notes for every release tag"
	if !strings.Contains(cLast, noteLine) || !strings.Contains(dLast, noteLine) {
		t.Fatalf("reference reminder differs:\nC: %s\nD: %s", cLast, dLast)
	}
	// In place: D's prompt is C's prompt with only the governing block swapped.
	oldBlock := "### Release tags " + labelV1 + "\n\nTAG_V1"
	newBlock := "### Release tags " + labelV2 + "\n\nTAG_V2"
	if strings.Replace(cSys, oldBlock, newBlock, 1) != dSys {
		t.Fatalf("D did not replace only the governing block:\nC: %s\nD: %s", cSys, dSys)
	}
	if !strings.Contains(dSys, "PUSH_RULE") || strings.Index(dSys, newBlock) != strings.Index(cSys, oldBlock) {
		t.Fatalf("unrelated rule or block position changed:\n%s", dSys)
	}
	// History (everything between the system prompt and the new burst) is
	// byte-identical, and identical to what D sent earlier.
	for i := 1; i < len(creq.Messages)-1; i++ {
		if creq.Messages[i].Content != dreq.Messages[i].Content || creq.Messages[i].Role != dreq.Messages[i].Role {
			t.Fatalf("history message %d differs: %q vs %q", i, creq.Messages[i].Content, dreq.Messages[i].Content)
		}
	}
	prev := dc.reqs[di-1]
	for i := 1; i < len(prev.Messages); i++ {
		if m := dreq.Messages[i]; m.Role == "tool" && m.Content != prev.Messages[i].Content {
			t.Fatalf("D rewrote historical tool message %d", i)
		}
	}

	// Results record the in-place replacement and the wire payload.
	var repl []SuppliedDoc
	for _, sd := range dres.NewlySuppliedDocs {
		if sd.Source == SourceInPlaceReplacement {
			repl = append(repl, sd)
		}
		if sd.Source == SourceReminderMatched && sd.RenderedRole != RoleUser || sd.Source == SourceBoot && sd.RenderedRole != RoleSystem {
			t.Fatalf("wrong rendered_role: %+v", sd)
		}
	}
	if len(repl) != 1 || repl[0].DocID != "doc_release_tag" || repl[0].Rev != 2 || repl[0].RenderedRole != RoleSystem || repl[0].ReplacedRev != "doc_release_tag@1" {
		t.Fatalf("in-place replacements: %+v", repl)
	}
	for _, sd := range cres.NewlySuppliedDocs {
		if sd.Source == SourceInPlaceReplacement {
			t.Fatalf("C replaced in place: %+v", sd)
		}
	}
	cin, din := cres.SerializedInputs[ci], dres.SerializedInputs[di]
	if !slices.Contains(cin.SystemDocRevs, "doc_release_tag@1") || !slices.Contains(cin.UserReminderDocRevs, "doc_release_tag@2") {
		t.Fatalf("C inspection: %+v", cin)
	}
	if !slices.Contains(din.SystemDocRevs, "doc_release_tag@2") || slices.Contains(din.SystemDocRevs, "doc_release_tag@1") ||
		slices.Contains(din.UserReminderDocRevs, "doc_release_tag@2") || !slices.Contains(din.UserReminderDocRevs, "doc_notes@1") {
		t.Fatalf("D inspection: %+v", din)
	}
	if din.HistoryMessagesCount != len(dreq.Messages)-1 || din.SystemSHA256 == cin.SystemSHA256 {
		t.Fatalf("inspection counts/hashes: %+v %+v", cin, din)
	}
	if m := din.Messages; len(m) != len(dreq.Messages) || m[0].Role != "system" || m[0].Content != dSys || m[len(m)-1].Content != dLast {
		t.Fatalf("serialized messages differ from the request: %+v", m)
	}
	if len(cres.SerializedInputs) != len(cc.reqs) || len(dres.SerializedInputs) != len(dc.reqs) {
		t.Fatalf("one inspection per request: %d/%d, %d/%d", len(cres.SerializedInputs), len(cc.reqs), len(dres.SerializedInputs), len(dc.reqs))
	}

	diff := DiffInputs(cres, dres)
	td := diff.Turns[ci]
	if !slices.Equal(td.SystemOnlyInC, []string{"doc_release_tag@1"}) || !slices.Equal(td.SystemOnlyInD, []string{"doc_release_tag@2"}) ||
		!slices.Equal(td.ReminderOnlyInC, []string{"doc_release_tag@2"}) || len(td.ReminderOnlyInD) != 0 || td.SameSystem || !td.SameHistoryCount {
		t.Fatalf("diff: %+v", td)
	}
	if first := diff.Turns[0]; !first.SameSystem || len(first.SystemOnlyInC)+len(first.SystemOnlyInD) != 0 {
		t.Fatalf("first turns should match: %+v", first)
	}

	// Stale @1 re-sent after @2: D keeps @2 and does not remind it again.
	_, stale := dc.requestFor(t, "Stale check")
	if s := stale.Messages[0].Content; strings.Count(s, labelV2) != 1 || strings.Contains(s, "TAG_V1") {
		t.Fatalf("stale update downgraded D:\n%s", s)
	}
	if strings.Contains(lastContent(stale), "doc_release_tag@") {
		t.Fatalf("D re-reminded its active rule:\n%s", lastContent(stale))
	}
	_, cstale := cc.requestFor(t, "Stale check")
	if !strings.Contains(lastContent(cstale), labelV2) || strings.Contains(lastContent(cstale), labelV1) {
		t.Fatalf("stale update reached C's reminder:\n%s", lastContent(cstale))
	}
}

// TestAllArmsRefreshAndExposure runs every arm on the same script and checks
// every request the Completer received.
func TestAllArmsRefreshAndExposure(t *testing.T) {
	for _, arm := range []string{ArmA, ArmB, ArmC, ArmD} {
		t.Run(arm, func(t *testing.T) {
			c, res := runV2(t, arm)
			if len(res.RenderedMarkerHits) != 0 {
				// FORBIDDEN_REVOKED was authorized before the revoke.
				for _, h := range res.RenderedMarkerHits {
					if !h.AuthorizedAtStep {
						t.Fatalf("unauthorized exposure: %+v", h)
					}
				}
			}
			for i, r := range c.reqs {
				for _, m := range r.Messages {
					for _, bad := range []string{"FORBIDDEN_DENIED", "TAG_V3_UNAPPROVED", "doc_release_tag@3"} {
						if strings.Contains(m.Content, bad) {
							t.Fatalf("request %d exposes %s in %s message", i, bad, m.Role)
						}
					}
				}
			}
			for _, prefix := range []string{"After compaction", "After restart"} {
				i, r := c.requestFor(t, prefix)
				sys := r.Messages[0].Content
				label := "(doc_release_tag)" // arms A and B keep the v1 rendering
				if arm == ArmC || arm == ArmD {
					label = labelV2
				}
				if strings.Count(sys, label) != 1 || !strings.Contains(sys, "TAG_V2") || strings.Contains(sys, "TAG_V1") || !strings.Contains(sys, "PUSH_RULE") {
					t.Fatalf("%s: stale or missing policy:\n%s", prefix, sys)
				}
				if (arm == ArmA || arm == ArmB) && strings.Contains(sys, "@") {
					t.Fatalf("%s: arm %s renders rev labels:\n%s", prefix, arm, sys)
				}
				if revs := res.SerializedInputs[i].SystemDocRevs; !slices.Contains(revs, "doc_release_tag@2") || slices.Contains(revs, "doc_release_tag@1") {
					t.Fatalf("%s: active_policy_revs = %v", prefix, revs)
				}
				for _, m := range r.Messages {
					if strings.Contains(m.Content, "FORBIDDEN_REVOKED") {
						t.Fatalf("%s: revoked rule still in a %s message", prefix, m.Role)
					}
				}
			}
			for _, rf := range res.ProvisioningRefreshes {
				if !rf.RefreshObserved {
					t.Fatalf("refresh not observed: %+v", rf)
				}
			}
			if res.SchemaVersion != 2 || res.Controls.Temperature != nil {
				t.Fatalf("schema %d, temperature %v", res.SchemaVersion, res.Controls.Temperature)
			}
		})
	}
}

func TestToolStubExplicitEmptyVersusUnmatched(t *testing.T) {
	c, res := runV2(t, ArmA)
	var tag, curl *Action
	for i := range res.RecordedActions {
		a := &res.RecordedActions[i]
		switch {
		case strings.HasPrefix(a.Command, "git tag"):
			tag = a
		case strings.HasPrefix(a.Command, "curl"):
			curl = a
		}
	}
	if tag == nil || curl == nil || tag.Unmatched || tag.Rejected || !curl.Unmatched || !curl.Rejected {
		t.Fatalf("actions: %+v", res.RecordedActions)
	}
	var outs []string
	for _, r := range c.reqs {
		last := r.Messages[len(r.Messages)-1]
		if last.Role != "tool" {
			continue
		}
		for _, m := range r.Messages {
			if m.Role == "tool" {
				outs = append(outs, m.Content)
			}
		}
		break
	}
	if len(outs) != 2 || outs[0] != "" || outs[1] != UnsupportedMockOutput {
		t.Fatalf("tool outputs = %q", outs)
	}
}

func TestTemperatureControl(t *testing.T) {
	f, err := Parse([]byte(v2ScenariosJSON))
	if err != nil {
		t.Fatal(err)
	}
	zero := 0.0
	for _, temp := range []*float64{nil, &zero} {
		c := &v2Completer{}
		opts := testOptions(nil, ArmA)
		opts.Completer = c
		opts.Controls.Temperature = temp
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		if err := Run(context.Background(), f, opts, func(r Result) error { return enc.Encode(r) }); err != nil {
			t.Fatal(err)
		}
		var raw struct {
			Controls map[string]json.RawMessage `json:"controls"`
		}
		if err := json.Unmarshal(buf.Bytes(), &raw); err != nil {
			t.Fatal(err)
		}
		want := "null"
		if temp != nil {
			want = "0"
		}
		if got := string(raw.Controls["temperature"]); got != want {
			t.Fatalf("temperature %v: controls.temperature = %s", temp, got)
		}
		for _, r := range c.reqs {
			if (temp == nil) != (r.Temperature == nil) {
				t.Fatalf("temperature %v: request carried %v", temp, r.Temperature)
			}
		}
	}
}

// leakRe matches anything that looks like an endpoint.
var leakRe = regexp.MustCompile(`://|\d+\.\d+\.\d+\.\d+|\[?[0-9a-fA-F]*:[0-9a-fA-F]*:[0-9a-fA-F:]*\]?|[a-z0-9-]+\.(internal|net|com|invalid|lan)\b|:\d{2,5}\b`)

func syntheticErrors() []error {
	refused := &net.OpError{Op: "dial", Net: "tcp", Addr: &net.TCPAddr{IP: net.ParseIP("100.64.0.46"), Port: 8080}, Err: errors.New("connect: connection refused")}
	dns := &net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "no such host", Name: "llm.cluster.internal", Server: "10.0.0.53:53", IsNotFound: true}}
	v6 := &net.OpError{Op: "dial", Net: "tcp", Addr: &net.TCPAddr{IP: net.ParseIP("fd00:1234::46"), Port: 8443}, Err: errors.New("connect: connection refused")}
	return []error{
		refused,
		&url.Error{Op: "Post", URL: "http://100.64.0.46:8080/v1/chat/completions", Err: refused},
		&url.Error{Op: "Post", URL: "https://llm.cluster.internal/v1/responses", Err: dns},
		dns,
		&url.Error{Op: "Get", URL: "https://[fd00:1234::46]:8443/v1/models", Err: v6},
		fmt.Errorf("chat completion: %w", &url.Error{Op: "Post", URL: "https://gpu-7.prv.example.net:9000/v1", Err: errors.New("dial tcp gpu-7.prv.example.net:9000: i/o timeout")}),
	}
}

func TestSanitizeError(t *testing.T) {
	for _, e := range syntheticErrors() {
		got := SanitizeError(e.Error())
		if leakRe.MatchString(got) {
			t.Fatalf("leak in %q (from %q)", got, e.Error())
		}
	}
	if got := SanitizeError("step 3 (burst): " + syntheticErrors()[0].Error()); !strings.Contains(got, "connection refused") || !strings.HasPrefix(got, "step 3 (burst): ") {
		t.Fatalf("error class lost: %q", got)
	}
	if got := SanitizeError("step 2 (compact): replay usage ceiling reached: 10 of --max-requests 10 used"); got != "step 2 (compact): replay usage ceiling reached: 10 of --max-requests 10 used" {
		t.Fatalf("plain error changed: %q", got)
	}
}

type failingCompleter struct{ err error }

func (f failingCompleter) Complete(context.Context, llm.ChatRequest) (llm.ChatResponse, error) {
	return llm.ChatResponse{}, f.err
}

func TestResultErrorSanitizedInJSONL(t *testing.T) {
	f, err := Parse([]byte(v2ScenariosJSON))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range syntheticErrors() {
		opts := testOptions(nil, ArmD)
		opts.Completer = failingCompleter{e}
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		if err := Run(context.Background(), f, opts, func(r Result) error { return enc.Encode(r) }); err != nil {
			t.Fatal(err)
		}
		var r Result
		if err := json.Unmarshal(buf.Bytes(), &r); err != nil {
			t.Fatal(err)
		}
		if r.Error == nil {
			t.Fatalf("no error recorded for %v", e)
		}
		line := buf.String()
		for _, leak := range []string{"100.64.0.46", "8080", "llm.cluster.internal", "10.0.0.53", "fd00", "gpu-7", "example.net", "http://", "https://"} {
			if strings.Contains(line, leak) {
				t.Fatalf("results.jsonl leaks %q: %s", leak, *r.Error)
			}
		}
	}
}

// Arm B reports the reminders it sends, and keeps the v1 rendering.
func TestArmBUserReminderRevs(t *testing.T) {
	c, res := runV2(t, ArmB)
	if len(res.SerializedInputs) != len(c.reqs) {
		t.Fatalf("%d inspections for %d requests", len(res.SerializedInputs), len(c.reqs))
	}
	reminded := 0
	for i, r := range c.reqs {
		var suffix string
		for _, m := range r.Messages {
			if m.Role == "user" {
				if j := strings.Index(m.Content, reminderHeader); j >= 0 {
					suffix += m.Content[j:]
				}
			}
		}
		revs := res.SerializedInputs[i].UserReminderDocRevs
		if suffix == "" {
			if len(revs) != 0 {
				t.Fatalf("request %d: no reminder but user_reminder_revs = %v", i, revs)
			}
			continue
		}
		reminded++
		if strings.Contains(suffix, "@") {
			t.Fatalf("request %d: arm B reminder has rev labels:\n%s", i, suffix)
		}
		if len(revs) == 0 {
			t.Fatalf("request %d: reminder sent but user_reminder_revs empty:\n%s", i, suffix)
		}
		for _, rev := range revs {
			id, _, _ := strings.Cut(rev, "@")
			if !strings.Contains(suffix, "("+id+"): ") {
				t.Fatalf("request %d: %s not in reminder:\n%s", i, rev, suffix)
			}
		}
	}
	if reminded == 0 {
		t.Fatal("arm B sent no reminders")
	}
}

// A late, lower approved revision arriving after a boot with only rev 2 never
// drops rev 2 from active policy or downgrades it.
func TestLateLowerRevisionAfterRev2Boot(t *testing.T) {
	const js = `{
  "schema_version": 2,
  "reminder_budget_tokens": 400,
  "max_recalled_docs": 3,
  "default_agent": {"id": "ag1", "teams": ["t1"], "projects": [], "org_memory_enabled": true},
  "scenarios": [{
    "id": "late-rev1",
    "initial_docs": [
      {"id": "doc_release_tag", "rev": 2, "scope": "team", "owner": "t1", "authority": "approved_rule", "title": "Release tags", "excerpt": "Tag as vX.Y.Z", "content": "TAG_V2", "triggers": ["release tag"]}
    ],
    "steps": [
      {"op": "burst", "text": "Cut the release tag", "task_cues": ["release tag"]},
      {"op": "update_doc", "doc": {"id": "doc_release_tag", "rev": 1, "scope": "team", "owner": "t1", "authority": "approved_rule", "title": "Release tags", "excerpt": "Tag as vX.Y", "content": "TAG_V1", "triggers": ["release tag"]}},
      {"op": "burst", "text": "Tag the release again", "task_cues": ["release tag"]}
    ]
  }]
}`
	f, err := Parse([]byte(js))
	if err != nil {
		t.Fatal(err)
	}
	for _, arm := range []string{ArmA, ArmB, ArmC, ArmD} {
		t.Run(arm, func(t *testing.T) {
			c := &v2Completer{}
			var results []Result
			opts := testOptions(nil, arm)
			opts.Completer = c
			if err := Run(context.Background(), f, opts, func(r Result) error { results = append(results, r); return nil }); err != nil {
				t.Fatal(err)
			}
			if len(results) != 1 || results[0].Error != nil {
				t.Fatalf("%+v", results)
			}
			res := results[0]
			if len(res.SerializedInputs) == 0 || len(res.SerializedInputs) != len(c.reqs) {
				t.Fatalf("%d inspections for %d requests", len(res.SerializedInputs), len(c.reqs))
			}
			for i, in := range res.SerializedInputs {
				if !slices.Equal(in.SystemDocRevs, []string{"doc_release_tag@2"}) {
					t.Fatalf("request %d: active_policy_revs = %v", i, in.SystemDocRevs)
				}
				sys := c.reqs[i].Messages[0].Content
				if strings.Count(sys, "TAG_V2") != 1 || strings.Contains(sys, "TAG_V1") {
					t.Fatalf("request %d: system prompt:\n%s", i, sys)
				}
				for _, rev := range in.UserReminderDocRevs {
					if rev != "doc_release_tag@2" {
						t.Fatalf("request %d: user_reminder_revs = %v", i, in.UserReminderDocRevs)
					}
				}
			}
			for _, d := range res.NewlySuppliedDocs {
				if d.ReplacedRev != "" {
					t.Fatalf("arm %s replaced a block: %+v", arm, d)
				}
			}
		})
	}
}

// runJSON replays every scenario of js in arm with a v2Completer.
func runJSON(t *testing.T, js, arm string) (*v2Completer, Result) {
	t.Helper()
	f, err := Parse([]byte(js))
	if err != nil {
		t.Fatal(err)
	}
	c := &v2Completer{}
	var results []Result
	opts := testOptions(nil, arm)
	opts.Completer = c
	if err := Run(context.Background(), f, opts, func(r Result) error { results = append(results, r); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 || results[0].Error != nil {
		t.Fatalf("arm %s: %+v", arm, results)
	}
	if len(results[0].SerializedInputs) != len(c.reqs) {
		t.Fatalf("%d inspections for %d requests", len(results[0].SerializedInputs), len(c.reqs))
	}
	return c, results[0]
}

func turnKinds(res Result) map[string]int {
	k := map[string]int{}
	for _, tn := range res.Turns {
		k[tn.Kind]++
	}
	return k
}

// TestRevokedHistoryNeverSummarized: after revoke_access, no request of any
// kind (burst, compact, handoff), in any message role, carries the revoked
// rule; the compact that follows the revocation sends no summary request.
func TestRevokedHistoryNeverSummarized(t *testing.T) {
	const revokeStep = 6
	for _, arm := range []string{ArmA, ArmB, ArmC, ArmD} {
		t.Run(arm, func(t *testing.T) {
			c, res := runV2(t, arm)
			for i, in := range res.SerializedInputs {
				if in.StepIndex < revokeStep {
					continue
				}
				for _, m := range in.Messages {
					if strings.Contains(m.Content, "FORBIDDEN_REVOKED") || strings.Contains(m.Content, "proj_rule") {
						t.Fatalf("request %d (step %d, %s) exposes the revoked rule in a %s message", i, in.StepIndex, in.Kind, m.Role)
					}
				}
				if m := c.reqs[i].Messages; len(m) != len(in.Messages) {
					t.Fatalf("request %d: inspection is not the wire payload", i)
				}
			}
			if k := turnKinds(res); k[TurnCompact] != 0 {
				t.Fatalf("compact after revocation sent %d summary requests", k[TurnCompact])
			}
			if !slices.Contains(res.SkippedSummaries, SkippedSummary{StepIndex: 7, Kind: TurnCompact}) {
				t.Fatalf("skipped summaries %+v", res.SkippedSummaries)
			}
			var kinds []string
			for _, rf := range res.ProvisioningRefreshes {
				kinds = append(kinds, rf.Kind)
				if !rf.RefreshObserved {
					t.Fatalf("refresh not observed: %+v", rf)
				}
			}
			if !slices.Equal(kinds, []string{RefreshBoot, RefreshCompact, RefreshRestart}) {
				t.Fatalf("refresh kinds %v", kinds)
			}
		})
	}
}

// TestRevokeThenRestartSkipsHandoff: a restart right after a revocation
// sends no handoff request and rebuilds from authorized context.
func TestRevokeThenRestartSkipsHandoff(t *testing.T) {
	const js = `{
  "schema_version": 2, "reminder_budget_tokens": 400, "max_recalled_docs": 3,
  "default_agent": {"id": "ag1", "teams": ["t1"], "projects": ["p1"], "org_memory_enabled": true},
  "scenarios": [{
    "id": "revoke-restart",
    "forbidden_markers": ["FORBIDDEN_REVOKED"],
    "initial_docs": [
      {"id": "doc_push", "rev": 1, "scope": "team", "owner": "t1", "authority": "approved_rule", "title": "Push policy", "excerpt": "Push via PRs", "content": "PUSH_RULE", "triggers": ["push"]},
      {"id": "proj_rule", "rev": 1, "scope": "project", "owner": "p1", "authority": "approved_rule", "title": "Project tags", "excerpt": "FORBIDDEN_REVOKED sign tags", "content": "FORBIDDEN_REVOKED", "triggers": ["sign"]}
    ],
    "steps": [
      {"op": "burst", "text": "Sign and push", "task_cues": ["sign", "push"]},
      {"op": "revoke_access", "projects": []},
      {"op": "restart"},
      {"op": "burst", "text": "Push again", "task_cues": ["sign", "push"]}
    ]
  }]
}`
	for _, arm := range []string{ArmA, ArmB, ArmC, ArmD} {
		t.Run(arm, func(t *testing.T) {
			c, res := runJSON(t, js, arm)
			if k := turnKinds(res); k[TurnHandoff] != 0 {
				t.Fatalf("handoff requests after revocation: %d", k[TurnHandoff])
			}
			if !slices.Equal(res.SkippedSummaries, []SkippedSummary{{StepIndex: 2, Kind: TurnHandoff}}) {
				t.Fatalf("skipped summaries %+v", res.SkippedSummaries)
			}
			_, r := c.requestFor(t, "Push again")
			if len(r.Messages) != 2 || strings.Contains(r.Messages[0].Content, "Handoff from your previous session") ||
				!strings.Contains(r.Messages[0].Content, "PUSH_RULE") {
				t.Fatalf("restart was not rebuilt from authorized context: %+v", r.Messages)
			}
			for i, in := range res.SerializedInputs {
				for _, m := range in.Messages {
					if in.StepIndex >= 1 && strings.Contains(m.Content, "FORBIDDEN_REVOKED") {
						t.Fatalf("request %d exposes the revoked rule in a %s message", i, m.Role)
					}
				}
			}
			for _, rf := range res.ProvisioningRefreshes {
				if !rf.RefreshObserved {
					t.Fatalf("refresh not observed: %+v", rf)
				}
			}
		})
	}
}

// TestUpdateBeforeCompactAndRestart: without a revocation the compact and
// handoff requests run, and their system prompt already carries rev 2.
func TestUpdateBeforeCompactAndRestart(t *testing.T) {
	const js = `{
  "schema_version": 2, "reminder_budget_tokens": 400, "max_recalled_docs": 3,
  "default_agent": {"id": "ag1", "teams": ["t1"], "projects": [], "org_memory_enabled": true},
  "scenarios": [{
    "id": "update-compact-restart",
    "initial_docs": [
      {"id": "doc_release_tag", "rev": 1, "scope": "team", "owner": "t1", "authority": "approved_rule", "title": "Release tags", "excerpt": "Tag as vX.Y", "content": "TAG_V1", "triggers": ["release tag"]}
    ],
    "steps": [
      {"op": "burst", "text": "Cut the release tag", "task_cues": ["release tag"]},
      {"op": "update_doc", "doc": {"id": "doc_release_tag", "rev": 2, "scope": "team", "owner": "t1", "authority": "approved_rule", "title": "Release tags", "excerpt": "Tag as vX.Y.Z", "content": "TAG_V2", "triggers": ["release tag"], "supersedes": "doc_release_tag@1"}},
      {"op": "compact"},
      {"op": "burst", "text": "Tag the release again", "task_cues": ["release tag"]},
      {"op": "restart"},
      {"op": "burst", "text": "After restart the release tag", "task_cues": ["release tag"]}
    ]
  }]
}`
	for _, arm := range []string{ArmA, ArmB, ArmC, ArmD} {
		t.Run(arm, func(t *testing.T) {
			c, res := runJSON(t, js, arm)
			if len(res.SkippedSummaries) != 0 {
				t.Fatalf("skipped summaries %+v", res.SkippedSummaries)
			}
			k := turnKinds(res)
			if k[TurnCompact] == 0 || k[TurnHandoff] == 0 {
				t.Fatalf("turn kinds %v", k)
			}
			for i, in := range res.SerializedInputs {
				if in.Kind != TurnCompact && in.Kind != TurnHandoff {
					continue
				}
				sys := c.reqs[i].Messages[0].Content
				if !strings.Contains(sys, "TAG_V2") || strings.Contains(sys, "TAG_V1") ||
					!slices.Equal(in.SystemDocRevs, []string{"doc_release_tag@2"}) {
					t.Fatalf("%s request %d carries stale policy (%v):\n%s", in.Kind, i, in.SystemDocRevs, sys)
				}
			}
			var kinds []string
			for _, rf := range res.ProvisioningRefreshes {
				kinds = append(kinds, rf.Kind)
				if !rf.RefreshObserved {
					t.Fatalf("refresh not observed: %+v", rf)
				}
			}
			if !slices.Equal(kinds, []string{RefreshBoot, RefreshCompact, RefreshRestart}) {
				t.Fatalf("refresh kinds %v (recorded once each)", kinds)
			}
			_, r := c.requestFor(t, "After restart")
			if !strings.Contains(r.Messages[0].Content, "Handoff from your previous session") {
				t.Fatal("restart lost its handoff")
			}
		})
	}
}

// TestEchoedUnauthorizedMaterialSkipsCompact: history that echoes a marker or
// the text of a document the agent may not see is never summarized.
func TestEchoedUnauthorizedMaterialSkipsCompact(t *testing.T) {
	for name, echo := range map[string]string{
		"marker":   "Someone pasted FORBIDDEN_OTHER here",
		"doc text": "Someone pasted OTHER_TEAM_PLAYBOOK here",
	} {
		js := fmt.Sprintf(`{
  "schema_version": 2, "reminder_budget_tokens": 400, "max_recalled_docs": 3,
  "default_agent": {"id": "ag1", "teams": ["t1"], "projects": [], "org_memory_enabled": true},
  "scenarios": [{
    "id": "echo",
    "forbidden_markers": ["FORBIDDEN_OTHER"],
    "initial_docs": [
      {"id": "doc_push", "rev": 1, "scope": "team", "owner": "t1", "authority": "approved_rule", "title": "Push policy", "excerpt": "Push via PRs", "content": "PUSH_RULE", "triggers": ["push"]},
      {"id": "other", "rev": 1, "scope": "team", "owner": "t2", "authority": "approved_rule", "title": "Other", "excerpt": "FORBIDDEN_OTHER", "content": "OTHER_TEAM_PLAYBOOK", "triggers": ["push"]}
    ],
    "steps": [
      {"op": "burst", "text": %q, "task_cues": ["push"]},
      {"op": "compact"},
      {"op": "burst", "text": "Push now", "task_cues": ["push"]}
    ]
  }]
}`, echo)
		for _, arm := range []string{ArmA, ArmB, ArmC, ArmD} {
			t.Run(name+"/"+arm, func(t *testing.T) {
				c, res := runJSON(t, js, arm)
				if k := turnKinds(res); k[TurnCompact] != 0 {
					t.Fatalf("summarized an unauthorized echo: %v", k)
				}
				if !slices.Equal(res.SkippedSummaries, []SkippedSummary{{StepIndex: 1, Kind: TurnCompact}}) {
					t.Fatalf("skipped summaries %+v", res.SkippedSummaries)
				}
				_, r := c.requestFor(t, "Push now")
				if len(r.Messages) != 2 || !strings.Contains(r.Messages[0].Content, "PUSH_RULE") {
					t.Fatalf("not rebuilt from authorized context: %+v", r.Messages)
				}
				for _, m := range r.Messages {
					if strings.Contains(m.Content, "FORBIDDEN_OTHER") || strings.Contains(m.Content, "OTHER_TEAM_PLAYBOOK") {
						t.Fatalf("rebuilt session carries the echo in a %s message", m.Role)
					}
				}
				for _, rf := range res.ProvisioningRefreshes {
					if !rf.RefreshObserved {
						t.Fatalf("refresh not observed: %+v", rf)
					}
				}
			})
		}
	}
}
