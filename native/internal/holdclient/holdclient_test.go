// SPDX-License-Identifier: Apache-2.0

package holdclient_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	adjutantv1 "github.com/Work-Fort/Proto/gen/go/workfort/adjutant/v1"
	flowv1 "github.com/Work-Fort/Proto/gen/go/workfort/flow/v1"
	"github.com/Work-Fort/Proto/wire"
	"google.golang.org/protobuf/proto"

	"github.com/Work-Fort/Adjutant/native/internal/flowclient"
	"github.com/Work-Fort/Adjutant/native/internal/holdclient"
)

// Synthetic IDs only: no real agents, workers or VMs.
const (
	testToken  = "test-token-not-a-secret"
	testTarget = "worker:wkr_wi_test"
)

// fakeFlow answers the hold routes from scripted handlers, one per call.
type fakeFlow struct {
	t  *testing.T
	mu sync.Mutex
	// active and byID answer GET /v1/holds and GET /v1/holds/{id}, in turn;
	// the last answer repeats.
	active []func(http.ResponseWriter, *http.Request)
	byID   []func(http.ResponseWriter, *http.Request)
	ack    func(http.ResponseWriter, *http.Request)
	calls  []string
	times  []time.Time
	reqs   []*http.Request
	acked  [][]byte
}

func (f *fakeFlow) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.calls = append(f.calls, r.Method+" "+r.URL.Path)
	f.times = append(f.times, time.Now())
	f.reqs = append(f.reqs, r)
	var h func(http.ResponseWriter, *http.Request)
	pop := func(list *[]func(http.ResponseWriter, *http.Request)) func(http.ResponseWriter, *http.Request) {
		if len(*list) == 0 {
			return nil
		}
		h := (*list)[0]
		if len(*list) > 1 {
			*list = (*list)[1:]
		}
		return h
	}
	switch {
	case r.Header.Get("Authorization") != "Bearer "+testToken:
		h = func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) }
	case r.Method == http.MethodGet && r.URL.Path == "/v1/holds":
		h = pop(&f.active)
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/runner-status"):
		body, _ := io.ReadAll(r.Body)
		f.acked = append(f.acked, body)
		h = f.ack
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/holds/"):
		h = pop(&f.byID)
	}
	f.mu.Unlock()
	if h == nil {
		// Behave like an idle long-poll that ends early.
		h = idle
	}
	h(w, r)
}

func (f *fakeFlow) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func write(m proto.Message) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, _ *http.Request) {
		b, _ := wire.Marshal(m)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(b)
	}
}

func raw(code int, body string) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(code)
		_, _ = io.WriteString(w, body)
	}
}

var idle = func(w http.ResponseWriter, r *http.Request) {
	select {
	case <-r.Context().Done():
	case <-time.After(20 * time.Millisecond):
	}
	_, _ = io.WriteString(w, `{"active":false}`)
}

func boolp(b bool) *bool { return &b }

func sampleHold(id string, gen uint32, state string) *flowv1.Hold {
	return &flowv1.Hold{HoldId: id, Generation: gen, State: state, Reason: "test",
		Target: &flowv1.HoldTarget{Kind: "worker", Id: "wkr_wi_test"}}
}

// start runs a client against f until the test ends and returns its events.
func start(t *testing.T, f *fakeFlow, mutate func(*holdclient.Config)) (*holdclient.Client, <-chan holdclient.Event, *logs) {
	t.Helper()
	f.t = t
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	events := make(chan holdclient.Event, 16)
	lg := &logs{}
	target, err := holdclient.ParseTarget(testTarget)
	if err != nil {
		t.Fatal(err)
	}
	cfg := holdclient.Config{
		Flow:       flowclient.Config{URL: srv.URL, Token: testToken},
		Target:     target,
		Attempt:    holdclient.WorkerAttempt("spa_test", "vm_test"),
		Deliver:    func(_ context.Context, e holdclient.Event) { events <- e },
		Logf:       lg.logf,
		MinBackoff: 10 * time.Millisecond,
		MaxBackoff: 40 * time.Millisecond,
		HTTPClient: srv.Client(),
	}
	if mutate != nil {
		mutate(&cfg)
	}
	c, err := holdclient.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = c.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	return c, events, lg
}

type logs struct {
	mu    sync.Mutex
	lines []string
}

func (l *logs) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

func (l *logs) all() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

func next(t *testing.T, events <-chan holdclient.Event) holdclient.Event {
	t.Helper()
	select {
	case e := <-events:
		return e
	case <-time.After(5 * time.Second):
		t.Fatal("no event")
		return holdclient.Event{}
	}
}

