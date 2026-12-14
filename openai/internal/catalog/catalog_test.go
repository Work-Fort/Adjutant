// SPDX-License-Identifier: Apache-2.0

package catalog

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/openai/internal/config"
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

func TestPushBoundedAndSecretFree(t *testing.T) {
	var gotPath, gotMethod, gotAuth string
	var raw []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotMethod, gotAuth = r.URL.EscapedPath(), r.Method, r.Header.Get("Authorization")
		raw, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	if err := Push(context.Background(), srv.URL, "hive-tok", config.TLSConfig{}, "novita", []Model{{ID: "kimi-k2"}}); err != nil {
		t.Fatal(err)
	}
	if gotMethod != http.MethodPut || gotPath != "/v1/catalog/accounts/novita/models" || gotAuth != "Bearer hive-tok" {
		t.Fatalf("method=%s path=%s auth=%q", gotMethod, gotPath, gotAuth)
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	if len(body) != 1 || body["models"] == nil || strings.Contains(string(raw), "base_url") || strings.Contains(string(raw), "credential_ref") {
		t.Fatalf("push body: %s", raw)
	}

	if err := Push(context.Background(), srv.URL, "", config.TLSConfig{}, "../admin", []Model{{ID: "x"}}); err == nil {
		t.Fatal("expected invalid account error")
	}
	if err := Push(context.Background(), srv.URL, "", config.TLSConfig{}, "a", nil); err == nil {
		t.Fatal("expected empty models error")
	}
	if err := Push(context.Background(), srv.URL, "", config.TLSConfig{}, "a", make([]Model, HardMaxModels+1)); err == nil {
		t.Fatal("expected cap error")
	}
}
