// SPDX-License-Identifier: Apache-2.0

package llm_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/llm"
	"github.com/Work-Fort/Adjutant/native/internal/loop"
)

const (
	reasoningItem = `{"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":"gAAA<1>"}`
	commentary    = `{"type":"message","id":"msg_1","role":"assistant","phase":"commentary","status":"completed","content":[{"type":"output_text","text":"Looking.","annotations":[]}]}`
	callA         = `{"type":"function_call","id":"fc_1","call_id":"call_a","name":"bash","arguments":"{\"command\":\"echo a\"}","status":"completed"}`
	callB         = `{"type":"function_call","id":"fc_2","call_id":"call_b","name":"bash","arguments":"{\"command\":\"echo b\"}","status":"completed"}`
	finalAnswer   = `{"type":"message","id":"msg_2","role":"assistant","phase":"final_answer","status":"completed","content":[{"type":"output_text","text":"done","annotations":[]}]}`
)

func events(evs ...string) string {
	return "event: x\ndata: " + strings.Join(evs, "\n\nevent: x\ndata: ") + "\n\n"
}

func completed(items ...string) string {
	return events(`{"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[` + strings.Join(items, ",") +
		`],"usage":{"input_tokens":100,"input_tokens_details":{"cached_tokens":64},"output_tokens":20,"output_tokens_details":{"reasoning_tokens":0},"total_tokens":120}}}`)
}

func summaryItem(summary string) string {
	args, _ := json.Marshal(map[string]string{"summary": summary})
	item, _ := json.Marshal(map[string]string{"type": "function_call", "id": "fc_s", "call_id": "call_s", "name": "record_summary", "arguments": string(args)})
	return string(item)
}

type reply struct {
	status int // 0 = 200 with an event stream
	body   string
}

type responsesServer struct {
	*httptest.Server
	bodies []map[string]any
	auth   string
}

