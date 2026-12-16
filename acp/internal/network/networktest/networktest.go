// SPDX-License-Identifier: Apache-2.0

// Package networktest provides a company network for tests: a proxy that needs
// a password and inspects TLS traffic with certificates of a private CA.
package networktest

import (
	"bufio"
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
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Credentials of the proxy. The password is URL-encoded in its URL.
const (
	User     = "proxy-user"
	Password = "s3cret@word"
)

// CA is a private certificate authority.
type CA struct {
	File string // its certificate in PEM
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

// NewCA returns a new CA.
func NewCA(t *testing.T, name string) *CA {
	t.Helper()
	tmpl := &x509.Certificate{
		Subject:               pkix.Name{CommonName: name},
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	ca := &CA{File: filepath.Join(t.TempDir(), name+".pem")}
	der, key, err := ca.sign(tmpl)
	if err != nil {
		t.Fatal(err)
	}
	ca.key = key
	if ca.cert, err = x509.ParseCertificate(der); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ca.File, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return ca
}

// sign signs tmpl, or makes it self-signed if the CA has no key yet.
func (c *CA) sign(tmpl *x509.Certificate) ([]byte, *ecdsa.PrivateKey, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	if tmpl.SerialNumber, err = rand.Int(rand.Reader, big.NewInt(1<<62)); err != nil {
		return nil, nil, err
	}
	tmpl.NotBefore, tmpl.NotAfter = time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	parent, parentKey := c.cert, c.key
	if parentKey == nil {
		parent, parentKey = tmpl, key
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, &key.PublicKey, parentKey)
	return der, key, err
}

// Certificate returns a server certificate for host.
func (c *CA) Certificate(host string) (tls.Certificate, error) {
	tmpl := &x509.Certificate{
		Subject:     pkix.Name{CommonName: host},
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	if ip := net.ParseIP(host); ip != nil {
		tmpl.IPAddresses = []net.IP{ip}
	} else {
		tmpl.DNSNames = []string{host}
	}
	der, key, err := c.sign(tmpl)
	return tls.Certificate{Certificate: [][]byte{der, c.cert.Raw}, PrivateKey: key}, err
}

// Server is a service that is reached directly.
type Server struct {
	URL string
	log requestLog
}

// Requests returns the paths requested so far and forgets them.
func (s *Server) Requests() []string { return s.log.take() }

// NewServer starts a server with a certificate of ca that answers with {}.
func NewServer(t *testing.T, ca *CA) *Server {
	t.Helper()
	cert, err := ca.Certificate("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.log.add(r.URL.Path)
		_, _ = io.WriteString(w, "{}")
	}))
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	s.URL = srv.URL
	return s
}

type requestLog struct {
	mu      sync.Mutex
	entries []string
}

func (l *requestLog) add(s string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.entries = append(l.entries, s)
}

func (l *requestLog) take() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := l.entries
	l.entries = nil
	return out
}

// Proxy answers requests for every host itself, so nothing leaves the machine.
type Proxy struct {
	URL  string // with the user name and password
	Addr string // host:port

	ca     *CA
	maxTLS uint16
	answer http.Handler
	log    requestLog
	srv    *httptest.Server
}

// NewProxy starts a proxy that speaks at most TLS version maxTLS and passes the
// requests it inspects to answer.
func NewProxy(t *testing.T, ca *CA, maxTLS uint16, answer http.HandlerFunc) *Proxy {
	t.Helper()
	p := &Proxy{ca: ca, maxTLS: maxTLS, answer: answer}
	p.srv = httptest.NewServer(p)
	t.Cleanup(p.Close)
	p.Addr = strings.TrimPrefix(p.srv.URL, "http://")
	p.URL = "http://" + url.UserPassword(User, Password).String() + "@" + p.Addr
	return p
}

// Close stops the proxy.
func (p *Proxy) Close() { p.srv.Close() }

// Requests returns the requests so far, such as "TLS 1.2 https://host/path", and
// forgets them. A request without the password is "407".
func (p *Proxy) Requests() []string { return p.log.take() }

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	check := http.Request{Header: http.Header{"Authorization": r.Header["Proxy-Authorization"]}}
	if user, password, _ := check.BasicAuth(); user != User || password != Password {
		p.log.add("407")
		w.Header().Set("Proxy-Authenticate", `Basic realm="company"`)
		w.WriteHeader(http.StatusProxyAuthRequired)
		return
	}
	if r.Method != http.MethodConnect {
		p.log.add(r.URL.String())
		p.answer.ServeHTTP(w, r)
		return
	}
	conn, _, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return
	}
	defer conn.Close()
	_, _ = io.WriteString(conn, "HTTP/1.1 200 Connection established\r\n\r\n")
	cert, err := p.ca.Certificate(r.URL.Hostname())
	if err != nil {
		return
	}
	inner := tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{cert}, MaxVersion: p.maxTLS})
	_ = inner.SetDeadline(time.Now().Add(30 * time.Second))
	req, err := http.ReadRequest(bufio.NewReader(inner))
	if err != nil {
		return
	}
	p.log.add(fmt.Sprintf("%s https://%s%s", tls.VersionName(inner.ConnectionState().Version), r.URL.Hostname(), req.URL.Path))
	rec := httptest.NewRecorder()
	p.answer.ServeHTTP(rec, req)
	resp := rec.Result()
	resp.Close = true
	resp.ContentLength = int64(rec.Body.Len())
	_ = resp.Write(inner)
	_ = inner.Close()
}

// WriteFile writes content to a new file and returns its path.
func WriteFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

const childEnv = "ADJUTANT_NETWORKTEST_CHILD"

// InChild runs fn in a new test process, because Go reads the proxy variables
// and system certificates once per process, and returns its output. Call it
// directly from a top-level test. In the new process it does not return.
func InChild(t *testing.T, fn func()) string {
	t.Helper()
	if os.Getenv(childEnv) == "1" {
		fn()
		t.SkipNow() // ends the test here without another effect
	}
	cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.v")
	cmd.Env = append(os.Environ(), childEnv+"=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("child test: %v\n%s", err, out)
	}
	return string(out)
}
