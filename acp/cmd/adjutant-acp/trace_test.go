// SPDX-License-Identifier: Apache-2.0

package main

import (
	"crypto/rand"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/acp/internal/flowclient"
	a "github.com/Work-Fort/Proto/gen/go/workfort/adjutant/v1"
	f "github.com/Work-Fort/Proto/gen/go/workfort/flow/v1"
	"github.com/Work-Fort/Proto/wire"
)

func TestSyntheticWorkerTrace(t *testing.T) {
	for _, interrupt := range []bool{false, true} {
		t.Run(fmt.Sprint("interrupt=", interrupt), func(t *testing.T) {
			var events []*a.WorkerTraceEvent
			capability := rand.Text()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				data, _ := io.ReadAll(r.Body)
				var req f.AppendWorkerTraceRequest
				if r.Header.Get("X-Flow-Trace-Capability") != capability || wire.Unmarshal(data, &req) != nil || len(req.Events) != 1 {
					t.Error("bad append")
					return
				}
				if strings.Contains(string(data), capability) || strings.Contains(string(data), "CANARY") {
					t.Error("leaked sensitive text")
				}
				events = append(events, req.Events[0])
				b, _ := wire.Marshal(&f.AppendWorkerTraceResponse{AcceptedThroughSeq: int64(len(events))})
				w.Write(b)
			}))
			defer srv.Close()
			tr := flowclient.NewTrace(t.Context(), "wi_fake", `{"enabled":true,"attempt_id":"synthetic"}`, capability, func(s string) bool { return strings.Contains(s, "CANARY") }, func() (*flowclient.Client, error) { return flowclient.New(flowclient.Config{URL: srv.URL}) })
			if tr == nil {
				t.Fatal("capture disabled")
			}
			defer tr.Close()
			tr.Start("acp", "local", "model-a", "Fix Sum")
			for _, s := range os.Environ() {
				if strings.Contains(s, capability) {
					t.Fatal("capability in child environment")
				}
			}
			commands := []string{"go test ./pkg/sum", "sed -i 's/a+b-1/a+b/' pkg/sum/sum.go", "go test ./pkg/sum"}
			reader := newUpdateReader(t.Context(), nil)
			reader.trace = &sessionTrace{sink: tr, handIn: "review"}
			send := func(update string) { reader.read([]byte(`{"sessionId":"s","update":` + update + `}`)) }
			for i, command := range commands {
				send(fmt.Sprintf(`{"sessionUpdate":"tool_call","toolCallId":"id%d","name":"Bash","kind":"execute"}`, i))
				send(fmt.Sprintf(`{"sessionUpdate":"tool_call_update","toolCallId":"id%d","rawInput":{"command":%q}}`, i, command))
				if i == 2 && interrupt {
					tr.Flush()
					break
				}
				if i == 0 {
					send(`{"sessionUpdate":"tool_call_update","toolCallId":"id0","rawOutput":"CAN"}`)
					send(`{"sessionUpdate":"tool_call_update","toolCallId":"id0","rawOutput":{"output":"ARY","exit_code":1},"status":"failed"}`)
				} else {
					send(fmt.Sprintf(`{"sessionUpdate":"tool_call_update","toolCallId":"id%d","rawOutput":{"exit_code":0},"status":"completed"}`, i))
				}
			}
			send(`{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"CANARY"}}`)
			send(`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Tests "}}`)
			send(`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"pass."}}`)
			reader.trace.finish()
			tr.Close()
			want := 9
			if interrupt {
				want = 6
			}
			if len(events) != want {
				t.Fatalf("got %d events, want %d", len(events), want)
			}
			for i, e := range events {
				if e.Seq != int64(i+1) || e.AttemptId != "synthetic" {
					t.Fatal("gap")
				}
			}
			for i, cmd := range commands {
				c := events[1+2*i].GetToolCall()
				if c.GetCallId() == "" || c.GetArguments().GetFields()["command"].GetStringValue() != cmd {
					t.Fatalf("missing args %d", i)
				}
				if i == 2 && interrupt {
					return
				}
				result := events[2+2*i].GetToolResult()
				if result.GetCallId() != c.CallId || result.GetError() != (i == 0) || result.ExitCode == nil || (result.GetExitCode() != 0) != (i == 0) {
					t.Fatal("bad result")
				}
			}
			if !events[2].GetToolResult().GetMarkers().GetRedacted() || events[7].GetFinalAnswer().GetText() != "Tests pass." || events[8].GetEnd().GetStatus() != a.WorkerTraceEndStatus_WORKER_TRACE_END_STATUS_COMPLETE {
				t.Fatal("incomplete")
			}
		})
	}
}

func TestTraceMissingEvidenceLeavesPartialPrefix(t *testing.T) {
	for name, updates := range map[string][]string{
		"no arguments": {
			`{"sessionUpdate":"tool_call","name":"Bash","toolCallId":"id1","rawInput":{}}`,
			`{"sessionUpdate":"tool_call_update","toolCallId":"id1","status":"completed","rawOutput":"ok"}`,
		},
		"malformed chunk": {
			`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"first"}}`,
			`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":42}}`,
			`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"last"}}`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			var events []*a.WorkerTraceEvent
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				data, _ := io.ReadAll(r.Body)
				var req f.AppendWorkerTraceRequest
				if wire.Unmarshal(data, &req) != nil {
					t.Error("bad append")
					return
				}
				events = append(events, req.Events...)
				b, _ := wire.Marshal(&f.AppendWorkerTraceResponse{AcceptedThroughSeq: int64(len(events))})
				w.Write(b)
			}))
			defer srv.Close()
			tr := flowclient.NewTrace(t.Context(), "wi_fake", `{"enabled":true,"attempt_id":"synthetic"}`, rand.Text(), func(s string) bool { return strings.Contains(s, "CANARY") }, func() (*flowclient.Client, error) { return flowclient.New(flowclient.Config{URL: srv.URL}) })
			tr.Start("acp", "local", "CANARY", "task")
			reader := newUpdateReader(t.Context(), nil)
			reader.trace = &sessionTrace{sink: tr}
			for _, u := range updates {
				reader.read([]byte(`{"sessionId":"s","update":` + u + `}`))
			}
			reader.trace.finish()
			tr.Close()
			if len(events) != 1 || events[0].GetStart().GetProvider() != "local" || events[0].GetStart().GetModel() != "" {
				t.Fatal("expected only the sanitized start, no result, final or complete end")
			}
		})
	}
}