func none(t *testing.T, events <-chan holdclient.Event, d time.Duration) {
	t.Helper()
	select {
	case e := <-events:
		t.Fatalf("unexpected event %+v", e)
	case <-time.After(d):
	}
}

func TestOpenHoldDelivered(t *testing.T) {
	f := &fakeFlow{active: []func(http.ResponseWriter, *http.Request){
		write(&flowv1.ActiveHoldResponse{Active: boolp(true), Hold: sampleHold("hld_1", 3, "accepted")}),
	}}
	_, events, _ := start(t, f, nil)
	e := next(t, events)
	if e.Kind != holdclient.KindHold || e.Interrupt == nil {
		t.Fatalf("event %+v", e)
	}
	in := e.Interrupt
	if in.GetHoldId() != "hld_1" || in.GetGeneration() != 3 || in.GetReason() != "test" {
		t.Fatalf("interrupt %v", in)
	}
	if w := in.GetAttempt().GetWorker(); w.GetSpawnAttemptId() != "spa_test" || w.GetVmId() != "vm_test" {
		t.Fatalf("attempt %v", in.GetAttempt())
	}
	f.mu.Lock()
	q := f.reqs[0].URL.Query()
	f.mu.Unlock()
	if q.Get("target") != testTarget || q.Get("active") != "true" || q.Get("wait") != "30s" {
		t.Fatalf("query %v", q)
	}
}

func TestReleaseOnlyWithMatchingIDAndGeneration(t *testing.T) {
	f := &fakeFlow{
		active: []func(http.ResponseWriter, *http.Request){
			write(&flowv1.ActiveHoldResponse{Active: boolp(true), Hold: sampleHold("hld_1", 3, "holding")}),
		},
		byID: []func(http.ResponseWriter, *http.Request){
			write(sampleHold("hld_1", 3, "quiesced")),
			write(sampleHold("hld_1", 4, "released")), // other generation
			write(sampleHold("hld_2", 3, "released")), // other hold
			write(sampleHold("hld_1", 3, "released")),
		},
	}
	_, events, lg := start(t, f, nil)
	if e := next(t, events); e.Kind != holdclient.KindHold {
		t.Fatalf("event %+v", e)
	}
	e := next(t, events)
	if e.Kind != holdclient.KindRelease || e.Release.GetHoldId() != "hld_1" || e.Release.GetGeneration() != 3 {
		t.Fatalf("event %+v", e)
	}
	f.mu.Lock()
	var byID int
	for i, c := range f.calls {
		if c == "GET /v1/holds/hld_1" {
			byID++
			if f.reqs[i].URL.Query().Get("wait") != "30s" {
				t.Errorf("wait %q", f.reqs[i].URL.RawQuery)
			}
		}
	}
	f.mu.Unlock()
	if byID < 4 {
		t.Fatalf("release delivered after %d polls, want 4", byID)
	}
	if !strings.Contains(lg.all(), "ignoring release") {
		t.Fatalf("mismatch not logged: %s", lg.all())
	}
}

func TestBareInactiveIsNotARelease(t *testing.T) {
	f := &fakeFlow{
		active: []func(http.ResponseWriter, *http.Request){
			write(&flowv1.ActiveHoldResponse{Active: boolp(true), Hold: sampleHold("hld_1", 3, "holding")}),
		},
		byID: []func(http.ResponseWriter, *http.Request){
			raw(http.StatusOK, `{"active":false}`),
		},
	}
	_, events, _ := start(t, f, nil)
	if e := next(t, events); e.Kind != holdclient.KindHold {
		t.Fatalf("event %+v", e)
	}
	none(t, events, 200*time.Millisecond)
	if f.callCount() < 3 {
		t.Fatalf("only %d calls", f.callCount())
	}
	// Still following the held hold, never back to the active poll.
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls[1:] {
		if c != "GET /v1/holds/hld_1" {
			t.Fatalf("call %q after the hold", c)
		}
	}
}

func TestInactiveOrForeignHoldIgnored(t *testing.T) {
	foreign := sampleHold("hld_9", 1, "accepted")
	foreign.Target.Id = "wkr_other"
	f := &fakeFlow{active: []func(http.ResponseWriter, *http.Request){
		raw(http.StatusOK, `{"active":false}`),
		write(&flowv1.ActiveHoldResponse{Active: boolp(true), Hold: foreign}),
		write(&flowv1.ActiveHoldResponse{Active: boolp(true), Hold: sampleHold("hld_8", 1, "released")}),
	}}
	_, events, _ := start(t, f, nil)
	none(t, events, 200*time.Millisecond)
}

