// SPDX-License-Identifier: Apache-2.0

package hive

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	hivev1 "github.com/Work-Fort/Proto/gen/go/workfort/hive/v1"
)

// watchPause runs a watcher against handler and returns the delivered states and
// the log.
func watchPause(t *testing.T, handler http.HandlerFunc) (<-chan *hivev1.AgentPauseState, func() string) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	states := make(chan *hivev1.AgentPauseState, 16)
	var revision atomic.Uint64
	var mu sync.Mutex
	var log strings.Builder
	w, err := NewPauseWatcher(PauseWatcherOptions{
		BaseURL: srv.URL + "/", Token: "tok",
		Revision: revision.Load,
		Deliver: func(_ context.Context, st *hivev1.AgentPauseState) {
			revision.Store(st.GetRevision())
			states <- st
		},
		Logf: func(format string, args ...any) {
			mu.Lock()
			defer mu.Unlock()
			log.WriteString(strings.TrimSpace(format) + "\n")
			for _, a := range args {
				if s, ok := a.(string); ok {
					log.WriteString(s + "\n")
				}
			}
		},
		MinBackoff: 5 * time.Millisecond, MaxBackoff: 20 * time.Millisecond, MinPoll: 5 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); w.Run(ctx) }()
	t.Cleanup(func() { // before srv.Close, which waits for open polls
		cancel()
		<-done
	})
	return states, func() string { mu.Lock(); defer mu.Unlock(); return log.String() }
}

func nextState(t *testing.T, states <-chan *hivev1.AgentPauseState) *hivev1.AgentPauseState {
	t.Helper()
	select {
	case st := <-states:
		return st
	case <-time.After(5 * time.Second):
		t.Fatal("no pause state delivered")
		return nil
	}
}

func TestPauseWatcherFollowsRevisions(t *testing.T) {
	var polls atomic.Int32
	states, _ := watchPause(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/agents/me/pause/watch" || r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("request %s %s", r.Method, r.URL)
		}
		after := r.URL.Query().Get("after_revision")
		n := polls.Add(1)
		switch {
		case n == 1 && after == "0":
			_, _ = w.Write([]byte(`{"paused":true,"mode":"AGENT_PAUSE_MODE_IMMEDIATE","revision":"9007199254740993","last_stop_revision":"9007199254740993"}`))
		case n == 2: // the wait ended: the same state again
			_, _ = w.Write([]byte(`{"paused":true,"mode":"AGENT_PAUSE_MODE_IMMEDIATE","revision":"9007199254740993"}`))
		case n == 3:
			w.WriteHeader(http.StatusNoContent)
		case n == 4: // an outage
			http.Error(w, "down", http.StatusServiceUnavailable)
		case n == 5 && after == "9007199254740993":
			_, _ = w.Write([]byte(`{"revision":"9007199254740994","last_stop_revision":"9007199254740993"}`))
		default:
			<-r.Context().Done()
		}
	})
	if st := nextState(t, states); !st.GetPaused() || st.GetRevision() != 9007199254740993 ||
		st.GetMode() != hivev1.AgentPauseMode_AGENT_PAUSE_MODE_IMMEDIATE {
		t.Fatalf("state %v", st)
	}
	if st := nextState(t, states); st.GetPaused() || st.GetLastStopRevision() != 9007199254740993 {
		t.Fatalf("state %v", st)
	}
}

func TestPauseWatcherRefusesRedirectsAndBrokenAnswers(t *testing.T) {
	var leaked atomic.Bool
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		leaked.Store(true)
		_, _ = w.Write([]byte(`{"revision":"99"}`))
	}))
	defer other.Close()
	var polls atomic.Int32
	answers := []string{
		`not json`,
		`{"paused":"odd","mode":"AGENT_PAUSE_MODE_AFTER_TURN","revision":"7"}`,
		`{"mode":"AGENT_PAUSE_MODE_AFTER_TURN","revision":"7"}`,
		`{"paused":true,"revision":"odd"}`,
	}
	states, log := watchPause(t, func(w http.ResponseWriter, r *http.Request) {
		switch n := int(polls.Add(1)); {
		case n == 1:
			http.Redirect(w, r, other.URL, http.StatusFound)
		case n-2 < len(answers):
			_, _ = w.Write([]byte(answers[n-2]))
		case n-2 == len(answers): // a mode of a newer Hive still pauses
			_, _ = w.Write([]byte(`{"paused":true,"mode":"AGENT_PAUSE_MODE_NEW","revision":"8"}`))
		default:
			<-r.Context().Done()
		}
	})
	if st := nextState(t, states); !st.GetPaused() || st.GetRevision() != 8 {
		t.Fatalf("state %v", st)
	}
	if leaked.Load() {
		t.Fatal("the watcher followed a redirect")
	}
	if strings.Contains(log(), "127.0.0.1") {
		t.Fatalf("the log names the host:\n%s", log())
	}
}

func TestPauseWatcherBacksOff(t *testing.T) {
	for name, answer := range map[string]http.HandlerFunc{
		"older Hive":     http.NotFound,
		"instant answer": func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{}`)) },
	} {
		t.Run(name, func(t *testing.T) {
			var polls atomic.Int32
			states, _ := watchPause(t, func(w http.ResponseWriter, r *http.Request) { polls.Add(1); answer(w, r) })
			time.Sleep(200 * time.Millisecond)
			if n := polls.Load(); n < 2 || n > 60 || len(states) != 0 {
				t.Fatalf("%d polls, %d states", n, len(states))
			}
		})
	}
}

func TestProvisioningAgentPause(t *testing.T) {
	for body, want := range map[string]string{
		`{}`:                   "none",
		`{"agent_pause":null}`: "none",
		`{"agent_pause":{}}`:   "running",
		`{"agent_pause":{"mode":"AGENT_PAUSE_MODE_IMMEDIATE","revision":"3"}}`:               "none",
		`{"agent_pause":{"paused":true,"mode":"AGENT_PAUSE_MODE_AFTER_TURN","revision":3}}`:  "paused",
		`{"agent_pause":{"paused":true,"mode":"AGENT_PAUSE_MODE_NEW","revision":"3"}}`:       "paused",
		`{"agent_pause":{"revision":"4","last_stop_revision":"3","paused_at":"not a time"}}`: "running",
	} {
		prov, err := decodeProvisioning([]byte(body))
		if err != nil {
			t.Fatal(err)
		}
		got := "none"
		if st := prov.AgentPause; st != nil {
			got = map[bool]string{true: "paused", false: "running"}[st.GetPaused()]
		}
		if got != want {
			t.Errorf("%s: %s, want %s", body, got, want)
		}
	}
}
