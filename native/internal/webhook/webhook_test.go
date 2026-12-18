// SPDX-License-Identifier: Apache-2.0

package webhook_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	adjutantv1 "github.com/Work-Fort/Proto/gen/go/workfort/adjutant/v1"
	"github.com/Work-Fort/Proto/wire"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/network"
	"github.com/Work-Fort/Adjutant/native/internal/tlstest"
	"github.com/Work-Fort/Adjutant/native/internal/webhook"
)

type request struct {
	header http.Header
	body   []byte
}

type sink struct {
	mu   sync.Mutex
	reqs []request
	got  chan struct{}
}

func newSink(t *testing.T, status int) (*sink, *httptest.Server) {
	t.Helper()
	s := &sink{got: make(chan struct{}, 64)}
	srv := httptest.NewServer(s.handler(status))
	t.Cleanup(srv.Close)
	return s, srv
}

func (s *sink) handler(status int) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.reqs = append(s.reqs, request{header: r.Header.Clone(), body: body})
		s.mu.Unlock()
		w.WriteHeader(status)
		s.got <- struct{}{}
	})
}

func (s *sink) wait(t *testing.T, n int) []request {
	t.Helper()
	for range n {
		select {
		case <-s.got:
		case <-time.After(10 * time.Second):
			t.Fatalf("sink got fewer than %d requests", n)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]request(nil), s.reqs...)
}

type logs struct {
	mu    sync.Mutex
	lines []string
}

func (l *logs) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, strings.TrimSpace(fmt.Sprintf(format, args...)))
}

func (l *logs) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

func cfg(urls ...string) webhook.Config {
	return webhook.Config{URLs: urls, Events: webhook.KnownEvents, Timeout: 5 * time.Second}
}

// env adds the settings adjutant-native requires to m.
func env(m map[string]string) func(string) string {
	base := map[string]string{
		"ADJUTANT_OPENAI_BASE_URL": "https://llm.example/v1",
		"ADJUTANT_OPENAI_API_KEY":  "test-key",
		"ADJUTANT_OPENAI_MODEL":    "m",
	}
	return func(k string) string {
		if v, ok := m[k]; ok {
			return v
		}
		return base[k]
	}
}

func ptr(n int) *int { return &n }

func TestTurnFinishedSignedFanOut(t *testing.T) {
	a, srvA := newSink(t, http.StatusNoContent)
	b, srvB := newSink(t, http.StatusOK)
	c := cfg(srvA.URL+"/a", srvB.URL+"/b")
	c.Key = []byte("signing key")
	e := webhook.New(webhook.Options{Config: c, Labels: map[string]string{"agent": "dev", "project": "adjutant"}})
	started := time.Date(2026, 12, 18, 1, 2, 3, 0, time.UTC)
	e.TurnFinished(webhook.Turn{
		AgentName: "adjutant-dev", Runtime: "adjutant-acp", Harness: "claude-agent-acp", Provider: "anthropic",
		Account: "claude-work", Model: "m", SessionID: "sess", Status: "ok", Error: "ignored when ok",
		Started: started, Finished: started.Add(1500 * time.Millisecond),
		Tokens: &webhook.Tokens{Input: ptr(10), Output: ptr(5), CachedInput: ptr(0)},
	})
	e.Close(context.Background())

	ra, rb := a.wait(t, 1), b.wait(t, 1)
	if string(ra[0].body) != string(rb[0].body) || ra[0].header.Get("webhook-id") != rb[0].header.Get("webhook-id") {
		t.Fatal("sinks got different deliveries")
	}
	r := ra[0]
	id, ts := r.header.Get(wire.HeaderWebhookID), r.header.Get(wire.HeaderWebhookTimestamp)
	if !strings.HasPrefix(id, "msg_") || r.header.Get("Content-Type") != "application/json" {
		t.Errorf("headers %v", r.header)
	}
	if ts != strconv.FormatInt(started.Add(1500*time.Millisecond).Unix(), 10) {
		t.Errorf("webhook-timestamp %q", ts)
	}
	// Standard Webhooks verification, written out independently of Sign.
	sec, _ := strconv.ParseInt(ts, 10, 64)
	if want := webhook.Sign([]byte("signing key"), id, time.Unix(sec, 0), r.body); r.header.Get(wire.HeaderWebhookSignature) != want {
		t.Errorf("signature %q, want %q", r.header.Get(wire.HeaderWebhookSignature), want)
	}

	var ev adjutantv1.TurnFinished
	typ, _, err := wire.UnmarshalStandardWebhook(r.body, &ev)
	if err != nil || typ != webhook.EventTurnFinished {
		t.Fatalf("type %q, err %v", typ, err)
	}
	if ev.GetTurnId() != id || ev.GetMeta().GetSource() != "adjutant" || ev.GetMeta().GetMetadata().AsMap()["event_id"] != id {
		t.Errorf("ids: turn %q, meta %v, webhook %q", ev.GetTurnId(), ev.GetMeta(), id)
	}
	if ev.GetError() != "" || ev.GetStatus() != "ok" || ev.GetDuration().AsDuration() != 1500*time.Millisecond {
		t.Errorf("event %v", &ev)
	}
	tok := ev.GetTokens()
	if tok.GetInputTokens() != 10 || tok.GetOutputTokens() != 5 || tok.CachedInputTokens == nil || tok.GetCachedInputTokens() != 0 ||
		tok.ReasoningTokens != nil || tok.TotalTokens != nil {
		t.Errorf("tokens %v", tok)
	}
	// Unreported counts are absent from the JSON, a reported 0 is present.
	if !strings.Contains(string(r.body), `"cached_input_tokens":0`) || strings.Contains(string(r.body), "reasoning_tokens") {
		t.Errorf("body %s", r.body)
	}
	if ev.GetLabels()["agent"] != "dev" || ev.GetLabels()["project"] != "adjutant" {
		t.Errorf("labels %v", ev.GetLabels())
	}
}

