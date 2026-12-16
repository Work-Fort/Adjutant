// SPDX-License-Identifier: Apache-2.0

package network

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"syscall"
)

// ProviderTransport returns a transport for requests to LLM providers. It uses
// the proxy variables and keeps the proxy's address out of errors, which end up
// in logs and chat messages. Never use it for the WorkFort services.
func ProviderTransport(tc *tls.Config) http.RoundTripper {
	return &providerTransport{&http.Transport{
		Proxy:           http.ProxyFromEnvironment,
		TLSClientConfig: tc,
		// With a TLSClientConfig, Go only uses HTTP/2 when asked to.
		ForceAttemptHTTP2: true,
		OnProxyConnectResponse: func(_ context.Context, _ *url.URL, _ *http.Request, resp *http.Response) error {
			if resp.StatusCode != http.StatusOK {
				return refused(resp.StatusCode)
			}
			return nil
		},
	}}
}

func refused(status int) error {
	err := fmt.Errorf("the proxy refused the connection: HTTP %d %s", status, http.StatusText(status))
	return &proxyError{err.Error(), err}
}

// ProxyFailure returns what was wrong with the connection to the proxy, without
// its address, or "" if err has another cause.
func ProxyFailure(err error) string {
	var pe *proxyError
	if errors.As(err, &pe) {
		return pe.text
	}
	return ""
}

type providerTransport struct{ base *http.Transport }

func (t *providerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if proxy, proxyErr := t.base.Proxy(req); proxy == nil && proxyErr == nil {
		return resp, err
	}
	if err != nil {
		return nil, hideProxy(err)
	}
	if resp.StatusCode == http.StatusProxyAuthRequired {
		resp.Body.Close()
		return nil, refused(resp.StatusCode)
	}
	resp.Body = &proxiedBody{resp.Body}
	return resp, nil
}

// proxiedBody hides the proxy in errors while a response is read.
type proxiedBody struct{ io.ReadCloser }

func (b *proxiedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && err != io.EOF {
		err = hideProxy(err)
	}
	return n, err
}

// proxyError is err with a text that does not say where the proxy is.
type proxyError struct {
	text string
	err  error
}

func (e *proxyError) Error() string   { return e.text }
func (e *proxyError) Unwrap() error   { return e.err }
func (e *proxyError) Timeout() bool   { return timeout(e.err) }
func (e *proxyError) Temporary() bool { return timeout(e.err) }

func timeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func hideProxy(err error) error {
	var op *net.OpError
	if !errors.As(err, &op) {
		if text := Redact(err.Error()); text != err.Error() {
			return &proxyError{text, err}
		}
		return err
	}
	text := "the connection through the proxy failed: "
	if op.Op == "proxyconnect" {
		text = "could not connect to the proxy: "
	}
	var (
		dns     *net.DNSError
		errno   syscall.Errno
		unknown x509.UnknownAuthorityError
		cert    *tls.CertificateVerificationError
	)
	switch {
	case timeout(err):
		text += "timeout"
	case errors.As(err, &dns):
		text += "its host name was not found"
	case errors.As(err, &errno):
		text += errno.Error()
	case errors.As(err, &unknown):
		text += "its certificate is signed by an unknown authority"
	case errors.As(err, &cert):
		text += "its certificate is not valid"
	default:
		text += "network error"
	}
	return &proxyError{text, err}
}
