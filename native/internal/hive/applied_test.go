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
	"sync"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/config"
)

func appliedClient(t *testing.T, h http.HandlerFunc) *AppliedProfileClient {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c, err := NewAppliedProfileClient(srv.URL+"/", "tok", config.TLSConfig{})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestAppliedProfilePut(t *testing.T) {
	var got map[string]any
	c := appliedClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut || r.URL.Path != "/v1/agents/me/applied-profile" || r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("bad request %s %s", r.Method, r.URL.Path)
		}
		if ct := r.Header.Get("Content-Type"); ct != "application/json" {
			t.Errorf("Content-Type = %q", ct)
		}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Error(err)
		}
		_, _ = fmt.Fprint(w, `{"agent_id":"a1","applied_profile_revision":7,"applied_runtime":"adjutant-native","applied_harness":"agy","applied_model":"m","applied_at":"2026-12-18T15:00:00Z","profile_revision":7,"in_sync":true}`)
	})
	status, err := c.Put(context.Background(), AppliedProfile{AppliedProfileRevision: 7, Runtime: "adjutant-native", Harness: "agy", Model: "m", Runtimes: []string{"adjutant-native"}})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"applied_profile_revision": float64(7), "runtime": "adjutant-native", "harness": "agy", "model": "m", "runtimes": []any{"adjutant-native"}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("request = %v, want %v", got, want)
	}
	if status.AgentID != "a1" || status.AppliedProfileRevision != 7 || !status.InSync || status.ProfileRevision != 7 || status.AppliedHarness != "agy" {
		t.Fatalf("status = %+v", status)
	}
}

func TestAppliedProfilePutOmitsEmptyFields(t *testing.T) {
	var raw string
	c := appliedClient(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		raw = string(b)
		w.WriteHeader(http.StatusOK)
	})
	if _, err := c.Put(context.Background(), AppliedProfile{AppliedProfileRevision: 3}); err != nil {
		t.Fatal(err)
	}
	if raw != `{"applied_profile_revision":3}` {
		t.Fatalf("body = %s", raw)
	}
}

func TestAppliedProfilePutErrors(t *testing.T) {
	for _, tc := range []struct {
		code        int
		unsupported bool
	}{
		{http.StatusNotFound, true},
		{http.StatusMethodNotAllowed, true},
		{http.StatusNotImplemented, true},
		{http.StatusInternalServerError, false},
		{http.StatusBadRequest, false},
	} {
		c := appliedClient(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(tc.code) })
		_, err := c.Put(context.Background(), AppliedProfile{AppliedProfileRevision: 1})
		if err == nil || errors.Is(err, ErrAppliedProfileUnsupported) != tc.unsupported {
			t.Errorf("HTTP %d: err = %v", tc.code, err)
		}
	}
	if _, err := appliedClient(t, func(http.ResponseWriter, *http.Request) {}).Put(context.Background(), AppliedProfile{AppliedProfileRevision: -1}); err == nil {
		t.Error("negative revision accepted")
	}
}

func TestAppliedProfilePutNetworkError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	url := srv.URL
	srv.Close()
	c, err := NewAppliedProfileClient(url, "tok", config.TLSConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Put(context.Background(), AppliedProfile{AppliedProfileRevision: 1}); err == nil {
		t.Fatal("no error for a closed server")
	}
}

type reportLog struct {
	mu    sync.Mutex
	lines []string
}

func (l *reportLog) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

func (l *reportLog) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.lines)
}

func TestAppliedReporterDedupesAndOrders(t *testing.T) {
	var mu sync.Mutex
	var sent []int64
	logs := &reportLog{}
	r := &AppliedReporter{Logf: logs.logf, Put: func(_ context.Context, a AppliedProfile) (AppliedProfileStatus, error) {
		mu.Lock()
		defer mu.Unlock()
		sent = append(sent, a.AppliedProfileRevision)
		return AppliedProfileStatus{AppliedProfileRevision: a.AppliedProfileRevision, ProfileRevision: a.AppliedProfileRevision, InSync: true}, nil
	}}
	ctx := context.Background()
	r.Report(ctx, AppliedProfile{AppliedProfileRevision: 0}) // never reported
	r.Report(ctx, AppliedProfile{AppliedProfileRevision: 5, Model: "a"})
	r.Wait()
	r.Report(ctx, AppliedProfile{AppliedProfileRevision: 5, Model: "a"}) // same: skipped
	r.Wait()
	r.Report(ctx, AppliedProfile{AppliedProfileRevision: 6, Model: "b"})
	r.Wait()
	r.Report(ctx, AppliedProfile{AppliedProfileRevision: 5, Model: "a"}) // older: skipped
	r.Wait()
	if fmt.Sprint(sent) != "[5 6]" {
		t.Fatalf("sent = %v", sent)
	}
	if logs.count() != 0 {
		t.Fatalf("logs = %v", logs.lines)
	}
	var nilReporter *AppliedReporter
	nilReporter.Report(ctx, AppliedProfile{AppliedProfileRevision: 1})
	nilReporter.Wait()
}