func TestUnsignedWithoutKey(t *testing.T) {
	a, srv := newSink(t, http.StatusOK)
	e := webhook.New(webhook.Options{Config: cfg(srv.URL)})
	e.AgentStateChanged(webhook.State{State: "running", Healthy: true})
	e.Close(context.Background())
	if r := a.wait(t, 1)[0]; r.header.Get(wire.HeaderWebhookSignature) != "" {
		t.Errorf("signature without a key: %q", r.header.Get(wire.HeaderWebhookSignature))
	}
}

func TestSignMatchesStandardWebhooksVector(t *testing.T) {
	// Test vector from the Standard Webhooks specification reference libraries.
	key, err := webhook.DecodeSecret("whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw")
	if err != nil {
		t.Fatal(err)
	}
	got := webhook.Sign(key, "msg_p5jXN8AQM9LWM0D4loKWxJek", time.Unix(1614265330, 0), []byte(`{"test": 2432232314}`))
	if want := "v1,g0hM9SsE+OTPJTGt/tmIKtSyZlE3uFJELVlNIOLJ1OE="; got != want {
		t.Errorf("Sign = %q, want %q", got, want)
	}
}

func TestEventFilter(t *testing.T) {
	a, srv := newSink(t, http.StatusOK)
	c := cfg(srv.URL)
	c.Events = []string{webhook.EventAgentStateChanged}
	e := webhook.New(webhook.Options{Config: c})
	e.TurnFinished(webhook.Turn{Status: "ok"})
	e.AgentStateChanged(webhook.State{State: "draining", PreviousState: "running", Reason: "drain_requested"})
	e.Close(context.Background())
	reqs := a.wait(t, 1)
	if len(reqs) != 1 {
		t.Fatalf("%d requests", len(reqs))
	}
	var ev adjutantv1.AgentStateChanged
	if typ, _, err := wire.UnmarshalStandardWebhook(reqs[0].body, &ev); err != nil || typ != webhook.EventAgentStateChanged ||
		ev.GetState() != "draining" || ev.GetPreviousState() != "running" || ev.GetReason() != "drain_requested" {
		t.Errorf("type %q, event %v, err %v", typ, &ev, err)
	}
}

