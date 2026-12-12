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

	"github.com/Work-Fort/Adjutant/acp/internal/config"
)

func TestFetchMeRetriesAndDetectsMismatch(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) < 2 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_, _ = w.Write([]byte(`{"Name":"acp-worker","Runtime":"acp"}`))
	}))
	defer srv.Close()

	info, err := FetchMe(context.Background(), srv.URL, "tok", config.TLSConfig{}, 3, 5*time.Millisecond, "acp")
	if err != nil {
		t.Fatalf("FetchMe: %v", err)
	}
	if info.Name != "acp-worker" {
		t.Fatalf("unexpected info: %+v", info)
	}

	_, err = FetchMe(context.Background(), srv.URL, "tok", config.TLSConfig{}, 1, 5*time.Millisecond, "openai")
	if !errors.Is(err, ErrRuntimeMismatch) {
		t.Fatalf("expected ErrRuntimeMismatch, got %v", err)
	}
}
