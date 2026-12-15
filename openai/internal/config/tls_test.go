// SPDX-License-Identifier: Apache-2.0

package config

import (
	"crypto/tls"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/openai/internal/tlstest"
)

func tlsGet(tc *tls.Config, url string) error {
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{TLSClientConfig: tc}}
	resp, err := client.Get(url)
	if err == nil {
		resp.Body.Close()
	}
	return err
}

func TestBuildLLMTLSConfigCAExtendsSystemRoots(t *testing.T) {
	tlstest.WithSystemRoot(t, func(system *tlstest.Server) {
		private := tlstest.NewServer(t, "private")
		unknown := tlstest.NewServer(t, "unknown")
		tc, err := BuildLLMTLSConfig(TLSConfig{CAFile: private.CAFile})
		if err != nil {
			t.Fatal(err)
		}
		if err := tlsGet(tc, system.URL); err != nil {
			t.Errorf("server signed by system root: %v", err)
		}
		if err := tlsGet(tc, private.URL); err != nil {
			t.Errorf("server signed by configured CA: %v", err)
		}
		if err := tlsGet(tc, unknown.URL); err == nil {
			t.Error("server signed by unknown CA was accepted")
		}
	})
}

func TestBuildTLSConfigCAReplacesSystemRoots(t *testing.T) {
	tlstest.WithSystemRoot(t, func(system *tlstest.Server) {
		private := tlstest.NewServer(t, "private")
		// Prove the system root is in effect before asserting it is ignored.
		if err := tlsGet(nil, system.URL); err != nil {
			t.Fatalf("system root not in effect: %v", err)
		}
		tc, err := BuildTLSConfig(TLSConfig{CAFile: private.CAFile})
		if err != nil {
			t.Fatal(err)
		}
		if err := tlsGet(tc, private.URL); err != nil {
			t.Errorf("server signed by configured CA: %v", err)
		}
		if err := tlsGet(tc, system.URL); err == nil {
			t.Error("server signed only by a system root was accepted")
		}
	})
}

func TestBuildTLSConfigRejectsInvalidCA(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(path, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := BuildTLSConfig(TLSConfig{CAFile: path}); err == nil {
		t.Error("BuildTLSConfig: expected error for CA file without certificates")
	}
	if _, err := BuildLLMTLSConfig(TLSConfig{CAFile: path}); err == nil {
		t.Error("BuildLLMTLSConfig: expected error for CA file without certificates")
	}
}
