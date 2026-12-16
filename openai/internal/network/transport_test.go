// SPDX-License-Identifier: Apache-2.0

package network

import (
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/openai/internal/network/networktest"
)

// Errors end up in logs and chat messages, so they must not say where the proxy
// is, also when it comes from the container's own variables.
func TestProviderTransportHidesTheProxy(t *testing.T) {
	networktest.InChild(t, func() {
		// Accepts connections and closes them, or answers a little too much.
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		answers := make(chan string, 1)
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				buf := make([]byte, 4096)
				_, _ = conn.Read(buf)
				_, _ = io.WriteString(conn, <-answers)
				_ = conn.(*net.TCPConn).SetLinger(0) // reset
				time.Sleep(50 * time.Millisecond)
				conn.Close()
			}
		}()
		t.Setenv("HTTPS_PROXY", "http://me:s3cret@"+ln.Addr().String())
		t.Setenv("HTTP_PROXY", "http://me:s3cret@"+ln.Addr().String())
		t.Setenv("NO_PROXY", "")
		client := &http.Client{Transport: ProviderTransport(&tls.Config{MinVersion: tls.VersionTLS12}), Timeout: 10 * time.Second}
		get := func(url, answer string) error {
			answers <- answer
			resp, err := client.Get(url)
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			_, err = io.ReadAll(resp.Body)
			return err
		}
		require := func(name string, err error, want string) {
			t.Helper()
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s: error %v, want %q", name, err, want)
			} else if strings.Contains(err.Error(), "127.0.0.1") || strings.Contains(err.Error(), "s3cret") {
				t.Errorf("%s: the error names the proxy: %v", name, err)
			}
		}
		require("wrong password", get("https://vendor.example/", "HTTP/1.1 407 x\r\n\r\n"), "the proxy refused the connection: HTTP 407 Proxy Authentication Required")
		require("wrong password without TLS", get("http://vendor.example/", "HTTP/1.1 407 x\r\nContent-Length: 0\r\n\r\n"), "the proxy refused the connection: HTTP 407")
		require("blocked", get("https://vendor.example/", "HTTP/1.1 403 127.0.0.1\r\n\r\n"), "HTTP 403 Forbidden")
		require("reset in the body", get("http://vendor.example/", "HTTP/1.1 200 OK\r\nContent-Length: 99\r\n\r\npart"), "the connection through the proxy failed: connection reset by peer")

		ln.Close()
		err = get("https://vendor.example/", "")
		require("no proxy there", err, "could not connect to the proxy: connection refused")
		var op *net.OpError
		if !errors.As(err, &op) {
			t.Error("the cause is gone")
		}
	})
}

// newTunnel starts a proxy that connects CONNECT requests to the address that
// targets has for their host and port. reset breaks its open connections.
func newTunnel(t *testing.T, targets map[string]string) (addr string, reset func()) {
	t.Helper()
	conns := make(chan *net.TCPConn, 10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstream, err := net.Dial("tcp", targets[r.Host])
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer upstream.Close()
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		conns <- conn.(*net.TCPConn)
		_, _ = io.WriteString(conn, "HTTP/1.1 200 Connection established\r\n\r\n")
		go func() {
			_, _ = io.Copy(upstream, conn)
			upstream.Close()
		}()
		_, _ = io.Copy(conn, upstream)
	}))
	t.Cleanup(srv.Close)
	return srv.Listener.Addr().String(), func() {
		for len(conns) > 0 {
			conn := <-conns
			_ = conn.SetLinger(0)
			conn.Close()
		}
	}
}

func TestProviderTransportHTTPVersions(t *testing.T) {
	networktest.InChild(t, func() {
		release := make(chan struct{})
		start := func(http2 bool) *httptest.Server {
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, r.Proto)
				if r.URL.Path == "/hang" {
					_ = http.NewResponseController(w).Flush()
					<-release
				}
			}))
			srv.EnableHTTP2 = http2
			srv.StartTLS()
			t.Cleanup(srv.Close)
			return srv
		}
		h2, h1 := start(true), start(false)
		defer close(release) // before the servers close

		// Both servers have the certificate of httptest, for 127.0.0.1 and
		// example.com. Go never uses a proxy for 127.0.0.1.
		addr, reset := newTunnel(t, map[string]string{
			"example.com:443":  h2.Listener.Addr().String(),
			"example.com:8443": h1.Listener.Addr().String(),
		})
		t.Setenv("HTTPS_PROXY", "http://me:s3cret@"+addr)
		t.Setenv("NO_PROXY", "")
		roots := h2.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
		client := &http.Client{Transport: ProviderTransport(&tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}), Timeout: 10 * time.Second}

		for _, tc := range []struct{ name, url, want string }{
			{"HTTP/2", h2.URL, "HTTP/2.0"},
			{"HTTP/2 through the proxy", "https://example.com/", "HTTP/2.0"},
			{"HTTP/1.1", h1.URL, "HTTP/1.1"},
			{"HTTP/1.1 through the proxy", "https://example.com:8443/", "HTTP/1.1"},
		} {
			resp, err := client.Get(tc.url)
			if err != nil {
				t.Errorf("%s: %v", tc.name, err)
				continue
			}
			body, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil || resp.Proto != tc.want || string(body) != tc.want {
				t.Errorf("%s: client %s, server %s, error %v", tc.name, resp.Proto, body, err)
			}
		}

		resp, err := client.Get("https://example.com/hang")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if _, err := io.ReadFull(resp.Body, make([]byte, len("HTTP/2.0"))); err != nil {
			t.Fatal(err)
		}
		reset()
		_, err = io.ReadAll(resp.Body)
		if err == nil || err.Error() != "the connection through the proxy failed: connection reset by peer" {
			t.Errorf("reset while reading an HTTP/2 response: error %v", err)
		}
	})
}
