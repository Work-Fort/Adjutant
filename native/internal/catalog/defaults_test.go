// SPDX-License-Identifier: Apache-2.0

package catalog

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"

	"github.com/Work-Fort/Adjutant/native/internal/config"
)

// listOne serves one model entry with the given extra fields next to a plain
// one, and returns the first as the JSON that would be pushed.
func listOne(t *testing.T, fields string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"data":[{"id":"m",`+fields+`},{"id":"other"}]}`)
	}))
	defer srv.Close()
	models, err := ListOpenAI(context.Background(), srv.Client(), srv.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != 2 || models[1].DefaultSettings != nil || models[1].Features != nil {
		t.Fatalf("models=%+v", models)
	}
	out, err := json.Marshal(models[0])
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func TestListOpenAIDefaults(t *testing.T) {
	cases := []struct{ name, fields, want string }{
		{"novita", `"context_size":262144,"max_output_tokens":65536,"features":["serverless","function-calling","structured-outputs","reasoning"]`,
			`{"id":"m","context_window":262144,"default_settings":{"max_output_tokens":65536},"features":["reasoning","serverless","structured_outputs","tools"]}`},
		{"openrouter", `"context_length":1048576,"top_provider":{"context_length":1048576,"max_completion_tokens":943718,"is_moderated":false},
			"default_parameters":{"temperature":1,"top_p":0.95,"top_k":20,"min_p":0.05,"repetition_penalty":1.1,"frequency_penalty":0,"presence_penalty":null},
			"supported_parameters":["tools","tool_choice","reasoning"]`,
			`{"id":"m","context_window":1048576,"default_settings":{"max_output_tokens":943718,"temperature":1,"top_p":0.95,"extra_body":{"frequency_penalty":0,"min_p":0.05,"repetition_penalty":1.1,"top_k":20}},"features":["reasoning","tool_choice","tools"]}`},
		{"openrouter without values", `"top_provider":{"max_completion_tokens":null},"default_parameters":{"temperature":null,"top_p":null},"supported_parameters":[]`, `{"id":"m"}`},
		{"temperature zero is kept", `"default_parameters":{"temperature":0}`, `{"id":"m","default_settings":{"temperature":0}}`},
		{"extra_body allowlist", `"default_parameters":{"model":"evil","messages":[],"tools":[],"stream":false,"max_tokens":5,"top_k":5}`,
			`{"id":"m","default_settings":{"extra_body":{"top_k":5}}}`},
		{"null fields", `"max_output_tokens":null,"top_provider":null,"default_parameters":null,"features":null,"supported_parameters":null`, `{"id":"m"}`},
		{"wrong types", `"max_output_tokens":"8192","top_provider":[],"default_parameters":"x","features":{"a":1},"supported_parameters":"tools"`, `{"id":"m"}`},
		{"zero output", `"max_output_tokens":0`, `{"id":"m"}`},
		{"negative output", `"max_output_tokens":-1`, `{"id":"m"}`},
		{"fractional output", `"max_output_tokens":10.5`, `{"id":"m"}`},
		{"absurd output", `"max_output_tokens":100000001`, `{"id":"m"}`},
		{"bad values drop only themselves", `"default_parameters":{"temperature":9,"top_p":0,"top_k":1.5,"min_p":"0.1","top_a":2,"repetition_penalty":{},"presence_penalty":1}`,
			`{"id":"m","default_settings":{"extra_body":{"presence_penalty":1}}}`},
		{"features normalized", `"features":["Function-Calling",7,null,""," reasoning ","bad/name"],"supported_parameters":["tools","reasoning"]`,
			`{"id":"m","features":["reasoning","tools"]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := listOne(t, tc.fields); got != tc.want {
				t.Fatalf("\n got %s\nwant %s", got, tc.want)
			}
		})
	}
}

func TestListAnthropicMaxOutputTokens(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[
			{"type":"model","id":"ok","max_input_tokens":1000000,"max_tokens":128000},
			{"type":"model","id":"missing"},
			{"type":"model","id":"null","max_tokens":null},
			{"type":"model","id":"zero","max_tokens":0},
			{"type":"model","id":"string","max_tokens":"4096"}
		],"has_more":false}`)
	}))
	defer srv.Close()
	api := sdk.NewClient(option.WithBaseURL(srv.URL), option.WithAPIKey("k"), option.WithMaxRetries(0))
	models, err := ListAnthropic(context.Background(), &api)
	if err != nil || len(models) != 5 {
		t.Fatalf("models=%+v err=%v", models, err)
	}
	if s := models[0].DefaultSettings; s == nil || s.MaxOutputTokens != 128000 || models[0].ContextWindow != 1000000 {
		t.Fatalf("ok: %+v", models[0])
	}
	for _, m := range models[1:] {
		if m.DefaultSettings != nil {
			t.Errorf("%s: unexpected defaults %+v", m.ID, m.DefaultSettings)
		}
	}
}

func TestPushDefaultSettings(t *testing.T) {
	var raw []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ = io.ReadAll(r.Body)
	}))
	defer srv.Close()
	temp := 1.0
	models, _ := Normalize([]Model{{ID: "b"}, {
		ID: "a", ContextWindow: 200000, Features: []string{"reasoning", "tools"},
		DefaultSettings: &DefaultSettings{MaxOutputTokens: 65536, Temperature: &temp, ExtraBody: map[string]json.RawMessage{"top_k": json.RawMessage("20")}},
	}}, 0)
	if err := Push(context.Background(), srv.URL, "", config.TLSConfig{}, "novita", models); err != nil {
		t.Fatal(err)
	}
	want := `{"models":[{"id":"a","context_window":200000,"default_settings":{"extra_body":{"top_k":20},"max_output_tokens":65536,"temperature":1},"features":["reasoning","tools"]},{"id":"b"}]}`
	if string(raw) != want {
		t.Fatalf("push body:\n got %s\nwant %s", raw, want)
	}
}
