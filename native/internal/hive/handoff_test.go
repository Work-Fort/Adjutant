// SPDX-License-Identifier: Apache-2.0

package hive

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/config"
)

func handoffClient(t *testing.T, h http.HandlerFunc) *HandoffClient {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c, err := NewHandoffClient(srv.URL+"/", "tok", config.TLSConfig{}, time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestHandoffRoundTrip(t *testing.T) {
	stored := ""
	c := handoffClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/agents/me/handoff" || r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("bad request %s %s", r.Method, r.URL.Path)
		}
		switch r.Method {
		case http.MethodPut:
			var in struct{ Content string }
			body, _ := io.ReadAll(r.Body)
			if err := json.Unmarshal(body, &in); err != nil {
				t.Error(err)
			}
			stored = in.Content
		case http.MethodDelete:
			stored = ""
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if stored == "" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"agent_id": "a", "content": stored, "updated_at": "2026-12-15T06:00:00.5Z"})
	})
	ctx := context.Background()
	if _, found, err := c.Get(ctx); found || err != nil {
		t.Fatalf("empty get: found=%t err=%v", found, err)
	}
	put, err := c.Put(ctx, "note")
	if err != nil {
		t.Fatal(err)
	}
	got, found, err := c.Get(ctx)
	if err != nil || !found || got != put || got.Content != "note" || got.UpdatedAt != "2026-12-15T06:00:00.5Z" {
		t.Fatalf("got %+v found=%t err=%v", got, found, err)
	}
	if err := c.Delete(ctx); err != nil || stored != "" {
		t.Fatalf("delete: %v", err)
	}
}

func TestHandoffErrors(t *testing.T) {
	for _, tc := range []struct {
		status      int
		calls       int
		unsupported bool
	}{
		{http.StatusNotFound, 1, true},
		{http.StatusMethodNotAllowed, 1, true},
		{http.StatusForbidden, 1, false},
		{http.StatusBadGateway, handoffAttempts, false},
	} {
		calls := 0
		c := handoffClient(t, func(w http.ResponseWriter, r *http.Request) {
			calls++
			body, _ := io.ReadAll(r.Body)
			w.WriteHeader(tc.status)
			_, _ = w.Write(body) // an echoing server must not get content into errors
		})
		err := c.Delete(context.Background())
		if err == nil || errors.Is(err, ErrHandoffUnsupported) != tc.unsupported || calls != tc.calls {
			t.Errorf("HTTP %d: err=%v calls=%d", tc.status, err, calls)
		}
		if _, err := c.Put(context.Background(), "SECRET"); err == nil || strings.Contains(err.Error(), "SECRET") {
			t.Errorf("HTTP %d: put err=%v", tc.status, err)
		}
	}
}

func TestProvisioningHandoffFields(t *testing.T) {
	var p ProvisioningResponse
	if err := json.Unmarshal([]byte(`{"handoff":{"content":"n","updated_at":"t"},"shutdown_handoff_prompt":"s"}`), &p); err != nil {
		t.Fatal(err)
	}
	if p.Handoff == nil || p.Handoff.Content != "n" || p.Handoff.UpdatedAt != "t" || p.ShutdownHandoffPrompt != "s" {
		t.Fatalf("%+v", p)
	}
	if got := FormatProvisioning(p, MemoryBudget{}); got != "" {
		t.Fatalf("the note must not be part of the regular prompt: %q", got)
	}
}
