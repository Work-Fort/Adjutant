// SPDX-License-Identifier: Apache-2.0

package hive

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/native/internal/catalog"
	"github.com/Work-Fort/Adjutant/native/internal/config"
)

func TestPushBoundedAndSecretFree(t *testing.T) {
	var gotPath, gotMethod, gotAuth string
	var raw []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotMethod, gotAuth = r.URL.EscapedPath(), r.Method, r.Header.Get("Authorization")
		raw, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	if err := PushModels(context.Background(), srv.URL, "hive-tok", config.TLSConfig{}, "novita", []catalog.Model{{ID: "kimi-k2"}}, false); err != nil {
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

	if err := PushModels(context.Background(), srv.URL, "", config.TLSConfig{}, "../admin", []catalog.Model{{ID: "x"}}, false); err == nil {
		t.Fatal("expected invalid account error")
	}
	if err := PushModels(context.Background(), srv.URL, "", config.TLSConfig{}, "a", nil, false); err == nil {
		t.Fatal("expected empty models error")
	}
	if err := PushModels(context.Background(), srv.URL, "", config.TLSConfig{}, "a", make([]catalog.Model, catalog.HardMaxModels+1), false); err == nil {
		t.Fatal("expected cap error")
	}
}

func TestPushContextWindow(t *testing.T) {
	var raw []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ = io.ReadAll(r.Body)
	}))
	defer srv.Close()
	models, _ := catalog.Normalize([]catalog.Model{{ID: " b "}, {ID: " a ", DisplayName: "A", ContextWindow: 262144}}, 0)
	if err := PushModels(context.Background(), srv.URL, "", config.TLSConfig{}, "novita", models, false); err != nil {
		t.Fatal(err)
	}
	if want := `{"models":[{"id":"a","display_name":"A","context_window":262144},{"id":"b"}]}`; string(raw) != want {
		t.Fatalf("push body:\n got %s\nwant %s", raw, want)
	}
}

func TestPushDefaultSettings(t *testing.T) {
	var raw []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ = io.ReadAll(r.Body)
	}))
	defer srv.Close()
	temp := 1.0
	models, _ := catalog.Normalize([]catalog.Model{{ID: "b"}, {
		ID: "a", ContextWindow: 200000, Features: []string{"reasoning", "tools"},
		DefaultSettings: &catalog.DefaultSettings{MaxOutputTokens: 65536, Temperature: &temp, ExtraBody: map[string]json.RawMessage{"top_k": json.RawMessage("20")}},
	}}, 0)
	if err := PushModels(context.Background(), srv.URL, "", config.TLSConfig{}, "novita", models, false); err != nil {
		t.Fatal(err)
	}
	want := `{"models":[{"id":"a","context_window":200000,"default_settings":{"extra_body":{"top_k":20},"max_output_tokens":65536,"temperature":1},"features":["reasoning","tools"]},{"id":"b"}]}`
	if string(raw) != want {
		t.Fatalf("push body:\n got %s\nwant %s", raw, want)
	}
}
