// SPDX-License-Identifier: Apache-2.0

package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/native/internal/llm"
)

// compactionStream is a response that compacted the history: a compaction
// block (content: summary, or null for a failed compaction), then text.
func compactionStream(summary string, iterations string) string {
	content := `"content_block":{"type":"compaction","content":null,"encrypted_content":"","signature":null}`
	delta := `{"type":"content_block_delta","index":0,"delta":{"type":"compaction_delta","content":null,"encrypted_content":"enc-1"}}`
	if summary != "" {
		content = `"content_block":{"type":"compaction","content":"","encrypted_content":"","signature":null}`
		delta = `{"type":"content_block_delta","index":0,"delta":{"type":"compaction_delta","content":"` + summary + `","encrypted_content":"enc-1"}}`
	}
	usage := `{"output_tokens":7}`
	if iterations != "" {
		usage = `{"output_tokens":7,"iterations":` + iterations + `}`
	}
	return sse(
		`{"type":"message_start","message":{"id":"msg_c","type":"message","role":"assistant","model":"claude-test","content":[],"stop_reason":null,"usage":{"input_tokens":30,"output_tokens":1}}}`,
		`{"type":"content_block_start","index":0,`+content+`}`,
		delta,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"continuing"}}`,
		`{"type":"content_block_stop","index":1}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":`+usage+`}`,
		`{"type":"message_stop"}`,
	)
}

const mixedIterations = `[{"type":"compaction","input_tokens":180000,"output_tokens":900,"cache_read_input_tokens":500,"cache_creation_input_tokens":0},{"type":"message","input_tokens":30,"output_tokens":7,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}]`

func compactingRequest(trigger int) llm.ChatRequest {
	return llm.ChatRequest{
		Model:                "claude-test",
		ServerCompactTrigger: trigger,
		Messages: []llm.Message{
			{Role: "system", Content: "sys"},
			{Role: "user", Content: "hello"},
		},
	}
}

func TestServerCompactionRequestAndResponse(t *testing.T) {
	cap := &captured{}
	srv := newServer(t, cap, streamResp(compactionStream("summary of earlier turns", mixedIterations)), streamResp(textStream("next")))
	c, err := NewClient(Options{BaseURL: srv.URL, APIKey: "k", ServerCompaction: true, PromptCache: true})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Complete(context.Background(), compactingRequest(120000))
	if err != nil {
		t.Fatal(err)
	}
	if got := cap.headers[0].Get("anthropic-beta"); !strings.Contains(got, "compact-2026-01-12") {
		t.Fatalf("anthropic-beta = %q", got)
	}
	cm, _ := json.Marshal(cap.bodies[0]["context_management"])
	if want := `{"edits":[{"trigger":{"type":"input_tokens","value":120000},"type":"compact_20260112"}]}`; string(cm) != want {
		t.Fatalf("context_management = %s, want %s", cm, want)
	}
	if cap.bodies[0]["system"] == nil || cap.bodies[0]["stream"] != true {
		t.Fatalf("beta body lost the stable params: %v", cap.bodies[0])
	}
	if !resp.Compacted || resp.Message.Content != "continuing" {
		t.Fatalf("compacted=%v content=%q", resp.Compacted, resp.Message.Content)
	}

	// The compaction block goes back verbatim, through the beta endpoint, also
	// for a request without a trigger (a handoff summary).
	next := llm.ChatRequest{Model: "claude-test", Messages: []llm.Message{
		{Role: "system", Content: "sys"},
		resp.Message,
		{Role: "user", Content: "go on"},
	}}
	if _, err := c.Complete(context.Background(), next); err != nil {
		t.Fatal(err)
	}
	if got := cap.headers[1].Get("anthropic-beta"); !strings.Contains(got, "compact-2026-01-12") {
		t.Fatalf("second request anthropic-beta = %q", got)
	}
	if _, ok := cap.bodies[1]["context_management"]; ok {
		t.Fatal("context_management sent without a trigger")
	}
	msgs, _ := json.Marshal(cap.bodies[1]["messages"])
	for _, want := range []string{`"type":"compaction"`, `"encrypted_content":"enc-1"`, `"content":"summary of earlier turns"`} {
		if !strings.Contains(string(msgs), want) {
			t.Fatalf("messages lack %s: %s", want, msgs)
		}
	}
	if i, j := strings.Index(string(msgs), `"type":"compaction"`), strings.Index(string(msgs), `"text":"continuing"`); i < 0 || j < i {
		t.Fatalf("compaction block not kept ahead of the text: %s", msgs)
	}
}

