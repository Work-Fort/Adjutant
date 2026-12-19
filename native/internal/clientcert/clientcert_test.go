// SPDX-License-Identifier: Apache-2.0

package clientcert_test

import (
	"crypto/tls"
	"testing"

	"github.com/Work-Fort/Adjutant/native/internal/clientcert"
	"github.com/Work-Fort/Adjutant/native/internal/tlstest"
)

func TestGetClientCertificateReloads(t *testing.T) {
	tlstest.CheckClientCertReload(t, func(certFile, keyFile, caFile string) (*tls.Config, error) {
		getCert, err := clientcert.GetClientCertificate(certFile, keyFile)
		if err != nil {
			return nil, err
		}
		ca, err := tlstest.LoadPool(caFile)
		if err != nil {
			return nil, err
		}
		return &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: ca, GetClientCertificate: getCert}, nil
	})
}
