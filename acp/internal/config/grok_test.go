// SPDX-License-Identifier: Apache-2.0

package config

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/acp/internal/drain"
)

func loadGrok(t *testing.T, env map[string]string) Config {
	t.Helper()
	all := map[string]string{"ADJUTANT_ACP_MODE": "grok", "ADJUTANT_STATE_DIR": "/var/state", "ADJUTANT_TOOLS_DIR": t.TempDir(), "ADJUTANT_AUTH_SHARE_DIR": t.TempDir()}
	for k, v := range env {
		all[k] = v
	}
	cfg, err := LoadFromEnv(func(k string) string { return all[k] })
	if err != nil {
		t.Fatalf("LoadFromEnv: %v", err)
	}
	return cfg
}

func putExecutable(t *testing.T, path string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestGrokModeDefaults(t *testing.T) {
	cfg := loadGrok(t, nil)
	if cfg.Harness() != HarnessGrok || cfg.Provider != "xai" {
		t.Errorf("harness %q, provider %q", cfg.Harness(), cfg.Provider)
	}
	if cfg.ACPBin != "/usr/local/bin/grok" {
		t.Errorf("ACPBin %q", cfg.ACPBin)
	}
	if got := strings.Join(cfg.ACPArgs, " "); got != "agent --no-leader stdio" {
		t.Errorf("ACPArgs %q", got)
	}
	if cfg.GrokConfigDir != "/var/state/grok" || cfg.AuthSentinel != "/var/state/grok/auth.json" {
		t.Errorf("GrokConfigDir %q, AuthSentinel %q", cfg.GrokConfigDir, cfg.AuthSentinel)
	}
	if !slices.Equal(cfg.ExpectedRuntimes, []string{"acp", "grok"}) {
		t.Errorf("ExpectedRuntimes %v", cfg.ExpectedRuntimes)
	}
}

// GROK_EXECUTABLE, then the tools folder, then PATH.
func TestGrokProgramOrder(t *testing.T) {
	tools, path := t.TempDir(), t.TempDir()
	env := map[string]string{"ADJUTANT_TOOLS_DIR": tools, "PATH": "relative:" + t.TempDir() + ":" + path}
	inPath := putExecutable(t, filepath.Join(path, "grok"))
	if got := loadGrok(t, env).ACPBin; got != inPath {
		t.Errorf("ACPBin %q, want the one in PATH", got)
	}
	inTools := putExecutable(t, filepath.Join(tools, "bin", "grok"))
	if got := loadGrok(t, env).ACPBin; got != inTools {
		t.Errorf("ACPBin %q, want the one in the tools folder", got)
	}
	env["GROK_EXECUTABLE"] = "/srv/grok"
	if got := loadGrok(t, env).ACPBin; got != "/srv/grok" {
		t.Errorf("ACPBin %q, want GROK_EXECUTABLE", got)
	}
	env["ADJUTANT_ACP_BIN"] = "/srv/other"
	if got := loadGrok(t, env).ACPBin; got != "/srv/other" {
		t.Errorf("ACPBin %q, want ADJUTANT_ACP_BIN", got)
	}
}

// An API key is used only in grok mode, without a shared sign-in and without
// a profile.
func TestGrokAPIKeyNeverBesideASubscription(t *testing.T) {
	cfg := loadGrok(t, map[string]string{"XAI_API_KEY": "xai-key"})
	if cfg.XAIAPIKey != "xai-key" || cfg.GrokSubscription() || cfg.AuthSentinel != "" {
		t.Errorf("explicit key: subscription %v, sentinel %q", cfg.GrokSubscription(), cfg.AuthSentinel)
	}
	cfg = loadGrok(t, map[string]string{"XAI_API_KEY": "xai-key", "ADJUTANT_GROK_AUTH_FILE": "/share/auth.json"})
	if cfg.XAIAPIKey != "" || !cfg.GrokSubscription() || cfg.AuthSentinel != "/share/auth.json" {
		t.Errorf("shared sign-in: subscription %v, sentinel %q", cfg.GrokSubscription(), cfg.AuthSentinel)
	}
	if loadGrok(t, map[string]string{"XAI_API_KEY": "xai-key", "ADJUTANT_ACP_MODE": "agy"}).XAIAPIKey != "" {
		t.Error("the key was read for another agent")
	}

	tools, share := t.TempDir(), t.TempDir()
	bin := putExecutable(t, filepath.Join(tools, "bin", "grok"))
	shared := filepath.Join(share, "ref", "auth.json")
	if err := os.MkdirAll(filepath.Dir(shared), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(shared, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"XAI_API_KEY": "xai-key", "ADJUTANT_TOOLS_DIR": tools, "ADJUTANT_AUTH_SHARE_DIR": share}
	for _, tc := range []struct {
		profile Profile
		file    string
	}{
		{Profile{Harness: "grok", Provider: "xai", CredentialRef: "ref"}, shared},
		{Profile{Provider: "xai", CredentialRef: "ref"}, shared},
		{Profile{Provider: "grok", CredentialRef: "ref"}, shared},
		{Profile{CredentialRef: "ref"}, shared},
		{Profile{Harness: "grok"}, ""},
	} {
		cfg := loadGrok(t, env)
		if err := cfg.ApplyProfile(&tc.profile); err != nil {
			t.Fatalf("%+v: %v", tc.profile, err)
		}
		if cfg.ACPMode != HarnessGrok || cfg.ACPBin != bin || cfg.Provider != "xai" || cfg.XAIAPIKey != "" || !cfg.GrokSubscription() || cfg.GrokAuthFile != tc.file {
			t.Errorf("%+v: mode %q, bin %q, provider %q, file %q", tc.profile, cfg.ACPMode, cfg.ACPBin, cfg.Provider, cfg.GrokAuthFile)
		}
		if drop := cfg.AccountEnv(); !slices.Contains(drop, "XAI_API_KEY") || !slices.Contains(drop, "GROK_AUTH_PATH") {
			t.Errorf("AccountEnv %v", drop)
		}
	}

	// Another account's folder is never used instead.
	cfg = loadGrok(t, env)
	if err := cfg.ApplyProfile(&Profile{Harness: "grok", CredentialRef: "other"}); err == nil {
		t.Error("a missing folder was accepted")
	}
	if err := os.MkdirAll(filepath.Join(share, "empty"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg = loadGrok(t, env)
	if err := cfg.ApplyProfile(&Profile{Harness: "grok", CredentialRef: "empty"}); !errors.Is(err, drain.ErrNoSignIn) {
		t.Errorf("folder without a sign-in: %v", err)
	}
	cfg = loadGrok(t, env)
	if err := cfg.ApplyProfile(&Profile{Harness: "grok", CredentialRef: "../ref"}); !errors.Is(err, ErrProfile) {
		t.Errorf("ref outside the share: %v", err)
	}
}
