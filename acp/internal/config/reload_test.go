// SPDX-License-Identifier: Apache-2.0

package config

import (
	"crypto/tls"
	"testing"

	"github.com/Work-Fort/Adjutant/acp/internal/tlstest"
)

func TestBuildTLSConfigReloadsClientCertificate(t *testing.T) {
	tlstest.CheckClientCertReload(t, func(certFile, keyFile, caFile string) (*tls.Config, error) {
		return BuildTLSConfig(TLSConfig{CertFile: certFile, KeyFile: keyFile, CAFile: caFile})
	})
}
