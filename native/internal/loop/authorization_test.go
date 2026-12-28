// SPDX-License-Identifier: Apache-2.0

package loop

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/native/internal/llm"
)

const (
	oldPolicy     = "POLICY_REV_1"
	newPolicy     = "POLICY_REV_2"
	revokedCanary = "REVOKED_CANARY_7f3a"
)

// recorder answers every request with a recorded summary or a plain reply
// and keeps the serialized requests.
type recorder struct {
	reqs    []llm.ChatRequest
	summary string // recorded summary; "summary ok" when empty
}

func (c *recorder) Complete(_ context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
	req.Messages = append([]llm.Message(nil), req.Messages...)
	c.reqs = append(c.reqs, req)
	last := req.Messages[len(req.Messages)-1].Content
	if last == compactPrompt || last == handoffSummaryPrompt {
		summary := c.summary
		if summary == "" {
			summary = "summary ok"
		}
		args, _ := json.Marshal(map[string]string{"summary": summary})
		return llm.ChatResponse{Message: llm.Message{
			Role: "assistant",
			ToolCalls: []llm.ToolCall{{
				ID: "sum", Type: "function",
				Function: llm.FunctionCall{Name: "record_summary", Arguments: string(args)},
			}},
		}}, nil
	}
	return llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: "done"}}, nil
}

// containing returns how many recorded requests carry s in any message of any
// role, as serialized on the wire.
func (c *recorder) containing(t *testing.T, s string) int {
	t.Helper()
	n := 0
	for _, req := range c.reqs {
		raw, err := json.Marshal(req.Messages)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), s) {
			n++
		}
	}
	return n
}

func (c *recorder) summaries() int {
	n := 0
	for _, req := range c.reqs {
		last := req.Messages[len(req.Messages)-1].Content
		if last == compactPrompt || last == handoffSummaryPrompt {
			n++
		}
	}
	return n
}

// seeded returns a runner whose system prompt and history (in every role)
// carry the canary and the old policy.
func seeded(t *testing.T, c *recorder) *Runner {
	t.Helper()
	r := NewRunner(c, "test-model", "sys "+oldPolicy+" "+revokedCanary, testConfig(), nil, nil)
	r.history = append(r.history,
		llm.Message{Role: "user", Content: "use the doc " + revokedCanary},
		llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{
			ID: "b1", Type: "function",
			Function: llm.FunctionCall{Name: "bash", Arguments: `{"command":"echo ` + revokedCanary + `"}`},
		}}},
		llm.Message{Role: "tool", ToolCallID: "b1", Content: "exit_code: 0\n" + revokedCanary},
		llm.Message{Role: "assistant", Content: "noted " + revokedCanary},
	)
	return r
}

func refresher(auth Authorization, err error) AuthorizationRefresher {
	return func(context.Context) (Authorization, error) { return auth, err }
}

