// SPDX-License-Identifier: Apache-2.0

package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/config"
)

func fixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "gemini", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

type recordedSleeps struct {
	mu sync.Mutex
	d  []time.Duration
}

func (r *recordedSleeps) sleep(_ context.Context, d time.Duration) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.d = append(r.d, d)
	return nil
}

func newGoogleClient(t *testing.T, url string, sleeps *recordedSleeps) *Client {
	t.Helper()
	c, err := NewClient(url, "gemini-test-key", config.TLSConfig{})
	if err != nil {
		t.Fatal(err)
	}
	c.SetProvider(ProviderGoogle)
	p := DefaultRetryPolicy()
	p.Jitter = func(time.Duration) time.Duration { return 0 }
	if sleeps != nil {
		p.Sleep = sleeps.sleep
	}
	c.SetRetryPolicy(p)
	return c
}

func testTools() []Tool {
	return []Tool{{
		Type: "function",
		Function: ToolFunction{
			Name:        "bash",
			Description: "run bash",
			Parameters: map[string]any{
				"$schema":              "http://json-schema.org/draft-07/schema#",
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"command": map[string]any{"type": "string", "format": "uri"},
					"default": map[string]any{"type": []any{"string", "null"}, "default": "x"},
				},
				"required": []string{"command"},
			},
		},
	}}
}

func TestGoogleStreamWholeToolCallsSignaturesUsageAndRequestShape(t *testing.T) {
	var body map[string]any
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, fixture(t, "stream_tool_calls.sse"))
	}))
	defer srv.Close()

	c := newGoogleClient(t, srv.URL, nil)
	resp, err := c.Complete(context.Background(), ChatRequest{
		Model:                 "gemini-2.5-flash",
		Messages:              []Message{{Role: "user", Content: "look around"}},
		Tools:                 testTools(),
		ReasoningBudgetTokens: 4096,
	})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}

	// Request shape.
	if auth != "Bearer gemini-test-key" {
		t.Fatalf("unexpected auth header %q", auth)
	}
	if _, ok := body["reasoning_budget_tokens"]; ok {
		t.Fatalf("reasoning_budget_tokens must not be sent to google: %v", body)
	}
	if body["reasoning_effort"] != "medium" {
		t.Fatalf("expected reasoning_effort=medium, got %v", body["reasoning_effort"])
	}
	if so, _ := body["stream_options"].(map[string]any); so["include_usage"] != true {
		t.Fatalf("expected stream_options.include_usage, got %v", body["stream_options"])
	}
	params := body["tools"].([]any)[0].(map[string]any)["function"].(map[string]any)["parameters"].(map[string]any)
	if _, ok := params["$schema"]; ok {
		t.Fatalf("$schema not stripped: %v", params)
	}
	if _, ok := params["additionalProperties"]; ok {
		t.Fatalf("additionalProperties not stripped: %v", params)
	}
	props := params["properties"].(map[string]any)
	if _, ok := props["command"].(map[string]any)["format"]; ok {
		t.Fatalf("unsupported string format not stripped: %v", props["command"])
	}
	def, ok := props["default"].(map[string]any)
	if !ok {
		t.Fatalf("property named 'default' must survive sanitizing: %v", props)
	}
	if def["type"] != "string" || def["nullable"] != true {
		t.Fatalf("type array not converted to nullable: %v", def)
	}

	// Response reassembly.
	calls := resp.Message.ToolCalls
	if len(calls) != 3 {
		t.Fatalf("expected 3 whole tool calls, got %d: %+v", len(calls), calls)
	}
	wantArgs := []string{`{"command":"ls -la"}`, `{"command":"pwd"}`, `{"command":"git status"}`}
	seen := map[string]bool{}
	for i, tc := range calls {
		if tc.Function.Name != "bash" || tc.Function.Arguments != wantArgs[i] {
			t.Fatalf("call %d mangled: %+v", i, tc)
		}
		if tc.ID == "" || seen[tc.ID] {
			t.Fatalf("call %d id missing or duplicate: %q", i, tc.ID)
		}
		seen[tc.ID] = true
	}
	if calls[0].ID != "function-call-1" {
		t.Fatalf("provider id must be kept, got %q", calls[0].ID)
	}
	if string(calls[0].ExtraContent) != `{"google":{"thought_signature":"CiQBVKhc7sigA1"}}` {
		t.Fatalf("thought signature not preserved: %s", calls[0].ExtraContent)
	}
	if len(calls[1].ExtraContent) != 0 {
		t.Fatalf("unexpected extra_content on call 1: %s", calls[1].ExtraContent)
	}
	if resp.Usage.PromptTokens != 1200 || resp.Usage.CompletionTokens != 42 || resp.Usage.TotalTokens != 1242 {
		t.Fatalf("usage not captured: %+v", resp.Usage)
	}
	if resp.FinishReason != "tool_calls" {
		t.Fatalf("finish reason %q", resp.FinishReason)
	}

	// History round trip: the signature is sent back byte-for-byte.
	out, err := json.Marshal(resp.Message)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), `"extra_content":{"google":{"thought_signature":"CiQBVKhc7sigA1"}}`) {
		t.Fatalf("signature lost on re-marshal: %s", out)
	}
	if strings.Contains(string(out), `"index"`) {
		t.Fatalf("stream index must not leak into history: %s", out)
	}
}

