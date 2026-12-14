// SPDX-License-Identifier: Apache-2.0

package loop

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/openai/internal/llm"
)

// scriptedCompleter returns the scripted responses in order and records requests.
type scriptedCompleter struct {
	responses []scriptedResponse
	requests  []llm.ChatRequest
}

type scriptedResponse struct {
	msg llm.Message
	err error
}

func (s *scriptedCompleter) Complete(_ context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
	idx := len(s.requests)
	cp := req
	cp.Messages = append([]llm.Message(nil), req.Messages...)
	s.requests = append(s.requests, cp)
	if idx >= len(s.responses) {
		return llm.ChatResponse{}, errors.New("unexpected extra completion request")
	}
	r := s.responses[idx]
	return llm.ChatResponse{Message: r.msg}, r.err
}

func summaryCall(id, args string) llm.Message {
	return llm.Message{
		Role: "assistant",
		ToolCalls: []llm.ToolCall{{
			ID:       id,
			Type:     "function",
			Function: llm.FunctionCall{Name: "record_summary", Arguments: args},
		}},
	}
}

func newCompactRunner(t *testing.T, client Completer, extra ...llm.Message) *Runner {
	t.Helper()
	runner := NewRunner(client, "qwen-test", "sys", testConfig(), nil, nil)
	if len(extra) == 0 {
		extra = []llm.Message{
			{Role: "user", Content: "do the thing"},
			{Role: "assistant", Content: "done the thing"},
		}
	}
	runner.history = append(runner.history, extra...)
	runner.lastPromptTokens = 777
	return runner
}

func snapshotHistory(r *Runner) []llm.Message {
	return append([]llm.Message(nil), r.history...)
}

func assertCompactFailedUnchanged(t *testing.T, r *Runner, before []llm.Message, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("expected Compact to return an error")
	}
	if !reflect.DeepEqual(r.history, before) {
		t.Fatalf("history mutated on failed compaction:\nbefore=%#v\nafter=%#v", before, r.history)
	}
	if r.lastPromptTokens != 777 {
		t.Fatalf("lastPromptTokens mutated on failed compaction: %d", r.lastPromptTokens)
	}
}

func TestCompactRejectsInvalidSummaries(t *testing.T) {
	cases := map[string]llm.Message{
		"empty response":      {Role: "assistant"},
		"whitespace response": {Role: "assistant", Content: "  \n\t"},
		"unrelated bash call": {
			Role:    "assistant",
			Content: "let me check first",
			ToolCalls: []llm.ToolCall{{
				ID:       "tc_bash",
				Type:     "function",
				Function: llm.FunctionCall{Name: "bash", Arguments: `{"command":"ls"}`},
			}},
		},
		"malformed json":  summaryCall("sum_1", `{"summary":`),
		"empty summary":   summaryCall("sum_1", `{"summary":"   "}`),
		"missing summary": summaryCall("sum_1", `{}`),
	}
	for name, msg := range cases {
		t.Run(name, func(t *testing.T) {
			client := &scriptedCompleter{responses: []scriptedResponse{{msg: msg}}}
			runner := newCompactRunner(t, client)
			before := snapshotHistory(runner)
			assertCompactFailedUnchanged(t, runner, before, runner.Compact(context.Background()))
		})
	}
}

func TestCompactRequestErrorLeavesHistoryUnchanged(t *testing.T) {
	client := &scriptedCompleter{responses: []scriptedResponse{{err: errors.New("boom")}}}
	runner := newCompactRunner(t, client)
	before := snapshotHistory(runner)
	assertCompactFailedUnchanged(t, runner, before, runner.Compact(context.Background()))
}

