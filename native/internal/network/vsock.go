// SPDX-License-Identifier: Apache-2.0

package network

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// The vsock transport serves isolated runs in a microVM without a network
// ("network: none"): the guest reaches one OpenAI-compatible endpoint on the
// host through AF_VSOCK, and nothing else. The trusted launcher maps
// ADJUTANT_OPENAI_BASE_URL to vsock://2:<port>/v1; the host side holds the
// credentials, the TLS settings and the choice of upstream.
const (
	// VsockScheme is the URL scheme of the transport.
	VsockScheme = "vsock"
	// VsockHostCID is VMADDR_CID_HOST, the only context ID the guest may dial.
	VsockHostCID = 2
	// VsockMinPort is the lowest port allowed. Ports up to 1024 are privileged,
	// and 1024 is the Kata agent's control port.
	VsockMinPort = 1025
	// VsockHost is the fixed Host header of every request over the transport.
	VsockHost = "vsock.local"
	// VsockBaseURL is the base URL the HTTP client uses over the transport.
	VsockBaseURL = "http://" + VsockHost + "/v1"
)

// ErrVsockURL marks an invalid vsock:// URL.
var ErrVsockURL = errors.New("invalid vsock base URL")

// ErrVsockRedirect is returned for any HTTP redirect over the transport.
var ErrVsockRedirect = errors.New("vsock transport refuses HTTP redirects")

// IsVsockURL reports whether raw uses the vsock:// scheme (in any case). It
// does not check the rest of the URL: use ParseVsockURL for that.
func IsVsockURL(raw string) bool {
	scheme, _, ok := strings.Cut(strings.TrimSpace(raw), ":")
	return ok && strings.EqualFold(scheme, VsockScheme)
}

// ParseVsockURL checks raw strictly and returns its port. Only
// vsock://2:<port>, vsock://2:<port>/ and vsock://2:<port>/v1 (with an optional
// trailing slash) are accepted, with a port from VsockMinPort to 2^32-1.
// Errors never quote raw.
func ParseVsockURL(raw string) (uint32, error) {
	fail := func(why string) (uint32, error) { return 0, fmt.Errorf("%w: %s", ErrVsockURL, why) }
	if raw != strings.TrimSpace(raw) {
		return fail("surrounding spaces")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fail("not a valid URL")
	}
	if u.Scheme != VsockScheme {
		return fail("the scheme must be vsock")
	}
	if u.Opaque != "" {
		return fail("the URL must be vsock://2:<port>")
	}
	if u.User != nil {
		return fail("the URL must not hold user information")
	}
	if u.RawQuery != "" || u.ForceQuery {
		return fail("the URL must not have a query")
	}
	if u.Fragment != "" || strings.Contains(raw, "#") {
		return fail("the URL must not have a fragment")
	}
	if u.Hostname() != strconv.Itoa(VsockHostCID) {
		return fail("the host must be the host CID 2")
	}
	port := u.Port()
	if port == "" {
		return fail("a port is required")
	}
	for _, r := range port {
		if r < '0' || r > '9' {
			return fail("the port must be a number")
		}
	}
	n, err := strconv.ParseUint(port, 10, 32)
	if err != nil {
		return fail("the port is out of range")
	}
	if n < VsockMinPort {
		return fail("the port must be at least 1025 (1024 is the Kata control port)")
	}
	if u.RawPath != "" {
		return fail("the path must be empty, / or /v1")
	}
	switch u.Path {
	case "", "/", "/v1", "/v1/":
	default:
		return fail("the path must be empty, / or /v1")
	}
	return uint32(n), nil
}

// CanonicalVsockURL returns vsock://2:<port>/v1.
func CanonicalVsockURL(port uint32) string {
	return fmt.Sprintf("%s://%d:%d/v1", VsockScheme, VsockHostCID, port)
}

// VsockAddr is the address of a vsock connection.
type VsockAddr struct {
	CID  uint32
	Port uint32
}

