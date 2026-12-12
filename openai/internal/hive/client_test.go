// SPDX-License-Identifier: GPL-3.0-or-later

package hive

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/openai/internal/config"
)

func TestFetchMeRetriesTransient5xxAndChecksAuth(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/agents/me" {
			http.NotFound(w, r)
			return
		}
		if got := r.Header.Get("Authorization"); got != "Bearer hive-secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if calls.Add(1) < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"Name":"worker-1","Runtime":"openai","Model":"qwen"}`))
	}))
	defer srv.Close()

	info, err := FetchMe(context.Background(), srv.URL, "hive-secret", config.TLSConfig{}, 5, 5*time.Millisecond, "openai")
	if err != nil {
		t.Fatalf("FetchMe failed: %v", err)
	}
	if info.Name != "worker-1" || info.Model != "qwen" {
		t.Fatalf("unexpected info: %+v", info)
	}
	if calls.Load() != 3 {
		t.Fatalf("expected 3 attempts, got %d", calls.Load())
	}
}

func TestFetchMeRuntimeMismatchAndNoRetryOn401(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") == "" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"Name":"worker-1","Runtime":"claude-cli","Model":"sonnet"}`))
	}))
	defer srv.Close()

	_, err := FetchMe(context.Background(), srv.URL, "", config.TLSConfig{}, 5, 5*time.Millisecond, "openai")
	if err == nil {
		t.Fatal("expected 401 error")
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 attempt on 401, got %d", calls.Load())
	}

	_, err = FetchMe(context.Background(), srv.URL, "tok", config.TLSConfig{}, 2, 5*time.Millisecond, "openai")
	if !errors.Is(err, ErrRuntimeMismatch) {
		t.Fatalf("expected ErrRuntimeMismatch, got %v", err)
	}
}
