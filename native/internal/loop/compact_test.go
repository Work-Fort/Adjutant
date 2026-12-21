// SPDX-License-Identifier: Apache-2.0

package loop

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/Work-Fort/Adjutant/native/internal/llm"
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

func TestTruncateHeadTailUTF8Safe(t *testing.T) {
	s := "HEAD-TASK 決定事項 café 🚀🚀 " + strings.Repeat("中文🙂é", 200) + " NEXT-STEPS 次の手順 ✅"
	for _, max := range []int{0, 1, 2, 3, 5, 10, 40, 64, 77, 78, 79, 80, 81, 128, 257, 1000} {
		got := truncateHeadTail(s, max, compactSummaryOmitted)
		if max <= 0 {
			if got != s {
				t.Fatalf("max=%d: expected unchanged input", max)
			}
			continue
		}
		if len(got) > max {
			t.Fatalf("max=%d: result is %d bytes", max, len(got))
		}
		if !utf8.ValidString(got) {
			t.Fatalf("max=%d: result is not valid UTF-8: %q", max, got)
		}
	}
	got := truncateHeadTail(s, 128, compactSummaryOmitted)
	if !strings.HasPrefix(got, "HEAD-TASK") || !strings.HasSuffix(got, "次の手順 ✅") || !strings.Contains(got, compactSummaryOmitted) {
		t.Fatalf("expected head, marker, and tail to be retained, got %q", got)
	}
	if short := "short 🙂"; truncateHeadTail(short, 128, compactSummaryOmitted) != short {
		t.Fatal("strings within the limit must be returned unchanged")
	}
}

func TestCompactStillOversizedRetryIsTruncatedSafely(t *testing.T) {
	long := "TASK: migrate 数据库 ✨ " + strings.Repeat("詳細🙂ü", 100) + " NEXT: run tests 🚀"
	client := &scriptedCompleter{responses: []scriptedResponse{
		{msg: llm.Message{Role: "assistant", Content: long + " (first)"}},
		{msg: summaryCall("sum_2", `{"summary":"`+long+`"}`)},
	}}
	runner := newCompactRunner(t, client)
	if err := runner.Compact(context.Background()); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	summary := strings.TrimPrefix(runner.history[1].Content, "Conversation summary from earlier turns:\n\n")
	if len(summary) > runner.cfg.CompactMaxBytes || !utf8.ValidString(summary) {
		t.Fatalf("summary must be valid UTF-8 within %d bytes, got %d bytes: %q", runner.cfg.CompactMaxBytes, len(summary), summary)
	}
	if !strings.HasPrefix(summary, "TASK: migrate") || !strings.HasSuffix(summary, "NEXT: run tests 🚀") {
		t.Fatalf("expected head and tail details retained, got %q", summary)
	}
	if strings.Contains(summary, "(first)") {
		t.Fatal("retry summary must be preferred over the first summary")
	}
}

func TestCompactFailedRetryLeavesHistoryUnchanged(t *testing.T) {
	oversized := llm.Message{Role: "assistant", Content: strings.Repeat("z", 200)}
	cases := map[string]scriptedResponse{
		"client error":   {err: errors.New("retry boom")},
		"empty response": {msg: llm.Message{Role: "assistant"}},
		"bash call": {msg: llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{
			ID: "tc_bash", Type: "function", Function: llm.FunctionCall{Name: "bash", Arguments: `{"command":"ls"}`},
		}}}},
		"empty summary": {msg: summaryCall("sum_2", `{"summary":""}`)},
	}
	for name, retry := range cases {
		t.Run(name, func(t *testing.T) {
			client := &scriptedCompleter{responses: []scriptedResponse{{msg: oversized}, retry}}
			runner := newCompactRunner(t, client)
			var events []string
			runner.SetWorkerLog(func(format string, args ...any) { events = append(events, fmt.Sprintf(format, args...)) })
			before := snapshotHistory(runner)
			assertCompactFailedUnchanged(t, runner, before, runner.Compact(context.Background()))
			if len(events) != 3 || events[1] != "worker_context shorter_retry=1" || strings.Contains(strings.Join(events, " "), "compaction=1") {
				t.Errorf("events=%q", events)
			}
			if len(client.requests) != 2 {
				t.Fatalf("expected a retry request, got %d requests", len(client.requests))
			}
		})
	}
}

func bashCall(id, cmd string) llm.Message {
	return llm.Message{
		Role: "assistant",
		ToolCalls: []llm.ToolCall{{
			ID:       id,
			Type:     "function",
			Function: llm.FunctionCall{Name: "bash", Arguments: `{"command":"` + cmd + `"}`},
		}},
	}
}

