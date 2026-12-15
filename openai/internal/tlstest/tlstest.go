// SPDX-License-Identifier: Apache-2.0

// Package tlstest provides helpers for testing which CAs TLS clients trust.
package tlstest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

const childEnv = "ADJUTANT_TLSTEST_CHILD"

// Server is a TLS server with its own self-signed certificate. It answers
// every request with an empty JSON object.
type Server struct {
	URL    string
	CAFile string // PEM file that verifies the server

	hits atomic.Int64
}

// Hits returns how many requests got past the TLS handshake.
func (s *Server) Hits() int64 { return s.hits.Load() }

// NewServer starts a Server that is closed when the test ends.
func NewServer(t *testing.T, name string) *Server {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:           []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{CAFile: filepath.Join(t.TempDir(), name+".pem")}
	if err := os.WriteFile(s.CAFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		s.hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, "{}")
	}))
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	s.URL = srv.URL
	return s
}

// WithSystemRoot runs fn with a server that is the only one trusted by the
// system roots. fn runs in a re-executed test process, because crypto/x509
// loads the system roots only once per process. Call it directly from a
// top-level test.
func WithSystemRoot(t *testing.T, fn func(system *Server)) {
	t.Helper()
	if os.Getenv(childEnv) == "1" {
		system := NewServer(t, "system")
		t.Setenv("SSL_CERT_FILE", system.CAFile)
		t.Setenv("SSL_CERT_DIR", t.TempDir())
		fn(system)
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.v")
	cmd.Env = append(os.Environ(), childEnv+"=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("child test: %v\n%s", err, out)
	}
}