// newResponsesServer gives the replies in order.
func newResponsesServer(t *testing.T, replies ...reply) *responsesServer {
	t.Helper()
	s := &responsesServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		s.bodies = append(s.bodies, body)
		s.auth = r.Header.Get("Authorization")
		if r.URL.Path != "/v1/responses" || len(s.bodies) > len(replies) {
			t.Errorf("unexpected request %d to %s", len(s.bodies), r.URL.Path)
			w.WriteHeader(http.StatusTeapot)
			return
		}
		rep := replies[len(s.bodies)-1]
		w.Header().Set("X-Request-Id", "req_1")
		if rep.status != 0 {
			w.WriteHeader(rep.status)
		} else {
			w.Header().Set("Content-Type", "text/event-stream")
		}
		_, _ = io.WriteString(w, rep.body)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *responsesServer) client(t *testing.T, change func(*llm.ResponsesOptions)) *llm.ResponsesClient {
	t.Helper()
	o := llm.ResponsesOptions{BaseURL: s.URL + "/v1/", APIKey: "token", Retry: llm.RetryPolicy{
		MaxRetries: 2, Sleep: func(context.Context, time.Duration) error { return nil },
	}}
	if change != nil {
		change(&o)
	}
	c, err := llm.NewResponsesClient(o)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func (s *responsesServer) input(n int) []any {
	input, _ := s.bodies[n]["input"].([]any)
	return input
}

func decode(t *testing.T, raw string) any {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func responsesConfig() config.Config {
	return config.Config{
		Harness: config.HarnessResponsesLoop, ContextWindow: 100000, CompactThreshold: 0.75, MaxTurns: 10,
		ReasoningBudgetTokens: 4096, ReasoningEffort: "high", CompactReasoningEffort: "low", CompactMaxBytes: 4096,
	}
}

func echoBash(_ context.Context, cmd string) string { return "exit_code: 0\n" + cmd }

func TestResponsesMultiStepTask(t *testing.T) {
	srv := newResponsesServer(t,
		reply{body: completed(reasoningItem, commentary, callA, callB)},
		reply{body: completed(finalAnswer)},
	)
	r := loop.NewRunner(srv.client(t, nil), "m", "sys", responsesConfig(), nil, echoBash)
	var seen []llm.ChatResponse
	r.SetResponseFunc(func(resp llm.ChatResponse) { seen = append(seen, resp) })
	out, err := r.HandleBurst(context.Background(), "go")
	if err != nil || out != "done" {
		t.Fatalf("out=%q err=%v", out, err)
	}

	first := srv.bodies[0]
	for k, want := range map[string]any{"model": "m", "store": false, "stream": true, "tool_choice": "auto", "reasoning": map[string]any{"effort": "high"}} {
		if !reflect.DeepEqual(first[k], want) {
			t.Errorf("%s = %v, want %v", k, first[k], want)
		}
	}
	if len(first) != 7 { // and input, tools
		t.Errorf("unexpected fields in %v", first)
	}
	tool := first["tools"].([]any)[0].(map[string]any)
	if tool["type"] != "function" || tool["name"] != "bash" || tool["strict"] != false || tool["parameters"] == nil {
		t.Errorf("tool = %v", tool)
	}
	if srv.auth != "Bearer token" {
		t.Errorf("Authorization = %q", srv.auth)
	}
	want := []any{
		decode(t, `{"type":"message","role":"developer","content":"sys"}`),
		decode(t, `{"type":"message","role":"user","content":"go"}`),
		decode(t, reasoningItem), decode(t, commentary), decode(t, callA), decode(t, callB),
		decode(t, `{"type":"function_call_output","call_id":"call_a","output":"exit_code: 0\necho a"}`),
		decode(t, `{"type":"function_call_output","call_id":"call_b","output":"exit_code: 0\necho b"}`),
	}
	if got := srv.input(1); !reflect.DeepEqual(got, want) {
		t.Errorf("second input:\n got %v\nwant %v", got, want)
	}

	if len(seen) != 2 || seen[0].ID != "resp_1" {
		t.Fatalf("responses = %+v", seen)
	}
	u := r.LastTurnUsage()
	if u.PromptTokens != 200 || u.CompletionTokens != 40 || *u.CachedTokens != 128 || *u.ReasoningTokens != 0 {
		t.Errorf("usage = %+v", u)
	}
}

// Some endpoints leave the output out of the last event.
func TestResponsesAssemblesStreamedItems(t *testing.T) {
	srv := newResponsesServer(t, reply{body: ": comment\n\n" + events(
		`{"type":"response.created","response":{"id":"resp_1","status":"in_progress","output":[]}}`,
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"reasoning","id":"rs_1","summary":[]}}`,
		`{"type":"response.output_item.added","output_index":1,"item":{"type":"function_call","id":"fc_1","call_id":"call_a","name":"bash","arguments":""}}`,
		`{"type":"response.output_item.added","output_index":2,"item":{"type":"function_call","id":"fc_2","call_id":"call_b","name":"bash","arguments":""}}`,
		`{"type":"response.function_call_arguments.delta","output_index":2,"delta":"{\"command\":"}`,
		`{"type":"response.function_call_arguments.delta","output_index":1,"delta":"{\"command\""}`,
		`{"type":"response.function_call_arguments.delta","output_index":2,"delta":"\"echo b\"}"}`,
		`{"type":"response.function_call_arguments.delta","output_index":1,"delta":":\"echo a\"}"}`,
		`{"type":"response.output_item.done","output_index":2,"item":{"type":"function_call","id":"fc_2","call_id":"call_b","name":"bash","arguments":""}}`,
		`{"type":"response.output_item.done","output_index":1,"item":`+callA+`}`,
		`{"type":"response.output_item.done","output_index":0,"item":`+reasoningItem+`}`,
		`{"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[]}}`,
	)}, reply{body: completed(finalAnswer)})
	c := srv.client(t, nil)
	resp, err := c.Complete(context.Background(), llm.ChatRequest{Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, tc := range resp.Message.ToolCalls {
		got = append(got, tc.ID+" "+tc.Function.Arguments)
	}
	if want := []string{`call_a {"command":"echo a"}`, `call_b {"command":"echo b"}`}; !reflect.DeepEqual(got, want) {
		t.Fatalf("calls = %q", got)
	}
	if resp.Usage.Reported {
		t.Fatal("usage was not reported")
	}
	if _, err := c.Complete(context.Background(), llm.ChatRequest{Model: "m", Messages: []llm.Message{resp.Message}}); err != nil {
		t.Fatal(err)
	}
	input := srv.input(1)
	if len(input) != 3 || !reflect.DeepEqual(input[0], decode(t, reasoningItem)) || input[2].(map[string]any)["arguments"] != `{"command":"echo b"}` {
		t.Fatalf("replayed %v", input)
	}
}

func TestResponsesPlanUsage(t *testing.T) {
	srv := newResponsesServer(t, reply{body: completed(finalAnswer)})
	temp := 0.5
	c := srv.client(t, func(o *llm.ResponsesOptions) {
		o.PlanUsage, o.Temperature, o.TopP = true, &temp, &temp
		o.ExtraBody = map[string]json.RawMessage{"user": json.RawMessage(`"u"`), "truncation": json.RawMessage(`"auto"`), "max_tokens": json.RawMessage(`5`)}
	})
	_, err := c.Complete(context.Background(), llm.ChatRequest{
		Model: "m", MaxOutputTokens: 1000, ReasoningEffort: "low", ToolChoice: "auto",
		Messages: []llm.Message{{Role: "system", Content: "sys"}, {Role: "user", Content: "hi"}},
		Tools:    []llm.Tool{{Type: "function", Function: llm.ToolFunction{Name: "bash", Parameters: map[string]any{"type": "object"}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := decode(t, `{"model":"m","store":false,"stream":true,"tool_choice":"auto","reasoning":{"effort":"low"},"input":[
		{"type":"additional_tools","role":"developer","tools":[{"type":"function","name":"bash","parameters":{"type":"object"},"strict":false}]},
		{"type":"message","role":"developer","content":"sys"},{"type":"message","role":"user","content":"hi"}]}`)
	if got := any(srv.bodies[0]); !reflect.DeepEqual(got, want) {
		t.Fatalf("body = %v", got)
	}
}

// captureLog collects the standard logger's output for the test.
func captureLog(t *testing.T) *strings.Builder {
	t.Helper()
	var buf strings.Builder
	prev, flags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() { log.SetOutput(prev); log.SetFlags(flags) })
	return &buf
}

const metadataEvent = `{"type":"response.metadata","sequence_number":3,"metadata":{"plan_type":"SENTINEL_PLAN"},` +
	`"rate_limits":{"primary":{"used_percent":"SENTINEL_PCT"},"window_minutes":"SENTINEL_WIN"},"account_id":"SENTINEL_ID",` +
	`"cli\u0001note, x":"SENTINEL_CTRL","usage_window":"SENTINEL_SCALAR"}`

func TestResponsesMetadataKeysLoggedOnce(t *testing.T) {
	logs := captureLog(t)
	other := strings.Replace(metadataEvent, `"account_id"`, `"other_key"`, 1)
	srv := newResponsesServer(t,
		reply{body: events(metadataEvent, metadataEvent) + completed(finalAnswer)},
		reply{body: events(other) + completed(finalAnswer)})
	c := srv.client(t, func(o *llm.ResponsesOptions) { o.PlanUsage = true })
	for range 2 {
		if _, err := c.Complete(context.Background(), llm.ChatRequest{Model: "m"}); err != nil {
			t.Fatal(err)
		}
	}
	got := logs.String()
	want := "adjutant-native: response.metadata keys: account_id,cli?note__x,metadata,metadata.plan_type," +
		"rate_limits,rate_limits.primary,rate_limits.window_minutes,sequence_number,type,usage_window\n"
	if got != want {
		t.Fatalf("logs = %q, want %q", got, want)
	}
	if strings.Contains(got, "SENTINEL") || strings.Contains(got, "other_key") {
		t.Fatalf("logged values or a second event: %q", got)
	}
}

func TestResponsesMetadataKeysNotLoggedWithoutPlan(t *testing.T) {
	logs := captureLog(t)
	srv := newResponsesServer(t, reply{body: events(metadataEvent) + completed(finalAnswer)})
	if _, err := srv.client(t, nil).Complete(context.Background(), llm.ChatRequest{Model: "m"}); err != nil {
		t.Fatal(err)
	}
	if got := logs.String(); got != "" {
		t.Fatalf("logs = %q", got)
	}
}

func TestResponsesMetadataKeysBounded(t *testing.T) {
	logs := captureLog(t)
	ev := map[string]any{"type": "response.metadata", strings.Repeat("k", 200): 1}
	for i := range 100 {
		ev[fmt.Sprintf("key_%03d", i)] = "SENTINEL"
	}
	raw, _ := json.Marshal(ev)
	srv := newResponsesServer(t, reply{body: events(string(raw)) + completed(finalAnswer)})
	c := srv.client(t, func(o *llm.ResponsesOptions) { o.PlanUsage = true })
	if _, err := c.Complete(context.Background(), llm.ChatRequest{Model: "m"}); err != nil {
		t.Fatal(err)
	}
	line, ok := strings.CutPrefix(strings.TrimSuffix(logs.String(), "\n"), "adjutant-native: response.metadata keys: ")
	if !ok {
		t.Fatalf("logs = %q", logs.String())
	}
	keys := strings.Split(line, ",")
	if len(keys) != 65 || keys[64] != "..." || strings.Contains(line, "SENTINEL") {
		t.Fatalf("keys = %d %q", len(keys), line)
	}
	for _, k := range keys {
		if len(k) > 64 {
			t.Fatalf("key %q is too long", k)
		}
	}
}

func TestResponsesMalformedMetadataCompletes(t *testing.T) {
	for name, ev := range map[string]string{
		"no metadata":   `{"type":"response.metadata"}`,
		"null metadata": `{"type":"response.metadata","metadata":null}`,
		"scalar":        `{"type":"response.metadata","metadata":"x","rate_limits":7}`,
		"array":         `{"type":"response.metadata","metadata":[1,2],"rate_limits":[]}`,
	} {
		t.Run(name, func(t *testing.T) {
			captureLog(t)
			srv := newResponsesServer(t, reply{body: events(ev) + completed(finalAnswer)})
			c := srv.client(t, func(o *llm.ResponsesOptions) { o.PlanUsage = true })
			resp, err := c.Complete(context.Background(), llm.ChatRequest{Model: "m"})
			if err != nil || resp.Message.Content != "done" {
				t.Fatalf("resp = %+v, err = %v", resp.Message, err)
			}
		})
	}
}

func TestResponsesExtraBody(t *testing.T) {
	for _, tc := range []struct{ extra, effort, want string }{
		{`{"store":true,"input":"x","previous_response_id":"y","service_tier":"flex"}`, "", `{"service_tier":"flex"}`},
		{`{"reasoning_effort":"low","reasoning_budget_tokens":5,"max_completion_tokens":7}`, "high", `{"reasoning":{"effort":"low"},"max_output_tokens":7}`},
		{`{"reasoning":{"summary":"auto"}}`, "high", `{"reasoning":{"effort":"high","summary":"auto"}}`},
		{`{"reasoning":{"effort":"low"}}`, "high", `{"reasoning":{"effort":"low"}}`},
	} {
		srv := newResponsesServer(t, reply{body: completed(finalAnswer)})
		c := srv.client(t, func(o *llm.ResponsesOptions) {
			if err := json.Unmarshal([]byte(tc.extra), &o.ExtraBody); err != nil {
				t.Fatal(err)
			}
		})
		if _, err := c.Complete(context.Background(), llm.ChatRequest{Model: "m", ReasoningBudgetTokens: 99, ReasoningEffort: tc.effort}); err != nil {
			t.Fatal(err)
		}
		got := srv.bodies[0]
		if got["store"] != false || len(got["input"].([]any)) != 0 {
			t.Errorf("%s: body %v", tc.extra, got)
		}
		for _, k := range []string{"model", "store", "stream", "input"} {
			delete(got, k)
		}
		if !reflect.DeepEqual(any(got), decode(t, tc.want)) {
			t.Errorf("%s: got %v, want %s", tc.extra, got, tc.want)
		}
	}
}

func TestResponsesErrors(t *testing.T) {
	failed := func(code string) reply {
		return reply{body: events(fmt.Sprintf(`{"type":"response.failed","response":{"id":"r","status":"failed","error":{"code":%q,"message":"no"}}}`, code))}
	}
	ok := reply{body: completed(finalAnswer)}
	incomplete := func(reason string) reply {
		return reply{body: events(`{"type":"response.incomplete","response":{"id":"r","status":"incomplete","incomplete_details":{"reason":"` + reason + `"},"output":[],"usage":{"input_tokens":9,"output_tokens":3,"total_tokens":12}}}`)}
	}
	for _, tc := range []struct {
		name     string
		limit    int
		replies  []reply
		want     error // nil with fails = any other error
		fails    bool
		contains string
	}{
		{"rate limit, then success", 0, []reply{{429, `{"error":{"message":"slow"}}`}, failed("rate_limit_exceeded"), ok}, nil, false, ""},
		{"overload event", 0, []reply{{body: events(`{"type":"error","code":"server_is_overloaded","message":"busy","param":null}`)}, ok}, nil, false, ""},
		{"nested error event", 0, []reply{{body: events(`{"type":"error","error":{"code":"slow_down","message":"busy"}}`)}, ok}, nil, false, ""},
		{"plan usage unavailable", 0, []reply{failed("subscription_sharing_usage_unavailable"), ok}, nil, false, ""},
		{"rate limit exhausted", 0, []reply{{429, ""}, {429, ""}, {429, ""}}, llm.ErrRateLimited, true, "request id req_1"},
		{"plan limit", 0, []reply{{429, `{"error":{"code":"subscription_sharing_usage_limit_exceeded","message":"no"}}`}}, llm.ErrRateLimited, true, "responses HTTP 429"},
		{"plan limit in stream", 0, []reply{failed("subscription_sharing_usage_limit_exceeded")}, llm.ErrRateLimited, true, ""},
		{"refused credential", 0, []reply{{401, `{"detail":"no"}`}}, llm.ErrUnauthorized, true, "detail"},
		{"invalid plan user", 0, []reply{failed("subscription_sharing_invalid_user")}, llm.ErrUnauthorized, true, ""},
		{"overflow", 0, []reply{{400, `{"error":{"code":"context_length_exceeded","message":"too long"}}`}}, llm.ErrContextOverflow, true, ""},
		{"overflow in llama.cpp", 0, []reply{{400, `{"error":{"code":400,"type":"exceed_context_size_error","message":"request (28150 tokens) exceeds the available context size (16384 tokens), try increasing it"}}`}}, llm.ErrContextOverflow, true, ""},
		{"overflow in stream", 0, []reply{failed("context_length_exceeded")}, llm.ErrContextOverflow, true, ""},
		{"window full", 0, []reply{incomplete("max_output_tokens")}, llm.ErrContextOverflow, true, ""},
		{"own limit reached", 50, []reply{incomplete("max_output_tokens")}, nil, true, "incomplete (max_output_tokens)"},
		{"content filter", 0, []reply{incomplete("content_filter")}, nil, true, "incomplete (content_filter)"},
		{"cut stream", 0, []reply{{body: events(`{"type":"response.output_item.done","output_index":0,"item":` + finalAnswer + `}`)}}, nil, true, "before response.completed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newResponsesServer(t, tc.replies...)
			resp, err := srv.client(t, nil).Complete(context.Background(), llm.ChatRequest{Model: "m", MaxOutputTokens: tc.limit})
			if len(srv.bodies) != len(tc.replies) {
				t.Errorf("%d requests, want %d", len(srv.bodies), len(tc.replies))
			}
			if !tc.fails {
				if err != nil || resp.Message.Content != "done" {
					t.Fatalf("content=%q err=%v", resp.Message.Content, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.contains) {
				t.Fatalf("err = %v", err)
			}
			for _, sentinel := range []error{llm.ErrRateLimited, llm.ErrUnauthorized, llm.ErrContextOverflow} {
				if errors.Is(err, sentinel) != (sentinel == tc.want) {
					t.Errorf("err = %v, want %v", err, tc.want)
				}
			}
			if strings.Contains(tc.replies[0].body, "response.incomplete") && (!resp.Usage.Reported || resp.Usage.PromptTokens != 9) {
				t.Errorf("usage of the failed response = %+v", resp.Usage)
			}
		})
	}
}

func TestResponsesCancel(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.(http.Flusher).Flush()
		<-release
	}))
	defer srv.Close()
	defer close(release)
	c, err := llm.NewResponsesClient(llm.ResponsesOptions{BaseURL: srv.URL, Retry: llm.DefaultRetryPolicy()})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := c.Complete(ctx, llm.ChatRequest{Model: "m"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
}

func outputs(input []any) []string {
	var out []string
	for _, item := range input {
		if m := item.(map[string]any); m["type"] == "function_call_output" {
			out = append(out, m["output"].(string))
		}
	}
	return out
}

// Compaction repeats what the model has seen without a change, so that its
// reasoning items and prompt cache stay valid.
func TestResponsesCompactionKeepsPrefix(t *testing.T) {
	srv := newResponsesServer(t,
		reply{body: completed(reasoningItem, callA)},
		reply{body: completed(finalAnswer)},
		reply{body: completed(summaryItem(strings.Repeat("long ", 1000)))},
		reply{body: completed(summaryItem("short"))},
		reply{body: completed(finalAnswer)},
	)
	r := loop.NewRunner(srv.client(t, nil), "m", "sys", responsesConfig(), nil, echoBash)
	if _, err := r.HandleBurst(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	if err := r.Compact(context.Background()); err != nil {
		t.Fatal(err)
	}
	seen, compact, shorter := srv.input(1), srv.input(2), srv.input(3)
	if !reflect.DeepEqual(compact[:len(seen)], seen) || len(compact) != len(seen)+2 {
		t.Errorf("compaction input %v does not extend %v", compact, seen)
	}
	if !reflect.DeepEqual(shorter[:len(compact)], compact) || len(shorter) != len(compact)+3 {
		t.Errorf("retry input %v does not extend %v", shorter, compact)
	}
	if !reflect.DeepEqual(srv.bodies[2]["reasoning"], map[string]any{"effort": "low"}) || srv.bodies[2]["max_output_tokens"] != nil {
		t.Errorf("compaction request %v", srv.bodies[2])
	}
	if _, err := r.HandleBurst(context.Background(), "next"); err != nil {
		t.Fatal(err)
	}
	if got := srv.input(4); len(got) != 3 || !strings.Contains(got[1].(map[string]any)["content"].(string), "short") {
		t.Errorf("input after compaction %v", got)
	}
}

// A history that does not fit the window is shortened for the summary.
func TestResponsesOverflowRecovery(t *testing.T) {
	tooLong := reply{400, `{"error":{"code":"context_length_exceeded","message":"too long"}}`}
	for name, replies := range map[string][]reply{
		"turn":       {{body: completed(reasoningItem, callA)}, {body: completed(reasoningItem, callB)}, tooLong, {body: completed(summaryItem("s"))}, {body: completed(finalAnswer)}},
		"compaction": {{body: completed(reasoningItem, callA)}, {body: completed(finalAnswer)}, tooLong, {body: completed(summaryItem("s"))}},
	} {
		t.Run(name, func(t *testing.T) {
			srv := newResponsesServer(t, replies...)
			r := loop.NewRunner(srv.client(t, nil), "m", "sys", responsesConfig(), nil, echoBash)
			out, err := r.HandleBurst(context.Background(), "go")
			if err != nil || out != "done" {
				t.Fatalf("out=%q err=%v", out, err)
			}
			if name == "compaction" {
				if err := r.Compact(context.Background()); err != nil {
					t.Fatal(err)
				}
				if got := outputs(srv.input(2)); got[0] != "exit_code: 0\necho a" {
					t.Errorf("first compaction sent %q", got)
				}
			}
			if len(srv.bodies) != len(replies) {
				t.Fatalf("%d requests, want %d", len(srv.bodies), len(replies))
			}
			if got := outputs(srv.input(3)); got[0] != "result shown after the summary" {
				t.Errorf("shortened compaction sent %q", got)
			}
		})
	}
}

func TestChatUsageDetails(t *testing.T) {
	for body, want := range map[string]string{
		`{"prompt_tokens":10,"completion_tokens":0,"total_tokens":10}`: "10 0 - - true",
		`{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15,"prompt_tokens_details":{"cached_tokens":0},"completion_tokens_details":{"reasoning_tokens":3,"audio_tokens":0}}`: "10 5 0 3 true",
		`{"prompt_tokens":10,"completion_tokens":5,"prompt_tokens_details":null,"completion_tokens_details":{}}`:                                                                       "10 5 - - true",
		`{}`: "0 0 - - false",
	} {
		c, _ := newRecorded(t, otherURL, `{"id":"chat_1","usage":`+body+`,"choices":[{"message":{"content":"hi"}}]}`)
		resp, err := c.Complete(context.Background(), llm.ChatRequest{Model: "m"})
		if err != nil || resp.ID != "chat_1" {
			t.Fatalf("id=%q err=%v", resp.ID, err)
		}
		count := func(p *int) string {
			if p == nil {
				return "-"
			}
			return fmt.Sprint(*p)
		}
		u := resp.Usage
		if got := fmt.Sprint(u.PromptTokens, u.CompletionTokens, " ", count(u.CachedTokens), " ", count(u.ReasoningTokens), " ", u.Reported); got != want {
			t.Errorf("%s: got %q, want %q", body, got, want)
		}
	}
}

func TestPlanLimitResponse(t *testing.T) {
	const code = "subscription_sharing_usage_limit_exceeded"
	const date = "Sun, 06 Nov 1994 08:49:37 GMT"
	for _, tc := range []struct {
		name, header, want string
		stream, plan       bool
	}{
		{"delay", "60", "60", false, true},
		{"zero", "0", "0", false, true},
		{"date", date, date, false, true},
		{"invalid", "sensitive", "", false, true},
		{"failed stream", "", "", true, true},
		{"ordinary API", "60", "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.stream {
					w.Header().Set("Content-Type", "text/event-stream")
					io.WriteString(w, events(`{"type":"response.failed","response":{"status":"failed","error":{"code":"`+code+`"},"usage":{"input_tokens":4,"output_tokens":1}}}`))
					return
				}
				w.Header().Set("Retry-After", tc.header)
				w.WriteHeader(http.StatusTooManyRequests)
				io.WriteString(w, `{"error":{"code":"`+code+`","message":"private"}}`)
			}))
			defer srv.Close()
			client := (&responsesServer{Server: srv}).client(t, func(o *llm.ResponsesOptions) { o.PlanUsage = tc.plan })
			runner := loop.NewRunner(client, "m", "sys", responsesConfig(), nil, echoBash)
			var seen []llm.ChatResponse
			runner.SetResponseFunc(func(resp llm.ChatResponse) { seen = append(seen, resp) })
			_, err := runner.HandleBurst(context.Background(), "go")
			if !errors.Is(err, llm.ErrRateLimited) {
				t.Fatalf("error = %v", err)
			}
			if !tc.plan {
				if len(seen) != 0 {
					t.Fatal("recorded a non-plan error")
				}
				return
			}
			want := &llm.PlanLimit{ErrorCode: code, RetryAfter: tc.want}
			if len(seen) != 1 || !reflect.DeepEqual(seen[0].PlanLimit, want) || seen[0].Usage.Reported != tc.stream {
				t.Fatalf("responses = %+v, want limit %+v", seen, want)
			}
		})
	}
}

func TestPlanLimitResets(t *testing.T) {
	const code = "subscription_sharing_usage_limit_exceeded"
	now := time.Now()
	at := now.Add(2 * time.Hour).Unix()
	atText := time.Unix(at, 0).UTC().Format(time.RFC3339)
	past31 := now.Add(32 * 24 * time.Hour).Unix()
	i := func(n int64) *int64 { return &n }
	for _, tc := range []struct {
		name   string
		fields string // added to the error object
		stream string // "" = HTTP 429, else "failed" or "error"
		in     *int64
		at     string // "computed" = the answer time plus in
	}{
		{"both", fmt.Sprintf(`,"resets_in_seconds":3600,"resets_at":%d`, at), "", i(3600), atText},
		{"only seconds", `,"resets_in_seconds":3600`, "", i(3600), "computed"},
		{"only resets_at", fmt.Sprintf(`,"resets_at":%d`, at), "", nil, atText},
		{"absent", ``, "", nil, ""},
		{"zero seconds", `,"resets_in_seconds":0`, "", i(0), "computed"},
		{"31 days", `,"resets_in_seconds":2678400`, "", i(2678400), "computed"},
		{"string values", fmt.Sprintf(`,"resets_in_seconds":"3600","resets_at":"%d"`, at), "", nil, ""},
		{"fractions", fmt.Sprintf(`,"resets_in_seconds":1.5,"resets_at":%d.5`, at), "", nil, ""},
		{"negative", `,"resets_in_seconds":-1,"resets_at":-1`, "", nil, ""},
		{"null", `,"resets_in_seconds":null,"resets_at":null`, "", nil, ""},
		{"above 31 days", fmt.Sprintf(`,"resets_in_seconds":2678401,"resets_at":%d`, past31), "", nil, ""},
		{"invalid resets_at falls back to seconds", fmt.Sprintf(`,"resets_in_seconds":60,"resets_at":%d`, past31), "", i(60), "computed"},
		{"failed stream", fmt.Sprintf(`,"resets_in_seconds":3600,"resets_at":%d`, at), "failed", i(3600), atText},
		{"failed stream, only seconds", `,"resets_in_seconds":3600`, "failed", i(3600), "computed"},
		{"error event", fmt.Sprintf(`,"resets_at":%d`, at), "error", nil, atText},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obj := `{"code":"` + code + `","message":"private"` + tc.fields + `}`
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch tc.stream {
				case "failed":
					w.Header().Set("Content-Type", "text/event-stream")
					io.WriteString(w, events(`{"type":"response.failed","response":{"status":"failed","error":`+obj+`}}`))
				case "error":
					w.Header().Set("Content-Type", "text/event-stream")
					io.WriteString(w, events(`{"type":"error","code":"`+code+`","message":"private"`+tc.fields+`}`))
				default:
					w.WriteHeader(http.StatusTooManyRequests)
					io.WriteString(w, `{"error":`+obj+`}`)
				}
			}))
			defer srv.Close()
			client := (&responsesServer{Server: srv}).client(t, func(o *llm.ResponsesOptions) { o.PlanUsage = true })
			runner := loop.NewRunner(client, "m", "sys", responsesConfig(), nil, echoBash)
			var seen []llm.ChatResponse
			runner.SetResponseFunc(func(resp llm.ChatResponse) { seen = append(seen, resp) })
			before := time.Now()
			if _, err := runner.HandleBurst(context.Background(), "go"); !errors.Is(err, llm.ErrRateLimited) {
				t.Fatalf("error = %v", err)
			}
			after := time.Now()
			if len(seen) != 1 || seen[0].PlanLimit == nil {
				t.Fatalf("responses = %+v", seen)
			}
			got := seen[0].PlanLimit
			if !reflect.DeepEqual(got.ResetsInSeconds, tc.in) {
				t.Errorf("resets_in_seconds = %v, want %v", got.ResetsInSeconds, tc.in)
			}
			if tc.at != "computed" {
				if got.ResetsAt != tc.at {
					t.Errorf("resets_at = %q, want %q", got.ResetsAt, tc.at)
				}
			} else {
				ts, err := time.Parse(time.RFC3339, got.ResetsAt)
				d := time.Duration(*tc.in) * time.Second
				if err != nil || !strings.HasSuffix(got.ResetsAt, "Z") ||
					ts.Before(before.Add(d).Truncate(time.Second)) || ts.After(after.Add(d)) {
					t.Errorf("resets_at = %q, want about %s", got.ResetsAt, before.Add(d).UTC().Format(time.RFC3339))
				}
			}
			line, _ := json.Marshal(got)
			if strings.Contains(string(line), "private") {
				t.Errorf("provider message recorded: %s", line)
			}
		})
	}
}