func TestGoogleStreamTextMessageSignature(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, fixture(t, "stream_text_signature.sse"))
	}))
	defer srv.Close()
	resp, err := newGoogleClient(t, srv.URL, nil).Complete(context.Background(), ChatRequest{Model: "gemini-3-pro-preview"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Message.Content != "All done." {
		t.Fatalf("content %q", resp.Message.Content)
	}
	if string(resp.Message.ExtraContent) != `{"google":{"thought_signature":"EjQKMgEXT"}}` {
		t.Fatalf("message signature not preserved: %s", resp.Message.ExtraContent)
	}
	if resp.Usage.TotalTokens != 1303 {
		t.Fatalf("usage %+v", resp.Usage)
	}
}

func TestGoogleJSONNullContentAndSynthesizedID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, fixture(t, "json_tool_call_null_content.json"))
	}))
	defer srv.Close()
	c := newGoogleClient(t, srv.URL, nil)
	resp, err := c.Complete(context.Background(), ChatRequest{Model: "gemini-2.5-pro"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Message.Content != "" || len(resp.Message.ToolCalls) != 1 {
		t.Fatalf("unexpected message: %+v", resp.Message)
	}
	tc := resp.Message.ToolCalls[0]
	if !strings.HasPrefix(tc.ID, "call_adj_") {
		t.Fatalf("expected synthesized id, got %q", tc.ID)
	}
	if string(tc.ExtraContent) != `{"google":{"thought_signature":"Q2lRQlZL"}}` {
		t.Fatalf("signature lost: %s", tc.ExtraContent)
	}
	// A second response gets a different synthesized id.
	resp2, err := c.Complete(context.Background(), ChatRequest{Model: "gemini-2.5-pro"})
	if err != nil {
		t.Fatal(err)
	}
	if resp2.Message.ToolCalls[0].ID == tc.ID {
		t.Fatalf("synthesized ids must be unique across responses: %q", tc.ID)
	}
	if resp.Usage.TotalTokens != 352 {
		t.Fatalf("usage %+v", resp.Usage)
	}
}

func TestGoogleRetryOnListWrappedResourceExhaustedHonoursRetryInfo(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		switch calls {
		case 1:
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, fixture(t, "error_resource_exhausted.json"))
		case 2:
			w.Header().Set("Retry-After", "3")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, fixture(t, "error_unavailable.json"))
		case 3:
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, fixture(t, "error_unavailable.json"))
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
		}
	}))
	defer srv.Close()

	sleeps := &recordedSleeps{}
	resp, err := newGoogleClient(t, srv.URL, sleeps).Complete(context.Background(), ChatRequest{Model: "m"})
	if err != nil {
		t.Fatalf("expected success after retries: %v", err)
	}
	if resp.Message.Content != "ok" || calls != 4 {
		t.Fatalf("content=%q calls=%d", resp.Message.Content, calls)
	}
	// RetryInfo 7s, Retry-After 3s, then exponential backoff for attempt 2 (8s base → 4s fixed half, zero jitter).
	want := []time.Duration{7 * time.Second, 3 * time.Second, 4 * time.Second}
	if !reflect.DeepEqual(sleeps.d, want) {
		t.Fatalf("sleeps = %v, want %v", sleeps.d, want)
	}
}