// Billing counts the compaction iteration once on top of the top-level usage;
// the context size is the last message iteration.
func TestServerCompactionUsageBillingVersusContext(t *testing.T) {
	for name, tc := range map[string]struct {
		iterations                                 string
		prompt, completion, total, context, cached int
		cachedSet                                  bool
		contextOut                                 int
	}{
		"mixed iterations":   {mixedIterations, 30 + 180000 + 500, 7 + 900, 30 + 180000 + 500 + 7 + 900, 30, 500, true, 7},
		"missing iterations": {"", 30, 7, 37, 30, 0, false, 7},
	} {
		t.Run(name, func(t *testing.T) {
			cap := &captured{}
			srv := newServer(t, cap, streamResp(compactionStream("s", tc.iterations)))
			c, _ := NewClient(Options{BaseURL: srv.URL, APIKey: "k", ServerCompaction: true})
			resp, err := c.Complete(context.Background(), compactingRequest(120000))
			if err != nil {
				t.Fatal(err)
			}
			u := resp.Usage
			if u.PromptTokens != tc.prompt || u.CompletionTokens != tc.completion || u.TotalTokens != tc.total {
				t.Fatalf("usage = %+v, want prompt=%d completion=%d total=%d", u, tc.prompt, tc.completion, tc.total)
			}
			if (u.CachedTokens != nil) != tc.cachedSet || (u.CachedTokens != nil && *u.CachedTokens != tc.cached) {
				t.Fatalf("cached = %v, want %d (set=%v)", u.CachedTokens, tc.cached, tc.cachedSet)
			}
			if resp.ContextPromptTokens != tc.context {
				t.Fatalf("ContextPromptTokens = %d, want %d", resp.ContextPromptTokens, tc.context)
			}
			if resp.ContextCompletionTokens != tc.contextOut {
				t.Fatalf("ContextCompletionTokens = %d, want %d", resp.ContextCompletionTokens, tc.contextOut)
			}
		})
	}
}

// A compaction block with a null summary is a failed compaction: no
// compaction is reported and the block is not kept.
func TestServerCompactionNullBlockIsNoOp(t *testing.T) {
	cap := &captured{}
	srv := newServer(t, cap, streamResp(compactionStream("", mixedIterations)), streamResp(textStream("next")))
	c, _ := NewClient(Options{BaseURL: srv.URL, APIKey: "k", ServerCompaction: true})
	resp, err := c.Complete(context.Background(), compactingRequest(120000))
	if err != nil {
		t.Fatal(err)
	}
	if resp.Compacted {
		t.Fatal("a null compaction block reported a compaction")
	}
	if hasCompaction([]llm.Message{resp.Message}) {
		t.Fatal("null compaction block kept in the history")
	}
	next := llm.ChatRequest{Model: "claude-test", Messages: []llm.Message{{Role: "system", Content: "sys"}, {Role: "user", Content: "a"}, resp.Message, {Role: "user", Content: "b"}}}
	if _, err := c.Complete(context.Background(), next); err != nil {
		t.Fatal(err)
	}
	if msgs, _ := json.Marshal(cap.bodies[1]["messages"]); strings.Contains(string(msgs), `"compaction"`) {
		t.Fatalf("null compaction block sent back: %s", msgs)
	}
}

// Native blocks are not serialized: a history restored from JSON (restart,
// handoff state) carries the text only and goes to the stable endpoint.
func TestServerCompactionNativeNotPersisted(t *testing.T) {
	cap := &captured{}
	srv := newServer(t, cap, streamResp(compactionStream("secret summary", mixedIterations)), streamResp(textStream("next")))
	c, _ := NewClient(Options{BaseURL: srv.URL, APIKey: "k"})
	resp, err := c.Complete(context.Background(), compactingRequest(120000))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(resp.Message)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "secret summary") || strings.Contains(string(raw), "enc-1") {
		t.Fatalf("compaction block serialized: %s", raw)
	}
	var restored llm.Message
	if err := json.Unmarshal(raw, &restored); err != nil {
		t.Fatal(err)
	}
	next := llm.ChatRequest{Model: "claude-test", Messages: []llm.Message{{Role: "system", Content: "sys"}, {Role: "user", Content: "a"}, restored, {Role: "user", Content: "b"}}}
	if _, err := c.Complete(context.Background(), next); err != nil {
		t.Fatal(err)
	}
	if got := cap.headers[1].Get("anthropic-beta"); got != "" {
		t.Fatalf("restored history sent with anthropic-beta = %q", got)
	}
}

