// SPDX-License-Identifier: Apache-2.0

package nexusexec

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	flowv1 "github.com/Work-Fort/Proto/gen/go/workfort/flow/v1"
	nexusv1 "github.com/Work-Fort/Proto/gen/go/workfort/nexus/v1"
	"github.com/coder/websocket"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/Work-Fort/Adjutant/native/internal/flowclient"
	"github.com/Work-Fort/Adjutant/native/internal/hold"
)

const testToken = "nxe_test-exec-token"

// fakeNexus serves the exec stream of vm-1. run plays the command after start.
type fakeNexus struct {
	*httptest.Server
	run func(*stream)

	mu      sync.Mutex
	tokens  map[string]bool // accepted
	starts  []*nexusv1.ExecStreamStart
	headers []http.Header
}

// stream is one connection on the side of Nexus.
type stream struct {
	t     *testing.T
	conn  *websocket.Conn
	start *nexusv1.ExecStreamStart
}

func newFakeNexus(t *testing.T, run func(*stream)) *fakeNexus {
	t.Helper()
	f := &fakeNexus{run: run, tokens: map[string]bool{testToken: true}}
	f.Server = httptest.NewServer(f.handler(t))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeNexus) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.headers = append(f.headers, r.Header.Clone())
		ok := f.tokens[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
		f.mu.Unlock()
		if r.Method != http.MethodGet || r.URL.Path != "/v1/vms/vm-1/exec/stream" || r.URL.RawQuery != "" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if !ok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		conn.SetReadLimit(4 << 20) // Nexus's default
		s := &stream{t: t, conn: conn}
		first := s.next()
		if first.GetStart() == nil {
			t.Errorf("first message is %v, want start", first)
			return
		}
		s.start = first.GetStart()
		f.mu.Lock()
		f.starts = append(f.starts, s.start)
		f.mu.Unlock()
		f.run(s)
	})
}

func (f *fakeNexus) endpoint() Endpoint {
	return NewEndpoint("vm-1", f.URL, testToken, time.Now().Add(time.Hour))
}

// next reads a client message; nil once the connection ended.
func (s *stream) next() *nexusv1.ExecStreamClientMessage {
	kind, b, err := s.conn.Read(context.Background())
	if err != nil {
		return nil
	}
	m := &nexusv1.ExecStreamClientMessage{}
	if err := proto.Unmarshal(b, m); err != nil || kind != websocket.MessageBinary {
		s.t.Errorf("client message: kind %v, %v", kind, err)
	}
	return m
}

func (s *stream) send(m *nexusv1.ExecStreamServerMessage) {
	b, err := proto.Marshal(m)
	if err != nil {
		s.t.Error(err)
	}
	_ = s.conn.Write(context.Background(), websocket.MessageBinary, b)
}

func (s *stream) stdout(b string) {
	s.send(&nexusv1.ExecStreamServerMessage{Payload: &nexusv1.ExecStreamServerMessage_Stdout{Stdout: []byte(b)}})
}

func (s *stream) stderr(b string) {
	s.send(&nexusv1.ExecStreamServerMessage{Payload: &nexusv1.ExecStreamServerMessage_Stderr{Stderr: []byte(b)}})
}

func (s *stream) exit(e *nexusv1.ExecStreamExit) {
	s.send(&nexusv1.ExecStreamServerMessage{Payload: &nexusv1.ExecStreamServerMessage_Exit{Exit: e}})
}

func (s *stream) fail(code, message string) {
	s.send(&nexusv1.ExecStreamServerMessage{Payload: &nexusv1.ExecStreamServerMessage_Error{
		Error: &nexusv1.ExecStreamError{Code: code, Message: message}}})
}

func (s *stream) close() { _ = s.conn.Close(websocket.StatusNormalClosure, "") }

// within fails the test if f takes too long.
func within[T any](t *testing.T, what string, c <-chan T) T {
	t.Helper()
	select {
	case v := <-c:
		return v
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out: %s", what)
		panic("unreachable")
	}
}

type outcome struct {
	res *Result
	err error
}

func start(run func() (*Result, error)) <-chan outcome {
	c := make(chan outcome, 1)
	go func() {
		res, err := run()
		c <- outcome{res, err}
	}()
	return c
}

