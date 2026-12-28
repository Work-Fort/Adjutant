// SPDX-License-Identifier: Apache-2.0

package catalog

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func TestNormalize(t *testing.T) {
	in := []Model{{ID: " b-model "}, {ID: "a/model:latest"}, {ID: "b-model"}, {ID: ""}, {ID: "bad id"}, {ID: "../x"}, {ID: strings.Repeat("x", 300)}}
	out, dropped := Normalize(in, 0)
	if len(out) != 2 || out[0].ID != "a/model:latest" || out[1].ID != "b-model" || dropped != 5 {
		t.Fatalf("out=%v dropped=%d", out, dropped)
	}
	many := make([]Model, 0, 30)
	for i := 0; i < 30; i++ {
		many = append(many, Model{ID: "m" + strings.Repeat("0", i)})
	}
	out, dropped = Normalize(many, 10)
	if len(out) != 10 || dropped != 20 {
		t.Fatalf("cap: %d %d", len(out), dropped)
	}
	if _, d := Normalize(many, HardMaxModels+5000); d != 0 {
		t.Fatal("hard cap should not drop under limit")
	}
}

func TestListOpenAIKeylessAndGeminiPrefix(t *testing.T) {
	var auth []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = append(auth, r.Header.Get("Authorization"))
		if r.URL.Path != "/v1/models" {
			t.Errorf("path %s", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"models/gemini-2.5-pro","display_name":"Gemini"},{"id":"qwen3:8b"}]}`))
	}))
	defer srv.Close()
	models, err := ListOpenAI(context.Background(), srv.Client(), srv.URL+"/v1", "")
	if err != nil || len(models) != 2 || models[0].ID != "gemini-2.5-pro" || models[0].DisplayName != "Gemini" {
		t.Fatalf("models=%v err=%v", models, err)
	}
	if _, err := ListOpenAI(context.Background(), srv.Client(), srv.URL+"/v1", "k"); err != nil {
		t.Fatal(err)
	}
	if auth[0] != "" || auth[1] != "Bearer k" {
		t.Fatalf("auth headers: %q", auth)
	}
}

func TestListOpenAIContextWindow(t *testing.T) {
	cases := []struct {
		name, fields string
		want         int
	}{
		{"context_length (OpenRouter, Moonshot)", `"context_length":262144`, 262144},
		{"context_window (Groq)", `"context_window":131072`, 131072},
		{"max_model_len (vLLM)", `"max_model_len":32768`, 32768},
		{"context_size (Novita)", `"context_size":1048576`, 1048576},
		{"max_context_length (Mistral)", `"max_context_length":40000`, 40000},
		{"largest accepted", `"context_length":100000000`, 100000000},
		{"missing", `"object":"model"`, 0},
		{"null", `"context_length":null`, 0},
		{"zero", `"context_length":0`, 0},
		{"negative", `"context_length":-1`, 0},
		{"fraction", `"context_length":4096.5`, 0},
		{"string", `"context_length":"4096"`, 0},
		{"object", `"context_length":{"max":4096}`, 0},
		{"absurd", `"context_length":100000001`, 0},
		{"int64 overflow", `"context_length":99999999999999999999`, 0},
		{"unusable falls through to usable", `"context_length":0,"max_model_len":8192`, 8192},
		{"llama.cpp training context ignored", `"meta":{"n_ctx_train":131072}`, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, `{"data":[{"id":"m",`+tc.fields+`},{"id":"other","context_length":1000}]}`)
			}))
			defer srv.Close()
			models, err := ListOpenAI(context.Background(), srv.Client(), srv.URL, "")
			if err != nil {
				t.Fatal(err)
			}
			if len(models) != 2 || !reflect.DeepEqual(models[0], Model{ID: "m", ContextWindow: tc.want}) || models[1].ContextWindow != 1000 {
				t.Fatalf("models=%+v, want window %d", models, tc.want)
			}
		})
	}
}

// A ChatGPT plan's GET /v1/models lists models[] with slug, display_name and
// visibility; hidden models are not offered.
func TestListOpenAIChatGPTPlanModels(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer plan-token" {
			t.Errorf("auth %q", r.Header.Get("Authorization"))
		}
		_, _ = w.Write([]byte(`{"models":[
			{"slug":"gpt-5.5","display_name":"GPT-5.5","visibility":"list","context_window":272000,"max_output_tokens":128000},
			{"slug":"gpt-5.5-mini","display_name":"GPT-5.5 mini","visibility":"list"},
			{"slug":"internal-preview","display_name":"Hidden","visibility":"hide"},
			{"slug":"no-visibility","name":"ignored"}
		]}`))
	}))
	defer srv.Close()
	models, err := ListOpenAI(context.Background(), srv.Client(), srv.URL+"/v1", "plan-token")
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, len(models))
	for i, m := range models {
		ids[i] = m.ID
	}
	if !reflect.DeepEqual(ids, []string{"gpt-5.5", "gpt-5.5-mini", "no-visibility"}) {
		t.Fatalf("ids = %v", ids)
	}
	if m := models[0]; m.DisplayName != "GPT-5.5" || m.ContextWindow != 272000 || m.DefaultSettings == nil || m.DefaultSettings.MaxOutputTokens != 128000 {
		t.Fatalf("model = %+v (defaults %+v)", m, m.DefaultSettings)
	}
	if models[1].ContextWindow != 0 || models[1].DefaultSettings != nil {
		t.Fatalf("model without limits = %+v", models[1])
	}
}

func TestListOpenAIWholePages(t *testing.T) {
	for body, want := range map[string]bool{
		`{"data":[{"id":"a"}]}`:                              true,
		`{"data":[{"id":"a"}],"has_more":false,"next":null}`: true,
		`{"data":[{"id":"a"}],"has_more":true}`:              false,
		`{"data":[{"id":"a"}],"next_page_token":"abc"}`:      false,
		`{"models":[{"name":"a"}],"nextPageToken":"abc"}`:    false,
		`{"data":[{"id":"a"}],"next_page_token":""}`:         true,
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, body)
		}))
		models, whole, err := ListOpenAIWhole(context.Background(), srv.Client(), srv.URL, "")
		srv.Close()
		if err != nil || len(models) != 1 || whole != want {
			t.Errorf("%s: %v, whole=%t (want %t), %v", body, models, whole, want, err)
		}
	}
}

func TestNormalizeCutCounts(t *testing.T) {
	in := []Model{{ID: "a"}, {ID: "a"}, {ID: "bad id"}, {ID: "b"}, {ID: "c"}}
	out, dropped, cut := NormalizeCut(in, 2)
	if len(out) != 2 || dropped != 2 || cut != 1 {
		t.Fatalf("%v dropped=%d cut=%d", out, dropped, cut)
	}
}