func TestCompactPreservesUninterpretedToolOutput(t *testing.T) {
	client := &scriptedCompleter{responses: []scriptedResponse{{msg: summaryCall("sum_1", `{"summary":"ok"}`)}}}
	runner := newCompactRunner(t, client,
		llm.Message{Role: "user", Content: "investigate"},
		bashCall("tc_old", "ls"),
		llm.Message{Role: "tool", ToolCallID: "tc_old", Content: "OLD OUTPUT"},
		bashCall("tc_new", "go test"),
		llm.Message{Role: "tool", ToolCallID: "tc_new", Content: "LATEST OUTPUT: FAIL TestFoo"},
	)
	if err := runner.Compact(context.Background()); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	tools := map[string]string{}
	for _, m := range client.requests[0].Messages {
		if m.Role == "tool" {
			tools[m.ToolCallID] = m.Content
		}
	}
	if tools["tc_old"] != compactedToolPlaceholder {
		t.Fatalf("expected older tool output placeholdered, got %q", tools["tc_old"])
	}
	if tools["tc_new"] != "LATEST OUTPUT: FAIL TestFoo" {
		t.Fatalf("expected latest tool output preserved, got %q", tools["tc_new"])
	}
	assertToolCallsAnswered(t, client.requests[0].Messages)
}

func TestCompactBoundsLargeRecentToolOutput(t *testing.T) {
	huge := "BEGIN 開始 " + strings.Repeat("出力🙂é", 20000) + " END 終了"
	client := &scriptedCompleter{responses: []scriptedResponse{{msg: summaryCall("sum_1", `{"summary":"ok"}`)}}}
	runner := newCompactRunner(t, client,
		llm.Message{Role: "user", Content: "build"},
		llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{
			{ID: "tc_a", Type: "function", Function: llm.FunctionCall{Name: "bash", Arguments: `{"command":"a"}`}},
			{ID: "tc_b", Type: "function", Function: llm.FunctionCall{Name: "bash", Arguments: `{"command":"b"}`}},
			{ID: "tc_c", Type: "function", Function: llm.FunctionCall{Name: "bash", Arguments: `{"command":"c"}`}},
		}},
		llm.Message{Role: "tool", ToolCallID: "tc_a", Content: huge},
		llm.Message{Role: "tool", ToolCallID: "tc_b", Content: huge},
		llm.Message{Role: "tool", ToolCallID: "tc_c", Content: huge},
	)
	if err := runner.Compact(context.Background()); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	total := 0
	for _, m := range client.requests[0].Messages {
		if m.Role != "tool" {
			continue
		}
		total += len(m.Content)
		if len(m.Content) > compactRecentToolMaxBytes || !utf8.ValidString(m.Content) {
			t.Fatalf("tool excerpt must be valid UTF-8 within %d bytes, got %d", compactRecentToolMaxBytes, len(m.Content))
		}
		if !strings.HasPrefix(m.Content, "BEGIN 開始") || !strings.HasSuffix(m.Content, "END 終了") || !strings.Contains(m.Content, "truncated") {
			t.Fatalf("expected head, tail, and truncation notice in excerpt")
		}
	}
	if total > compactRecentToolsTotalBytes {
		t.Fatalf("recent tool outputs exceed total budget: %d > %d", total, compactRecentToolsTotalBytes)
	}
}

func TestBuildCompactInputBoundsMoreResultsThanBudgetBytes(t *testing.T) {
	// At the budget each result still gets one byte; above it the share is zero.
	for _, count := range []int{compactRecentToolsTotalBytes, compactRecentToolsTotalBytes + 1} {
		calls := make([]llm.ToolCall, count)
		results := make([]llm.Message, count)
		for i := range calls {
			id := fmt.Sprintf("tc_%d", i)
			calls[i] = llm.ToolCall{ID: id, Type: "function", Function: llm.FunctionCall{Name: "bash", Arguments: `{}`}}
			results[i] = llm.Message{Role: "tool", ToolCallID: id, Content: "some output"}
		}
		msgs := append([]llm.Message{
			{Role: "user", Content: "build"},
			{Role: "assistant", ToolCalls: calls},
		}, results...)

		for _, keepSeen := range []bool{false, true} {
			got := buildCompactInput(msgs, keepSeen)
			if len(got) != len(msgs) {
				t.Fatalf("count=%d: got %d messages, want %d", count, len(got), len(msgs))
			}
			total := 0
			for i, m := range got[2:] {
				if m.Role != "tool" || m.ToolCallID != calls[i].ID {
					t.Fatalf("count=%d: result %d no longer answers %s: %+v", count, i, calls[i].ID, m)
				}
				total += len(m.Content)
			}
			if total > compactRecentToolsTotalBytes {
				t.Fatalf("count=%d: recent tool outputs exceed total budget: %d > %d", count, total, compactRecentToolsTotalBytes)
			}
		}
		if msgs[2].Content != "some output" {
			t.Fatal("buildCompactInput must not change its input")
		}
	}
}