func TestNexusExecStreamRunCancelTimeoutAndTruncated(t *testing.T) {
	t.Run("stdin stdout and stderr", func(t *testing.T) {
		f := newFakeNexus(t, func(s *stream) {
			if s.start.GetStdinEof() {
				t.Error("stdin_eof in start, with stdin to send")
			}
			s.stderr("warn\xff")
			for {
				m := s.next()
				if m.GetStdinEof() {
					break
				}
				if m == nil || m.GetCancel() {
					t.Errorf("unexpected %v", m)
					return
				}
				s.stdout(string(m.GetStdin()))
			}
			s.exit(&nexusv1.ExecStreamExit{})
			s.close()
		})
		input := bytes.Repeat([]byte("\x00\xffbinary\n"), 20_000)
		res, err := New(Options{}).Run(t.Context(), f.endpoint(), Command{
			Args: []string{"cat"}, Dir: "/workspace", Env: map[string]string{"LANG": "C"},
			TimeoutSec: 7, MaxOutputBytes: 1 << 20, Stdin: bytes.NewReader(input),
		})
		if err != nil || !res.Complete() || !bytes.Equal(res.Stdout, input) || string(res.Stderr) != "warn\xff" {
			t.Fatalf("err %v, complete %v, %d bytes, stderr %q", err, res.Complete(), len(res.Stdout), res.Stderr)
		}
		want := &nexusv1.ExecStreamStart{Cmd: []string{"cat"}, Cwd: "/workspace", Env: map[string]string{"LANG": "C"}, TimeoutSec: 7, MaxOutputBytes: 1 << 20}
		if !proto.Equal(f.starts[0], want) {
			t.Errorf("start = %v", f.starts[0])
		}
	})

	t.Run("no stdin, output to writers", func(t *testing.T) {
		f := newFakeNexus(t, func(s *stream) {
			if !s.start.GetStdinEof() {
				t.Error("no stdin_eof in start")
			}
			s.stdout("out")
			s.stderr("err")
			s.exit(&nexusv1.ExecStreamExit{})
			if m := s.next(); m != nil {
				t.Errorf("unexpected %v", m)
			}
		})
		var out, errw bytes.Buffer
		res, err := New(Options{}).Run(t.Context(), f.endpoint(), Command{Args: []string{"x"}, Stdout: &out, Stderr: &errw})
		if err != nil || !res.Complete() || out.String() != "out" || errw.String() != "err" || res.Stdout != nil {
			t.Fatalf("%+v, %v, %q %q", res, err, &out, &errw)
		}
	})

	for _, tc := range []struct {
		name string
		run  func(*stream)
		want func(*Result, error) bool
	}{
		{"nonzero", func(s *stream) { s.exit(&nexusv1.ExecStreamExit{ExitCode: 3}) }, func(r *Result, err error) bool {
			var e *ExitError
			return errors.As(err, &e) && e.ExitCode == 3 && r.Exited && r.ExitCode == 3
		}},
		{"timed out with 0", func(s *stream) { s.exit(&nexusv1.ExecStreamExit{TimedOut: true}) }, func(r *Result, err error) bool {
			var e *ExitError
			return errors.As(err, &e) && e.TimedOut && r.TimedOut
		}},
		{"truncated", func(s *stream) { s.exit(&nexusv1.ExecStreamExit{Truncated: true}) }, func(r *Result, err error) bool {
			var e *ExitError
			return errors.As(err, &e) && e.Truncated && r.Truncated
		}},
		{"stream error", func(s *stream) { s.fail("failed_precondition", "stopped "+testToken) }, func(r *Result, err error) bool {
			var e *StreamError
			return errors.As(err, &e) && e.Code == "failed_precondition" && e.Message == "stopped [redacted]" && !r.Exited
		}},
		{"unknown error code", func(s *stream) { s.fail("ok", "") }, func(_ *Result, err error) bool {
			var e *StreamError
			return errors.As(err, &e) && e.Code == "internal"
		}},
		{"clean close without a terminal message", func(s *stream) { s.close() }, func(_ *Result, err error) bool {
			return errors.Is(err, ErrNoTerminal)
		}},
		{"connection lost", func(s *stream) { _ = s.conn.CloseNow() }, func(_ *Result, err error) bool {
			return errors.Is(err, ErrNoTerminal)
		}},
		{"output after the exit", func(s *stream) { s.exit(&nexusv1.ExecStreamExit{}); s.stdout("more") }, func(_ *Result, err error) bool {
			return errors.Is(err, ErrProtocol)
		}},
		{"text message", func(s *stream) {
			_ = s.conn.Write(context.Background(), websocket.MessageText, []byte(`{"exit":{}}`))
		}, func(_ *Result, err error) bool { return errors.Is(err, ErrProtocol) }},
		{"no payload", func(s *stream) { s.send(&nexusv1.ExecStreamServerMessage{}) }, func(_ *Result, err error) bool {
			return errors.Is(err, ErrProtocol)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeNexus(t, func(s *stream) { s.stdout("part"); tc.run(s) })
			res, err := New(Options{}).Run(t.Context(), f.endpoint(), Command{Args: []string{"x"}})
			if !tc.want(res, err) || res.Complete() || string(res.Stdout) != "part" {
				t.Errorf("complete %v, %+v, %v", res.Complete(), res, err)
			}
		})
	}

	// The command answers a cancel with exit code 0; the cancel still wins, and
	// nothing follows it.
	cancelled := func(t *testing.T, gate *hold.Gate, ctx context.Context, cancel func()) {
		running := make(chan struct{})
		after := make(chan *nexusv1.ExecStreamClientMessage, 1)
		f := newFakeNexus(t, func(s *stream) {
			close(running)
			if m := s.next(); !m.GetCancel() {
				t.Errorf("got %v, want cancel", m)
			}
			s.exit(&nexusv1.ExecStreamExit{})
			after <- s.next()
		})
		// An open stdin that never ends must not matter.
		stdin, w := io.Pipe()
		defer w.Close()
		done := start(func() (*Result, error) {
			return New(Options{Gate: gate}).Run(ctx, f.endpoint(), Command{Args: []string{"sleep"}, Stdin: stdin})
		})
		within(t, "start", running)
		cancel()
		o := within(t, "cancelled run", done)
		if !errors.Is(o.err, ErrCancelled) || o.res.Complete() {
			t.Errorf("complete %v, err %v", o.res.Complete(), o.err)
		}
		if m := within(t, "end of the connection", after); m != nil {
			t.Errorf("%v followed the cancel", m)
		}
	}
	t.Run("context cancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancelled(t, nil, ctx, cancel)
	})
	t.Run("Flow hold", func(t *testing.T) {
		gate := hold.New(hold.Options{})
		cancelled(t, gate, t.Context(), func() {
			if rep := gate.Latch(context.Background(), &hold.Interrupt{HoldID: "h", Generation: 1}); rep.Partial() {
				t.Errorf("report %+v", rep)
			}
		})
		f := newFakeNexus(t, func(*stream) { t.Error("a held runner started a command") })
		if res, err := New(Options{Gate: gate}).Run(t.Context(), f.endpoint(), Command{Args: []string{"x"}}); !errors.Is(err, hold.ErrLatched) || res.Complete() {
			t.Errorf("held: %+v, %v", res, err)
		}
		if len(f.headers) != 0 {
			t.Error("a held runner connected")
		}
	})
	t.Run("Hive emergency stop", func(t *testing.T) {
		gate := hold.New(hold.Options{})
		cancelled(t, gate, t.Context(), func() {
			gate.SetHivePause(context.Background(), hold.HivePause{Paused: true, Mode: hold.PauseImmediate, Revision: 1, LastEmergencyRevision: 1})
		})
	})

	t.Run("cancel unanswered", func(t *testing.T) {
		running, over := make(chan struct{}), make(chan struct{})
		f := newFakeNexus(t, func(s *stream) {
			close(running)
			for s.next() != nil {
			}
			close(over)
		})
		c := New(Options{})
		c.grace = 50 * time.Millisecond
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := start(func() (*Result, error) { return c.Run(ctx, f.endpoint(), Command{Args: []string{"x"}}) })
		within(t, "start", running)
		cancel()
		if o := within(t, "run", done); !errors.Is(o.err, ErrCancelled) {
			t.Error(o.err)
		}
		within(t, "end of the connection", over)
	})

	t.Run("cancel behind blocked stdin", func(t *testing.T) {
		running, release := make(chan struct{}), make(chan struct{})
		f := newFakeNexus(t, func(*stream) { close(running); <-release })
		defer close(release)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := start(func() (*Result, error) {
			return New(Options{}).Run(ctx, f.endpoint(), Command{Args: []string{"x"}, Stdin: zeros{}})
		})
		within(t, "start", running)
		time.Sleep(200 * time.Millisecond) // let the socket buffers fill
		cancel()
		if o := within(t, "run", done); !errors.Is(o.err, ErrCancelled) {
			t.Error(o.err)
		}
	})

	// A part of the input must not pass for all of it, nor a part of the output.
	broken := errors.New("broken")
	for name, cmd := range map[string]Command{
		"stdin fails":  {Args: []string{"x"}, Stdin: io.MultiReader(strings.NewReader("part"), iotest.ErrReader(broken))},
		"stdout fails": {Args: []string{"x"}, Stdout: failingWriter{broken}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeNexus(t, func(s *stream) {
				s.stdout("out")
				for {
					m := s.next()
					if m.GetStdinEof() {
						t.Error("stdin_eof after a failed read")
					}
					if m == nil || m.GetCancel() {
						break
					}
				}
				s.exit(&nexusv1.ExecStreamExit{})
			})
			res, err := New(Options{}).Run(t.Context(), f.endpoint(), cmd)
			if !errors.Is(err, broken) || !errors.Is(err, ErrCancelled) || res.Complete() {
				t.Errorf("complete %v, err %v", res.Complete(), err)
			}
		})
	}
}

