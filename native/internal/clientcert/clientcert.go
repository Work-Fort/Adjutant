// SPDX-License-Identifier: Apache-2.0

// Package clientcert serves an mTLS client certificate that is reloaded from
// disk on every new TLS handshake, so a certificate renewed in place (for
// example by a drive's cert renewer) is picked up without a restart.
//
// The package is the same in adjutant-acp and adjutant-native (checked by
// copy_test.go in adjutant-native).
package clientcert

import (
	"crypto/tls"
	"crypto/x509"
	"sync"
	"time"
)

// GetClientCertificate loads certFile and keyFile once, so a missing or
// invalid pair fails at startup, and returns a tls.Config.GetClientCertificate
// callback that reloads the pair on every new handshake.
//
// When a reload fails (for example mid-rotation, with the certificate and key
// momentarily mismatched), the callback keeps serving the last certificate it
// loaded, but only while that certificate is unexpired; otherwise it returns
// the reload error. It starts no goroutines and watches no files.
func GetClientCertificate(certFile, keyFile string) (func(*tls.CertificateRequestInfo) (*tls.Certificate, error), error) {
	cert, err := load(certFile, keyFile)
	if err != nil {
		return nil, err
	}
	var mu sync.Mutex
	cached := cert
	return func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
		fresh, err := load(certFile, keyFile)
		mu.Lock()
		defer mu.Unlock()
		if err == nil {
			cached = fresh
			return fresh, nil
		}
		if cached.Leaf != nil && time.Now().Before(cached.Leaf.NotAfter) {
			return cached, nil
		}
		return nil, err
	}, nil
}

func load(certFile, keyFile string) (*tls.Certificate, error) {
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, err
	}
	if cert.Leaf == nil {
		leaf, err := x509.ParseCertificate(cert.Certificate[0])
		if err != nil {
			return nil, err
		}
		cert.Leaf = leaf
	}
	return &cert, nil
}
