// SPDX-License-Identifier: Apache-2.0

package config

import (
	"crypto/tls"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLoadFromEnvDefaultsAndSecretFiles(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "openai.key")
	if err := os.WriteFile(keyPath, []byte("test-key-from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	env := map[string]string{
		"ADJUTANT_OPENAI_BASE_URL":     "http://localhost:8080/v1/",
		"ADJUTANT_OPENAI_MODEL":        "local-model",
		"ADJUTANT_OPENAI_API_KEY_FILE": keyPath,
		"ADJUTANT_TLS_CERT":            "/etc/certs/client.pem",
		"ADJUTANT_TLS_KEY":             "/etc/certs/client.key",
		"ADJUTANT_TLS_CA":              "/etc/certs/ca.pem",
	}

	cfg, err := LoadFromEnv(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("LoadFromEnv: %v", err)
	}
	if cfg.OpenAIBaseURL != "http://localhost:8080/v1" {
		t.Fatalf("unexpected base URL: %q", cfg.OpenAIBaseURL)
	}
	if cfg.OpenAIAPIKey != "test-key-from-file" {
		t.Fatalf("unexpected api key: %q", cfg.OpenAIAPIKey)
	}
	if cfg.HiveTLS.CertFile != "/etc/certs/client.pem" || cfg.OpenAITLS.CAFile != "/etc/certs/ca.pem" {
		t.Fatalf("expected fallback TLS paths to propagate: hive=%+v openai=%+v", cfg.HiveTLS, cfg.OpenAITLS)
	}
	if cfg.ReasoningBudgetTokens != 4096 || cfg.CompactReasoningBudgetTokens != 512 || cfg.CompactMaxBytes != 8192 {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
	if cfg.AgentName != "adjutant-openai" {
		t.Fatalf("expected default AgentName adjutant-openai, got %q", cfg.AgentName)
	}
	if cfg.HiveMemoryMaxBytes != 16384 {
		t.Fatalf("expected default HiveMemoryMaxBytes 16384, got %d", cfg.HiveMemoryMaxBytes)
	}
	if cfg.BootstrapFileSet {
		t.Fatal("expected BootstrapFileSet false when ADJUTANT_BOOTSTRAP_FILE is unset")
	}

	env["ADJUTANT_AGENT_NAME"] = "agent-sandbox-openai"
	env["ADJUTANT_HIVE_MEMORY_MAX_BYTES"] = "8192"
	env["ADJUTANT_BOOTSTRAP_FILE"] = "/tmp/custom-bootstrap.md"
	cfg, err = LoadFromEnv(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("LoadFromEnv with ADJUTANT_AGENT_NAME: %v", err)
	}
	if !cfg.BootstrapFileSet || cfg.BootstrapFile != "/tmp/custom-bootstrap.md" {
		t.Fatalf("expected custom BootstrapFileSet=true, got %+v", cfg)
	}
	if cfg.AgentName != "agent-sandbox-openai" {
		t.Fatalf("expected custom AgentName agent-sandbox-openai, got %q", cfg.AgentName)
	}
	if cfg.HiveMemoryMaxBytes != 8192 {
		t.Fatalf("expected custom HiveMemoryMaxBytes 8192, got %d", cfg.HiveMemoryMaxBytes)
	}
}

func TestBuildTLSConfigRequiresPair(t *testing.T) {
	if _, err := BuildTLSConfig(TLSConfig{CertFile: "/tmp/only-cert.pem"}); err == nil {
		t.Fatal("expected error when only CertFile is set")
	}

	tc, err := BuildTLSConfig(TLSConfig{})
	if err != nil {
		t.Fatalf("BuildTLSConfig(empty): %v", err)
	}
	if tc.MinVersion != tls.VersionTLS13 {
		t.Fatalf("expected TLS 1.3 MinVersion, got %x", tc.MinVersion)
	}
}

func TestLoadFromLookupSharkfinHandle(t *testing.T) {
	lookupMap := func(m map[string]string) func(string) (string, bool) {
		return func(k string) (string, bool) {
			v, ok := m[k]
			return v, ok
		}
	}

	cfg, err := LoadFromLookup(lookupMap(map[string]string{"ADJUTANT_OPENAI_BASE_URL": "http://127.0.0.1:8080/v1", "ADJUTANT_OPENAI_MODEL": "m"}))
	if err != nil || cfg.SharkfinHandleSet || cfg.SharkfinHandle != "" {
		t.Fatalf("expected unset handle defaults, got set=%v handle=%q err=%v", cfg.SharkfinHandleSet, cfg.SharkfinHandle, err)
	}
	if cfg.PreemptGrace != 15*time.Second {
		t.Fatalf("unexpected PreemptGrace default: %s", cfg.PreemptGrace)
	}

	cfg, err = LoadFromLookup(lookupMap(map[string]string{"ADJUTANT_OPENAI_BASE_URL": "http://127.0.0.1:8080/v1", "ADJUTANT_OPENAI_MODEL": "m", "ADJUTANT_SHARKFIN_HANDLE": ""}))
	if err != nil || !cfg.SharkfinHandleSet || cfg.SharkfinHandle != "" {
		t.Fatalf("expected explicit empty override, got set=%v handle=%q err=%v", cfg.SharkfinHandleSet, cfg.SharkfinHandle, err)
	}

	cfg, err = LoadFromLookup(lookupMap(map[string]string{"ADJUTANT_OPENAI_BASE_URL": "http://127.0.0.1:8080/v1", "ADJUTANT_OPENAI_MODEL": "m", "ADJUTANT_SHARKFIN_HANDLE": "showrunner"}))
	if err != nil || !cfg.SharkfinHandleSet || cfg.SharkfinHandle != "showrunner" {
		t.Fatalf("expected custom handle, got set=%v handle=%q err=%v", cfg.SharkfinHandleSet, cfg.SharkfinHandle, err)
	}
}
