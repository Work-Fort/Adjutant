// SPDX-License-Identifier: Apache-2.0

package network

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseVsockURL(t *testing.T) {
	valid := map[string]uint32{
		"vsock://2:1025":          1025,
		"vsock://2:1025/":         1025,
		"vsock://2:8080/v1":       8080,
		"vsock://2:8080/v1/":      8080,
		"vsock://2:4294967295/v1": 4294967295,
	}
	for raw, want := range valid {
		got, err := ParseVsockURL(raw)
		if err != nil || got != want {
			t.Errorf("ParseVsockURL(%q) = %d, %v; want %d", raw, got, err, want)
		}
	}
	invalid := []string{
		"", "vsock:", "vsock:2:1025", "vsock://", "vsock://2", "vsock://2:",
		"vsock://3:1025", "vsock://1:1025", "vsock://0:1025", "vsock://localhost:1025", "vsock://[::1]:1025",
		"vsock://2:1024", "vsock://2:1", "vsock://2:0", "vsock://2:22", "vsock://2:4294967296", "vsock://2:-1", "vsock://2:+1025", "vsock://2:0x500",
		"vsock://2:1025/v2", "vsock://2:1025/v1/chat/completions", "vsock://2:1025/models", "vsock://2:1025//v1", "vsock://2:1025/v1%2F",
		"vsock://2:1025/v1?x=1", "vsock://2:1025/v1?", "vsock://2:1025/v1#f", "vsock://2:1025#",
		"vsock://user:pass@2:1025/v1", "vsock://user@2:1025",
		" vsock://2:1025", "http://2:1025/v1",
	}
	for _, raw := range invalid {
		if _, err := ParseVsockURL(raw); !errors.Is(err, ErrVsockURL) {
			t.Errorf("ParseVsockURL(%q) = %v; want ErrVsockURL", raw, err)
		} else if strings.Contains(err.Error(), "pass") {
			t.Errorf("error quotes the URL: %v", err)
		}
	}
	if got := CanonicalVsockURL(1025); got != "vsock://2:1025/v1" {
		t.Errorf("CanonicalVsockURL = %q", got)
	}
}

func TestIsVsockURL(t *testing.T) {
	for raw, want := range map[string]bool{"vsock://2:1025": true, " VSOCK://x": true, "vsock:": true, "https://h/v1": false, "": false, "vsockx://2": false} {
		if IsVsockURL(raw) != want {
			t.Errorf("IsVsockURL(%q) != %t", raw, want)
		}
	}
}

// pipeServer serves each dialled connection with handle and counts the dials.
func pipeServer(t *testing.T, handle func(*http.Request, net.Conn)) (VsockDialer, *atomic.Int32) {
	t.Helper()
	var dials atomic.Int32
	return func(_ context.Context, cid, port uint32) (net.Conn, error) {
		dials.Add(1)
		if cid != VsockHostCID || port != 4000 {
			t.Errorf("dialled %d:%d", cid, port)
		}
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			req, err := http.ReadRequest(bufio.NewReader(server))
			if err != nil {
				return
			}
			_, _ = io.Copy(io.Discard, req.Body)
			handle(req, server)
		}()
		return client, nil
	}, &dials
}

func TestVsockClientRefusesRedirects(t *testing.T) {
	for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "NO_PROXY"} {
		t.Setenv(name, "http://127.0.0.1:9")
	}
	dial, dials := pipeServer(t, func(req *http.Request, c net.Conn) {
		if req.Host != VsockHost || req.Method != http.MethodPost || req.URL.Path != "/v1/chat/completions" {
			t.Errorf("request %s %s host %q", req.Method, req.URL.Path, req.Host)
		}
		_, _ = io.WriteString(c, "HTTP/1.1 302 Found\r\nLocation: http://vsock.local/v1/models\r\nContent-Length: 0\r\n\r\n")
	})
	c := VsockClientDialer(4000, 5*time.Second, dial)
	resp, err := c.Post(VsockBaseURL+"/chat/completions", "application/json", strings.NewReader("{}"))
	if resp != nil {
		resp.Body.Close()
	}
	if !errors.Is(err, ErrVsockRedirect) {
		t.Fatalf("err = %v; want ErrVsockRedirect", err)
	}
	if n := dials.Load(); n != 1 {
		t.Fatalf("%d dials; want 1 (no proxy, no redirect follow)", n)
	}
}

func TestVsockClientOnlySendsToVsockHost(t *testing.T) {
	dial, dials := pipeServer(t, func(*http.Request, net.Conn) {})
	c := VsockClientDialer(4000, 5*time.Second, dial)
	for _, u := range []string{"http://example.com/v1/chat/completions", "https://vsock.local/v1/chat/completions", "http://127.0.0.1/v1"} {
		resp, err := c.Get(u)
		if resp != nil {
			resp.Body.Close()
		}
		if err == nil {
			t.Errorf("request to %s was sent", u)
		}
	}
	if n := dials.Load(); n != 0 {
		t.Fatalf("%d dials; want 0", n)
	}
}

func TestVsockTransportHasNoProxyOrHTTP2(t *testing.T) {
	tr := VsockTransport(1025)
	if tr.Proxy != nil {
		t.Error("Proxy is set")
	}
	if tr.ForceAttemptHTTP2 || tr.TLSNextProto == nil {
		t.Error("HTTP/2 is possible")
	}
}

// TestVsockDialUnreachableFails dials the real AF_VSOCK host port, which no
// one serves here: the request must fail, with no TCP or DNS fallback.
func TestVsockDialUnreachableFails(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := dialVsock(ctx, VsockHostCID, 65000)
	if err == nil {
		conn.Close()
		t.Skip("something serves vsock 2:65000 here")
	}
	c := VsockClient(65000, 5*time.Second)
	resp, err := c.Post(VsockBaseURL+"/chat/completions", "application/json", strings.NewReader("{}"))
	if resp != nil {
		resp.Body.Close()
	}
	if err == nil {
		t.Fatal("request over an unreachable vsock port succeeded")
	}
	var op *net.OpError
	if !errors.As(err, &op) || op.Net != VsockScheme {
		t.Fatalf("err = %v; want a vsock dial error", err)
	}
}