func TestServerCompactionOffOrSmallTriggerUsesStableEndpoint(t *testing.T) {
	for name, tc := range map[string]struct {
		enabled bool
		trigger int
	}{
		"disabled":      {false, 120000},
		"small trigger": {true, llm.MinServerCompactTrigger - 1},
		"no trigger":    {true, 0},
	} {
		t.Run(name, func(t *testing.T) {
			cap := &captured{}
			srv := newServer(t, cap, streamResp(textStream("ok")))
			c, _ := NewClient(Options{BaseURL: srv.URL, APIKey: "k", ServerCompaction: tc.enabled})
			if _, err := c.Complete(context.Background(), compactingRequest(tc.trigger)); err != nil {
				t.Fatal(err)
			}
			if got := cap.headers[0].Get("anthropic-beta"); got != "" {
				t.Fatalf("anthropic-beta = %q", got)
			}
			if _, ok := cap.bodies[0]["context_management"]; ok {
				t.Fatal("context_management sent")
			}
		})
	}
}

// An explicit rejection of the feature is remembered and returned as
// ErrServerCompactionUnsupported without resending the request.
func TestServerCompactionRejectedReturnsSentinel(t *testing.T) {
	cap := &captured{}
	srv := newServer(t, cap,
		errResp(http.StatusBadRequest, "invalid_request_error", "context_management: compact_20260112 is not supported on this model"),
		streamResp(textStream("ok")))
	c, _ := NewClient(Options{BaseURL: srv.URL, APIKey: "k", ServerCompaction: true})
	if !c.ServerCompaction("claude-test") {
		t.Fatal("ServerCompaction false before a rejection")
	}
	_, err := c.Complete(context.Background(), compactingRequest(120000))
	if !errors.Is(err, llm.ErrServerCompactionUnsupported) {
		t.Fatalf("err = %v, want ErrServerCompactionUnsupported", err)
	}
	if errors.Is(err, llm.ErrRequestRejected) || errors.Is(err, llm.ErrContextOverflow) {
		t.Fatalf("err %v wraps another sentinel that a caller could resend on", err)
	}
	if len(cap.bodies) != 1 {
		t.Fatalf("requests = %d, want 1 (no resend inside Complete)", len(cap.bodies))
	}
	if c.ServerCompaction("claude-test") {
		t.Fatal("ServerCompaction still true after the model rejected it")
	}
	if !c.ServerCompaction("claude-other") {
		t.Fatal("rejection leaked to another model")
	}
}

// Other 400s (validation, overflow, a beta header problem without the
// feature) are not a compaction rejection.
func TestServerCompactionOtherErrorsAreNotRejection(t *testing.T) {
	for _, msg := range []string{
		"messages: field required",
		"prompt is too long: 210000 tokens > 200000 maximum",
		"unknown anthropic-beta value",
		"context_management.edits.0.trigger.value: must be at least 50000",
	} {
		t.Run(msg, func(t *testing.T) {
			cap := &captured{}
			srv := newServer(t, cap, errResp(http.StatusBadRequest, "invalid_request_error", msg))
			c, _ := NewClient(Options{BaseURL: srv.URL, APIKey: "k", ServerCompaction: true, MaxRetries: 0})
			_, err := c.Complete(context.Background(), compactingRequest(120000))
			if err == nil || errors.Is(err, llm.ErrServerCompactionUnsupported) {
				t.Fatalf("err = %v", err)
			}
			if !c.ServerCompaction("claude-test") {
				t.Fatal("server compaction turned off by an unrelated 400")
			}
		})
	}
}