// Network returns "vsock".
func (VsockAddr) Network() string { return VsockScheme }

func (a VsockAddr) String() string { return fmt.Sprintf("%d:%d", a.CID, a.Port) }

// vsockDial connects to (cid, port) over AF_VSOCK. Tests replace it.
var vsockDial = dialVsock

// VsockTransport returns an HTTP/1.1 transport that dials only
// (AF_VSOCK, CID 2, port), whatever host a request names: no proxy, no DNS,
// no TCP and no TLS. A failed dial fails the request; nothing else is tried.
func VsockTransport(port uint32) *http.Transport {
	return vsockTransport(port, vsockDial)
}

// VsockDialer connects to (cid, port); VsockClientDialer takes one for tests.
type VsockDialer func(ctx context.Context, cid, port uint32) (net.Conn, error)

// vsockDialTimeout bounds every AF_VSOCK connect, also when the request has
// no deadline. Tests shorten it.
var vsockDialTimeout = 30 * time.Second

// dialCtxKey carries the per-request dial context from vsockOnly.RoundTrip
// to the transport's DialContext. net/http dials with
// context.WithoutCancel(req.Context()), which keeps values but drops the
// request's cancellation; the carried context restores it.
type dialCtxKey struct{}

func vsockTransport(port uint32, dial VsockDialer) *http.Transport {
	return &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			dialCtx, ok := ctx.Value(dialCtxKey{}).(context.Context)
			if !ok {
				// Not sent through vsockOnly: still bound by the dial timeout.
				var cancel context.CancelFunc
				dialCtx, cancel = context.WithTimeout(ctx, vsockDialTimeout)
				defer cancel()
			}
			conn, err := dial(dialCtx, VsockHostCID, port)
			if err != nil {
				if cerr := dialCtx.Err(); cerr != nil {
					return nil, cerr
				}
				return nil, err
			}
			if cerr := dialCtx.Err(); cerr != nil {
				// Connected after the request gave up or timed out: never use it.
				_ = conn.Close()
				return nil, cerr
			}
			return conn, nil
		},
		DialTLSContext: func(context.Context, string, string) (net.Conn, error) {
			return nil, errors.New("vsock transport does not use TLS")
		},
		ForceAttemptHTTP2: false,
		TLSNextProto:      map[string]func(string, *tls.Conn) http.RoundTripper{},
		// One connection per request: a late or idle connection is never
		// pooled or reused.
		DisableKeepAlives:     true,
		MaxIdleConns:          0,
		ResponseHeaderTimeout: 0,
	}
}

// VsockClient returns an HTTP client over VsockTransport that refuses every
// redirect and only sends requests to VsockHost over plain HTTP.
func VsockClient(port uint32, timeout time.Duration) *http.Client {
	return VsockClientDialer(port, timeout, vsockDial)
}

// VsockClientDialer is VsockClient with dial in place of AF_VSOCK, so tests
// can serve the transport over a pipe. Never use it outside tests.
func VsockClientDialer(port uint32, timeout time.Duration, dial VsockDialer) *http.Client {
	return &http.Client{
		Transport: vsockOnly{vsockTransport(port, dial)},
		Timeout:   timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return ErrVsockRedirect
		},
	}
}

// vsockOnly refuses requests to anything but http://vsock.local.
type vsockOnly struct{ base http.RoundTripper }

func (t vsockOnly) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "http" || req.URL.Host != VsockHost || (req.Host != "" && req.Host != VsockHost) {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, errors.New("vsock transport only sends requests to " + VsockBaseURL)
	}
	// Bind the dial to the request's cancellation and deadline, and to the
	// finite dial timeout. Cancelling dialCtx once RoundTrip returns only ends
	// a dial still pending; an established connection lives on the request.
	dialCtx, cancel := context.WithTimeout(req.Context(), vsockDialTimeout)
	defer cancel()
	req = req.WithContext(context.WithValue(req.Context(), dialCtxKey{}, dialCtx))
	return t.base.RoundTrip(req)
}