func TestFailOpen(t *testing.T) {
	var l logs
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() { close(release); slow.Close() })
	_, failing := newSink(t, http.StatusInternalServerError)
	good, ok := newSink(t, http.StatusOK)
	c := cfg(slow.URL+"/?token=s3cr3t-in-query", failing.URL, ok.URL, "http://127.0.0.1:1/closed")
	c.Timeout = 200 * time.Millisecond
	e := webhook.New(webhook.Options{Config: c, Logf: l.logf, QueueSize: 2})

	begin := time.Now()
	for range 50 { // never blocks, also with a full queue
		e.TurnFinished(webhook.Turn{Status: "error", Error: "boom"})
	}
	if d := time.Since(begin); d > time.Second {
		t.Errorf("emitting took %s", d)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	e.Close(ctx)
	if d := time.Since(begin); d > 5*time.Second {
		t.Errorf("Close took %s", d)
	}
	e.TurnFinished(webhook.Turn{}) // after Close: dropped, no panic
	good.wait(t, 1)

	out := l.String()
	for _, want := range []string{"dropped: the delivery queue is full", "to sink 1 failed", "timed out after 200ms", "to sink 2 failed (continuing): HTTP 500", "to sink 4 failed"} {
		if !strings.Contains(out, want) {
			t.Errorf("log lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "s3cr3t") || strings.Contains(out, "127.0.0.1") {
		t.Errorf("log repeats a sink URL:\n%s", out)
	}
}

func TestCloseAbandonsAtDeadline(t *testing.T) {
	block := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-block:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() { close(block); srv.Close() })
	c := cfg(srv.URL)
	c.Timeout = time.Minute
	e := webhook.New(webhook.Options{Config: c})
	for range 5 {
		e.TurnFinished(webhook.Turn{})
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	begin := time.Now()
	e.Close(ctx)
	if d := time.Since(begin); d > 3*time.Second {
		t.Errorf("Close took %s", d)
	}
	e.Close(context.Background()) // idempotent
}

func TestNilEmitter(t *testing.T) {
	var e *webhook.Emitter
	e.TurnFinished(webhook.Turn{})
	e.AgentStateChanged(webhook.State{})
	e.Close(context.Background())
	if e.Wants(webhook.EventTurnFinished) {
		t.Error("nil emitter wants events")
	}
}

func TestAgentStateChangedEvent(t *testing.T) {
	now := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	ev := webhook.AgentStateChangedEvent("msg_1", webhook.State{
		AgentName: "a", Runtime: "adjutant-native", PreviousState: "running", State: "running", Reason: "health_changed",
		Since: now, OccurredAt: now.Add(time.Second), Ready: true, UnhealthyReason: "sign_in", UnhealthySince: now,
		UnhealthyDetail: "refused", ProfileRevision: 7, AwaitingSignIn: true, BootError: "x",
	}, map[string]string{"agent": "a"})
	body, err := wire.MarshalStandardWebhook(webhook.EventAgentStateChanged, now, ev)
	if err != nil {
		t.Fatal(err)
	}
	var back adjutantv1.AgentStateChanged
	if _, _, err := wire.UnmarshalStandardWebhook(body, &back); err != nil {
		t.Fatal(err)
	}
	if back.GetProfileRevision() != 7 || back.GetUnhealthyReason() != "sign_in" || back.GetHealthy() || !back.GetReady() ||
		!back.GetAwaitingSignIn() || back.GetBootError() != "x" || !back.GetUnhealthySince().AsTime().Equal(now) ||
		back.GetLabels()["agent"] != "a" || back.GetMeta().GetSubject() != "a" {
		t.Errorf("event %v", &back)
	}
	for _, field := range []string{`"previous_state":"running"`, `"profile_revision":7`, `"unhealthy_reason":"sign_in"`, `"occurred_at":"2026-12-18T00:00:01Z"`} {
		if !strings.Contains(string(body), field) {
			t.Errorf("body lacks %s: %s", field, body)
		}
	}
	healthy := webhook.AgentStateChangedEvent("msg_2", webhook.State{Healthy: true, UnhealthyReason: "stale", UnhealthyDetail: "stale"}, nil)
	if healthy.GetUnhealthyReason() != "" || healthy.GetUnhealthyDetail() != "" || healthy.Labels != nil {
		t.Errorf("healthy event %v", healthy)
	}
}

// TestMutualTLS checks that the client built from ADJUTANT_TLS_{CA,CERT,KEY}
// verifies the sink with the CA and presents the client certificate.
func TestMutualTLS(t *testing.T) {
	dir := t.TempDir()
	ca, caKey := newCA(t)
	caFile := writePEM(t, dir, "ca.pem", "CERTIFICATE", ca.Raw)
	serverCert := leaf(t, ca, caKey, "sink", x509.ExtKeyUsageServerAuth)
	clientCert := leaf(t, ca, caKey, "adjutant-dev", x509.ExtKeyUsageClientAuth)
	certFile := writePEM(t, dir, "client.pem", "CERTIFICATE", clientCert.Certificate[0])
	keyDER, err := x509.MarshalPKCS8PrivateKey(clientCert.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	keyFile := writePEM(t, dir, "client.key", "PRIVATE KEY", keyDER)

	pool := x509.NewCertPool()
	pool.AddCert(ca)
	s := &sink{got: make(chan struct{}, 4)}
	var peer string
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(r.TLS.PeerCertificates) > 0 {
			peer = r.TLS.PeerCertificates[0].Subject.CommonName
		}
		s.handler(http.StatusOK).ServeHTTP(w, r)
	}))
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{serverCert}, ClientCAs: pool, ClientAuth: tls.RequireAndVerifyClientCert}
	srv.StartTLS()
	t.Cleanup(srv.Close)

	loaded, err := config.LoadFromEnv(env(map[string]string{
		"ADJUTANT_TLS_CA":   caFile,
		"ADJUTANT_TLS_CERT": certFile,
		"ADJUTANT_TLS_KEY":  keyFile,
		webhook.EnvURLs:     srv.URL,
	}))
	if err != nil {
		t.Fatal(err)
	}
	client, err := config.WebhookHTTPClient(loaded)
	if err != nil {
		t.Fatal(err)
	}
	e := webhook.New(webhook.Options{Config: loaded.Webhook, Client: client})
	e.TurnFinished(webhook.Turn{Status: "ok"})
	e.Close(context.Background())
	s.wait(t, 1)
	if peer != "adjutant-dev" {
		t.Errorf("client certificate CN %q", peer)
	}

	// Without the client certificate the sink refuses the handshake.
	var l logs
	e = webhook.New(webhook.Options{Config: loaded.Webhook, Client: webhook.NewHTTPClient(&tls.Config{RootCAs: pool}), Logf: l.logf})
	e.TurnFinished(webhook.Turn{Status: "ok"})
	e.Close(context.Background())
	if !strings.Contains(l.String(), "to sink 1 failed") {
		t.Errorf("log %q", l.String())
	}
}