// A request that may compact is never resent by the SDK: a 429 or 500 makes
// exactly one HTTP request, whatever MaxRetries says.
func TestServerCompactionNoTransparentRetry(t *testing.T) {
	for name, status := range map[string]int{"429": http.StatusTooManyRequests, "500": http.StatusInternalServerError} {
		t.Run(name, func(t *testing.T) {
			cap := &captured{}
			srv := newServer(t, cap, errResp(status, "api_error", "try again"), streamResp(textStream("ok")), streamResp(textStream("ok")))
			c, _ := NewClient(Options{BaseURL: srv.URL, APIKey: "k", ServerCompaction: true, MaxRetries: 2})
			if _, err := c.Complete(context.Background(), compactingRequest(120000)); err == nil {
				t.Fatal("want an error")
			}
			if len(cap.bodies) != 1 {
				t.Fatalf("requests = %d, want 1", len(cap.bodies))
			}
		})
	}
}

// A rejected thinking control on a request that may compact is remembered but
// returned as ErrCapabilityDowngrade, not resent inside Complete.
func TestServerCompactionCapabilityRejectionNotResent(t *testing.T) {
	cap := &captured{}
	srv := newServer(t, cap,
		errResp(http.StatusBadRequest, "invalid_request_error", "adaptive thinking is not supported on this model"),
		streamResp(textStream("ok")))
	c, _ := NewClient(Options{BaseURL: srv.URL, APIKey: "k", ServerCompaction: true})
	_, err := c.Complete(context.Background(), compactingRequest(120000))
	if !errors.Is(err, llm.ErrCapabilityDowngrade) || errors.Is(err, llm.ErrRequestRejected) {
		t.Fatalf("err = %v, want only ErrCapabilityDowngrade", err)
	}
	if len(cap.bodies) != 1 {
		t.Fatalf("requests = %d, want 1", len(cap.bodies))
	}
	if !c.limits("claude-test").noAdaptive {
		t.Fatal("limit not remembered")
	}
	// The rebuilt request leaves the control out.
	if _, err := c.Complete(context.Background(), compactingRequest(120000)); err != nil {
		t.Fatal(err)
	}
	if th, _ := cap.bodies[1]["thinking"].(map[string]any); th["type"] == "adaptive" {
		t.Fatalf("resent with adaptive thinking: %v", th)
	}
}

// Field-level validation errors of the edit are not a missing feature.
func TestServerCompactionFieldValidationIsNotRejection(t *testing.T) {
	for _, msg := range []string{
		"context_management.edits.0.trigger: unknown field",
		"context_management.edits.0.trigger: Extra inputs are not permitted",
		"compact_20260112: unknown field `foo`",
	} {
		t.Run(msg, func(t *testing.T) {
			cap := &captured{}
			srv := newServer(t, cap, errResp(http.StatusBadRequest, "invalid_request_error", msg))
			c, _ := NewClient(Options{BaseURL: srv.URL, APIKey: "k", ServerCompaction: true})
			_, err := c.Complete(context.Background(), compactingRequest(120000))
			if err == nil || errors.Is(err, llm.ErrServerCompactionUnsupported) {
				t.Fatalf("err = %v", err)
			}
			if c.limits("claude-test").noCompaction {
				t.Fatal("noCompaction set by a validation error")
			}
		})
	}
}