func TestCompactSummarizerSeesUpdatedPolicy(t *testing.T) {
	c := &recorder{}
	r := seeded(t, c)
	r.SetAuthorizationRefresher(refresher(Authorization{SystemPrompt: "sys " + newPolicy}, nil))
	if err := r.Compact(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c.summaries() != 1 {
		t.Fatalf("summaries %d", c.summaries())
	}
	if got := c.reqs[0].Messages[0]; got.Role != "system" || got.Content != "sys "+newPolicy {
		t.Fatalf("summarizer system message %+v", got)
	}
	if c.containing(t, oldPolicy) != 0 {
		t.Fatal("old policy reached the summarizer")
	}
}

func TestSummarizeForHandoffSeesUpdatedPolicy(t *testing.T) {
	c := &recorder{}
	r := seeded(t, c)
	r.SetAuthorizationRefresher(refresher(Authorization{SystemPrompt: "sys " + newPolicy}, nil))
	summary, err := r.SummarizeForHandoff(context.Background(), 1000)
	if err != nil || summary != "summary ok" {
		t.Fatalf("summary %q, %v", summary, err)
	}
	if got := c.reqs[0].Messages[0].Content; got != "sys "+newPolicy {
		t.Fatalf("handoff summarizer system prompt %q", got)
	}
	if c.containing(t, oldPolicy) != 0 {
		t.Fatal("old policy reached the handoff summarizer")
	}
}

func TestCompactAfterRevocationSkipsSummary(t *testing.T) {
	c := &recorder{}
	r := seeded(t, c)
	r.SetAuthorizationRefresher(refresher(Authorization{SystemPrompt: "sys " + newPolicy, Revoked: true}, nil))
	if err := r.Compact(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(c.reqs) != 0 {
		t.Fatalf("%d requests sent on a revocation", len(c.reqs))
	}
	h := r.History()
	if len(h) != 2 || h[0].Content != "sys "+newPolicy || h[1].Content != revokedNotice {
		t.Fatalf("history %+v", h)
	}

	// The next burst carries only the authorized policy.
	r.SetAuthorizationRefresher(refresher(Authorization{SystemPrompt: "sys " + newPolicy}, nil))
	if _, err := r.HandleBurst(context.Background(), "next"); err != nil {
		t.Fatal(err)
	}
	if len(c.reqs) != 1 || c.containing(t, revokedCanary) != 0 || c.containing(t, oldPolicy) != 0 {
		t.Fatalf("burst requests %+v", c.reqs)
	}
	if c.reqs[0].Messages[0].Content != "sys "+newPolicy {
		t.Fatalf("burst system prompt %q", c.reqs[0].Messages[0].Content)
	}
}

func TestRevocationKeepsOnlyTheActiveUserMessage(t *testing.T) {
	c := &recorder{}
	r := seeded(t, c)
	r.history = append(r.history, llm.Message{Role: "user", Content: "current burst"})
	r.unseen = 1
	r.active = []activeInput{{content: "current burst", raw: "current burst"}}
	r.SetAuthorizationRefresher(refresher(Authorization{SystemPrompt: "sys " + newPolicy, Revoked: true}, nil))
	if err := r.Compact(context.Background()); err != nil {
		t.Fatal(err)
	}
	h := r.History()
	if len(h) != 3 || h[2].Content != "current burst" || r.unseen != 1 {
		t.Fatalf("history %+v, unseen %d", h, r.unseen)
	}
	if len(c.reqs) != 0 {
		t.Fatalf("%d requests", len(c.reqs))
	}
}

func TestProactiveCompactionAfterRevocationSendsNoCanary(t *testing.T) {
	c := &recorder{}
	r := seeded(t, c)
	r.lastPromptTokens = 10_000 // above the threshold: compacts before the first call
	r.SetAuthorizationRefresher(refresher(Authorization{SystemPrompt: "sys " + newPolicy, Revoked: true}, nil))
	if _, err := r.HandleBurst(context.Background(), "go on"); err != nil {
		t.Fatal(err)
	}
	if c.summaries() != 0 || c.containing(t, revokedCanary) != 0 {
		t.Fatalf("requests %+v", c.reqs)
	}
	last := c.reqs[len(c.reqs)-1].Messages
	if last[0].Content != "sys "+newPolicy || last[len(last)-1].Content != "go on" {
		t.Fatalf("burst messages %+v", last)
	}
}

func TestSummarizeForHandoffAfterRevocation(t *testing.T) {
	c := &recorder{}
	r := seeded(t, c)
	r.SetAuthorizationRefresher(refresher(Authorization{SystemPrompt: "sys " + newPolicy, Revoked: true}, nil))
	summary, err := r.SummarizeForHandoff(context.Background(), 1000)
	if !errors.Is(err, ErrAuthorizationRevoked) || summary != "" {
		t.Fatalf("summary %q, %v", summary, err)
	}
	if len(c.reqs) != 0 {
		t.Fatalf("%d requests", len(c.reqs))
	}
	if strings.Contains(r.TranscriptForHandoff(10_000), revokedCanary) {
		t.Fatal("the discarded history still holds the canary")
	}
}

func TestRefreshFailureFailsClosed(t *testing.T) {
	c := &recorder{}
	r := seeded(t, c)
	before := len(r.History())
	r.SetAuthorizationRefresher(refresher(Authorization{}, errors.New("HTTP 503")))
	if err := r.Compact(context.Background()); !errors.Is(err, ErrAuthorizationUnverified) {
		t.Fatalf("Compact: %v", err)
	}
	if _, err := r.SummarizeForHandoff(context.Background(), 1000); !errors.Is(err, ErrAuthorizationUnverified) {
		t.Fatalf("SummarizeForHandoff: %v", err)
	}
	if len(c.reqs) != 0 || len(r.History()) != before {
		t.Fatalf("requests %d, history %d", len(c.reqs), len(r.History()))
	}

	// Proactive compaction fails closed too: the burst stops before any
	// request (summary or turn) is built under the unverified prompt.
	r.lastPromptTokens = 10_000
	if _, err := r.HandleBurst(context.Background(), "go on"); !errors.Is(err, ErrAuthorizationUnverified) {
		t.Fatalf("HandleBurst: %v", err)
	}
	if len(c.reqs) != 0 {
		t.Fatalf("%d requests after a failed proactive refresh", len(c.reqs))
	}
}

func TestRevocationWithoutPromptFailsClosed(t *testing.T) {
	c := &recorder{}
	r := seeded(t, c)
	r.SetAuthorizationRefresher(refresher(Authorization{Revoked: true}, nil))
	if err := r.Compact(context.Background()); err == nil {
		t.Fatal("no error")
	}
	if len(c.reqs) != 0 {
		t.Fatalf("%d requests", len(c.reqs))
	}
}

// A compaction summary is never an active input: after an answered
// conversation was compacted into it, a revocation must drop it too.
func TestRevocationDropsAnEarlierSummary(t *testing.T) {
	const summaryCanary = "SUMMARY_CANARY_51c2"
	c := &recorder{summary: "the doc said " + summaryCanary}
	r := seeded(t, c)
	r.SetAuthorizationRefresher(refresher(Authorization{SystemPrompt: "sys " + oldPolicy}, nil))
	if err := r.Compact(context.Background()); err != nil {
		t.Fatal(err)
	}
	if h := r.History(); h[len(h)-1].Role != "user" || !strings.Contains(h[len(h)-1].Content, summaryCanary) || r.unseen != 0 {
		t.Fatalf("setup: history %+v, unseen %d", h, r.unseen)
	}

	c.reqs = nil
	r.SetAuthorizationRefresher(refresher(Authorization{SystemPrompt: "sys " + newPolicy, Revoked: true}, nil))
	if err := r.Compact(context.Background()); err != nil {
		t.Fatal(err)
	}
	h := r.History()
	if len(h) != 2 || h[1].Content != revokedNotice || r.unseen != 0 {
		t.Fatalf("history %+v, unseen %d", h, r.unseen)
	}

	r.SetAuthorizationRefresher(refresher(Authorization{SystemPrompt: "sys " + newPolicy}, nil))
	if _, err := r.HandleBurst(context.Background(), "fresh burst"); err != nil {
		t.Fatal(err)
	}
	if len(c.reqs) != 1 {
		t.Fatalf("%d requests", len(c.reqs))
	}
	for _, canary := range []string{summaryCanary, revokedCanary, oldPolicy} {
		if c.containing(t, canary) != 0 {
			t.Fatalf("%s reached a request: %+v", canary, c.reqs)
		}
	}
}

// Notices and other unseen messages that are not inputs of the burst under
// way are dropped by a revocation; the burst input and a steer are kept.
func TestRevocationKeepsOnlyBurstInputsAndSteers(t *testing.T) {
	c := &recorder{}
	r := seeded(t, c)
	r.history = append(r.history,
		llm.Message{Role: "user", Content: "the burst"},
		llm.Message{Role: "user", Content: "a notice " + revokedCanary},
		llm.Message{Role: "user", Content: "a steer"},
	)
	r.unseen = 3
	r.active = []activeInput{{content: "the burst", raw: "the burst"}, {content: "a steer", raw: "a steer"}}
	r.SetAuthorizationRefresher(refresher(Authorization{SystemPrompt: "sys " + newPolicy, Revoked: true}, nil))
	if err := r.Compact(context.Background()); err != nil {
		t.Fatal(err)
	}
	h := r.History()
	if len(h) != 4 || h[2].Content != "the burst" || h[3].Content != "a steer" || r.unseen != 2 {
		t.Fatalf("history %+v, unseen %d", h, r.unseen)
	}
	if len(c.reqs) != 0 {
		t.Fatalf("%d requests", len(c.reqs))
	}
}

// sequence answers each refresh with the next of auths, then the last again.
func sequence(auths ...Authorization) AuthorizationRefresher {
	i := 0
	return func(context.Context) (Authorization, error) {
		a := auths[min(i, len(auths)-1)]
		i++
		return a, nil
	}
}

// A handoff turn whose first refresh passes but whose nested proactive
// compaction finds a revocation stops there: no turn, summary or fallback
// request follows, and its input is withdrawn.
func TestAbortingBurstStopsOnNestedRevocation(t *testing.T) {
	c := &recorder{}
	r := seeded(t, c)
	r.SetAuthorizationRefresher(sequence(
		Authorization{SystemPrompt: "sys " + oldPolicy + " " + revokedCanary},
		Authorization{SystemPrompt: "sys " + newPolicy, Revoked: true},
	))
	if revoked, err := r.RefreshAuthorization(context.Background()); err != nil || revoked {
		t.Fatalf("first refresh: %v, %v", revoked, err)
	}
	r.lastPromptTokens = 10_000 // proactive compaction before the first call
	if _, err := r.HandleBurstAbortingOnRevocation(context.Background(), "write your handoff note"); !errors.Is(err, ErrAuthorizationRevoked) {
		t.Fatalf("HandleBurstAbortingOnRevocation: %v", err)
	}
	if len(c.reqs) != 0 {
		t.Fatalf("%d requests after the revocation: %+v", len(c.reqs), c.reqs)
	}
	h := r.History()
	if len(h) != 2 || h[0].Content != "sys "+newPolicy || h[1].Content != revokedNotice || r.unseen != 0 {
		t.Fatalf("history %+v, unseen %d", h, r.unseen)
	}
	if _, err := r.SummarizeForHandoff(context.Background(), 1000); !errors.Is(err, ErrAuthorizationRevoked) {
		t.Fatalf("SummarizeForHandoff: %v", err)
	}
	if c.containing(t, revokedCanary) != 0 {
		t.Fatal("the canary reached a request")
	}

	// An ordinary burst afterwards is not aborted.
	r.SetAuthorizationRefresher(refresher(Authorization{SystemPrompt: "sys " + newPolicy}, nil))
	if _, err := r.HandleBurst(context.Background(), "next"); err != nil {
		t.Fatal(err)
	}
}

const noticeCanary = "TURN_ZERO_NOTICE_CANARY_91c2"

// A turn-zero notice is appended to the burst message in the history, but it
// is not fresh input: after a revocation found by proactive compaction the
// next request carries the raw burst only, never the notice.
func TestRevocationDropsTheTurnZeroNotice(t *testing.T) {
	c := &recorder{}
	r := seeded(t, c)
	r.SetNoticeFunc(func(completed int) string {
		if completed == 0 {
			return "[notice] " + noticeCanary
		}
		return ""
	})
	r.lastPromptTokens = 10_000 // proactive compaction before the first call
	r.SetAuthorizationRefresher(refresher(Authorization{SystemPrompt: "sys " + newPolicy, Revoked: true}, nil))
	if _, err := r.HandleBurst(context.Background(), "fresh user input"); err != nil {
		t.Fatal(err)
	}
	if len(c.reqs) != 1 || c.summaries() != 0 {
		t.Fatalf("requests %+v", c.reqs)
	}
	if c.containing(t, noticeCanary) != 0 || c.containing(t, revokedCanary) != 0 {
		t.Fatalf("a canary reached the next request: %+v", c.reqs[0].Messages)
	}
	msgs := c.reqs[0].Messages
	if msgs[0].Content != "sys "+newPolicy || msgs[len(msgs)-1].Content != "fresh user input" {
		t.Fatalf("burst messages %+v", msgs)
	}
}

// The caller's scaffolding (recent context, notices, resume text) around the
// raw fresh input does not survive a revocation either.
func TestRevocationKeepsOnlyTheRawFreshInput(t *testing.T) {
	c := &recorder{}
	r := seeded(t, c)
	r.lastPromptTokens = 10_000
	r.SetAuthorizationRefresher(refresher(Authorization{SystemPrompt: "sys " + newPolicy, Revoked: true}, nil))
	text := "[recent] " + noticeCanary + "\n\nfresh user input"
	if _, err := r.HandleBurstWithRawInput(context.Background(), text, "fresh user input"); err != nil {
		t.Fatal(err)
	}
	if len(c.reqs) != 1 || c.containing(t, noticeCanary) != 0 || c.containing(t, revokedCanary) != 0 {
		t.Fatalf("requests %+v", c.reqs)
	}
	if msgs := c.reqs[0].Messages; msgs[len(msgs)-1].Content != "fresh user input" {
		t.Fatalf("burst messages %+v", msgs)
	}
}

// A burst without separable fresh input (resume or retry scaffolding only) is
// withdrawn and aborted on a revocation: no request is made.
func TestRevocationAbortsBurstWithoutRawInput(t *testing.T) {
	c := &recorder{}
	r := seeded(t, c)
	r.lastPromptTokens = 10_000
	r.SetAuthorizationRefresher(refresher(Authorization{SystemPrompt: "sys " + newPolicy, Revoked: true}, nil))
	_, err := r.HandleBurstWithRawInput(context.Background(), "[resume] "+noticeCanary, "")
	if !errors.Is(err, ErrAuthorizationRevoked) {
		t.Fatalf("err %v", err)
	}
	if len(c.reqs) != 0 {
		t.Fatalf("%d requests: %+v", len(c.reqs), c.reqs)
	}
	h := r.History()
	if len(h) != 2 || h[0].Content != "sys "+newPolicy || h[1].Content != revokedNotice || r.unseen != 0 {
		t.Fatalf("history %+v, unseen %d", h, r.unseen)
	}
}