func TestGoogleRetryBoundedThenErrRateLimited(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `[{"error":{"code":429,"message":"Resource has been exhausted (e.g. check quota).","status":"RESOURCE_EXHAUSTED"}}]`)
	}))
	defer srv.Close()
	sleeps := &recordedSleeps{}
	attempts := 0
	ctx := WithAttemptObserver(context.Background(), AttemptObserver{BeforeSend: func() { attempts++ }})
	_, err := newGoogleClient(t, srv.URL, sleeps).Complete(ctx, ChatRequest{Model: "m"})
	if attempts != 5 {
		t.Fatalf("observed %d attempts, want 5", attempts)
	}
	if !errors.Is(err, ErrRateLimited) {
		t.Fatalf("expected ErrRateLimited, got %v", err)
	}
	if calls != 5 || len(sleeps.d) != 4 {
		t.Fatalf("expected 1+4 attempts, got calls=%d sleeps=%v", calls, sleeps.d)
	}
	for i := 1; i < len(sleeps.d); i++ {
		if sleeps.d[i] < sleeps.d[i-1] {
			t.Fatalf("backoff not increasing: %v", sleeps.d)
		}
	}
	if !strings.Contains(err.Error(), "RESOURCE_EXHAUSTED") {
		t.Fatalf("error should carry provider status: %v", err)
	}
}

func TestRetryAfterAboveCapFailsFast(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Retry-After", "3600")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"code":429,"message":"daily quota","status":"RESOURCE_EXHAUSTED"}}`)
	}))
	defer srv.Close()
	sleeps := &recordedSleeps{}
	_, err := newGoogleClient(t, srv.URL, sleeps).Complete(context.Background(), ChatRequest{Model: "m"})
	if !errors.Is(err, ErrRateLimited) || calls != 1 || len(sleeps.d) != 0 {
		t.Fatalf("expected immediate ErrRateLimited; err=%v calls=%d sleeps=%v", err, calls, sleeps.d)
	}
	if got := RetryAfter(fmt.Errorf("wrapped: %w", err)); got != time.Hour {
		t.Fatalf("RetryAfter = %s, want what the server asked for", got)
	}
}

func TestRetryStopsOnContextCancel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()
	c := newGoogleClient(t, srv.URL, nil)
	ctx, cancel := context.WithCancel(context.Background())
	p := DefaultRetryPolicy()
	p.Sleep = func(ctx context.Context, d time.Duration) error { cancel(); return ctx.Err() }
	c.SetRetryPolicy(p)
	_, err := c.Complete(ctx, ChatRequest{Model: "m"})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestGoogleErrorClassification(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, fixture(t, "error_invalid_argument.json"))
	}))
	defer srv.Close()

	overflowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, fixture(t, "error_context_overflow.json"))
	}))
	defer overflowSrv.Close()
	_, err := newGoogleClient(t, overflowSrv.URL, nil).Complete(context.Background(), ChatRequest{Model: "m"})
	if !errors.Is(err, ErrContextOverflow) {
		t.Fatalf("expected ErrContextOverflow, got %v", err)
	}

	sleeps := &recordedSleeps{}
	_, err = newGoogleClient(t, srv.URL, sleeps).Complete(context.Background(), ChatRequest{Model: "m"})
	if err == nil || errors.Is(err, ErrContextOverflow) || errors.Is(err, ErrRateLimited) || len(sleeps.d) != 0 {
		t.Fatalf("400 INVALID_ARGUMENT must fail without retry: %v (sleeps %v)", err, sleeps.d)
	}
	if !strings.Contains(err.Error(), "INVALID_ARGUMENT") || !strings.Contains(err.Error(), "thought_signature") {
		t.Fatalf("parsed error message missing: %v", err)
	}
}

func TestSSEErrorChunkRateLimitedIsRetried(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "text/event-stream")
		if calls == 1 {
			_, _ = io.WriteString(w, "data: {\"error\":{\"code\":429,\"message\":\"quota\",\"status\":\"RESOURCE_EXHAUSTED\"}}\n\n")
			return
		}
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()
	resp, err := newGoogleClient(t, srv.URL, &recordedSleeps{}).Complete(context.Background(), ChatRequest{Model: "m"})
	if err != nil || resp.Message.Content != "hi" || calls != 2 {
		t.Fatalf("err=%v content=%q calls=%d", err, resp.Message.Content, calls)
	}
}

