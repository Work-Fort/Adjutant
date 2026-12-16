// SPDX-License-Identifier: Apache-2.0

package llm_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/openai/internal/config"
	"github.com/Work-Fort/Adjutant/openai/internal/llm"
	"github.com/Work-Fort/Adjutant/openai/internal/loop"
)

const (
	openAIURL = "https://api.openai.com/v1"
	azureURL  = "https://x.openai.azure.com/openai/v1"
	otherURL  = "https://llm.example.test/v1"
)

// recorder answers requests in order (the last reply repeats) and records them.
type recorder struct {
	replies []string
	bodies  []map[string]any
}

func (r *recorder) RoundTrip(req *http.Request) (*http.Response, error) {
	var body map[string]any
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		return nil, err
	}
	r.bodies = append(r.bodies, body)
	reply := r.replies[min(len(r.bodies), len(r.replies))-1]
	status := http.StatusOK
	if strings.HasPrefix(reply, `{"error"`) {
		status = http.StatusBadRequest
	}
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(reply)),
		Request:    req,
	}, nil
}

func answer(content string) string {
	b, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": content}}}})
	return string(b)
}

const overflow = `{"error":{"code":"context_length_exceeded","message":"This model's maximum context length is 1000 tokens."}}`

func newRecorded(t *testing.T, baseURL string, replies ...string) (*llm.Client, *recorder) {
	t.Helper()
	c, err := llm.NewClient(baseURL, "", config.TLSConfig{})
	if err != nil {
		t.Fatal(err)
	}
	rec := &recorder{replies: replies}
	c.SetTransport(rec)
	return c, rec
}

func checkReasoning(t *testing.T, what string, body map[string]any, budget, effort any) {
	t.Helper()
	gotBudget, hasBudget := body["reasoning_budget_tokens"]
	gotEffort, hasEffort := body["reasoning_effort"]
	if gotBudget != budget || gotEffort != effort || hasBudget != (budget != nil) || hasEffort != (effort != nil) {
		t.Errorf("%s: budget=%v effort=%v, want %v and %v", what, gotBudget, gotEffort, budget, effort)
	}
}

func TestReasoningFields(t *testing.T) {
	extra := func(kv string) map[string]json.RawMessage {
		var m map[string]json.RawMessage
		if err := json.Unmarshal([]byte(kv), &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	for _, tc := range []struct {
		name, url, provider string
		budget              int
		effort              string
		extra               map[string]json.RawMessage
		wantBudget          any
		wantEffort          any
	}{
		{"OpenAI sends nothing by default", openAIURL, "", 4096, "", nil, nil, nil},
		{"OpenAI effort", openAIURL, "", 4096, "xhigh", nil, nil, "xhigh"},
		{"OpenAI effort none", openAIURL, "", 4096, "none", nil, nil, "none"},
		{"regional OpenAI", "https://eu.api.openai.com/v1", "", 4096, "low", nil, nil, "low"},
		{"Azure sends nothing by default", azureURL, "", 4096, "", nil, nil, nil},
		{"Azure effort", azureURL, "", 4096, "high", nil, nil, "high"},
		{"OpenAI extra_body effort wins", openAIURL, "", 4096, "low", extra(`{"reasoning_effort":"high"}`), nil, "high"},
		{"OpenAI drops extra_body budget", openAIURL, "", 4096, "low", extra(`{"reasoning_budget_tokens":9}`), nil, "low"},
		{"other keeps budget", otherURL, "", 4096, "", nil, 4096.0, nil},
		{"other omits zero budget", otherURL, "", 0, "", nil, nil, nil},
		{"other effort replaces budget", otherURL, "", 4096, "max", nil, nil, "max"},
		{"other extra_body effort wins", otherURL, "", 4096, "low", extra(`{"reasoning_effort":"high"}`), nil, "high"},
		{"other extra_body budget wins", otherURL, "", 4096, "low", extra(`{"reasoning_budget_tokens":9}`), 9.0, nil},
		{"google maps budget", otherURL, llm.ProviderGoogle, 4096, "", nil, nil, "medium"},
		{"google effort wins", otherURL, llm.ProviderGoogle, 4096, "minimal", nil, nil, "minimal"},
	} {
		c, rec := newRecorded(t, tc.url, answer("ok"))
		c.SetProvider(tc.provider)
		c.SetExtraBody(tc.extra)
		if _, err := c.Complete(context.Background(), llm.ChatRequest{Model: "m", ReasoningBudgetTokens: tc.budget, ReasoningEffort: tc.effort}); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		checkReasoning(t, tc.name, rec.bodies[0], tc.wantBudget, tc.wantEffort)
	}
}

// Every request the loop makes carries the right control on the wire: a normal
// turn, overflow recovery with a shorter-summary retry, the repeated turn, and
// the handoff summary.
func TestLoopReasoningFields(t *testing.T) {
	for _, tc := range []struct {
		name, url, effort, compactEffort string
		turnBudget, turnEffort           any
		compactBudget, compactEffortWire any
	}{
		{"OpenAI default", openAIURL, "", "", nil, nil, nil, nil},
		{"OpenAI efforts", openAIURL, "high", "low", nil, "high", nil, "low"},
		{"OpenAI turn effort only", openAIURL, "high", "", nil, "high", nil, nil},
		{"other default", otherURL, "", "", 4096.0, nil, 512.0, nil},
		{"other efforts", otherURL, "high", "low", nil, "high", nil, "low"},
		{"other compaction effort only", otherURL, "", "low", 4096.0, nil, nil, "low"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, rec := newRecorded(t, tc.url,
				answer("first"), overflow, answer(strings.Repeat("long ", 60)), answer("short"), answer("second"), answer("handoff"))
			r := loop.NewRunner(c, "m", "sys", config.Config{
				OpenAIBaseURL: tc.url, ContextWindow: 100000, CompactThreshold: 0.75, CompactMaxBytes: 128, MaxTurns: 5,
				ReasoningBudgetTokens: 4096, CompactReasoningBudgetTokens: 512,
				ReasoningEffort: tc.effort, CompactReasoningEffort: tc.compactEffort,
			}, nil, nil)
			for _, want := range []string{"first", "second"} {
				if got, err := r.HandleBurst(context.Background(), "go"); err != nil || got != want {
					t.Fatalf("got %q, %v; want %q", got, err, want)
				}
			}
			if got, err := r.SummarizeForHandoff(context.Background(), 1000); err != nil || got != "handoff" {
				t.Fatalf("handoff: %q %v", got, err)
			}
			steps := []string{"turn", "overflowing turn", "compaction", "compaction retry", "turn after recovery", "handoff summary"}
			if len(rec.bodies) != len(steps) {
				t.Fatalf("%d requests, want %d", len(rec.bodies), len(steps))
			}
			for i, step := range steps {
				if strings.Contains(step, "turn") {
					checkReasoning(t, step, rec.bodies[i], tc.turnBudget, tc.turnEffort)
				} else {
					checkReasoning(t, step, rec.bodies[i], tc.compactBudget, tc.compactEffortWire)
				}
			}
		})
	}
}
