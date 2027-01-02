// SPDX-License-Identifier: Apache-2.0

package llm_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/llm"
	"github.com/Work-Fort/Adjutant/native/internal/loop"
)

func xai(o *llm.ResponsesOptions) { o.Provider = config.ProviderXAI }

var encryptedReasoning = []any{"reasoning.encrypted_content"}

const (
	grokReasoning  = `{"type":"reasoning","id":"rs_g1","status":"completed","summary":[{"type":"summary_text","text":"Plan."}],"encrypted_content":"enc+/1=="}`
	grokReasoning2 = `{"type":"reasoning","id":"rs_g2","status":"completed","summary":[],"encrypted_content":"enc+/2=="}`
)

func TestXAIInclude(t *testing.T) {
	for _, tc := range []struct {
		name, provider, extra string
		want                  any
	}{
		{"default", config.ProviderXAI, `{}`, encryptedReasoning},
		{"other extra_body keys", config.ProviderXAI, `{"service_tier":"x"}`, encryptedReasoning},
		{"own include", config.ProviderXAI, `{"include":["web_search_call.action.sources"]}`, []any{"web_search_call.action.sources"}},
		{"switched off", config.ProviderXAI, `{"include":[]}`, []any{}},
		{"other provider", config.ProviderOpenAICompatible, `{}`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newResponsesServer(t, reply{body: completed(finalAnswer)})
			c := srv.client(t, func(o *llm.ResponsesOptions) {
				o.Provider = tc.provider
				if err := json.Unmarshal([]byte(tc.extra), &o.ExtraBody); err != nil {
					t.Fatal(err)
				}
			})
			if _, err := c.Complete(context.Background(), llm.ChatRequest{Model: "grok-5-beta"}); err != nil {
				t.Fatal(err)
			}
			if got := srv.bodies[0]["include"]; !reflect.DeepEqual(got, tc.want) {
				t.Errorf("include = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestXAIIncludeByHost(t *testing.T) {
	for url, want := range map[string]bool{
		"https://api.x.ai/v1": true, "https://api.grok.com/v1": true, "https://api.openai.com/v1": false,
	} {
		c, err := llm.NewResponsesClient(llm.ResponsesOptions{BaseURL: url})
		if err != nil {
			t.Fatal(err)
		}
		if got := llm.IncludesReasoning(c); got != want {
			t.Errorf("%s: include = %v", url, got)
		}
	}
}

func TestXAIReasoningEffort(t *testing.T) {
	for _, tc := range []struct{ effort, extra, want string }{
		{"low", `{}`, `{"effort":"low"}`},
		{"medium", `{}`, `{"effort":"medium"}`},
		{"high", `{}`, `{"effort":"high"}`},
		{"max", `{}`, `{"effort":"max"}`},
		{"high", `{"reasoning_effort":"low"}`, `{"effort":"low"}`},
		{"high", `{"reasoning":{"effort":"max","summary":"auto"}}`, `{"effort":"max","summary":"auto"}`},
	} {
		srv := newResponsesServer(t, reply{body: completed(finalAnswer)})
		c := srv.client(t, func(o *llm.ResponsesOptions) {
			xai(o)
			if err := json.Unmarshal([]byte(tc.extra), &o.ExtraBody); err != nil {
				t.Fatal(err)
			}
		})
		if _, err := c.Complete(context.Background(), llm.ChatRequest{Model: "grok-5-beta", ReasoningEffort: tc.effort, ReasoningBudgetTokens: 4096}); err != nil {
			t.Fatal(err)
		}
		if got := srv.bodies[0]["reasoning"]; !reflect.DeepEqual(got, decode(t, tc.want)) {
			t.Errorf("%s %s: reasoning = %v", tc.effort, tc.extra, got)
		}
	}
}

// Encrypted reasoning goes back unchanged within a turn and on the next turns.
func TestXAIEncryptedReasoningReplay(t *testing.T) {
	stream := func(last string, items ...string) reply {
		var evs []string
		for i, item := range items {
			evs = append(evs, `{"type":"response.output_item.done","output_index":`+string(rune('0'+i))+`,"item":`+item+`}`)
		}
		return reply{body: events(append(evs, last)...)}
	}
	last := `{"type":"response.completed","response":{"id":"r","status":"completed","output":[],"usage":{"input_tokens":1000,"input_tokens_details":{"cached_tokens":800},"output_tokens":300,"output_tokens_details":{"reasoning_tokens":250},"total_tokens":1300}}}`
	srv := newResponsesServer(t,
		stream(last, grokReasoning, callA),
		stream(last, grokReasoning2, finalAnswer),
		stream(last, finalAnswer),
	)
	r := loop.NewRunner(srv.client(t, xai), "grok-5-beta", "sys", responsesConfig(), nil, echoBash)
	out, err := r.HandleBurst(context.Background(), "go")
	if err != nil || out != "done" {
		t.Fatalf("out=%q err=%v", out, err)
	}
	u := r.LastTurnUsage()
	if u.PromptTokens != 2000 || u.CompletionTokens != 600 || u.CachedTokens == nil || *u.CachedTokens != 1600 || u.ReasoningTokens == nil || *u.ReasoningTokens != 500 {
		t.Errorf("usage = %+v", u)
	}
	if _, err := r.HandleBurst(context.Background(), "next"); err != nil {
		t.Fatal(err)
	}
	want := []any{
		decode(t, `{"type":"message","role":"developer","content":"sys"}`),
		decode(t, `{"type":"message","role":"user","content":"go"}`),
		decode(t, grokReasoning), decode(t, callA),
		decode(t, `{"type":"function_call_output","call_id":"call_a","output":"exit_code: 0\necho a"}`),
		decode(t, grokReasoning2), decode(t, finalAnswer),
		decode(t, `{"type":"message","role":"user","content":"next"}`),
	}
	if got := srv.input(2); !reflect.DeepEqual(got, want) {
		t.Errorf("third input:\n got %v\nwant %v", got, want)
	}
	for i, body := range srv.bodies {
		if body["store"] != false || !reflect.DeepEqual(body["include"], encryptedReasoning) {
			t.Errorf("request %d: store=%v include=%v", i, body["store"], body["include"])
		}
	}
}

func TestXAIImageToolOutput(t *testing.T) {
	srv := newResponsesServer(t, reply{body: completed(grokReasoning, callA)}, reply{body: completed(finalAnswer)})
	c := srv.client(t, xai)
	resp, err := c.Complete(context.Background(), llm.ChatRequest{Model: "grok-5-beta"})
	if err != nil || len(resp.Message.ToolCalls) != 1 || resp.FinishReason != "tool_calls" {
		t.Fatalf("resp=%+v err=%v", resp, err)
	}
	_, err = c.Complete(context.Background(), llm.ChatRequest{Model: "grok-5-beta", Messages: []llm.Message{
		resp.Message,
		{Role: "tool", ToolCallID: "call_a", Content: "shot.png", Images: []llm.Image{{MediaType: "image/png", Data: []byte("png")}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	want := decode(t, `{"type":"function_call_output","call_id":"call_a","output":[{"type":"input_text","text":"shot.png"},{"type":"input_image","image_url":"data:image/png;base64,cG5n","detail":"auto"}]}`)
	if input := srv.input(1); len(input) != 3 || !reflect.DeepEqual(input[2], want) {
		t.Errorf("input = %v", input)
	}
}

// xAI sends its errors as {"code":"…","error":"…"}.
func TestXAIErrors(t *testing.T) {
	for _, tc := range []struct {
		name    string
		replies []reply
		want    error // nil = success
	}{
		{"401", []reply{{401, `{"code":"unauthenticated","error":"no auth"}`}}, llm.ErrUnauthorized},
		{"wrong key is a 400", []reply{{400, `{"code":"invalid-argument","error":"Incorrect API key provided: xa***yz."}`}}, llm.ErrUnauthorized},
		{"429, then success", []reply{{429, `{"code":"resource-exhausted","error":"Too many requests"}`}, {body: completed(finalAnswer)}}, nil},
		{"429 until the end", []reply{{429, `{"error":"slow"}`}, {429, `{"error":"slow"}`}, {429, `{"error":"slow"}`}}, llm.ErrRateLimited},
		{"overflow", []reply{{400, `{"code":"invalid-argument","error":"This model's maximum prompt length is 576000 but the request contains 600000 tokens."}`}}, llm.ErrContextOverflow},
		{"string error in the stream", []reply{{body: events(`{"type":"error","code":"rate_limit_exceeded","error":"slow"}`)}, {body: completed(finalAnswer)}}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newResponsesServer(t, tc.replies...)
			_, err := srv.client(t, xai).Complete(context.Background(), llm.ChatRequest{Model: "grok-5-beta"})
			if !errors.Is(err, tc.want) || len(srv.bodies) != len(tc.replies) {
				t.Errorf("err = %v after %d requests, want %v after %d", err, len(srv.bodies), tc.want, len(tc.replies))
			}
			if err != nil && strings.Contains(err.Error(), `{"`) {
				t.Errorf("the message is raw JSON: %v", err)
			}
		})
	}
}

// A provider that repeats the key in an error does not get it into the error
// or the log, over either API and with a fixed key or a key file.
func TestXAIKeyIsRedacted(t *testing.T) {
	const key = "xai-0123456789abcdefghij"
	var logged bytes.Buffer
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	keyFile := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(keyFile, []byte(key+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	retry := llm.RetryPolicy{MaxRetries: 1, Sleep: func(context.Context, time.Duration) error { return nil }}
	for _, tc := range []struct {
		name string
		rep  reply
		want error
	}{
		{"401", reply{401, `{"code":"unauthenticated","error":"bad key ` + key + `"}`}, llm.ErrUnauthorized},
		{"400", reply{400, `{"code":"invalid-argument","error":"Incorrect API key provided: ` + key + `"}`}, llm.ErrUnauthorized},
		{"429", reply{429, `{"error":"slow down, ` + key + `"}`}, llm.ErrRateLimited},
		{"not JSON", reply{401, "denied: Bearer " + key}, llm.ErrUnauthorized},
		{"in the stream", reply{body: events(`{"type":"error","code":"invalid_api_key","error":"` + key + `"}`)}, llm.ErrUnauthorized},
	} {
		for _, file := range []string{"", keyFile} {
			auth := ""
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				auth = r.Header.Get("Authorization")
				if tc.rep.status != 0 {
					w.WriteHeader(tc.rep.status)
				} else {
					w.Header().Set("Content-Type", "text/event-stream")
				}
				_, _ = io.WriteString(w, tc.rep.body)
			}))
			t.Cleanup(srv.Close)
			fixed := key
			if file != "" {
				fixed = ""
			}
			responses, err := llm.NewResponsesClient(llm.ResponsesOptions{BaseURL: srv.URL, Provider: config.ProviderXAI, APIKey: fixed, KeyFile: file, Retry: retry})
			if err != nil {
				t.Fatal(err)
			}
			chat, err := llm.NewClient(srv.URL, fixed, config.TLSConfig{})
			if err != nil {
				t.Fatal(err)
			}
			chat.SetProvider(config.ProviderXAI)
			chat.SetKeyFile(file)
			chat.SetRetryPolicy(retry)
			for api, c := range map[string]loop.Completer{"responses": responses, "chat": chat} {
				_, err := c.Complete(context.Background(), llm.ChatRequest{Model: "grok-5-beta"})
				log.Printf("turn failed: %v", err)
				if !errors.Is(err, tc.want) || auth != "Bearer "+key {
					t.Errorf("%s, %s: err = %v, want %v", tc.name, api, err, tc.want)
				}
				if err != nil && (strings.Contains(err.Error(), key) || !strings.Contains(err.Error(), "[secret]")) {
					t.Errorf("%s, %s: the key is not redacted", tc.name, api)
				}
			}
		}
	}
	if logged.Len() == 0 || strings.Contains(logged.String(), key) {
		t.Error("the log is empty or holds the key")
	}
}
