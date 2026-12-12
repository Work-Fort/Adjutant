// SPDX-License-Identifier: Apache-2.0

package config

import (
	"crypto/tls"
	"os"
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

func TestLoadFromEnvToolsDirResolution(t *testing.T) {
	toolsDir := t.TempDir()
	binDir := filepath.Join(toolsDir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	// Without <ToolsDir>/bin/agy present, falls back to /usr/local/bin/agy.
	cfg, err := LoadFromEnv(func(k string) string {
		if k == "ADJUTANT_TOOLS_DIR" {
			return toolsDir
		}
		return ""
	})
	if err != nil {
		t.Fatalf("LoadFromEnv: %v", err)
	}
	if cfg.ToolsDir != toolsDir {
		t.Fatalf("expected ToolsDir=%q, got %q", toolsDir, cfg.ToolsDir)
	}
	if cfg.ACPBin != "/usr/local/bin/agy" {
		t.Fatalf("expected fallback /usr/local/bin/agy, got %q", cfg.ACPBin)
	}

	// When <ToolsDir>/bin/agy exists, ADJUTANT_ACP_BIN unset prefers it.
	toolsAgy := filepath.Join(binDir, "agy")
	if err := os.WriteFile(toolsAgy, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	cfg, err = LoadFromEnv(func(k string) string {
		if k == "ADJUTANT_TOOLS_DIR" {
			return toolsDir
		}
		return ""
	})
	if err != nil {
		t.Fatalf("LoadFromEnv: %v", err)
	}
	if cfg.ACPBin != toolsAgy {
		t.Fatalf("expected %q, got %q", toolsAgy, cfg.ACPBin)
	}

	// Explicit ADJUTANT_ACP_BIN overrides ToolsDir resolution.
	cfg, err = LoadFromEnv(func(k string) string {
		switch k {
		case "ADJUTANT_TOOLS_DIR":
			return toolsDir
		case "ADJUTANT_ACP_BIN":
			return "/custom/agy"
		default:
			return ""
		}
	})
	if err != nil {
		t.Fatalf("LoadFromEnv: %v", err)
	}
	if cfg.ACPBin != "/custom/agy" {
		t.Fatalf("expected /custom/agy, got %q", cfg.ACPBin)
	}
}