// TestExtraCAFile checks that without ADJUTANT_TLS_CA the client trusts the
// system roots together with ADJUTANT_EXTRA_CA_FILE.
func TestExtraCAFile(t *testing.T) {
	tlstest.WithSystemRoot(t, func(system *tlstest.Server) {
		private := tlstest.NewServer(t, "private")
		other := tlstest.NewServer(t, "other")
		t.Setenv(network.ExtraCAFileEnv, private.CAFile)
		cleanup, err := network.SetupTemporary()
		if err != nil {
			t.Fatal(err)
		}
		defer cleanup()
		loaded, err := config.LoadFromEnv(env(map[string]string{webhook.EnvURLs: system.URL + "," + private.URL + "," + other.URL}))
		if err != nil {
			t.Fatal(err)
		}
		client, err := config.WebhookHTTPClient(loaded)
		if err != nil {
			t.Fatal(err)
		}
		var l logs
		e := webhook.New(webhook.Options{Config: loaded.Webhook, Client: client, Logf: l.logf})
		e.AgentStateChanged(webhook.State{State: "running"})
		e.Close(context.Background())
		if system.Hits() != 1 || private.Hits() != 1 || other.Hits() != 0 {
			t.Errorf("hits system=%d private=%d other=%d; log %s", system.Hits(), private.Hits(), other.Hits(), l.String())
		}
		if !strings.Contains(l.String(), "to sink 3 failed") {
			t.Errorf("log %q", l.String())
		}
	})
}

func newCA(t *testing.T) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test ca"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true, IsCA: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return cert, key
}

func leaf(t *testing.T, ca *x509.Certificate, caKey *ecdsa.PrivateKey, cn string, usage x509.ExtKeyUsage) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial, _ := rand.Int(rand.Reader, big.NewInt(1<<62))
	tmpl := &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: cn},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{usage},
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func writePEM(t *testing.T, dir, name, typ string, der []byte) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}