type zeros struct{}

func (zeros) Read(b []byte) (int, error) { return len(b), nil }

type failingWriter struct{ err error }

func (w failingWriter) Write([]byte) (int, error) { return 0, w.err }

func TestNexusExecRefusals(t *testing.T) {
	var reached bool
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	defer other.Close()
	node := httptest.NewServer(http.RedirectHandler(other.URL, http.StatusTemporaryRedirect))
	defer node.Close()
	_, err := New(Options{}).Run(t.Context(), NewEndpoint("vm-1", node.URL, testToken, time.Time{}), Command{Args: []string{"x"}})
	var se *StatusError
	if !errors.As(err, &se) || se.Code != http.StatusTemporaryRedirect || reached {
		t.Errorf("redirect: %v, followed %v", err, reached)
	}
	for _, node := range []string{"", "node-1", "ftp://node", "https://", "https://u:p@node", "https://node?x=1"} {
		if _, err := New(Options{}).Run(t.Context(), NewEndpoint("vm-1", node, testToken, time.Time{}), Command{Args: []string{"x"}}); err == nil {
			t.Errorf("node %q was accepted", node)
		}
	}
	for name, cmd := range map[string]Command{
		"no command": {}, "empty command": {Args: []string{""}}, "timeout": {Args: []string{"x"}, TimeoutSec: -1}, "output": {Args: []string{"x"}, MaxOutputBytes: -1},
	} {
		if _, err := New(Options{}).Run(t.Context(), NewEndpoint("vm-1", "http://127.0.0.1:1", testToken, time.Time{}), cmd); err == nil || errors.As(err, new(*StatusError)) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The runner's CA verifies the node; its client certificate is never shown.
func TestNexusExecTLSWithoutClientCertificate(t *testing.T) {
	f := &fakeNexus{tokens: map[string]bool{testToken: true}, run: func(s *stream) { s.exit(&nexusv1.ExecStreamExit{}); s.close() }}
	certs := make(chan int, 1)
	h := f.handler(t)
	f.Server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		certs <- len(r.TLS.PeerCertificates)
		h.ServeHTTP(w, r)
	}))
	f.TLS = &tls.Config{ClientAuth: tls.RequestClientCert}
	f.StartTLS()
	defer f.Close()
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: f.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"NEXUS_CA_CERT", "ADJUTANT_TLS_CA"} {
		conf, err := TLSConfigFromEnv(func(k string) string { return map[string]string{name: ca}[k] })
		if err != nil {
			t.Fatal(err)
		}
		conf.Certificates = f.TLS.Certificates
		conf.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return &f.TLS.Certificates[0], nil }
		if _, err := New(Options{TLS: conf}).Run(t.Context(), f.endpoint(), Command{Args: []string{"x"}}); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if n := <-certs; n != 0 {
			t.Errorf("%s: the node got a client certificate", name)
		}
	}
	if _, err := TLSConfigFromEnv(func(string) string { return "/nonexistent" }); err == nil {
		t.Error("a missing CA file was accepted")
	}
}

