// SPDX-License-Identifier: Apache-2.0

package flowclient_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	flowv1 "github.com/Work-Fort/Proto/gen/go/workfort/flow/v1"
	"github.com/Work-Fort/Proto/wire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/Work-Fort/Adjutant/native/internal/flowclient"
	"github.com/Work-Fort/Adjutant/native/internal/flowclient/flowtest"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestConfigFromEnv(t *testing.T) {
	dir := t.TempDir()
	raw := filepath.Join(dir, "raw")
	js := filepath.Join(dir, "creds.json")
	empty := filepath.Join(dir, "empty")
	_ = os.WriteFile(raw, []byte(" tok-raw\n"), 0o600)
	_ = os.WriteFile(js, []byte(`{"token":"tok-json"}`), 0o600)
	_ = os.WriteFile(empty, nil, 0o600)

	c, err := flowclient.ConfigFromEnv(env(nil))
	if err != nil || c.Enabled() {
		t.Fatalf("no FLOW_URL: %+v, %v", c, err)
	}
	c, err = flowclient.ConfigFromEnv(env(map[string]string{
		"FLOW_URL": "https://flow.example/", "ADJUTANT_TLS_CERT": "a.pem", "ADJUTANT_TLS_KEY": "a.key", "ADJUTANT_TLS_CA": "a-ca.pem",
	}))
	if err != nil || c.URL != "https://flow.example" || c.CertFile != "a.pem" || c.KeyFile != "a.key" || c.CAFile != "a-ca.pem" || c.Token != "" {
		t.Fatalf("fallback: %+v, %v", c, err)
	}
	c, _ = flowclient.ConfigFromEnv(env(map[string]string{
		"FLOW_URL": "https://f", "FLOW_CLIENT_CERT": "f.pem", "FLOW_CLIENT_KEY": "f.key", "FLOW_CA_CERT": "f-ca.pem",
		"ADJUTANT_TLS_CERT": "a.pem", "ADJUTANT_TLS_KEY": "a.key", "ADJUTANT_TLS_CA": "a-ca.pem", "FLOW_TOKEN": "tok",
	}))
	if c.CertFile != "f.pem" || c.KeyFile != "f.key" || c.CAFile != "f-ca.pem" || c.Token != "tok" {
		t.Fatalf("flow vars: %+v", c)
	}
	for file, want := range map[string]string{raw: "tok-raw", js: "tok-json"} {
		for _, v := range []string{"FLOW_TOKEN_FILE", "FLOW_CREDENTIALS_FILE"} {
			c, err := flowclient.ConfigFromEnv(env(map[string]string{"FLOW_URL": "https://f", v: file}))
			if err != nil || c.Token != want {
				t.Fatalf("%s=%s: %q, %v", v, file, c.Token, err)
			}
		}
	}
	if _, err := flowclient.ConfigFromEnv(env(map[string]string{"FLOW_URL": "https://f", "FLOW_TOKEN_FILE": empty})); err == nil {
		t.Fatal("empty token file accepted")
	}
	if _, err := flowclient.ConfigFromEnv(env(map[string]string{"FLOW_URL": "https://f", "FLOW_TOKEN_FILE": filepath.Join(dir, "none")})); err == nil {
		t.Fatal("missing token file accepted")
	}
	if _, err := flowclient.New(flowclient.Config{URL: "https://f", CertFile: "x"}); err == nil {
		t.Fatal("cert without key accepted")
	}
}

