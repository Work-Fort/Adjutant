// SPDX-License-Identifier: Apache-2.0

// Package flowtest is a fake Flow schedule and wake API for tests. It checks
// request bodies as strictly as Flow (additionalProperties: false), requires a
// client certificate and, if set, a bearer token.
package flowtest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"math/big"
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
	"google.golang.org/protobuf/types/known/timestamppb"
)

// scheduleBody lists the properties Flow's ScheduleBody allows.
var scheduleBody = []string{"$schema", "agent_id", "cron_expr", "enabled", "instance_id", "interval", "labels", "metadata", "name", "payload", "project_id", "prompt", "run_at", "target"}

// Server is a fake Flow.
type Server struct {
	*httptest.Server
	// Files for the client: FLOW_CLIENT_CERT, FLOW_CLIENT_KEY and FLOW_CA_CERT.
	CertFile, KeyFile, CAFile string
	// Token, if set, must come as a bearer token.
	Token string

	mu        sync.Mutex
	schedules []map[string]any // as Flow answers them
	nextID    int
	nextSeq   int
	bodies    []map[string]any // POST /v1/schedules bodies
	queries   []string         // GET /v1/schedules raw queries
	wakes     []wake           // unacked wakes, in order
	acks      []string
	lastIDs   []string // Last-Event-ID of every stream request
	streams   int
	connected chan struct{}
	publish   chan struct{}
	closeAll  chan struct{}

	streamCode int // guarded by mu; see FailStreams
	// Keepalive, if set, is sent as a comment before the wakes.
	Keepalive bool
}

type wake struct {
	seq  int
	id   string
	data []byte
}

// New starts a Server that is closed when the test ends.
func New(t *testing.T) *Server {
	t.Helper()
	s := &Server{connected: make(chan struct{}, 16), publish: make(chan struct{}, 1), closeAll: make(chan struct{})}
	dir := t.TempDir()
	clientCert := makeCert(t, "adjutant-test")
	s.CertFile = filepath.Join(dir, "client.pem")
	s.KeyFile = filepath.Join(dir, "client.key")
	writePEM(t, s.CertFile, "CERTIFICATE", clientCert.Certificate[0])
	key, err := x509.MarshalPKCS8PrivateKey(clientCert.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	writePEM(t, s.KeyFile, "PRIVATE KEY", key)
	leaf, _ := x509.ParseCertificate(clientCert.Certificate[0])
	clients := x509.NewCertPool()
	clients.AddCert(leaf)

	s.Server = httptest.NewUnstartedServer(http.HandlerFunc(s.serve))
	s.Server.Config.ErrorLog = log.New(io.Discard, "", 0) // refused handshakes are tested
	s.Server.TLS = &tls.Config{ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: clients}
	s.Server.StartTLS()
	s.CAFile = filepath.Join(dir, "ca.pem")
	writePEM(t, s.CAFile, "CERTIFICATE", s.Server.Certificate().Raw)
	t.Cleanup(func() {
		s.CloseStreams()
		s.Server.Close()
	})
	return s
}

// Env returns the environment that points a client at s.
func (s *Server) Env() map[string]string {
	env := map[string]string{
		"FLOW_URL":         s.URL,
		"FLOW_CLIENT_CERT": s.CertFile,
		"FLOW_CLIENT_KEY":  s.KeyFile,
		"FLOW_CA_CERT":     s.CAFile,
	}
	if s.Token != "" {
		env["FLOW_TOKEN"] = s.Token
	}
	return env
}

// Getenv returns a lookup over Env plus extra.
func (s *Server) Getenv(extra map[string]string) func(string) string {
	env := s.Env()
	for k, v := range extra {
		env[k] = v
	}
	return func(k string) string { return env[k] }
}

// Bodies returns the bodies of the schedules created so far.
func (s *Server) Bodies() []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.bodies)
}

// Queries returns the queries of the schedule lists so far.
func (s *Server) Queries() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.queries)
}

// AddSchedule adds a schedule as Flow would answer it.
func (s *Server) AddSchedule(m map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.schedules = append(s.schedules, m)
}

