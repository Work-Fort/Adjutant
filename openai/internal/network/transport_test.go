// SPDX-License-Identifier: Apache-2.0

package network

import (
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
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