func TestOpenAICompatibleKeepsReasoningBudgetAndSchema(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
	}))
	defer srv.Close()
	c, err := NewClient(srv.URL, "", config.TLSConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Complete(context.Background(), ChatRequest{Model: "m", Tools: testTools(), ReasoningBudgetTokens: 4096}); err != nil {
		t.Fatal(err)
	}
	if body["reasoning_budget_tokens"] != float64(4096) {
		t.Fatalf("expected reasoning_budget_tokens kept for openai-compatible: %v", body)
	}
	if _, ok := body["reasoning_effort"]; ok {
		t.Fatalf("reasoning_effort must not be added for openai-compatible: %v", body)
	}
	params := body["tools"].([]any)[0].(map[string]any)["function"].(map[string]any)["parameters"].(map[string]any)
	if _, ok := params["additionalProperties"]; !ok {
		t.Fatalf("schema must be untouched for openai-compatible: %v", params)
	}
}

func TestReasoningEffortForBudget(t *testing.T) {
	cases := map[int]string{0: "", -1: "", 1: "low", 512: "low", 1024: "low", 1025: "medium", 4096: "medium", 8192: "medium", 8193: "high", 32768: "high"}
	for in, want := range cases {
		if got := ReasoningEffortForBudget(in); got != want {
			t.Errorf("ReasoningEffortForBudget(%d) = %q, want %q", in, got, want)
		}
	}
}

func TestSanitizeGoogleSchema(t *testing.T) {
	in := map[string]any{
		"$schema": "x", "$defs": map[string]any{}, "type": "object", "additionalProperties": true,
		"properties": map[string]any{
			"mode":  map[string]any{"const": "fast"},
			"when":  map[string]any{"type": "string", "format": "date-time"},
			"count": map[string]any{"type": "integer", "format": "int32", "exclusiveMinimum": 0},
			"choice": map[string]any{"oneOf": []any{
				map[string]any{"type": "string", "additionalProperties": false},
				map[string]any{"type": "number"},
			}},
			"list": map[string]any{"type": "array", "items": map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{"x": map[string]any{"type": "string", "format": "email"}}}},
		},
	}
	out := SanitizeGoogleSchema(in).(map[string]any)
	b, _ := json.Marshal(out)
	s := string(b)
	for _, bad := range []string{"$schema", "$defs", "additionalProperties", "exclusiveMinimum", "oneOf", `"email"`, "const"} {
		if strings.Contains(s, bad) {
			t.Fatalf("sanitized schema still contains %s: %s", bad, s)
		}
	}
	for _, good := range []string{`"enum":["fast"]`, `"format":"date-time"`, `"format":"int32"`, `"anyOf"`} {
		if !strings.Contains(s, good) {
			t.Fatalf("sanitized schema missing %s: %s", good, s)
		}
	}
	// Input must not be mutated.
	if _, ok := in["$schema"]; !ok {
		t.Fatal("input schema was mutated")
	}
}

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	if d := ParseRetryAfter("5", now); d != 5*time.Second {
		t.Fatalf("seconds: %v", d)
	}
	if d := ParseRetryAfter(now.Add(30*time.Second).Format(http.TimeFormat), now); d != 30*time.Second {
		t.Fatalf("http-date: %v", d)
	}
	if d := ParseRetryAfter("garbage", now); d != 0 {
		t.Fatalf("garbage: %v", d)
	}
}

func TestRetryReportsOnlyDiscardedUsage(t *testing.T) {
	var discarded []int
	ctx := WithAttemptObserver(context.Background(), AttemptObserver{
		DiscardedUsage: func(u Usage) { discarded = append(discarded, u.PromptTokens) },
	})
	p := RetryPolicy{MaxRetries: 1, Sleep: func(context.Context, time.Duration) error { return nil }}
	calls := 0
	final, err := p.run(ctx, func() (ChatResponse, error) {
		calls++
		return ChatResponse{Usage: Usage{Reported: true, PromptTokens: calls}}, &providerError{status: http.StatusTooManyRequests}
	})
	if !errors.Is(err, ErrRateLimited) || final.Usage.PromptTokens != 2 || !reflect.DeepEqual(discarded, []int{1}) {
		t.Fatalf("discarded=%v final=%d err=%v", discarded, final.Usage.PromptTokens, err)
	}
}