func client(t *testing.T, s *flowtest.Server) *flowclient.Client {
	t.Helper()
	c, err := flowclient.NewFromEnv(s.Getenv(nil))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestSchedulesMTLSAndBearer(t *testing.T) {
	s := flowtest.New(t)
	s.Token = "tok-1"
	c := client(t, s)
	ctx := context.Background()

	created, err := c.CreateSchedule(ctx, &flowv1.Schedule{
		Id: "ignored", AgentId: "agt_other", Name: "hourly", Prompt: "check CI", Enabled: true,
		Interval: durationpb.New(time.Hour), Target: "ignored",
	})
	if err != nil {
		t.Fatal(err)
	}
	if created.GetId() != "sch_0001" || created.GetInterval().AsDuration() != time.Hour || created.GetNextRunAt() == nil {
		t.Fatalf("created = %v", created)
	}
	body := s.Bodies()[0]
	want := map[string]any{"name": "hourly", "prompt": "check CI", "enabled": true, "interval": "3600s"}
	if fmt.Sprint(body) != fmt.Sprint(want) {
		t.Fatalf("body = %v, want %v", body, want)
	}

	list, err := c.ListSchedules(ctx, true)
	if err != nil || len(list) != 1 || list[0].GetId() != "sch_0001" {
		t.Fatalf("list = %v, %v", list, err)
	}
	if q := s.Queries(); q[0] != "enabled=true" {
		t.Fatalf("query = %q", q)
	}
	if err := c.DeleteSchedule(ctx, "sch_0001"); err != nil {
		t.Fatal(err)
	}
	var se *flowclient.StatusError
	if err := c.DeleteSchedule(ctx, "sch_0001"); !errors.As(err, &se) || se.Code != http.StatusNotFound || !strings.Contains(err.Error(), "schedule not found") {
		t.Fatalf("second delete: %v", err)
	}

	// Wrong token.
	bad, _ := flowclient.NewFromEnv(s.Getenv(map[string]string{"FLOW_TOKEN": "nope"}))
	if _, err := bad.ListSchedules(ctx, true); !errors.As(err, &se) || se.Code != http.StatusUnauthorized {
		t.Fatalf("bad token: %v", err)
	}
	// No client certificate: the handshake fails, and the error names no host.
	nocert, _ := flowclient.NewFromEnv(s.Getenv(map[string]string{"FLOW_CLIENT_CERT": "", "FLOW_CLIENT_KEY": ""}))
	_, err = nocert.ListSchedules(ctx, true)
	if err == nil || strings.Contains(err.Error(), strings.TrimPrefix(s.URL, "https://")) {
		t.Fatalf("no cert: %v", err)
	}
}

// inbox is an in-memory flowclient.Notices.
type inbox struct {
	mu       sync.Mutex
	notices  []string
	flushErr error
	order    *[]string
}

func (b *inbox) Push(n string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.notices = append(b.notices, n)
	if b.order != nil {
		*b.order = append(*b.order, "push")
	}
}

func (b *inbox) Has(p string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.ContainsFunc(b.notices, func(n string) bool { return strings.HasPrefix(n, p) })
}

func (b *inbox) Flush() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.order != nil {
		*b.order = append(*b.order, "flush")
	}
	return b.flushErr
}

func (b *inbox) take() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := b.notices
	b.notices = nil
	return out
}

func (b *inbox) list() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.notices)
}

// gate is a fake drain controller.
type gate struct {
	mu      sync.Mutex
	active  bool
	changed chan struct{}
}

func newGate() *gate { return &gate{changed: make(chan struct{})} }

func (g *gate) Active() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.active
}

func (g *gate) Changed() <-chan struct{} {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.changed
}

