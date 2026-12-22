// SPDX-License-Identifier: Apache-2.0

package acpclient

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/modelwatch"
)

// fixtureLine is an ACP message of the agent from a synthetic, redacted
// fixture. _call names the request a response answers, and _requested the
// operator's selection it carries; neither is part of the protocol.
type fixtureLine struct {
	rpcEnvelope
	Call      string `json:"_call"`
	Requested string `json:"_requested"`
}

// TestModelSignalFixtures replays testdata/modelsignals through the client's
// reader and a modelwatch.Watcher wired as the runner wires them, and checks
// the events. No agent or model runs.
func TestModelSignalFixtures(t *testing.T) {
	files, err := filepath.Glob("testdata/modelsignals/*.jsonl")
	if err != nil || len(files) == 0 {
		t.Fatalf("no fixtures: %v", err)
	}
	for _, file := range files {
		t.Run(strings.TrimSuffix(filepath.Base(file), ".jsonl"), func(t *testing.T) {
			f, err := os.Open(file)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			scanner := bufio.NewScanner(f)
			scanner.Buffer(nil, 1<<20)
			if !scanner.Scan() {
				t.Fatal("empty fixture")
			}
			var head struct {
				Requested string   `json:"requested"`
				Expect    []string `json:"expect"`
			}
			if err := json.Unmarshal(scanner.Bytes(), &head); err != nil {
				t.Fatal(err)
			}

			var got []string
			var events []modelwatch.Event
			w := modelwatch.New(func(e modelwatch.Event) {
				events = append(events, e)
				got = append(got, string(e.Category)+":"+e.Observed)
			})
			w.SetClock(func() time.Time { return time.Unix(0, 0) })
			c := &Client{calls: map[string]*pendingCall{}}
			c.SetModelSignalFunc(w.Observed)

			for scanner.Scan() {
				var line fixtureLine
				if err := json.Unmarshal(scanner.Bytes(), &line); err != nil {
					t.Fatalf("%s: %v", scanner.Text(), err)
				}
				if line.Call == "" {
					c.dispatch(line.rpcEnvelope)
					continue
				}
				call := &pendingCall{method: line.Call, prompt: line.Call == "session/prompt", done: make(chan struct{})}
				if line.Requested != "" {
					call.selection = modelSelection{requested: line.Requested, Value: line.Requested}
				}
				id := idKey(line.ID)
				c.calls[id] = call
				if call.prompt {
					w.TurnStarted()
				}
				c.dispatch(line.rpcEnvelope)
				var callErr error
				if e := call.response.Error; e != nil {
					callErr = &CallError{Method: line.Call, Code: e.Code, Message: e.Message, Kind: e.Kind}
				}
				switch {
				case callErr != nil:
					w.CallFailed(ErrorKind(callErr))
				case line.Call == "session/new":
					var r struct {
						SessionID string `json:"sessionId"`
					}
					_ = json.Unmarshal(line.Result, &r)
					c.session.id = r.SessionID
					w.SessionStarted(r.SessionID, head.Requested, "")
				case line.Call == "session/set_config_option":
					if _, model, reported := c.ModelIdentity(); reported {
						w.Observed(model)
					}
				case call.prompt:
					var r struct {
						StopReason string `json:"stopReason"`
					}
					_ = json.Unmarshal(line.Result, &r)
					w.TurnEnded(r.StopReason)
				}
			}
			if err := scanner.Err(); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, head.Expect) && (len(got) > 0 || len(head.Expect) > 0) {
				t.Fatalf("events %q, want %q", got, head.Expect)
			}
			for _, e := range events {
				// Only allowlisted IDs, a category, a time and a correlation.
				for _, v := range []string{e.Requested, e.Observed} {
					if v != modelwatch.Unknown && modelwatch.ID(v) != v {
						t.Fatalf("not allowlisted: %q", v)
					}
				}
				if strings.Contains(e.String(), "REDACTED") || e.Session != "sess-0001" {
					t.Fatalf("event %q", e.String())
				}
			}
		})
	}
}

func TestErrorKind(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{nil, ""},
		{os.ErrNotExist, ""},
		{&CallError{Method: "session/set_config_option", Code: -32602}, "model_not_found"},
		{&CallError{Method: "session/set_model", Code: -32602}, "model_not_found"},
		{&CallError{Method: "session/prompt", Code: -32602}, ""},
		{&CallError{Method: "session/prompt", Code: -32003, Kind: "rate_limit"}, "rate_limit"},
		{&CallError{Method: "session/prompt", Code: -32603, Kind: "model_not_found"}, "model_not_found"},
	} {
		if got := ErrorKind(tc.err); got != tc.want {
			t.Errorf("ErrorKind(%v) = %q, want %q", tc.err, got, tc.want)
		}
	}
}

// TestNoFallbackConsent guards that the runner never accepts a provider's
// offer to retry a refused request on another model: claude-agent-acp only
// sends that dialog (elicitation/create) to clients declaring elicitation,
// and the runner answers any such request with "method not supported".
func TestNoFallbackConsent(t *testing.T) {
	for _, workers := range []bool{true, false} {
		raw, _ := json.Marshal(AsyncTaskCapabilities(workers))
		for _, word := range []string{"elicitation", "notices", "sessionFailure"} {
			if strings.Contains(string(raw), word) {
				t.Fatalf("capabilities declare %s: %s", word, raw)
			}
		}
	}
}