// Acks returns the acknowledged wake IDs, in order.
func (s *Server) Acks() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.acks)
}

// LastEventIDs returns the Last-Event-ID header of every stream request.
func (s *Server) LastEventIDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.lastIDs)
}

// Streams returns how many streams were opened.
func (s *Server) Streams() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.streams
}

// Connected is signalled when a stream opens.
func (s *Server) Connected() <-chan struct{} { return s.connected }

// AddWake queues a wake; it is sent on every stream until acknowledged.
func (s *Server) AddWake(t *testing.T, w *flowv1.AgentWake) {
	t.Helper()
	data, err := wire.MarshalStandardWebhook("agent.wake", time.Now(), w)
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.nextSeq++
	s.wakes = append(s.wakes, wake{seq: s.nextSeq, id: w.GetWakeId(), data: data})
	s.mu.Unlock()
	select {
	case s.publish <- struct{}{}:
	default:
	}
}

// Pending returns the IDs of the wakes not acknowledged.
func (s *Server) Pending() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var ids []string
	for _, w := range s.wakes {
		ids = append(ids, w.id)
	}
	return ids
}

// CloseStreams ends every open stream (once).
func (s *Server) CloseStreams() {
	s.mu.Lock()
	defer s.mu.Unlock()
	select {
	case <-s.closeAll:
	default:
		close(s.closeAll)
	}
}

// FailStreams makes new streams answer with code (0 = open normally).
func (s *Server) FailStreams(code int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.streamCode = code
}

// ReopenStreams lets new streams stay open again after CloseStreams.
func (s *Server) ReopenStreams() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closeAll = make(chan struct{})
}

func (s *Server) problem(w http.ResponseWriter, code int, detail string) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{"title": http.StatusText(code), "status": code, "detail": detail})
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	if len(r.TLS.PeerCertificates) == 0 {
		s.problem(w, http.StatusUnauthorized, "no client certificate")
		return
	}
	if s.Token != "" && r.Header.Get("Authorization") != "Bearer "+s.Token {
		s.problem(w, http.StatusUnauthorized, "bad token")
		return
	}
	switch {
	case r.URL.Path == "/v1/schedules" && r.Method == http.MethodPost:
		s.create(w, r)
	case r.URL.Path == "/v1/schedules" && r.Method == http.MethodGet:
		s.list(w, r)
	case strings.HasPrefix(r.URL.Path, "/v1/schedules/") && r.Method == http.MethodDelete:
		s.remove(w, strings.TrimPrefix(r.URL.Path, "/v1/schedules/"))
	case r.URL.Path == "/v1/agents/me/wakes/stream" && r.Method == http.MethodGet:
		s.stream(w, r)
	case strings.HasPrefix(r.URL.Path, "/v1/wakes/") && strings.HasSuffix(r.URL.Path, "/ack") && r.Method == http.MethodPost:
		s.ack(w, strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/wakes/"), "/ack"))
	default:
		s.problem(w, http.StatusNotFound, "not found")
	}
}

