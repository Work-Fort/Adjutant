// SPDX-License-Identifier: Apache-2.0

package catalog

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestIsGrok5(t *testing.T) {
	for id, want := range map[string]bool{
		"grok-5": true, "grok-5-beta": true, "Grok-5-Beta": true, "x-ai/grok-5-beta": true, "grok-5.1": true,
		"grok-4.7": false, "grok-50": false, "my-grok-5": false, "": false,
	} {
		if got := IsGrok5(id); got != want {
			t.Errorf("IsGrok5(%q) = %v", id, got)
		}
	}
}

// A discovered window becomes Hive's default setting, so it must stay below
// the price step too.
func TestListCapsGrok5Window(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"data":[{"id":"grok-5-beta","context_length":576000},{"id":"grok-4.7","context_length":500000},{"id":"grok-5-mini","context_length":128000},{"id":"grok-5"}]}`)
	}))
	defer srv.Close()
	models, err := ListOpenAI(context.Background(), srv.Client(), srv.URL, "k")
	if err != nil {
		t.Fatal(err)
	}
	want := [][2]int{{250000, 576000}, {500000, 0}, {128000, 0}, {0, 0}}
	if len(models) != len(want) {
		t.Fatalf("models = %+v", models)
	}
	for i, m := range models {
		if got := [2]int{m.ContextWindow, m.MaxContextWindow}; got != want[i] {
			t.Errorf("%s: window, max = %v, want %v", m.ID, got, want[i])
		}
	}
}

func TestListErrorHidesKey(t *testing.T) {
	const key = "xai-0123456789abcdefghij"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":"Incorrect API key provided: `+key+`"}`)
	}))
	defer srv.Close()
	_, _, err := ListOpenAIWhole(context.Background(), srv.Client(), srv.URL, key)
	if err == nil || strings.Contains(err.Error(), key) || !strings.Contains(err.Error(), "[secret]") {
		t.Error("no error, or the key is not redacted")
	}
}
