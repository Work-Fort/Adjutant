// SPDX-License-Identifier: Apache-2.0

package hive

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/config"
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

func TestFetchProvisioningHappyPathAndRetry(t *testing.T) {
	var calls atomic.Int32
	payload := ProvisioningResponse{
		Agent: AgentIdentity{
			ID:      "agent-1",
			Name:    "worker-1",
			TeamID:  "team-1",
			Model:   "qwen-27b",
			Runtime: "openai",
		},
		CurrentAssignment: &CurrentAssignment{
			Role:           "backend-dev",
			Project:        "adjutant",
			WorkflowID:     "wf-9",
			LeaseExpiresAt: time.Date(2026, 12, 12, 22, 0, 0, 0, time.UTC),
		},
		Roles: []ProvisioningRoleGroup{
			{
				Priority: 0,
				Chain: []ProvisioningChainEntry{
					{
						Role: "backend-dev",
						Documents: []Document{
							{ID: "doc-leaf", Kind: "role", Title: "Go Style", Content: "Write idiomatic Go."},
						},
					},
					{
						Role: "base-eng",
						Documents: []Document{
							{ID: "doc-root", Kind: "role", Title: "Core Rules", Content: "Verify tests pass."},
						},
					},
				},
			},
		},
		Memory: []Document{
			{ID: "mem-1", Kind: "memory", Title: "Conventions", Content: "Use strict TLS 1.3."},
		},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/agents/me/provisioning" {
			http.NotFound(w, r)
			return
		}
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_ = json.NewEncoder(w).Encode(payload)
	}))
	defer srv.Close()

	got, err := FetchProvisioning(context.Background(), srv.URL, "tok", config.TLSConfig{}, 3, 5*time.Millisecond, "openai")
	if err != nil {
		t.Fatalf("FetchProvisioning failed: %v", err)
	}
	if got.Agent.Name != "worker-1" || got.Agent.Model != "qwen-27b" {
		t.Fatalf("unexpected agent: %+v", got.Agent)
	}
	if len(got.Roles) != 1 || len(got.Memory) != 1 || got.Memory[0].Title != "Conventions" {
		t.Fatalf("unexpected provisioning payload: %+v", got)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected 2 attempts, got %d", calls.Load())
	}
}

func TestFetchProvisioningFallbackOn403And404AndNoRetryOn401(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusNotFound} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/agents/me/provisioning":
				w.WriteHeader(status)
			case "/v1/agents/me":
				_, _ = w.Write([]byte(`{"Name":"fallback-agent","Runtime":"openai","Model":"qwen"}`))
			default:
				http.NotFound(w, r)
			}
		}))

		got, err := FetchProvisioning(context.Background(), srv.URL, "tok", config.TLSConfig{}, 2, 5*time.Millisecond, "openai")
		if err != nil {
			srv.Close()
			t.Fatalf("status %d fallback failed: %v", status, err)
		}
		if got.Agent.Name != "fallback-agent" || got.Agent.Model != "qwen" {
			srv.Close()
			t.Fatalf("unexpected fallback identity: %+v", got.Agent)
		}

		_, err = FetchProvisioning(context.Background(), srv.URL, "tok", config.TLSConfig{}, 2, 5*time.Millisecond, "acp")
		srv.Close()
		if !errors.Is(err, ErrRuntimeMismatch) {
			t.Fatalf("status %d expected ErrRuntimeMismatch, got %v", status, err)
		}
	}

	var calls atomic.Int32
	unauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer unauthSrv.Close()

	_, err := FetchProvisioning(context.Background(), unauthSrv.URL, "", config.TLSConfig{}, 3, 5*time.Millisecond, "openai")
	if err == nil {
		t.Fatal("expected 401 error")
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 attempt on 401, got %d", calls.Load())
	}
}

func TestFormatProvisioningOrderingAndMemoryCap(t *testing.T) {
	if got := FormatProvisioning(ProvisioningResponse{}, MemoryBudget{Agent: 16384}); got != "" {
		t.Fatalf("expected empty string for empty provisioning, got %q", got)
	}

	resp := ProvisioningResponse{
		CurrentAssignment: &CurrentAssignment{
			Role:           "lead",
			Project:        "WorkFort",
			WorkflowID:     "wf-42",
			LeaseExpiresAt: time.Date(2026, 12, 12, 23, 0, 0, 0, time.UTC),
		},
		Roles: []ProvisioningRoleGroup{
			{
				Priority: 10,
				Chain: []ProvisioningChainEntry{
					{Role: "secondary", Documents: []Document{{Title: "Sec", Content: "Secondary doc."}}},
				},
			},
			{
				Priority: 0,
				Chain: []ProvisioningChainEntry{
					{Role: "leaf", Documents: []Document{{Title: "Leaf", Content: "Leaf instructions."}}},
					{Role: "root", Documents: []Document{{Title: "Root", Content: "Root principles."}}},
				},
			},
		},
		Memory: []Document{
			{ID: "m1", Title: "Small Note", Content: "Keep replies brief."},
			{ID: "m2", Title: "Big Note", Content: strings.Repeat("x", 200)},
		},
	}

	formatted := FormatProvisioning(resp, MemoryBudget{Agent: 80})
	rootIdx := strings.Index(formatted, "### Role: root")
	leafIdx := strings.Index(formatted, "### Role: leaf")
	secIdx := strings.Index(formatted, "### Role: secondary")
	if rootIdx < 0 || leafIdx < 0 || secIdx < 0 {
		t.Fatalf("missing role headers in:\n%s", formatted)
	}
	if !(rootIdx < leafIdx && leafIdx < secIdx) {
		t.Fatalf("expected root < leaf < secondary ordering, got indices %d, %d, %d", rootIdx, leafIdx, secIdx)
	}
	if !strings.Contains(formatted, "## Current Assignment") || !strings.Contains(formatted, "wf-42") {
		t.Fatalf("missing assignment details in:\n%s", formatted)
	}
	if !strings.Contains(formatted, "### Small Note (m1)") {
		t.Fatalf("expected small memory doc inline in:\n%s", formatted)
	}
	if !strings.Contains(formatted, "### Additional Memory") || !strings.Contains(formatted, "hive memory get m2") {
		t.Fatalf("expected overflow memory index with hive command in:\n%s", formatted)
	}
	if strings.Contains(formatted, strings.Repeat("x", 200)) {
		t.Fatalf("overflow memory body should not be inlined")
	}
}

func TestFetchMeAcceptsAnyExpectedRuntime(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"Name":"worker-1","Runtime":"openai","Model":"m"}`))
	}))
	defer srv.Close()

	for _, accepted := range [][]string{nil, {""}, {"openai"}, config.RuntimeAliases} {
		if _, err := FetchMe(context.Background(), srv.URL, "tok", config.TLSConfig{}, 1, time.Millisecond, accepted...); err != nil {
			t.Errorf("accepted %q: %v", accepted, err)
		}
	}
	_, err := FetchMe(context.Background(), srv.URL, "tok", config.TLSConfig{}, 1, time.Millisecond, "native", "adjutant-native")
	if !errors.Is(err, ErrRuntimeMismatch) {
		t.Fatalf("expected ErrRuntimeMismatch, got %v", err)
	}
}