func TestCompactExcludesActiveTrailingUser(t *testing.T) {
	const active = "ACTIVE REQUEST: please deploy now"
	client := &scriptedCompleter{responses: []scriptedResponse{{msg: summaryCall("sum_1", `{"summary":"handoff"}`)}}}
	runner := newCompactRunner(t, client,
		llm.Message{Role: "user", Content: "earlier request"},
		bashCall("tc_1", "make"),
		llm.Message{Role: "tool", ToolCallID: "tc_1", Content: "BUILD OUTPUT"},
		llm.Message{Role: "user", Content: active},
	)
	if err := runner.Compact(context.Background()); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	sent := client.requests[0].Messages
	for _, m := range sent {
		if strings.Contains(m.Content, active) {
			t.Fatal("active trailing user message must not be sent to the summarizer")
		}
	}
	if last := sent[len(sent)-1]; last.Role != "user" || last.Content != compactPrompt {
		t.Fatalf("expected compaction prompt last, got %#v", last)
	}
	// The steer-style trailing user does not hide the uninterpreted tool output.
	if tool := sent[len(sent)-2]; tool.Role != "tool" || tool.Content != "BUILD OUTPUT" {
		t.Fatalf("expected latest tool output preserved before the prompt, got %#v", tool)
	}
	count := 0
	for _, m := range runner.history {
		if m.Content == active {
			count++
		}
	}
	if count != 1 || runner.history[len(runner.history)-1].Content != active || len(runner.history) != 3 {
		t.Fatalf("expected [system, summary, active user], got %#v", runner.history)
	}
}

func TestCompactIncludesAllHistoryWithoutTrailingUser(t *testing.T) {
	client := &scriptedCompleter{responses: []scriptedResponse{{msg: summaryCall("sum_1", `{"summary":"handoff"}`)}}}
	runner := newCompactRunner(t, client,
		llm.Message{Role: "user", Content: "request"},
		llm.Message{Role: "assistant", Content: "FINAL ANSWER"},
	)
	if err := runner.Compact(context.Background()); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	sent := client.requests[0].Messages
	if len(sent) != 4 || sent[1].Content != "request" || sent[2].Content != "FINAL ANSWER" || sent[3].Content != compactPrompt {
		t.Fatalf("expected full history plus compaction prompt, got %#v", sent)
	}
	if len(runner.history) != 2 {
		t.Fatalf("expected [system, summary], got %#v", runner.history)
	}
}

func TestShouldCompactMeasuredWithTail(t *testing.T) {
	for _, tc := range []struct {
		name     string
		measured measuredPrompt
		tail     int
		want     bool
	}{
		{"crosses", measuredPrompt{tokens: 190000, messages: 3}, 20000, true},
		{"at threshold", measuredPrompt{tokens: 190000, messages: 3}, 14000, true},
		{"below", measuredPrompt{tokens: 190000, messages: 3}, 13999, false},
		{"missing", measuredPrompt{}, 20000, false},
		{"stale", measuredPrompt{tokens: 190000, messages: 5}, 20000, false},
		{"whole history fallback", measuredPrompt{}, 40000, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newCompactRunner(t, nil)
			r.cfg.ContextWindow, r.cfg.CompactThreshold, r.cfg.MaxOutputTokens = 240000, .85, 0
			// The prefix alone exceeds the threshold at three bytes/token, not four.
			r.history[1].Content = strings.Repeat("x", 720000)
			r.history = append(r.history, llm.Message{Role: "tool", Content: strings.Repeat("y", tc.tail*3)})
			r.measured = tc.measured
			if got := r.shouldCompact(); got != tc.want {
				t.Fatalf("shouldCompact = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestMeasuredPrefixInvalidation(t *testing.T) {
	for _, change := range []string{"compact", "system prompt"} {
		t.Run(change, func(t *testing.T) {
			r := newCompactRunner(t, &scriptedCompleter{responses: []scriptedResponse{{msg: summaryCall("sum", `{"summary":"short"}`)}}})
			r.measured = measuredPrompt{tokens: 190000, messages: len(r.history)}
			if change == "compact" {
				if err := r.Compact(context.Background()); err != nil {
					t.Fatal(err)
				}
			} else {
				r.SetSystemPrompt("new")
			}
			if r.measured != (measuredPrompt{}) || r.lastPromptTokens != 0 {
				t.Fatal("retained usage for replaced prefix")
			}
		})
	}
}
