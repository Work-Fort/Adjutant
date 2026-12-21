// SPDX-License-Identifier: Apache-2.0

package flowclient

import (
	"bytes"

	"crypto/rand"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	a "github.com/Work-Fort/Proto/gen/go/workfort/adjutant/v1"
	f "github.com/Work-Fort/Proto/gen/go/workfort/flow/v1"
	"github.com/Work-Fort/Proto/wire"
)

const enabledTrace = `{"enabled":true,"attempt_id":"att_golden"}`

func synthetic(t *testing.T, config string, handler http.HandlerFunc) *Trace {
	t.Helper()
	cap := rand.Text()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/items/wi_fake/traces" || r.Method != "POST" || r.Header.Get("X-Flow-Trace-Capability") != cap || r.Header.Get("Authorization") != "Bearer shared" {
			t.Error("unexpected request or identity")
		}
		b, _ := io.ReadAll(r.Body)
		if len(b) > 1<<20 || bytes.Contains(b, []byte(cap)) || bytes.Contains(b, []byte("CANARY")) {
			t.Error("unsafe body")
		}
		r.Body = io.NopCloser(bytes.NewReader(b))
		handler(w, r)
	}))
	t.Cleanup(server.Close)
	tr := NewTrace(t.Context(), "wi_fake", config, cap, func(s string) bool { return strings.Contains(s, "CANARY") }, func() (*Client, error) { return New(Config{URL: server.URL, Token: "shared"}) })
	if tr == nil {
		t.Fatal("disabled")
	}
	t.Cleanup(tr.Close)
	return tr
}

func TestTraceOptIn(t *testing.T) {
	t.Setenv("ADJUTANT_WORKER_TRACE_JSON", enabledTrace)
	if WorkerTrace(t.Context(), "wi_fake", func(string) bool { return false }) != nil {
		t.Fatal("production capability")
	}
	for _, raw := range []string{"", `{}`, `{"enabled":true}`, `{"attempt_id":"a"}`, `{"enabled":true,"attempt_id":"a","max_bytes":-1}`, `{"enabled":true,"attempt_id":"a","url":"ignored"}`, `{"enabled":true,"attempt_id":"../a"}`, `{`} {
		if NewTrace(t.Context(), "wi_fake", raw, rand.Text(), func(string) bool { return false }, func() (*Client, error) { t.Fatal("unexpected client"); return nil, nil }) != nil {
			t.Error("invalid config enabled")
		}
	}
}