func (g *gate) set(active bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.active = active
	close(g.changed)
	g.changed = make(chan struct{})
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func startWaker(t *testing.T, s *flowtest.Server, n flowclient.Notices, g flowclient.Gate) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	w := flowclient.NewWaker(flowclient.WakerOptions{
		Client: client(t, s), Notices: n, Gate: g,
		MinBackoff: 20 * time.Millisecond, MaxBackoff: 50 * time.Millisecond, Logf: t.Logf,
	})
	done := make(chan struct{})
	go func() { defer close(done); w.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
}

func TestWakerScheduleMentionManual(t *testing.T) {
	s := flowtest.New(t)
	s.Keepalive = true
	n := &inbox{}
	startWaker(t, s, n, nil)

	schedule := flowtest.Wake("wk_1", "schedule", "check CI\nand report")
	manual := flowtest.Wake("wk_3", "manual", "look at the queue")
	s.AddWake(t, schedule)
	s.AddWake(t, flowtest.Wake("wk_2", "mention", ""))
	s.AddWake(t, manual)
	s.AddWake(t, flowtest.Wake("wk_4", "manual", ""))
	eventually(t, "four acks", func() bool { return len(s.Acks()) == 4 })
	if got := s.Acks(); !slices.Equal(got, []string{"wk_1", "wk_2", "wk_3", "wk_4"}) {
		t.Fatalf("acks = %v", got)
	}
	notices := n.list()
	if len(notices) != 2 {
		t.Fatalf("notices = %q", notices)
	}
	if !strings.HasPrefix(notices[0], flowclient.WakeNoticePrefix(schedule)) || !strings.Contains(notices[0], "| check CI\n| and report\n") ||
		!strings.Contains(notices[0], "Schedule: sch_0001") || !strings.Contains(notices[0], "Name: standup") {
		t.Fatalf("schedule notice = %q", notices[0])
	}
	if !strings.HasPrefix(notices[1], flowclient.WakeNoticePrefix(manual)) || !strings.Contains(notices[1], "Reason: manual\n") {
		t.Fatalf("manual notice = %q", notices[1])
	}
}

func TestWakerPersistBeforeAck(t *testing.T) {
	s := flowtest.New(t)
	var order []string
	n := &inbox{order: &order}
	n.flushErr = errors.New("disk full")
	startWaker(t, s, n, nil)
	s.AddWake(t, flowtest.Wake("wk_1", "schedule", "p"))
	eventually(t, "a few attempts", func() bool { return s.Streams() >= 3 })
	if len(s.Acks()) != 0 {
		t.Fatalf("acked although the notice was not saved: %v", s.Acks())
	}
	// Replays were not queued twice.
	if got := len(n.list()); got != 1 {
		t.Fatalf("queued %d times", got)
	}
	n.mu.Lock()
	n.flushErr = nil
	n.mu.Unlock()
	eventually(t, "ack", func() bool { return len(s.Acks()) == 1 })
	n.mu.Lock()
	defer n.mu.Unlock()
	if order[0] != "push" || order[1] != "flush" {
		t.Fatalf("order = %v", order)
	}
}

func TestWakerDedupeAcrossRestart(t *testing.T) {
	// What a runner from before the reason-dependent headings saved.
	const legacy = "[Scheduled reminder from Flow. You set it with `adjutant cron` (or it was sent to wake you); it is not a message from a user.]\nWake: wk_1\n"
	for _, reason := range []string{"schedule", "manual", "sudo_request", "work", ""} {
		wake := flowtest.Wake("wk_1", reason, "p")
		for name, saved := range map[string]string{
			"current": flowclient.WakeNotice(wake, time.Now()),
			"legacy":  legacy + "Your saved prompt:\n| p\n",
		} {
			t.Run(reason+"/"+name, func(t *testing.T) {
				s := flowtest.New(t)
				// Saved by a previous runner that crashed before the ack.
				n := &inbox{notices: []string{saved}}
				s.AddWake(t, wake)
				// Another wake is not taken for the saved one.
				s.AddWake(t, flowtest.Wake("wk_10", reason, "p"))
				startWaker(t, s, n, nil)
				eventually(t, "acks", func() bool { return len(s.Acks()) == 2 })
				if got := n.list(); len(got) != 2 || got[0] != saved || !strings.Contains(got[1], "Wake: wk_10\n") {
					t.Fatalf("notices = %q, want the saved one and wk_10", got)
				}
			})
		}
	}
}

func TestWakerReplayAfterDeliveredDoesNotRequeue(t *testing.T) {
	s := flowtest.New(t)
	n := &inbox{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fc := client(t, s)
	w := flowclient.NewWaker(flowclient.WakerOptions{Client: fc, Notices: n, MinBackoff: 10 * time.Millisecond, Logf: t.Logf})
	done := make(chan struct{})
	go func() { defer close(done); w.Run(ctx) }()
	s.AddWake(t, flowtest.Wake("wk_1", "schedule", "p"))
	eventually(t, "ack", func() bool { return len(s.Acks()) == 1 })
	if got := n.take(); len(got) != 1 { // delivered to a turn
		t.Fatalf("notices = %q", got)
	}
	// Flow sends it again (say, the ack answer was lost).
	s.AddWake(t, flowtest.Wake("wk_1", "schedule", "p"))
	eventually(t, "second ack", func() bool { return len(s.Acks()) == 2 })
	if got := n.list(); len(got) != 0 {
		t.Fatalf("queued again: %q", got)
	}
	cancel()
	<-done
}

func TestWakerLastEventIDOnReconnect(t *testing.T) {
	s := flowtest.New(t)
	n := &inbox{}
	startWaker(t, s, n, nil)
	<-s.Connected()
	s.AddWake(t, flowtest.Wake("wk_7", "schedule", "p"))
	eventually(t, "ack", func() bool { return len(s.Acks()) == 1 })
	s.CloseStreams()
	eventually(t, "reconnect", func() bool { return s.Streams() >= 2 })
	s.ReopenStreams()
	ids := s.LastEventIDs()
	if ids[0] != "" || ids[len(ids)-1] != "wk_7" {
		t.Fatalf("Last-Event-ID = %q", ids)
	}
}

func TestWakerDrainHandoff(t *testing.T) {
	s := flowtest.New(t)
	n := &inbox{}
	g := newGate()
	startWaker(t, s, n, g)
	<-s.Connected()

	g.set(true) // draining
	// The stream is cut; nothing new is read or acknowledged.
	time.Sleep(100 * time.Millisecond)
	streams := s.Streams()
	s.AddWake(t, flowtest.Wake("wk_1", "schedule", "p"))
	s.AddWake(t, flowtest.Wake("wk_2", "mention", ""))
	time.Sleep(200 * time.Millisecond)
	if len(s.Acks()) != 0 || len(n.list()) != 0 || s.Streams() != streams {
		t.Fatalf("while draining: acks %v, notices %d, streams %d->%d", s.Acks(), len(n.list()), streams, s.Streams())
	}
	if got := s.Pending(); len(got) != 2 {
		t.Fatalf("pending = %v", got)
	}

	g.set(false) // drain cancelled
	eventually(t, "acks after the drain was cancelled", func() bool { return len(s.Acks()) == 2 })
	if len(n.list()) != 1 {
		t.Fatalf("notices = %q", n.list())
	}
}

func TestStreamWakesParsing(t *testing.T) {
	data, err := wire.MarshalStandardWebhook("agent.wake", time.Now(), flowtest.Wake("wk_9", "schedule", "p"))
	if err != nil {
		t.Fatal(err)
	}
	other, _ := wire.MarshalStandardWebhook("schedule.fired", time.Now(), &flowv1.ScheduleFired{ScheduleId: "x"})
	var gotHeader string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader = r.Header.Get("Last-Event-ID")
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, ": keepalive\n\n")
		fmt.Fprintf(w, "id: other\nevent: schedule.fired\ndata: %s\n\n", other)
		fmt.Fprint(w, "retry: 1000\n\n")
		fmt.Fprintf(w, "id: wk_9\nevent: agent.wake\ndata: %s\n\n", data)
	}))
	defer srv.Close()
	c, err := flowclient.New(flowclient.Config{URL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	var events []flowclient.Event
	last, err := c.StreamWakes(context.Background(), "wk_8", nil, func(ev flowclient.Event) error {
		events = append(events, ev)
		return nil
	})
	if err == nil || last != "wk_9" || gotHeader != "wk_8" {
		t.Fatalf("last = %q, err = %v, header = %q", last, err, gotHeader)
	}
	if len(events) != 1 || events[0].Wake.GetPrompt() != "p" || events[0].Wake.GetReason() != "schedule" {
		t.Fatalf("events = %v", events)
	}
}

func TestDeliverable(t *testing.T) {
	for _, tc := range []struct {
		reason, prompt string
		want           bool
	}{
		{"schedule", "p", true}, {"schedule", "", true}, {"mention", "p", false},
		{"manual", "p", true}, {"manual", " ", false}, {"other", "", false},
	} {
		if got := flowclient.Deliverable(flowtest.Wake("w", tc.reason, tc.prompt)); got != tc.want {
			t.Errorf("%s/%q = %v", tc.reason, tc.prompt, got)
		}
	}
}

func TestWakeNoticeHeading(t *testing.T) {
	const (
		scheduled = "[Scheduled reminder from Flow. You set it with `adjutant cron`; it is not a message from a user.]\n"
		neutral   = "[Wake from Flow. This is a system wake notice; it is not a message from a user.]\n"
	)
	for _, tc := range []struct{ reason, header, reasonLine, prompt string }{
		{"schedule", scheduled, "", "Your saved prompt:\n| one\n| two\n"},
		{"manual", neutral, "Reason: manual\n", "Prompt:\n| one\n| two\n"},
		{"sudo_request", neutral, "Reason: sudo_request\n", "Prompt:\n| one\n| two\n"},
		{"work", neutral, "Reason: work\n", "Prompt:\n| one\n| two\n"},
		{"", neutral, "", "Prompt:\n| one\n| two\n"},
	} {
		w := &flowv1.AgentWake{WakeId: "wk_1", Reason: tc.reason, Prompt: "one\r\ntwo"}
		want := tc.header + "Wake: wk_1\n" + tc.reasonLine + tc.prompt
		if got := flowclient.WakeNotice(w, time.Now()); got != want {
			t.Errorf("reason %q:\n%s\nwant:\n%s", tc.reason, got, want)
		}
	}
}

func TestWakeNoticeWorkItem(t *testing.T) {
	now := time.Now()
	withCtx := func(w *flowv1.AgentWake, fields map[string]*structpb.Value) *flowv1.AgentWake {
		w.Context = &structpb.Struct{Fields: fields}
		return w
	}
	const cronHint = "Schedule: sch_0001 (remove it with `adjutant cron rm sch_0001`)\n"

	// A regular schedule wake: the cron rm hint, no work item.
	got := flowclient.WakeNotice(flowtest.Wake("wk_1", "schedule", "p"), now)
	if !strings.Contains(got, cronHint) || strings.Contains(got, "Work item:") {
		t.Fatalf("regular wake:\n%s", got)
	}

	// Bound to a work item: no cron rm hint, the work item after Name.
	got = flowclient.WakeNotice(withCtx(flowtest.Wake("wk_2", "schedule", "p"), map[string]*structpb.Value{
		"work_item_id": structpb.NewStringValue(" wi_1234abcd\r\n"),
	}), now)
	if !strings.Contains(got, "Schedule: sch_0001\nName: standup\nWork item: wi_1234abcd\n") || strings.Contains(got, "adjutant cron rm") {
		t.Fatalf("work item wake:\n%s", got)
	}

	// A manual wake without a schedule still names its work item.
	w := withCtx(flowtest.Wake("wk_3", "manual", "p"), map[string]*structpb.Value{
		"work_item_id": structpb.NewStringValue("wi_1234abcd"),
	})
	w.ScheduleId = ""
	got = flowclient.WakeNotice(w, now)
	if !strings.Contains(got, "Work item: wi_1234abcd\n") || strings.Contains(got, "Schedule:") {
		t.Fatalf("manual work item wake:\n%s", got)
	}

	// Empty, whitespace or non-string work_item_id is ignored.
	for name, v := range map[string]*structpb.Value{
		"empty":      structpb.NewStringValue(""),
		"whitespace": structpb.NewStringValue(" \r\n\t"),
		"number":     structpb.NewNumberValue(42),
		"bool":       structpb.NewBoolValue(true),
		"null":       structpb.NewNullValue(),
	} {
		base := flowtest.Wake("wk_4", "schedule", "p")
		bound := proto.Clone(base).(*flowv1.AgentWake)
		withCtx(bound, map[string]*structpb.Value{"work_item_id": v})
		got, want := flowclient.WakeNotice(bound, now), flowclient.WakeNotice(base, now)
		if got != want || !strings.Contains(got, cronHint) || strings.Contains(got, "Work item:") {
			t.Fatalf("%s: work_item_id not ignored:\n%s\nwant:\n%s", name, got, want)
		}
	}
}

// healthLog collects what WakerOptions.Health reports; "" = healthy.
type healthLog struct {
	mu  sync.Mutex
	got []string
}

func (h *healthLog) report(err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	h.got = append(h.got, msg)
}

func (h *healthLog) last() (string, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.got) == 0 {
		return "", false
	}
	return h.got[len(h.got)-1], true
}

