// SPDX-License-Identifier: Apache-2.0

package hive

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/websearch"
)

func TestProvisioningToolBindings(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"agent":{"name":"a"},"tool_bindings":[
			{"tool":"web-search.brave","tool_account_id":"tac_0123456789abcdef","credential_source":{"kind":"file","ref":"brave"},"later":1},
			{"tool":"web-search.x","toolAccountId":"tac_camel","credentialSource":{"kind":"file","ref":"x"}},
			{"tool":7}]}`))
	}))
	defer srv.Close()
	prov, err := FetchProvisioning(context.Background(), srv.URL, "tok", config.TLSConfig{}, 1, time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if len(prov.ToolBindings) != 2 {
		t.Fatalf("want 2 bindings (the bad one left out), got %v", prov.ToolBindings)
	}
	b := prov.ToolBindings[0]
	if b.Tool != "web-search.brave" || b.ToolAccountID != "tac_0123456789abcdef" || b.CredentialSource == nil || *b.CredentialSource != (websearch.ToolCredentialSource{Kind: "file", Ref: "brave"}) {
		t.Errorf("binding %v", b)
	}
	if prov.ToolBindings[1].ToolAccountID != "tac_camel" {
		t.Errorf("camelCase binding %v", prov.ToolBindings[1])
	}
}

func TestProvisioningWithoutToolBindings(t *testing.T) {
	for _, body := range []string{`{"agent":{"name":"a"}}`, `{"agent":{"name":"a"},"tool_bindings":null}`, `{"agent":{"name":"a"},"tool_bindings":{}}`} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(body)) }))
		prov, err := FetchProvisioning(context.Background(), srv.URL, "tok", config.TLSConfig{}, 1, time.Millisecond)
		srv.Close()
		if err != nil || prov.ToolBindings != nil {
			t.Errorf("%s: err %v, bindings %v", body, err, prov.ToolBindings)
		}
	}
}

func TestFetchToolBindings(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != ToolBindingsPath || r.Header.Get("Authorization") != "Bearer tok" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"bindings":[{"tool":"web-search.brave","tool_account_id":"tac_1","credential_source":{"kind":"file","ref":"brave"}}]}`))
	}))
	defer srv.Close()
	got, err := FetchToolBindings(context.Background(), srv.URL, "tok", config.TLSConfig{}, 1, time.Millisecond)
	if err != nil || len(got) != 1 || got[0].ToolAccountID != "tac_1" {
		t.Fatalf("got %v, %v", got, err)
	}
	if _, err := FetchToolBindings(context.Background(), srv.URL, "other", config.TLSConfig{}, 1, time.Millisecond); err == nil {
		t.Error("want an error on HTTP 404")
	}
}

func TestFetchToolBindingsEmpty(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(`{}`)) }))
	defer srv.Close()
	got, err := FetchToolBindings(context.Background(), srv.URL, "tok", config.TLSConfig{}, 1, time.Millisecond)
	if err != nil || len(got) != 0 {
		t.Fatalf("got %v, %v", got, err)
	}
}
