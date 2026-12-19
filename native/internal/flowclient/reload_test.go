// SPDX-License-Identifier: Apache-2.0

package flowclient_test

import (
	"crypto/tls"
	"testing"

	"github.com/Work-Fort/Adjutant/native/internal/flowclient"
	"github.com/Work-Fort/Adjutant/native/internal/tlstest"
)

func TestTLSConfigReloadsClientCertificate(t *testing.T) {
	tlstest.CheckClientCertReload(t, func(certFile, keyFile, caFile string) (*tls.Config, error) {
		return flowclient.Config{URL: "https://flow.example", CertFile: certFile, KeyFile: keyFile, CAFile: caFile}.TLSConfig()
	})
}