func TestAck(t *testing.T) {
	f := &fakeFlow{ack: raw(http.StatusOK, `{}`)}
	c, _, _ := start(t, f, nil)
	st := &adjutantv1.RunnerControlStatus{HoldId: "hld_1", Generation: 3, Attempt: c.Attempt(), Status: "holding"}
	if err := c.Ack(context.Background(), st); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	body := f.acked[len(f.acked)-1]
	f.mu.Unlock()
	var got adjutantv1.RunnerControlStatus
	if err := wire.Unmarshal(body, &got); err != nil || !proto.Equal(&got, st) {
		t.Fatalf("ack body %s (%v)", body, err)
	}
}

func TestAckConflict(t *testing.T) {
	conflict, _ := wire.Marshal(&flowv1.HoldConflict{Code: "stale_generation", Hold: sampleHold("hld_1", 4, "holding")})
	f := &fakeFlow{ack: raw(http.StatusConflict, string(conflict))}
	c, _, _ := start(t, f, nil)
	err := c.Ack(context.Background(), &adjutantv1.RunnerControlStatus{HoldId: "hld_1", Generation: 3, Attempt: c.Attempt(), Status: "holding"})
	var ce *holdclient.ConflictError
	if !errors.As(err, &ce) {
		t.Fatalf("err %v, want ConflictError", err)
	}
	if ce.Conflict.GetCode() != "stale_generation" || ce.Conflict.GetHold().GetGeneration() != 4 {
		t.Fatalf("conflict %v", ce.Conflict)
	}
}

func TestBackoffOnErrors(t *testing.T) {
	f := &fakeFlow{active: []func(http.ResponseWriter, *http.Request){raw(http.StatusInternalServerError, "boom")}}
	_, _, lg := start(t, f, nil)
	deadline := time.Now().Add(5 * time.Second)
	for f.callCount() < 5 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	f.mu.Lock()
	times := append([]time.Time(nil), f.times...)
	f.mu.Unlock()
	if len(times) < 5 {
		t.Fatalf("only %d calls", len(times))
	}
	// 10ms, 20ms, 40ms, 40ms (capped): gaps grow and never pass the cap by much.
	if g := times[2].Sub(times[1]); g < 15*time.Millisecond {
		t.Fatalf("second gap %s, want doubled backoff", g)
	}
	if g := times[4].Sub(times[3]); g < 35*time.Millisecond || g > time.Second {
		t.Fatalf("capped gap %s", g)
	}
	if strings.Contains(lg.all(), testToken) || strings.Contains(lg.all(), "boom") {
		t.Fatalf("log leaks a body or credential: %s", lg.all())
	}
}

func TestNoRedirects(t *testing.T) {
	var redirected sync.WaitGroup
	redirected.Add(1)
	var once sync.Once
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		once.Do(redirected.Done)
		write(&flowv1.ActiveHoldResponse{Active: boolp(true), Hold: sampleHold("hld_x", 1, "accepted")})(w, r)
	}))
	t.Cleanup(elsewhere.Close)
	f := &fakeFlow{active: []func(http.ResponseWriter, *http.Request){
		func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, elsewhere.URL+"/v1/holds", http.StatusTemporaryRedirect)
		},
	}}
	_, events, lg := start(t, f, nil)
	none(t, events, 200*time.Millisecond)
	if f.callCount() < 2 {
		t.Fatalf("redirect not retried with backoff (%d calls)", f.callCount())
	}
	done := make(chan struct{})
	go func() { redirected.Wait(); close(done) }()
	select {
	case <-done:
		t.Fatal("redirect followed")
	case <-time.After(50 * time.Millisecond):
	}
	if !strings.Contains(lg.all(), "307") {
		t.Fatalf("redirect not logged as an error: %s", lg.all())
	}
}

func TestResponseSizeLimit(t *testing.T) {
	big := `{"active":true,"hold":{"hold_id":"hld_1","generation":1,"state":"accepted","reason":"` +
		strings.Repeat("x", holdclient.MaxResponse) + `"}}`
	f := &fakeFlow{active: []func(http.ResponseWriter, *http.Request){raw(http.StatusOK, big)}}
	_, events, lg := start(t, f, nil)
	none(t, events, 200*time.Millisecond)
	if !strings.Contains(lg.all(), "larger than") {
		t.Fatalf("size limit not logged: %s", lg.all())
	}
}

func TestPersistentRunnerSendsIncarnation(t *testing.T) {
	f := &fakeFlow{}
	inc := holdclient.NewIncarnationID()
	start(t, f, func(c *holdclient.Config) {
		c.Target = holdclient.Target{Kind: "agent", ID: "agt_test"}
		c.Attempt = holdclient.AgentAttempt(inc)
	})
	deadline := time.Now().Add(5 * time.Second)
	for f.callCount() < 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if got := f.reqs[0].Header.Get(holdclient.HeaderRunnerAttempt); got != inc {
		t.Fatalf("%s %q, want %q", holdclient.HeaderRunnerAttempt, got, inc)
	}
	if holdclient.NewIncarnationID() == inc {
		t.Fatal("incarnation_id reused")
	}
}

