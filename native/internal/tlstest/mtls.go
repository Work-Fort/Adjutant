// SPDX-License-Identifier: Apache-2.0

package tlstest

import (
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
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// CA is a test certificate authority that issues server and client certificates.
type CA struct {
	File string // PEM file holding the CA certificate

	cert   *x509.Certificate
	key    *ecdsa.PrivateKey
	pool   *x509.CertPool
	serial atomic.Int64
}

// NewCA creates a CA whose certificate is written to a temporary file.
func NewCA(t *testing.T) *CA {
	t.Helper()
	key := newKey(t)
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "tlstest CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	ca := &CA{File: filepath.Join(t.TempDir(), "ca.pem"), cert: cert, key: key, pool: x509.NewCertPool()}
	ca.pool.AddCert(cert)
	ca.serial.Store(1)
	writeFile(t, ca.File, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	return ca
}

// Pair is a PEM-encoded certificate and private key issued by a CA.
type Pair struct {
	Serial  int64
	CertPEM []byte
	KeyPEM  []byte
}

// Write writes the pair to certFile and keyFile.
func (p Pair) Write(t *testing.T, certFile, keyFile string) {
	t.Helper()
	writeFile(t, certFile, p.CertPEM)
	writeFile(t, keyFile, p.KeyPEM)
}

// Issue issues a client certificate valid from notBefore to notAfter.
func (ca *CA) Issue(t *testing.T, name string, notBefore, notAfter time.Time) Pair {
	t.Helper()
	serial := ca.serial.Add(1)
	key := newKey(t)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial),
		Subject:      pkix.Name{CommonName: name},
		NotBefore:    notBefore,
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return Pair{
		Serial:  serial,
		CertPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		KeyPEM:  pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}),
	}
}

// MTLSServer is a TLS 1.3 server that requires a client certificate signed by
// its CA and records the serial number of the last one it saw.
type MTLSServer struct {
	URL string

	mu     sync.Mutex
	serial int64
}

// LastSerial returns the serial number of the last client certificate seen.
func (s *MTLSServer) LastSerial() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.serial
}

// NewMTLSServer starts an MTLSServer for ca that is closed when the test ends.
func NewMTLSServer(t *testing.T, ca *CA) *MTLSServer {
	t.Helper()
	s := &MTLSServer{}
	s.URL = ca.Serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.serial = r.TLS.PeerCertificates[0].SerialNumber.Int64()
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, "{}")
	}))
	return s
}

// Serve starts a TLS 1.3 server for handler that requires a client certificate
// signed by ca, and returns its URL. It is closed when the test ends.
func (ca *CA) Serve(t *testing.T, handler http.Handler) string {
	t.Helper()
	key := newKey(t)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(ca.serial.Add(1)),
		Subject:      pkix.Name{CommonName: "tlstest server"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(handler)
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.TLS = &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    ca.pool,
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv.URL
}

// CheckClientCertReload checks that build, given client certificate, key and
// CA files, returns a *tls.Config that fails fast on a missing keypair and
// reloads the client certificate from disk on every new handshake:
//
//   - the first handshake presents cert A;
//   - after A is replaced on disk by B, the next new connection presents B;
//   - a mismatched pair mid-rotation falls back to the cached, unexpired B,
//     and the following valid replacement C is picked up;
//   - with an expired cached certificate and an unloadable pair on disk, the
//     reload error is returned instead of the expired certificate.
func CheckClientCertReload(t *testing.T, build func(certFile, keyFile, caFile string) (*tls.Config, error)) {
	t.Helper()
	ca := NewCA(t)
	srv := NewMTLSServer(t, ca)
	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "client.crt"), filepath.Join(dir, "client.key")

	if _, err := build(certFile, keyFile, ca.File); err == nil {
		t.Fatal("missing keypair: build succeeded")
	}

	now := time.Now()
	a := ca.Issue(t, "client-a", now.Add(-time.Hour), now.Add(time.Hour))
	b := ca.Issue(t, "client-b", now.Add(-time.Hour), now.Add(time.Hour))
	c := ca.Issue(t, "client-c", now.Add(-time.Hour), now.Add(time.Hour))
	a.Write(t, certFile, keyFile)

	cfg, err := build(certFile, keyFile, ca.File)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.GetClientCertificate == nil || len(cfg.Certificates) != 0 {
		t.Fatalf("client certificate is static: GetClientCertificate set %v, %d Certificates", cfg.GetClientCertificate != nil, len(cfg.Certificates))
	}
	tr := &http.Transport{TLSClientConfig: cfg}
	t.Cleanup(tr.CloseIdleConnections)
	client := &http.Client{Timeout: 10 * time.Second, Transport: tr}
	get := func(step string, want int64) {
		t.Helper()
		tr.CloseIdleConnections()
		resp, err := client.Get(srv.URL)
		if err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		// Read to EOF, so the connection is idle when Close returns. Since Go 1.27
		// Close drains an unread body in the background, and the connection could
		// become idle after the next CloseIdleConnections and be used again.
		_, err = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatalf("%s: read body: %v", step, err)
		}
		if got := srv.LastSerial(); got != want {
			t.Fatalf("%s: server saw serial %d, want %d", step, got, want)
		}
	}

	get("initial", a.Serial)
	b.Write(t, certFile, keyFile)
	get("after rotation to B", b.Serial)
	writeFile(t, certFile, c.CertPEM) // key still B's: mismatched mid-rotation
	get("mid-rotation fallback", b.Serial)
	writeFile(t, keyFile, c.KeyPEM)
	get("after rotation to C", c.Serial)

	expired := ca.Issue(t, "client-expired", now.Add(-2*time.Hour), now.Add(-time.Hour))
	expired.Write(t, certFile, keyFile)
	cfg, err = build(certFile, keyFile, ca.File)
	if err != nil {
		t.Fatalf("expired keypair: startup load: %v", err)
	}
	writeFile(t, keyFile, []byte("not a key"))
	if cert, err := cfg.GetClientCertificate(&tls.CertificateRequestInfo{}); err == nil {
		t.Fatalf("expired cached certificate served: serial %v", cert.Leaf.SerialNumber)
	}
}

// LoadPool returns a certificate pool holding the PEM certificates in file.
func LoadPool(file string) (*x509.CertPool, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(data) {
		return nil, fmt.Errorf("%s: no certificates found", file)
	}
	return pool, nil
}

func newKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func writeFile(t *testing.T, name string, data []byte) {
	t.Helper()
	if err := os.WriteFile(name, data, 0o600); err != nil {
		t.Fatal(err)
	}
}