// fakeFlow mints tokens for f and, like Flow, revokes the earlier ones.
type fakeFlow struct {
	nexus *fakeNexus
	ttl   time.Duration
	now   func() time.Time

	mu    sync.Mutex
	calls int
	err   error
}

func (f *fakeFlow) CreateWorkerToolVm(_ context.Context, item, attempt string) (*flowv1.CreateWorkerToolVmResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	if item != "wi_1" || attempt != "att_1" {
		return nil, &flowclient.StatusError{Code: http.StatusForbidden}
	}
	token := fmt.Sprintf("nxe_secret-%d", f.calls)
	f.nexus.mu.Lock()
	f.nexus.tokens = map[string]bool{token: true}
	f.nexus.mu.Unlock()
	return &flowv1.CreateWorkerToolVmResponse{
		VmId: "vm-1", Node: f.nexus.URL, ExecToken: token, ExecTokenExpiresAt: timestamppb.New(f.now().Add(f.ttl)),
	}, nil
}

func (f *fakeFlow) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *fakeFlow) fail(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

func TestNexusExecPassesZeroRunnerSecrets(t *testing.T) {
	const canary = "runner-secret-canary"
	for _, name := range []string{"HIVE_TOKEN", "FLOW_TOKEN", "SHARKFIN_KEY", "COMBINE_TOKEN", "OPENAI_API_KEY", "ANTHROPIC_API_KEY", "exec_token"} {
		t.Setenv(name, canary)
	}
	var logs bytes.Buffer
	log.SetOutput(&logs)
	defer log.SetOutput(os.Stderr)

	f := newFakeNexus(t, func(s *stream) { s.exit(&nexusv1.ExecStreamExit{ExitCode: 1}); s.close() })
	flow := &fakeFlow{nexus: f, ttl: time.Hour, now: time.Now}
	tokens := NewTokenManager(flow, "wi_1", "att_1")
	gate := hold.New(hold.Options{Logf: log.Printf})
	s := NewSession(New(Options{Gate: gate}), tokens)

	res, err := s.Run(t.Context(), Command{Args: []string{"env"}, Env: map[string]string{"LANG": "C", "TOKENIZERS": "1"}})
	if !errors.As(err, new(*ExitError)) {
		t.Fatal(err)
	}
	if len(f.starts) != 1 || !proto.Equal(f.starts[0], &nexusv1.ExecStreamStart{Cmd: []string{"env"}, Env: map[string]string{"LANG": "C", "TOKENIZERS": "1"}, StdinEof: true}) {
		t.Fatalf("starts = %v", f.starts)
	}
	token := tokens.cur.secret()
	if got := f.headers[0].Get("Authorization"); got != "Bearer "+token {
		t.Error("the token is not in the Authorization header")
	}

	// Even when asked to.
	for _, name := range []string{
		"HIVE_TOKEN", "HIVE_URL", "FLOW_SPAWN_ATTEMPT_ID", "SHARKFIN_KEY", "COMBINE_TOKEN", "OPENAI_API_KEY", "ANTHROPIC_API_KEY",
		"GH_TOKEN", "exec_token", "EXEC_TOKEN", "TOKEN", "NEXUS_CA_CERT", "ADJUTANT_TLS_KEY",
	} {
		_, err := s.Run(t.Context(), Command{Args: []string{"env"}, Env: map[string]string{name: canary}})
		if !errors.Is(err, ErrSecretEnv) || strings.Contains(err.Error(), canary) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for _, cmd := range []Command{
		{Args: []string{"echo", "x" + token}}, {Args: []string{"x"}, Dir: "/" + token}, {Args: []string{"x"}, Env: map[string]string{"X": token}},
	} {
		if _, err := s.Run(t.Context(), cmd); !errors.Is(err, ErrSecretEnv) || strings.Contains(err.Error(), token) {
			t.Errorf("the token in a command: %v", err)
		}
	}
	if len(f.starts) != 1 {
		t.Errorf("%d commands ran, want 1", len(f.starts))
	}

	// Nor does printing anything show it.
	gate.Latch(t.Context(), nil)
	_, err2 := s.Run(t.Context(), Command{Args: []string{"x"}})
	asJSON, _ := json.Marshal(tokens.cur)
	for _, v := range []any{tokens.cur, &tokens.cur, tokens, *s, s, res, err, err2} {
		log.Printf("%v %+v %#v", v, v, v)
	}
	log.Printf("%s", asJSON)
	if out := logs.String(); strings.Contains(out, token) || strings.Contains(out, canary) {
		t.Errorf("a secret is in the log:\n%s", out)
	}
}

func TestNexusExecTokenRefreshesOnlyWhenIdle(t *testing.T) {
	var mu sync.Mutex
	clock := time.Now()
	now := func() time.Time { mu.Lock(); defer mu.Unlock(); return clock }
	advance := func(d time.Duration) { mu.Lock(); defer mu.Unlock(); clock = clock.Add(d) }

	running, finish := make(chan struct{}, 1), make(chan struct{})
	f := newFakeNexus(t, func(s *stream) {
		if s.start.GetCmd()[0] == "long" {
			running <- struct{}{}
			<-finish
		}
		s.exit(&nexusv1.ExecStreamExit{})
		s.close()
	})
	flow := &fakeFlow{nexus: f, ttl: 10 * time.Minute, now: now}
	tokens := NewTokenManager(flow, "wi_1", "att_1")
	tokens.now = now
	s := NewSession(New(Options{}), tokens)
	short := func() error { _, err := s.Run(t.Context(), Command{Args: []string{"short"}}); return err }
	check := func(what string, calls int) {
		t.Helper()
		if n := flow.count(); n != calls {
			t.Errorf("%s: %d tokens were made, want %d", what, n, calls)
		}
	}

	if err := errors.Join(tokens.EnsureFresh(t.Context()), tokens.EnsureFresh(t.Context()), short()); err != nil {
		t.Fatal(err)
	}
	check("fresh", 1)

	long := start(func() (*Result, error) { return s.Run(t.Context(), Command{Args: []string{"long"}}) })
	within(t, "long command", running)
	advance(9 * time.Minute) // within the margin
	if err := errors.Join(tokens.EnsureFresh(t.Context()), short()); err != nil {
		t.Errorf("a valid token in use: %v", err)
	}
	check("in use", 1)
	advance(2 * time.Minute) // expired
	if err := tokens.EnsureFresh(t.Context()); !errors.Is(err, ErrTokenInUse) {
		t.Errorf("expired in use: %v", err)
	}
	if err := short(); !errors.Is(err, ErrTokenInUse) {
		t.Errorf("command with an expired token in use: %v", err)
	}
	check("expired in use", 1)
	close(finish)
	if o := within(t, "long command", long); o.err != nil || !o.res.Complete() {
		t.Errorf("the open stream was hurt: %v", o.err)
	}

	if err := short(); err != nil {
		t.Error(err)
	}
	check("idle again", 2)
	advance(8*time.Minute + time.Second) // idle and within the margin
	if err := tokens.EnsureFresh(t.Context()); err != nil {
		t.Error(err)
	}
	check("idle within the margin", 3)

	// Nexus refuses the token early: the VM was restarted.
	f.mu.Lock()
	f.tokens = nil
	f.mu.Unlock()
	var se *StatusError
	if err := short(); !errors.As(err, &se) || se.Code != http.StatusUnauthorized {
		t.Errorf("ended token: %v", err)
	}
	if err := short(); err != nil {
		t.Error(err)
	}
	check("after a 401", 4)

	// A refused attempt rotates nothing; after any other failure the old token
	// may be revoked.
	advance(9 * time.Minute)
	flow.fail(&flowclient.StatusError{Code: http.StatusForbidden})
	if err := tokens.EnsureFresh(t.Context()); err == nil || !tokens.valid {
		t.Errorf("refused: %v, valid %v", err, tokens.valid)
	}
	flow.fail(errors.New("lost answer"))
	if err := tokens.EnsureFresh(t.Context()); err == nil || tokens.valid {
		t.Errorf("lost answer: %v, valid %v", err, tokens.valid)
	}
	flow.fail(nil)

	// At once: one token for all, and every stream survives.
	before := flow.count()
	errs := make(chan error, 8)
	for range cap(errs) {
		go func() { errs <- short() }()
	}
	var failed []error
	for range cap(errs) {
		if err := within(t, "parallel commands", errs); err != nil {
			failed = append(failed, err)
		}
	}
	if len(failed) != 0 {
		t.Errorf("parallel commands: %v", failed)
	}
	check("parallel commands", before+1)
	if tokens.active != 0 {
		t.Errorf("%d streams are left", tokens.active)
	}
}