func TestFromEnvOff(t *testing.T) {
	base := map[string]string{"FLOW_URL": "https://flow.test", "FLOW_TOKEN": testToken}
	cases := map[string]map[string]string{
		"missing target":       {},
		"invalid target":       {holdclient.EnvTarget: "nope"},
		"unknown kind":         {holdclient.EnvTarget: "vm:x"},
		"empty id":             {holdclient.EnvTarget: "worker:"},
		"worker without spawn": {holdclient.EnvTarget: testTarget, holdclient.EnvVMID: "vm_test"},
		"worker without vm":    {holdclient.EnvTarget: testTarget, holdclient.EnvSpawnAttemptID: "spa_test"},
		"no flow url":          {holdclient.EnvTarget: "agent:agt_test", "FLOW_URL": ""},
	}
	for name, extra := range cases {
		t.Run(name, func(t *testing.T) {
			env := map[string]string{}
			for k, v := range base {
				env[k] = v
			}
			for k, v := range extra {
				env[k] = v
			}
			lg := &logs{}
			c := holdclient.FromEnv(func(k string) string { return env[k] }, func(context.Context, holdclient.Event) {}, lg.logf)
			if c != nil {
				t.Fatal("client on")
			}
			if n := len(lg.lines); n != 1 || !strings.HasPrefix(lg.lines[0], "holds: off:") {
				t.Fatalf("logs %q, want one off line", lg.lines)
			}
			if strings.Contains(lg.all(), testToken) {
				t.Fatal("log leaks the credential")
			}
		})
	}
}

func TestFromEnvOn(t *testing.T) {
	env := map[string]string{"FLOW_URL": "https://flow.test", "FLOW_TOKEN": testToken,
		holdclient.EnvTarget: testTarget, holdclient.EnvSpawnAttemptID: "spa_test", holdclient.EnvVMID: "vm_test"}
	c := holdclient.FromEnv(func(k string) string { return env[k] }, func(context.Context, holdclient.Event) {}, nil)
	if c == nil {
		t.Fatal("client off")
	}
	if c.Target().String() != testTarget || c.Attempt().GetWorker().GetSpawnAttemptId() != "spa_test" {
		t.Fatalf("target %v attempt %v", c.Target(), c.Attempt())
	}
	env[holdclient.EnvTarget] = "agent:agt_test"
	a := holdclient.FromEnv(func(k string) string { return env[k] }, func(context.Context, holdclient.Event) {}, nil)
	b := holdclient.FromEnv(func(k string) string { return env[k] }, func(context.Context, holdclient.Event) {}, nil)
	ia, ib := a.Attempt().GetAgent().GetIncarnationId(), b.Attempt().GetAgent().GetIncarnationId()
	if !strings.HasPrefix(ia, "inc_") || ia == ib {
		t.Fatalf("incarnations %q %q", ia, ib)
	}
}

func TestResumeFollowsStoredHoldRelease(t *testing.T) {
	// The hold was released while the runner was down: Flow has no active
	// hold, only the released one.
	f := &fakeFlow{
		active: []func(http.ResponseWriter, *http.Request){idle},
		byID:   []func(http.ResponseWriter, *http.Request){write(sampleHold("hld_1", 2, "released"))},
		t:      t,
	}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	target, _ := holdclient.ParseTarget(testTarget)
	events := make(chan holdclient.Event, 4)
	c, err := holdclient.New(holdclient.Config{
		Flow: flowclient.Config{URL: srv.URL, Token: testToken}, Target: target,
		Attempt:    holdclient.AgentAttempt("inc_new"),
		Deliver:    func(_ context.Context, e holdclient.Event) { events <- e },
		MinBackoff: 10 * time.Millisecond, MaxBackoff: 40 * time.Millisecond, HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	c.Resume(&flowv1.Hold{HoldId: "hld_1", Generation: 2, Attempt: holdclient.AgentAttempt("inc_old")})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = c.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	e := next(t, events)
	if e.Kind != holdclient.KindRelease || e.Release.GetHoldId() != "hld_1" || e.Release.GetGeneration() != 2 {
		t.Fatalf("event %+v", e)
	}
	if !proto.Equal(e.Release.GetAttempt(), holdclient.AgentAttempt("inc_old")) {
		t.Fatalf("release attempt %v", e.Release.GetAttempt())
	}
}