// Resend repeats the last report (a skipped revision) but never an older one.
func TestAppliedReporterResend(t *testing.T) {
	var mu sync.Mutex
	var sent []int64
	r := &AppliedReporter{Logf: (&reportLog{}).logf, Put: func(_ context.Context, a AppliedProfile) (AppliedProfileStatus, error) {
		mu.Lock()
		defer mu.Unlock()
		sent = append(sent, a.AppliedProfileRevision)
		return AppliedProfileStatus{AppliedProfileRevision: a.AppliedProfileRevision, ProfileRevision: 7}, nil
	}}
	ctx := context.Background()
	r.Report(ctx, AppliedProfile{AppliedProfileRevision: 6, Model: "b"})
	r.Wait()
	r.Resend(ctx, AppliedProfile{AppliedProfileRevision: 6, Model: "b"}) // same: sent again
	r.Wait()
	r.Resend(ctx, AppliedProfile{AppliedProfileRevision: 5, Model: "a"}) // older: skipped
	r.Resend(ctx, AppliedProfile{AppliedProfileRevision: 0})             // never reported
	r.Wait()
	if fmt.Sprint(sent) != "[6 6]" {
		t.Fatalf("sent = %v", sent)
	}
	var nilReporter *AppliedReporter
	nilReporter.Resend(ctx, AppliedProfile{AppliedProfileRevision: 1})
}

func TestAppliedReporterFailOpen(t *testing.T) {
	calls := 0
	logs := &reportLog{}
	r := &AppliedReporter{Logf: logs.logf, Timeout: 20 * time.Millisecond, Put: func(ctx context.Context, a AppliedProfile) (AppliedProfileStatus, error) {
		calls++
		switch calls {
		case 1:
			<-ctx.Done() // timeout
			return AppliedProfileStatus{}, ctx.Err()
		case 2:
			return AppliedProfileStatus{}, errors.New("put applied profile: HTTP 500")
		case 3:
			return AppliedProfileStatus{}, ErrAppliedProfileUnsupported
		}
		t.Errorf("reported after Hive said it has no endpoint")
		return AppliedProfileStatus{}, nil
	}}
	ctx := context.Background()
	start := time.Now()
	r.Report(ctx, AppliedProfile{AppliedProfileRevision: 1})
	if time.Since(start) > 10*time.Millisecond {
		t.Fatal("Report blocked")
	}
	r.Wait()
	r.Report(ctx, AppliedProfile{AppliedProfileRevision: 1}) // failed before: sent again
	r.Wait()
	r.Report(ctx, AppliedProfile{AppliedProfileRevision: 2})
	r.Wait()
	r.Report(ctx, AppliedProfile{AppliedProfileRevision: 3})
	r.Wait()
	if calls != 3 {
		t.Fatalf("calls = %d", calls)
	}
	if logs.count() != 3 {
		t.Fatalf("logs = %v", logs.lines)
	}
}

func TestNewAppliedReporterWithoutHive(t *testing.T) {
	if NewAppliedReporter("", "", config.TLSConfig{}, t.Logf) != nil {
		t.Fatal("reporter without a Hive URL")
	}
}

// A report whose runtimes changed is a new report, not a duplicate.
func TestAppliedReporterRuntimesChange(t *testing.T) {
	var sent []AppliedProfile
	r := &AppliedReporter{
		Put: func(_ context.Context, a AppliedProfile) (AppliedProfileStatus, error) {
			sent = append(sent, a)
			return AppliedProfileStatus{InSync: true}, nil
		},
		Logf: t.Logf,
	}
	ctx := context.Background()
	r.Report(ctx, AppliedProfile{AppliedProfileRevision: 2, Runtimes: []string{"adjutant-native"}})
	r.Wait()
	r.Report(ctx, AppliedProfile{AppliedProfileRevision: 2, Runtimes: []string{"adjutant-native"}})
	r.Wait()
	r.Report(ctx, AppliedProfile{AppliedProfileRevision: 2, Runtimes: []string{"adjutant-native", "other"}})
	r.Wait()
	if len(sent) != 2 {
		t.Fatalf("sent %d reports, want 2: %+v", len(sent), sent)
	}
}