func (s *Server) create(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		s.problem(w, http.StatusBadRequest, err.Error())
		return
	}
	for k := range body {
		if !slices.Contains(scheduleBody, k) {
			s.problem(w, http.StatusUnprocessableEntity, "unexpected property "+k)
			return
		}
	}
	timings := 0
	for _, k := range []string{"cron_expr", "interval", "run_at"} {
		if v, ok := body[k].(string); ok && v != "" {
			timings++
		}
	}
	if timings != 1 {
		s.problem(w, http.StatusUnprocessableEntity, "give exactly one of cron_expr, interval or run_at")
		return
	}
	if p, _ := body["prompt"].(string); p == "" {
		s.problem(w, http.StatusUnprocessableEntity, "prompt is required")
		return
	}
	s.mu.Lock()
	s.bodies = append(s.bodies, body)
	s.nextID++
	now := time.Now().UTC().Truncate(time.Second)
	out := map[string]any{
		"$schema":    "https://flow.example/schemas/ScheduleResponse.json",
		"id":         fmt.Sprintf("sch_%04d", s.nextID),
		"name":       body["name"],
		"agent_id":   "agt_self",
		"enabled":    true,
		"prompt":     body["prompt"],
		"created_at": now.Format(time.RFC3339),
		"updated_at": now.Format(time.RFC3339),
		"created_by": "agt_self",
	}
	if out["name"] == nil {
		out["name"] = ""
	}
	switch {
	case body["cron_expr"] != nil:
		out["cron_expr"] = body["cron_expr"]
		out["next_run_at"] = now.Add(time.Hour).Truncate(time.Hour).Format(time.RFC3339)
	case body["interval"] != nil:
		d, err := time.ParseDuration(body["interval"].(string))
		if err != nil {
			s.mu.Unlock()
			s.problem(w, http.StatusUnprocessableEntity, "bad interval")
			return
		}
		out["interval"] = body["interval"]
		out["next_run_at"] = now.Add(d).Format(time.RFC3339)
	default:
		out["run_at"] = body["run_at"]
		out["next_run_at"] = body["run_at"]
	}
	s.schedules = append(s.schedules, out)
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(out)
}

func (s *Server) list(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.queries = append(s.queries, r.URL.RawQuery)
	var out []map[string]any
	for _, sc := range s.schedules {
		if r.URL.Query().Get("enabled") == "true" && sc["enabled"] != true {
			continue
		}
		out = append(out, sc)
	}
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"$schema": "https://flow.example/schemas/ScheduleListOutputBody.json", "schedules": out})
}

func (s *Server) remove(w http.ResponseWriter, id string) {
	s.mu.Lock()
	n := len(s.schedules)
	s.schedules = slices.DeleteFunc(s.schedules, func(m map[string]any) bool { return m["id"] == id })
	found := len(s.schedules) != n
	s.mu.Unlock()
	if !found {
		s.problem(w, http.StatusNotFound, "schedule not found")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) ack(w http.ResponseWriter, id string) {
	s.mu.Lock()
	s.acks = append(s.acks, id)
	s.wakes = slices.DeleteFunc(s.wakes, func(x wake) bool { return x.id == id })
	s.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

// stream sends every unacked wake once per stream, then new ones as they come.
func (s *Server) stream(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.streams++
	s.lastIDs = append(s.lastIDs, r.Header.Get("Last-Event-ID"))
	closeAll, code := s.closeAll, s.streamCode
	s.mu.Unlock()
	if code != 0 {
		s.problem(w, code, "stream refused")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	fl := w.(http.Flusher)
	fmt.Fprint(w, ": connected\n\n")
	if s.Keepalive {
		fmt.Fprint(w, ": keepalive\n\n")
	}
	fl.Flush()
	select {
	case s.connected <- struct{}{}:
	default:
	}
	sent := map[int]bool{}
	for {
		s.mu.Lock()
		pending := slices.Clone(s.wakes)
		s.mu.Unlock()
		for _, x := range pending {
			if sent[x.seq] {
				continue
			}
			sent[x.seq] = true
			fmt.Fprintf(w, "id: %s\nevent: agent.wake\ndata: %s\n\n", x.id, x.data)
			if s.Keepalive {
				fmt.Fprint(w, ": keepalive\n\n")
			}
		}
		fl.Flush()
		select {
		case <-r.Context().Done():
			return
		case <-closeAll:
			return
		case <-s.publish:
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// Wake builds an AgentWake for tests.
func Wake(id, reason, prompt string) *flowv1.AgentWake {
	return &flowv1.AgentWake{
		WakeId:     id,
		AgentId:    "agt_self",
		ScheduleId: "sch_0001",
		Name:       "standup",
		Reason:     reason,
		Prompt:     prompt,
		FiredAt:    timestamppb.New(time.Now().UTC()),
	}
}

func makeCert(t *testing.T, name string) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func writePEM(t *testing.T, path, typ string, der []byte) {
	t.Helper()
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
}
