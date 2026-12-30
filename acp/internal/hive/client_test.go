// SPDX-License-Identifier: Apache-2.0

package hive

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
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

func TestFetchProvisioningHappyPathAndRetry(t *testing.T) {
	var calls atomic.Int32
	payload := ProvisioningResponse{
		Agent: AgentIdentity{
			ID:      "agent-2",
			Name:    "acp-worker",
			TeamID:  "team-1",
			Runtime: "acp",
		},
		CurrentAssignment: &CurrentAssignment{
			Role:           "acp-eng",
			Project:        "adjutant",
			WorkflowID:     "wf-7",
			LeaseExpiresAt: time.Date(2026, 12, 12, 22, 0, 0, 0, time.UTC),
		},
		Roles: []ProvisioningRoleGroup{
			{
				Priority: 0,
				Chain: []ProvisioningChainEntry{
					{
						Role: "acp-eng",
						Documents: []Document{
							{ID: "doc-leaf", Kind: "role", Title: "ACP Rules", Content: "Use ACP stdio cleanly."},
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
			{ID: "mem-1", Kind: "memory", Title: "Notes", Content: "Check /state mount."},
		},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/agents/me/provisioning" {
			http.NotFound(w, r)
			return
		}
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(payload)
	}))
	defer srv.Close()

	got, err := FetchProvisioning(context.Background(), srv.URL, "tok", config.TLSConfig{}, 3, 5*time.Millisecond, "acp")
	if err != nil {
		t.Fatalf("FetchProvisioning failed: %v", err)
	}
	if got.Agent.Name != "acp-worker" || len(got.Roles) != 1 || len(got.Memory) != 1 {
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
				_, _ = w.Write([]byte(`{"Name":"acp-fallback","Runtime":"acp"}`))
			default:
				http.NotFound(w, r)
			}
		}))

		got, err := FetchProvisioning(context.Background(), srv.URL, "tok", config.TLSConfig{}, 2, 5*time.Millisecond, "acp")
		if err != nil {
			srv.Close()
			t.Fatalf("status %d fallback failed: %v", status, err)
		}
		if got.Agent.Name != "acp-fallback" {
			srv.Close()
			t.Fatalf("unexpected fallback identity: %+v", got.Agent)
		}

		_, err = FetchProvisioning(context.Background(), srv.URL, "tok", config.TLSConfig{}, 2, 5*time.Millisecond, "openai")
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

	_, err := FetchProvisioning(context.Background(), unauthSrv.URL, "", config.TLSConfig{}, 3, 5*time.Millisecond, "acp")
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
			WorkflowID:     "wf-99",
			LeaseExpiresAt: time.Date(2026, 12, 12, 23, 0, 0, 0, time.UTC),
		},
		Roles: []ProvisioningRoleGroup{
			{
				Priority: 5,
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
	if !strings.Contains(formatted, "## Current Assignment") || !strings.Contains(formatted, "wf-99") {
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

// A runner that booted on the full answer reads 403 as a revocation; 401 and
// 403 are authorization rejections, 503 and network errors are not.
func TestRefreshProvisioningDoesNotFallBackOn403(t *testing.T) {
	var status atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/agents/me/provisioning":
			w.WriteHeader(int(status.Load()))
		case "/v1/agents/me":
			_, _ = w.Write([]byte(`{"Name":"acp-fallback","Runtime":"acp"}`))
		}
	}))
	defer srv.Close()

	status.Store(http.StatusForbidden)
	got, err := FetchProvisioningFor(context.Background(), srv.URL, "tok", config.TLSConfig{}, 1, time.Millisecond, ProvisioningQuery{})
	if err != nil || !got.ScopeFallback {
		t.Fatalf("boot fetch: %+v, %v; want the scope fallback", got, err)
	}
	for _, tc := range []struct {
		status   int
		rejected bool
	}{{http.StatusForbidden, true}, {http.StatusUnauthorized, true}, {http.StatusServiceUnavailable, false}} {
		status.Store(int32(tc.status))
		_, err := RefreshProvisioningFor(context.Background(), srv.URL, "tok", config.TLSConfig{}, 2, time.Millisecond, ProvisioningQuery{})
		if err == nil || AuthorizationRejected(err) != tc.rejected {
			t.Errorf("status %d: err %v, rejected=%v, want %v", tc.status, err, AuthorizationRejected(err), tc.rejected)
		}
	}
	srv.Close()
	_, err = RefreshProvisioningFor(context.Background(), srv.URL, "tok", config.TLSConfig{}, 1, time.Millisecond, ProvisioningQuery{})
	if err == nil || AuthorizationRejected(err) {
		t.Errorf("unreachable: err %v must not be an authorization rejection", err)
	}
}

// A 401 or 403 whose body is cut off is still a rejection: it is not retried
// (a retry could get a 200 and erase it) and never falls back to /v1/agents/me.
func TestRefreshProvisioningTruncatedRejection(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			var provisioning, me atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/agents/me/provisioning":
					provisioning.Add(1)
					w.Header().Set("Content-Length", "100")
					w.WriteHeader(status)
					_, _ = w.Write([]byte("short")) // the server drops the connection
				case "/v1/agents/me":
					me.Add(1)
					_, _ = w.Write([]byte(`{"Name":"acp-fallback","Runtime":"acp"}`))
				}
			}))
			defer srv.Close()
			_, err := RefreshProvisioningFor(context.Background(), srv.URL, "tok", config.TLSConfig{}, 3, time.Millisecond, ProvisioningQuery{})
			if !AuthorizationRejected(err) {
				t.Fatalf("err %v, want an authorization rejection", err)
			}
			if n := provisioning.Load(); n != 1 {
				t.Errorf("%d provisioning requests, want 1 (no retry)", n)
			}
			if n := me.Load(); n != 0 {
				t.Errorf("%d /v1/agents/me requests, want 0", n)
			}
		})
	}
}
