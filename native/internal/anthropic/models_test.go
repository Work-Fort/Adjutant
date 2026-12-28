// SPDX-License-Identifier: Apache-2.0

package anthropic

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func modelsClient(t *testing.T, url string) *Client {
	t.Helper()
	c, err := NewClient(Options{BaseURL: url, APIKey: "k"})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestListModelsContextWindow(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[
			{"type":"model","id":"ok","display_name":"OK","max_input_tokens":200000},
			{"type":"model","id":"missing"},
			{"type":"model","id":"null","max_input_tokens":null},
			{"type":"model","id":"zero","max_input_tokens":0},
			{"type":"model","id":"negative","max_input_tokens":-5},
			{"type":"model","id":"fraction","max_input_tokens":4096.5},
			{"type":"model","id":"string","max_input_tokens":"4096"},
			{"type":"model","id":"word","max_input_tokens":"lots"},
			{"type":"model","id":"object","max_input_tokens":{"max":4096}},
			{"type":"model","id":"absurd","max_input_tokens":100000001},
			{"type":"model","id":"overflow","max_input_tokens":99999999999999999999},
			{"type":"model","id":"last","max_input_tokens":1000000}
		],"has_more":false,"first_id":"ok","last_id":"last"}`)
	}))
	defer srv.Close()
	c := modelsClient(t, srv.URL)
	models, _, err := c.ListModels(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != 12 {
		t.Fatalf("got %d models: %+v", len(models), models)
	}
	want := map[string]int{"ok": 200000, "last": 1000000}
	for _, m := range models {
		if m.ContextWindow != want[m.ID] {
			t.Errorf("%s: window %d, want %d", m.ID, m.ContextWindow, want[m.ID])
		}
	}
}

func TestListModelsLeavesOutRetired(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[
			{"type":"model","id":"active","lifecycle":"active"},
			{"type":"model","id":"deprecated","lifecycle":"deprecated"},
			{"type":"model","id":"retired","lifecycle":"retired"},
			{"type":"model","id":"missing"}
		],"has_more":false}`)
	}))
	defer srv.Close()
	c := modelsClient(t, srv.URL)
	models, whole, err := c.ListModels(context.Background())
	if err != nil || !whole {
		t.Fatalf("whole=%v err=%v", whole, err)
	}
	var ids []string
	for _, m := range models {
		ids = append(ids, m.ID)
	}
	if strings.Join(ids, " ") != "active deprecated missing" {
		t.Fatalf("ids: %v", ids)
	}
}

func TestListModelsMaxOutputTokens(t *testing.T) {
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
	c := modelsClient(t, srv.URL)
	models, _, err := c.ListModels(context.Background())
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