// A stream that ends cleanly before message_stop is an error: no partial
// reply, no compaction, no tool calls.
func TestStreamWithoutMessageStopIsError(t *testing.T) {
	full := compactionStream("summary", mixedIterations)
	afterCompaction := full[:strings.Index(full, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1")]
	afterDelta := full[:strings.Index(full, "event: message_stop")]
	plain := textStream("x")
	plainNoStop := plain[:strings.Index(plain, "event: message_stop")]
	for name, tc := range map[string]struct {
		body    string
		trigger int
	}{
		"compaction block then EOF":     {afterCompaction, 120000},
		"message_delta then EOF (beta)": {afterDelta, 120000},
		"message_delta then EOF":        {plainNoStop, 0},
	} {
		t.Run(name, func(t *testing.T) {
			cap := &captured{}
			srv := newServer(t, cap, streamResp(tc.body))
			c, _ := NewClient(Options{BaseURL: srv.URL, APIKey: "k", ServerCompaction: true})
			resp, err := c.Complete(context.Background(), compactingRequest(tc.trigger))
			if err == nil || !strings.Contains(err.Error(), "message_stop") {
				t.Fatalf("err = %v, want a message_stop error", err)
			}
			if resp.Compacted || resp.Message.Native != nil || len(resp.Message.ToolCalls) > 0 {
				t.Fatalf("partial response returned: %+v", resp)
			}
		})
	}
}

// extra_body can never carry context_management, also on beta calls with
// retained compaction blocks and on calls without a trigger.
func TestExtraBodyCannotSetContextManagement(t *testing.T) {
	cap := &captured{}
	srv := newServer(t, cap, streamResp(textStream("a")), streamResp(compactionStream("s", mixedIterations)), streamResp(textStream("b")))
	extra := map[string]json.RawMessage{"context_management": json.RawMessage(`{"edits":[{"type":"compact_20260112"}]}`)}
	off, _ := NewClient(Options{BaseURL: srv.URL, APIKey: "k", ExtraBody: extra})
	if _, err := off.Complete(context.Background(), compactingRequest(120000)); err != nil {
		t.Fatal(err)
	}
	on, _ := NewClient(Options{BaseURL: srv.URL, APIKey: "k", ExtraBody: extra, ServerCompaction: true})
	resp, err := on.Complete(context.Background(), compactingRequest(120000))
	if err != nil {
		t.Fatal(err)
	}
	retained := llm.ChatRequest{Model: "claude-test", Messages: []llm.Message{{Role: "system", Content: "sys"}, resp.Message, {Role: "user", Content: "b"}}}
	if _, err := on.Complete(context.Background(), retained); err != nil {
		t.Fatal(err)
	}
	if _, ok := cap.bodies[0]["context_management"]; ok {
		t.Fatal("stable call carries context_management from extra_body")
	}
	if cm, _ := json.Marshal(cap.bodies[1]["context_management"]); !strings.Contains(string(cm), `"value":120000`) {
		t.Fatalf("triggered call context_management = %s, want only the runner's edit", cm)
	}
	if !strings.Contains(cap.headers[2].Get("anthropic-beta"), "compact-2026-01-12") {
		t.Fatal("retained-block call not on the beta endpoint")
	}
	if _, ok := cap.bodies[2]["context_management"]; ok {
		t.Fatal("retained-block call carries context_management from extra_body")
	}
}

// A message_stop alone does not make a stream complete: the reply needs a
// message_delta with a stop reason and every content block closed, or no
// compaction, reply or tool call is kept.
func TestStreamIncompleteLifecycleIsError(t *testing.T) {
	start := `{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"claude-test","content":[],"stop_reason":null,"usage":{"input_tokens":30,"output_tokens":1}}}`
	compStart := `{"type":"content_block_start","index":0,"content_block":{"type":"compaction","content":"","encrypted_content":"","signature":null}}`
	compDelta := `{"type":"content_block_delta","index":0,"delta":{"type":"compaction_delta","content":"summary","encrypted_content":"enc-1"}}`
	toolStart := `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"bash","input":{}}}`
	toolDelta := `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"command\":\"ls\"}"}}`
	stop0 := `{"type":"content_block_stop","index":0}`
	delta := func(reason string) string {
		return `{"type":"message_delta","delta":{"stop_reason":"` + reason + `"},"usage":{"output_tokens":7}}`
	}
	noReason := `{"type":"message_delta","delta":{},"usage":{"output_tokens":7}}`
	msgStop := `{"type":"message_stop"}`
	for name, tc := range map[string]struct {
		body    string
		trigger int
	}{
		"no message_delta, compaction block (beta)": {sse(start, compStart, compDelta, stop0, msgStop), 120000},
		"message_delta without stop_reason (beta)":  {sse(start, compStart, compDelta, stop0, noReason, msgStop), 120000},
		"unclosed compaction block (beta)":          {sse(start, compStart, compDelta, delta("end_turn"), msgStop), 120000},
		"unclosed tool_use block (beta)":            {sse(start, toolStart, toolDelta, delta("tool_use"), msgStop), 120000},
		"unclosed tool_use block":                   {sse(start, toolStart, toolDelta, delta("tool_use"), msgStop), 0},
		"no message_delta, tool_use block":          {sse(start, toolStart, toolDelta, stop0, msgStop), 0},
		"no message_start":                          {sse(toolStart, toolDelta, stop0, delta("tool_use"), msgStop), 0},
	} {
		t.Run(name, func(t *testing.T) {
			cap := &captured{}
			srv := newServer(t, cap, streamResp(tc.body))
			c, _ := NewClient(Options{BaseURL: srv.URL, APIKey: "k", ServerCompaction: true})
			resp, err := c.Complete(context.Background(), compactingRequest(tc.trigger))
			if err == nil {
				t.Fatal("want an incomplete-stream error")
			}
			if resp.Compacted || resp.Message.Native != nil || len(resp.Message.ToolCalls) > 0 || resp.Message.Content != "" {
				t.Fatalf("partial response returned: %+v", resp)
			}
		})
	}
}

// Out-of-order deltas are an error: a content_block_delta after its block
// closed or for a block never opened, and a final message_delta while a block
// is still open, even when the stream later closes the block and stops.
func TestStreamOutOfOrderDeltasAreError(t *testing.T) {
	start := `{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"claude-test","content":[],"stop_reason":null,"usage":{"input_tokens":30,"output_tokens":1}}}`
	textStart := `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`
	textDelta := `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`
	compStart := `{"type":"content_block_start","index":0,"content_block":{"type":"compaction","content":"","encrypted_content":"","signature":null}}`
	compDelta := `{"type":"content_block_delta","index":0,"delta":{"type":"compaction_delta","content":"summary","encrypted_content":"enc-1"}}`
	stop0 := `{"type":"content_block_stop","index":0}`
	endTurn := `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":7}}`
	msgStop := `{"type":"message_stop"}`
	for name, tc := range map[string]struct {
		body    string
		trigger int
	}{
		"late content_block_delta after content_block_stop":        {sse(start, textStart, textDelta, stop0, textDelta, endTurn, msgStop), 0},
		"late content_block_delta after content_block_stop (beta)": {sse(start, compStart, compDelta, stop0, compDelta, endTurn, msgStop), 120000},
		"message_delta while a block is open":                      {sse(start, textStart, textDelta, endTurn, stop0, msgStop), 0},
		"message_delta while a block is open (beta)":               {sse(start, compStart, compDelta, endTurn, stop0, msgStop), 120000},
	} {
		t.Run(name, func(t *testing.T) {
			cap := &captured{}
			srv := newServer(t, cap, streamResp(tc.body))
			c, _ := NewClient(Options{BaseURL: srv.URL, APIKey: "k", ServerCompaction: true})
			resp, err := c.Complete(context.Background(), compactingRequest(tc.trigger))
			if err == nil {
				t.Fatal("want an out-of-order stream error")
			}
			if resp.Compacted || resp.Message.Native != nil || len(resp.Message.ToolCalls) > 0 || resp.Message.Content != "" {
				t.Fatalf("partial response returned: %+v", resp)
			}
		})
	}
}

// streamLifecycle on its own flags each out-of-order delta, and still accepts
// a well-ordered stream.
func TestStreamLifecycleDeltaOrdering(t *testing.T) {
	type ev struct {
		typ    string
		index  int64
		reason string
	}
	ok := []ev{{"message_start", 0, ""}, {"content_block_start", 0, ""}, {"content_block_delta", 0, ""}, {"content_block_stop", 0, ""}, {"message_delta", 0, "end_turn"}, {"message_stop", 0, ""}}
	for name, tc := range map[string]struct {
		events []ev
		want   bool
	}{
		"well ordered":                        {ok, true},
		"delta after content_block_stop":      {[]ev{ok[0], ok[1], ok[2], ok[3], {"content_block_delta", 0, ""}, ok[4], ok[5]}, false},
		"delta for unopened block":            {[]ev{ok[0], ok[1], {"content_block_delta", 1, ""}, ok[3], ok[4], ok[5]}, false},
		"delta after message_delta":           {[]ev{ok[0], ok[1], ok[2], ok[3], ok[4], {"content_block_delta", 0, ""}, ok[5]}, false},
		"message_delta with open block":       {[]ev{ok[0], ok[1], ok[2], ok[4], ok[3], ok[5]}, false},
		"usage-only message_delta while open": {[]ev{ok[0], ok[1], ok[2], {"message_delta", 0, ""}, ok[3], ok[4], ok[5]}, true},
	} {
		t.Run(name, func(t *testing.T) {
			var l streamLifecycle
			for _, e := range tc.events {
				l.observe(e.typ, e.index, e.reason)
			}
			if got := l.complete("end_turn"); got != tc.want {
				t.Fatalf("complete = %v, want %v", got, tc.want)
			}
		})
	}
}
