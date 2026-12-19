// SPDX-License-Identifier: Apache-2.0

package config

import (
	"crypto/tls"
	"testing"

	"github.com/Work-Fort/Adjutant/native/internal/tlstest"
)

func TestBuildTLSConfigReloadsClientCertificate(t *testing.T) {
	for name, build := range map[string]func(TLSConfig) (*tls.Config, error){
		"BuildTLSConfig":    BuildTLSConfig,
		"BuildLLMTLSConfig": BuildLLMTLSConfig,
	} {
		t.Run(name, func(t *testing.T) {
			tlstest.CheckClientCertReload(t, func(certFile, keyFile, caFile string) (*tls.Config, error) {
				return build(TLSConfig{CertFile: certFile, KeyFile: keyFile, CAFile: caFile})
			})
		})
	}
}
