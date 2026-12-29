// SPDX-License-Identifier: Apache-2.0

package hive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	c, err := NewHandoffClient(srv.URL+"/", "tok", config.TLSConfig{}, time.Millisecond, "ctx-ref")
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestHandoffRoundTrip(t *testing.T) {
	stored, version, writes := "", "", 0
	c := handoffClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/agents/me/handoff" || r.URL.RawQuery != "" || r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("bad request %s %s", r.Method, r.URL)
		}
		switch r.Method {
		case http.MethodPut:
			var in struct {
				Content    string `json:"content"`
				ContextRef string `json:"context_ref"`
			}
			body, _ := io.ReadAll(r.Body)
			if err := json.Unmarshal(body, &in); err != nil {
				t.Error(err)
			}
			if in.ContextRef != "ctx-ref" {
				t.Errorf("PUT without the writer proof: %s", body)
			}
			writes++
			stored, version = in.Content, fmt.Sprintf("nv-%d", writes)
		case http.MethodDelete:
			if r.Header.Get("If-Match") != `"`+version+`"` {
				w.WriteHeader(http.StatusPreconditionFailed)
				return
			}
			stored, version = "", ""
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if stored == "" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"agent_id": "a", "content": stored, "updated_at": "2026-12-15T06:00:00.5Z", "note_version": version})
	})
	ctx := context.Background()
	if _, found, err := c.Get(ctx); found || err != nil {
		t.Fatalf("empty get: found=%t err=%v", found, err)
	}
	first, err := c.Put(ctx, "note")
	if err != nil || first.Version != "nv-1" || !first.Verified() {
		t.Fatalf("put: %+v %v", first, err)
	}
	put, err := c.Put(ctx, "note")
	if err != nil || put.Version == first.Version {
		t.Fatalf("second put of the same content: %+v %v", put, err)
	}
	got, found, err := c.Get(ctx)
	if err != nil || !found || got != put || got.Content != "note" || got.UpdatedAt != "2026-12-15T06:00:00.5Z" {
		t.Fatalf("got %+v found=%t err=%v", got, found, err)
	}
	if err := c.Delete(ctx, first.Version); !errors.Is(err, ErrHandoffChanged) || stored == "" {
		t.Fatalf("a stale version deleted the replacement: %v", err)
	}
	if err := c.Delete(ctx, ""); err == nil || stored == "" {
		t.Fatalf("a delete without a version must send nothing: %v", err)
	}
	if err := c.Delete(ctx, put.Version); err != nil || stored != "" {
		t.Fatalf("delete: %v", err)
	}
}

func TestHandoffStaleProof(t *testing.T) {
	for _, status := range []int{http.StatusConflict, http.StatusPreconditionFailed} {
		calls := 0
		c := handoffClient(t, func(w http.ResponseWriter, r *http.Request) {
			calls++
			w.WriteHeader(status)
		})
		_, err := c.Put(context.Background(), "SECRET")
		if !errors.Is(err, ErrHandoffStale) || calls != 1 || strings.Contains(err.Error(), "SECRET") || strings.Contains(err.Error(), "ctx-ref") {
			t.Errorf("HTTP %d: err=%v calls=%d (stale refusals are final)", status, err, calls)
		}
	}
}

func TestNoteVersionsAreStrongTags(t *testing.T) {
	for v, ok := range map[string]bool{"nv-1": true, "": false, "a b": false, `a"b`: false, `a\\b`: false, "*\x7f": false, "W/x": true} {
		if got := (HandoffNote{Version: v}).Verified(); got != ok {
			t.Errorf("%q: verified=%t", v, got)
		}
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
		{http.StatusPreconditionRequired, 1, false},
		{http.StatusBadGateway, handoffAttempts, false},
	} {
		calls := 0
		c := handoffClient(t, func(w http.ResponseWriter, r *http.Request) {
			calls++
			body, _ := io.ReadAll(r.Body)
			w.WriteHeader(tc.status)
			_, _ = w.Write(body) // an echoing server must not get content into errors
		})
		err := c.Delete(context.Background(), "nv-1")
		if err == nil || errors.Is(err, ErrHandoffUnsupported) != tc.unsupported || calls != tc.calls {
			t.Errorf("HTTP %d: err=%v calls=%d", tc.status, err, calls)
		}
		if _, err := c.Put(context.Background(), "SECRET"); err == nil || strings.Contains(err.Error(), "SECRET") || strings.Contains(err.Error(), "ctx-ref") {
			t.Errorf("HTTP %d: put err=%v", tc.status, err)
		}
	}
}

func TestProvisioningHandoffFields(t *testing.T) {
	var p ProvisioningResponse
	if err := json.Unmarshal([]byte(`{"handoff":{"content":"n","updated_at":"t"},"shutdown_handoff_prompt":"s"}`), &p); err != nil {
		t.Fatal(err)
	}
	if p.Handoff != nil && p.Handoff.Verified() {
		t.Fatal("a note without note_version must be unverified")
	}
	if p.Handoff == nil || p.Handoff.Content != "n" || p.Handoff.UpdatedAt != "t" || p.ShutdownHandoffPrompt != "s" {
		t.Fatalf("%+v", p)
	}
	if got := FormatProvisioning(p, MemoryBudget{}); got != "" {
		t.Fatalf("the note must not be part of the regular prompt: %q", got)
	}
}

func TestProvisioningCarriesTheWriterProofAndNoteVersion(t *testing.T) {
	p, err := decodeProvisioning([]byte(`{"handoff":{"content":"n","updatedAt":"2026-12-15T06:00:00Z","noteVersion":"nv-7"},"handoffContextRef":"proof"}`))
	if err != nil {
		t.Fatal(err)
	}
	if p.HandoffContextRef != "proof" || p.Handoff == nil || p.Handoff.Version != "nv-7" || !p.Handoff.Verified() {
		t.Fatalf("%+v", p)
	}
	out, err := json.Marshal(p)
	if err != nil || strings.Contains(string(out), "proof") {
		t.Fatalf("the writer proof must never be serialized: %s %v", out, err)
	}
	if strings.Contains(p.LogLine(), "proof") || strings.Contains(FormatProvisioning(p, MemoryBudget{}), "proof") {
		t.Fatal("the writer proof reached a log line or the prompt")
	}
}
