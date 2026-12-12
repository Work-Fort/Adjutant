// SPDX-License-Identifier: GPL-3.0-or-later

package config

import (
	"crypto/tls"
	"path/filepath"
	"testing"
)

func TestLoadFromEnvAgyDefaultsAndTLS13(t *testing.T) {
	env := map[string]string{
		"ADJUTANT_STATE_DIR": "/var/state",
		"ADJUTANT_TLS_CERT":  "/etc/tls/cert.pem",
		"ADJUTANT_TLS_KEY":   "/etc/tls/key.pem",
	}

	cfg, err := LoadFromEnv(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("LoadFromEnv: %v", err)
	}
	if cfg.GeminiDir != "/var/state/gemini" {
		t.Fatalf("unexpected GeminiDir: %q", cfg.GeminiDir)
	}
	wantSentinel := filepath.Join("/var/state/gemini", "antigravity-cli", "antigravity-oauth-token")
	if cfg.AuthSentinel != wantSentinel {
		t.Fatalf("unexpected AuthSentinel: %q", cfg.AuthSentinel)
	}
	if len(cfg.ACPArgs) < 4 || cfg.ACPArgs[0] != "acp" || cfg.ACPArgs[1] != "--stdio" {
		t.Fatalf("unexpected ACPArgs: %v", cfg.ACPArgs)
	}
	if cfg.HiveTLS.CertFile != "/etc/tls/cert.pem" {
		t.Fatalf("expected fallback TLS cert: %+v", cfg.HiveTLS)
	}

	tc, err := BuildTLSConfig(TLSConfig{})
	if err != nil {
		t.Fatalf("BuildTLSConfig: %v", err)
	}
	if tc.MinVersion != tls.VersionTLS13 {
		t.Fatalf("expected TLS 1.3 MinVersion, got %x", tc.MinVersion)
	}
}