func startHealthWaker(t *testing.T, s *flowtest.Server, n flowclient.Notices, h *healthLog) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	w := flowclient.NewWaker(flowclient.WakerOptions{
		Client: client(t, s), Notices: n,
		MinBackoff: 20 * time.Millisecond, MaxBackoff: 50 * time.Millisecond, Logf: t.Logf,
		Health: h.report, FailAfter: 200 * time.Millisecond,
	})
	done := make(chan struct{})
	go func() { defer close(done); w.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
}

func TestWakerHealthOfStream(t *testing.T) {
	s := flowtest.New(t)
	s.FailStreams(http.StatusServiceUnavailable)
	h := &healthLog{}
	start := time.Now()
	startHealthWaker(t, s, &inbox{}, h)
	eventually(t, "stream down", func() bool { m, _ := h.last(); return strings.Contains(m, "wake stream has been down since") })
	if d := time.Since(start); d < 200*time.Millisecond {
		t.Errorf("reported after %s, before FailAfter", d)
	}
	s.FailStreams(0)
	eventually(t, "healthy", func() bool { m, ok := h.last(); return ok && m == "" })
}

func TestWakerHealthOfSave(t *testing.T) {
	s := flowtest.New(t)
	n := &inbox{flushErr: errors.New("disk full")}
	h := &healthLog{}
	startHealthWaker(t, s, n, h)
	s.AddWake(t, flowtest.Wake("wk_1", "schedule", "p"))
	eventually(t, "save failure", func() bool { m, _ := h.last(); return strings.Contains(m, "save wake wk_1") })
	n.mu.Lock()
	n.flushErr = nil
	n.mu.Unlock()
	eventually(t, "ack", func() bool { return len(s.Acks()) == 1 })
	if m, _ := h.last(); m != "" {
		t.Fatalf("health %q after the wake was saved", m)
	}
}