func ack(w http.ResponseWriter, n int64) {
	b, _ := wire.Marshal(&f.AppendWorkerTraceResponse{AcceptedThroughSeq: n})
	w.Write(b)
}
func TestTraceTerminal(t *testing.T) {
	for _, test := range []struct {
		name   string
		status int
		body   string
	}{
		{"wrong capability", 403, ""}, {"closed", 410, ""}, {"limit", 413, `{"accepted_through_seq":"0"}`}, {"gap", 409, `{"code":"WORKER_TRACE_ERROR_CODE_GAP"}`}, {"conflict", 409, `{"code":"WORKER_TRACE_ERROR_CODE_CONFLICT"}`}, {"redirect", 307, ""}, {"malformed", 200, "?"}, {"ahead", 200, `{"accepted_through_seq":"2"}`}, {"behind", 200, `{}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			var calls atomic.Int32
			tr := synthetic(t, enabledTrace, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Location", "/redirect")
				w.WriteHeader(test.status)
				io.WriteString(w, test.body)
			})
			tr.Start("native", "local", "model-a", "task")
			tr.Finish("done")
			tr.Close()
			if calls.Load() != 1 {
				t.Fatal("continued past rejection")
			}
		})
	}
}

func TestTraceGoldenRetry(t *testing.T) {
	// Verify the dependency's actual fixture, including oneofs and optional zero.
	dir, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", "github.com/Work-Fort/Proto").Output()
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(strings.TrimSpace(string(dir)), "wire/testdata/worker_trace_v1_fail_fix_pass.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.Split(bytes.TrimSpace(b), []byte("\n"))
	var first []byte
	var n int
	tr := synthetic(t, enabledTrace, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if first == nil {
			first = raw
			w.WriteHeader(503)
			return
		}
		if n == 0 && !bytes.Equal(first, raw) {
			t.Error("retry changed")
		}
		var req f.AppendWorkerTraceRequest
		if wire.Unmarshal(raw, &req) != nil || req.AttemptId != "att_golden" || len(req.Events) != 1 {
			t.Error("bad batch")
			return
		}
		got, _ := wire.Marshal(req.Events[0])
		if n >= len(lines) || !bytes.Equal(lines[n], got) {
			t.Error("golden mismatch")
		}
		n++
		ack(w, int64(n))
	})
	for _, line := range lines {
		var e a.WorkerTraceEvent
		if err := wire.Unmarshal(line, &e); err != nil {
			t.Fatal(err)
		}
		tr.emit(&e)
	}
	tr.Close()
	if n != len(lines) {
		t.Fatal("missing events")
	}
}

func TestTraceSanitizedQueue(t *testing.T) {
	var events []*a.WorkerTraceEvent
	tr := synthetic(t, enabledTrace, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req f.AppendWorkerTraceRequest
		wire.Unmarshal(raw, &req)
		events = append(events, req.Events...)
		ack(w, int64(len(events)))
	})
	tr.Start("acp", "local", "model-a", "token: CANARY")
	tr.Call("Bash", []byte(`{"command":"go test ./...","nested":[{"key":"CANARY"}]}`))
	tr.Result("CANARY", true, nil)
	tr.Call("bash", []byte(`{"command":"cat ~/.ssh/id_rsa"}`))
	tr.Result("file contents", false, nil)
	tr.Call("bash", []byte(`{"command":"go test ./..."}`))
	tr.Result(strings.Repeat("x", 70000), false, nil)
	tr.Finish(tr.capability)
	tr.Close()
	if len(events) != 9 || events[1].GetToolCall().Arguments != nil || events[4].GetToolResult().Text != "[REDACTED]" || !events[6].GetToolResult().Markers.GetTruncated() || !events[7].GetFinalAnswer().Markers.GetRedacted() || events[8].GetEnd().GetReason() != "truncated" {
		t.Error("missing markers")
	}
}

func TestTraceBudgetAndTimeout(t *testing.T) {
	tr := synthetic(t, `{"enabled":true,"attempt_id":"tiny","max_bytes":"1"}`, func(http.ResponseWriter, *http.Request) { t.Error("over budget") })
	tr.Start("native", "local", "model-a", "task")
	tr.Close()
	tr = synthetic(t, enabledTrace, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	})
	start := time.Now()
	tr.Start("acp", "local", "model-a", "task")
	tr.Flush()
	tr.Close()
	if time.Since(start) > time.Second {
		t.Error("worker blocked")
	}
}

func TestTraceRework(t *testing.T) {
	first, second := rand.Text(), rand.Text()
	var requests, accepted atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("Authorization") != "Bearer shared" {
			t.Error("identity changed")
		}
		cap := r.Header.Get("X-Flow-Trace-Capability")
		if r.Method == http.MethodGet {
			if cap != "" {
				t.Error("capability on read")
			}
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var req f.AppendWorkerTraceRequest
		if wire.Unmarshal(raw, &req) != nil || len(req.Events) != 1 || req.Events[0].AttemptId != req.AttemptId || req.Events[0].Seq != 1 {
			t.Error("reused attempt state")
			return
		}
		if req.AttemptId == "first" && cap == first {
			w.WriteHeader(410)
			return
		}
		if req.AttemptId != "second" || cap != second {
			w.WriteHeader(403)
			return
		}
		accepted.Add(1)
		ack(w, 1)
	}))
	defer server.Close()
	c, _ := New(Config{URL: server.URL, Token: "shared"})
	client := func() (*Client, error) { return c, nil }
	for _, run := range []struct{ id, cap string }{{"first", first}, {"second", first}, {"second", second}} {
		tr := NewTrace(t.Context(), "wi_fake", `{"enabled":true,"attempt_id":"`+run.id+`"}`, run.cap, func(string) bool { return false }, client)
		tr.Start("acp", "local", "model-a", "test")
		tr.Close()
	}
	if _, err := c.do(t.Context(), "GET", "/v1/items/wi_fake/traces", nil, nil, 200); err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 4 || accepted.Load() != 1 {
		t.Fatal("retry or shared state")
	}
}