func TestCompactAcceptsValidSummaries(t *testing.T) {
	cases := map[string]llm.Message{
		"record_summary": summaryCall("sum_1", `{"summary":"  valid handoff  "}`),
		"prose fallback": {Role: "assistant", Content: "  valid handoff  "},
	}
	for name, msg := range cases {
		t.Run(name, func(t *testing.T) {
			client := &scriptedCompleter{responses: []scriptedResponse{{msg: msg}}}
			runner := newCompactRunner(t, client)
			if err := runner.Compact(context.Background()); err != nil {
				t.Fatalf("Compact: %v", err)
			}
			if len(runner.history) != 2 {
				t.Fatalf("expected 2 history messages, got %d", len(runner.history))
			}
			if got := runner.history[1].Content; !strings.HasSuffix(got, "\n\nvalid handoff") {
				t.Fatalf("unexpected summary message %q", got)
			}
			if runner.lastPromptTokens != 0 {
				t.Fatalf("expected lastPromptTokens reset, got %d", runner.lastPromptTokens)
			}
		})
	}
}

func TestCompactOversizedToolCallRetryIsProtocolValid(t *testing.T) {
	long := strings.Repeat("x", 200)
	first := summaryCall("sum_big", `{"summary":"`+long+`"}`)
	first.Role = "" // normalized to assistant in the retry transcript
	client := &scriptedCompleter{responses: []scriptedResponse{
		{msg: first},
		{msg: summaryCall("sum_short", `{"summary":"short handoff"}`)},
	}}
	runner := newCompactRunner(t, client)
	if err := runner.Compact(context.Background()); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if len(client.requests) != 2 {
		t.Fatalf("expected 2 requests, got %d", len(client.requests))
	}
	firstLen := len(client.requests[0].Messages)
	retry := client.requests[1].Messages
	if len(retry) != firstLen+3 {
		t.Fatalf("expected retry transcript of %d messages, got %d", firstLen+3, len(retry))
	}
	if !reflect.DeepEqual(retry[:firstLen], client.requests[0].Messages) {
		t.Fatal("retry transcript must extend the original compaction prefix unchanged")
	}
	assistant := retry[firstLen]
	if assistant.Role != "assistant" || len(assistant.ToolCalls) != 1 {
		t.Fatalf("expected assistant tool-call message, got %#v", assistant)
	}
	tool := retry[firstLen+1]
	if tool.Role != "tool" || tool.ToolCallID != "sum_big" || tool.Content == "" {
		t.Fatalf("expected matching tool result for sum_big, got %#v", tool)
	}
	user := retry[firstLen+2]
	if user.Role != "user" || !strings.Contains(user.Content, "COMPACT_RETRY_SHORTER") {
		t.Fatalf("expected user retry prompt last, got %#v", user)
	}
	assertToolCallsAnswered(t, retry)
	if got := runner.history[1].Content; !strings.HasSuffix(got, "short handoff") {
		t.Fatalf("expected retry summary in history, got %q", got)
	}
}

func TestCompactOversizedProseRetryIsProtocolValid(t *testing.T) {
	client := &scriptedCompleter{responses: []scriptedResponse{
		{msg: llm.Message{Role: "assistant", Content: strings.Repeat("y", 200)}},
		{msg: llm.Message{Role: "assistant", Content: "short prose handoff"}},
	}}
	runner := newCompactRunner(t, client)
	if err := runner.Compact(context.Background()); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	retry := client.requests[1].Messages
	n := len(retry)
	if retry[n-2].Role != "assistant" || retry[n-1].Role != "user" {
		t.Fatalf("expected assistant -> user tail, got %q -> %q", retry[n-2].Role, retry[n-1].Role)
	}
	assertToolCallsAnswered(t, retry)
	if got := runner.history[1].Content; !strings.HasSuffix(got, "short prose handoff") {
		t.Fatalf("expected retry summary in history, got %q", got)
	}
}

// assertToolCallsAnswered checks every assistant tool call is immediately followed
// by matching tool messages before any other role.
func assertToolCallsAnswered(t *testing.T, msgs []llm.Message) {
	t.Helper()
	for i, m := range msgs {
		if m.Role != "assistant" || len(m.ToolCalls) == 0 {
			continue
		}
		for k, tc := range m.ToolCalls {
			j := i + 1 + k
			if j >= len(msgs) || msgs[j].Role != "tool" || msgs[j].ToolCallID != tc.ID {
				t.Fatalf("tool call %q at message %d is not immediately answered", tc.ID, i)
			}
		}
	}
}