func TestHealthHasCapability(t *testing.T) {
	for _, tc := range []struct {
		body string
		want bool
	}{
		{`{"status":"ok","capabilities":["trace","report"]}`, true},
		{`{"capabilities":{"report":true}}`, true},
		{`{"capabilities":{"report":{"max_bytes":16384}}}`, true},
		{`{"capabilities":{"report":false}}`, false},
		{`{"capabilities":["trace"]}`, false},
		{`{"status":"ok"}`, false},
		{`not json`, false},
	} {
		if got := flowclient.HealthHasCapability([]byte(tc.body), "report"); got != tc.want {
			t.Errorf("%s: got %v", tc.body, got)
		}
	}
}

func TestListSchedulesOldAndNewFormat(t *testing.T) {
	for name, body := range map[string]string{
		// Flow's hand-written writer today: every field, numbers.
		"old": `{"schedules":[{"id":"s1","agent_id":"a","name":"n","prompt":"p","enabled":true,"cron_expr":"","interval":"60s","run_at":null,"next_run_at":"2026-12-23T12:00:00Z","last_fired_at":null}]}`,
		// The wire helpers: defaults left out.
		"new": `{"schedules":[{"id":"s1","agent_id":"a","name":"n","prompt":"p","enabled":true,"interval":"60s","next_run_at":"2026-12-23T12:00:00Z"}]}`,
		// A broken entry is left out, not a failure.
		"broken": `{"schedules":[{"id":"s1","agent_id":"a","name":"n","prompt":"p","enabled":true,"interval":"60s","next_run_at":"2026-12-23T12:00:00Z"},{"id":"s2","enabled":"yes"}],"later":1}`,
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(body))
			}))
			defer srv.Close()
			c, err := flowclient.New(flowclient.Config{URL: srv.URL, Token: "tok"})
			if err != nil {
				t.Fatal(err)
			}
			list, err := c.ListSchedules(context.Background(), true)
			if err != nil {
				t.Fatal(err)
			}
			if len(list) != 1 || list[0].GetId() != "s1" || !list[0].GetEnabled() || list[0].GetInterval().AsDuration() != time.Minute || list[0].GetRunAt() != nil {
				t.Fatalf("got %v", list)
			}
		})
	}
}
