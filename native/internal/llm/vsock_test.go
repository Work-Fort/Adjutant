// SPDX-License-Identifier: Apache-2.0

package llm_test

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/llm"
	"github.com/Work-Fort/Adjutant/native/internal/network"
)

type seenRequest struct {
	method, path, host, auth string
}

// vsockStub serves the vsock transport over net.Pipe with respond and
// records every request.
type vsockStub struct {
	mu     sync.Mutex
	seen   []seenRequest
	bodies [][]byte
	// closed receives once per connection when the client side closed it.
	closed chan struct{}
}

func newVsockStub(t *testing.T, respond func(net.Conn)) *vsockStub {
	t.Helper()
	s := &vsockStub{closed: make(chan struct{}, 4)}
	dial := func(_ context.Context, cid, port uint32) (net.Conn, error) {
		if cid != network.VsockHostCID || port != 5000 {
			t.Errorf("dialled %d:%d", cid, port)
		}
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			br := bufio.NewReader(server)
			req, err := http.ReadRequest(br)
			if err != nil {
				return
			}
			body, _ := io.ReadAll(req.Body)
			s.mu.Lock()
			s.seen = append(s.seen, seenRequest{req.Method, req.URL.RequestURI(), req.Host, req.Header.Get("Authorization")})
			s.bodies = append(s.bodies, body)
			s.mu.Unlock()
			respond(server)
			// Wait until the client closes the connection.
			_, _ = io.Copy(io.Discard, br)
			s.closed <- struct{}{}
		}()
		return client, nil
	}
	llm.SetVsockClient(t, func(port uint32, timeout time.Duration) *http.Client {
		return network.VsockClientDialer(port, timeout, dial)
	})
	return s
}

func (s *vsockStub) requests() []seenRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]seenRequest(nil), s.seen...)
}

func writeResponse(c net.Conn, contentType, body string) {
	_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Type: "+contentType+"\r\nConnection: close\r\n\r\n"+body)
	_ = c.Close()
}

func checkOnly(t *testing.T, got []seenRequest, path string) {
	t.Helper()
	if len(got) != 1 {
		t.Fatalf("%d requests %+v; want exactly 1", len(got), got)
	}
	want := seenRequest{http.MethodPost, path, network.VsockHost, ""}
	if got[0] != want {
		t.Fatalf("request %+v; want %+v", got[0], want)
	}
}

func TestOpenAILoopOverVsock(t *testing.T) {
	stub := newVsockStub(t, func(c net.Conn) {
		writeResponse(c, "application/json", `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"done"}}],"usage":{"prompt_tokens":1,"total_tokens":2}}`)
	})
	c, err := llm.NewClient("vsock://2:5000/v1", "", config.TLSConfig{})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Complete(context.Background(), llm.ChatRequest{Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Message.Content != "done" {
		t.Fatalf("content %q", resp.Message.Content)
	}
	checkOnly(t, stub.requests(), "/v1/chat/completions")
}

func TestResponsesLoopOverVsock(t *testing.T) {
	stub := newVsockStub(t, func(c net.Conn) {
		writeResponse(c, "text/event-stream", completed(finalAnswer))
	})
	c, err := llm.NewResponsesClient(llm.ResponsesOptions{BaseURL: "vsock://2:5000"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Complete(context.Background(), llm.ChatRequest{Model: "m"}); err != nil {
		t.Fatal(err)
	}
	checkOnly(t, stub.requests(), "/v1/responses")
}

func TestVsockClientsAreKeyless(t *testing.T) {
	if _, err := llm.NewClient("vsock://2:5000/v1", "sk-x", config.TLSConfig{}); err == nil {
		t.Error("openai-loop accepted a key")
	}
	for _, o := range []llm.ResponsesOptions{
		{BaseURL: "vsock://2:5000/v1", APIKey: "sk-x"},
		{BaseURL: "vsock://2:5000/v1", KeyFile: "/tmp/key"},
		{BaseURL: "vsock://2:5000/v1", PlanUsage: true},
	} {
		if _, err := llm.NewResponsesClient(o); err == nil {
			t.Errorf("responses-loop accepted %+v", o)
		}
	}
	for _, bad := range []string{"vsock://3:5000/v1", "vsock://2:1024/v1", "vsock://2:5000/v1/models"} {
		if _, err := llm.NewClient(bad, "", config.TLSConfig{}); !errors.Is(err, network.ErrVsockURL) {
			t.Errorf("NewClient(%q) = %v; want ErrVsockURL", bad, err)
		}
	}
}

func TestVsockCancelClosesStream(t *testing.T) {
	started := make(chan struct{})
	stub := newVsockStub(t, func(c net.Conn) {
		_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\n\r\n")
		_, _ = io.WriteString(c, "data: {\"choices\":[{\"delta\":{\"content\":\"par\"}}]}\n\n")
		close(started)
	})
	c, err := llm.NewClient("vsock://2:5000", "", config.TLSConfig{})
	if err != nil {
		t.Fatal(err)
	}
	c.SetRetryPolicy(llm.RetryPolicy{})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := c.Complete(ctx, llm.ChatRequest{Model: "m"})
		done <- err
	}()
	<-started
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v; want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Complete did not return after cancel")
	}
	select {
	case <-stub.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("the vsock connection was not closed after cancel")
	}
}
