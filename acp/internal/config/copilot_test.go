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

func loadCopilot(t *testing.T, env map[string]string) Config {
	t.Helper()
	// The sign-in share is the test's own unless a case names one, so the
	// host's /run/workfort-auth is never read.
	all := map[string]string{"ADJUTANT_ACP_MODE": "copilot", "ADJUTANT_STATE_DIR": "/var/state", "ADJUTANT_TOOLS_DIR": t.TempDir(), "ADJUTANT_AUTH_SHARE_DIR": t.TempDir()}
	for k, v := range env {
		all[k] = v
	}
	cfg, err := LoadFromEnv(func(k string) string { return all[k] })
	if err != nil {
		t.Fatalf("LoadFromEnv: %v", err)
	}
	return cfg
}

func TestCopilotModeDefaults(t *testing.T) {
	cfg := loadCopilot(t, nil)
	if cfg.Harness() != HarnessCopilot || cfg.Provider != "github-copilot" {
		t.Errorf("harness %q, provider %q", cfg.Harness(), cfg.Provider)
	}
	if cfg.ACPBin != "/usr/local/bin/copilot" {
		t.Errorf("ACPBin %q", cfg.ACPBin)
	}
	if got := strings.Join(cfg.ACPArgs, " "); got != "--acp --stdio" {
		t.Errorf("ACPArgs %q", got)
	}
	if cfg.CopilotConfigDir != "/var/state/copilot" {
		t.Errorf("CopilotConfigDir %q", cfg.CopilotConfigDir)
	}
	if cfg.AuthSentinel != "/var/state/copilot/config.json" {
		t.Errorf("AuthSentinel %q", cfg.AuthSentinel)
	}
	if !slices.Equal(cfg.ExpectedRuntimes, []string{"acp", "copilot"}) {
		t.Errorf("ExpectedRuntimes %v", cfg.ExpectedRuntimes)
	}
	if got := cfg.CheckACPArgs(); !slices.Equal(got, []string{"--acp", "--stdio", "--available-tools", ""}) {
		t.Errorf("CheckACPArgs %q", got)
	}
	if token, err := cfg.CopilotToken(); token != "" || err != nil {
		t.Errorf("CopilotToken = %q, %v", token, err)
	}
}

func TestCopilotModeToolsAndBinary(t *testing.T) {
	tools := t.TempDir()
	bin := filepath.Join(tools, "bin", "copilot")
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := loadCopilot(t, map[string]string{
		"ADJUTANT_TOOLS_DIR":               tools,
		"ADJUTANT_COPILOT_AVAILABLE_TOOLS": "shell,view",
		"ADJUTANT_COPILOT_EXCLUDED_TOOLS":  "web_fetch",
		"ADJUTANT_COPILOT_CONFIG_DIR":      "/srv/copilot",
	})
	if cfg.ACPBin != bin {
		t.Errorf("ACPBin %q, want %q", cfg.ACPBin, bin)
	}
	if want := []string{"--acp", "--stdio", "--available-tools", "shell,view", "--excluded-tools", "web_fetch"}; !slices.Equal(cfg.ACPArgs, want) {
		t.Errorf("ACPArgs %q, want %q", cfg.ACPArgs, want)
	}
	if want := []string{"--acp", "--stdio", "--available-tools", "", "--excluded-tools", "web_fetch"}; !slices.Equal(cfg.CheckACPArgs(), want) {
		t.Errorf("CheckACPArgs %q, want %q", cfg.CheckACPArgs(), want)
	}
	if cfg.AuthSentinel != "/srv/copilot/config.json" {
		t.Errorf("AuthSentinel %q", cfg.AuthSentinel)
	}

	// Explicit arguments are kept, also for --check.
	cfg = loadCopilot(t, map[string]string{"ADJUTANT_ACP_ARGS": "--acp --custom", "ADJUTANT_COPILOT_AVAILABLE_TOOLS": "shell"})
	if got := strings.Join(cfg.CheckACPArgs(), " "); got != "--acp --custom" {
		t.Errorf("explicit CheckACPArgs %q", got)
	}
}

func TestCopilotToken(t *testing.T) {
	cfg := loadCopilot(t, map[string]string{"COPILOT_GITHUB_TOKEN": " ghp-direct "})
	if cfg.AuthSentinel != "" {
		t.Errorf("AuthSentinel %q with a direct token", cfg.AuthSentinel)
	}
	if token, err := cfg.CopilotToken(); token != "ghp-direct" || err != nil {
		t.Errorf("CopilotToken = %q, %v", token, err)
	}

	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte("ghp-file-1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The file wins, like ANTHROPIC_API_KEY_FILE.
	cfg = loadCopilot(t, map[string]string{"COPILOT_GITHUB_TOKEN": "ghp-direct", "ADJUTANT_COPILOT_GITHUB_TOKEN_FILE": file})
	if cfg.AuthSentinel != file || cfg.CopilotGitHubToken != "" {
		t.Errorf("AuthSentinel %q, token %q", cfg.AuthSentinel, cfg.CopilotGitHubToken)
	}
	if token, err := cfg.CopilotToken(); token != "ghp-file-1" || err != nil {
		t.Errorf("CopilotToken = %q, %v", token, err)
	}
	// It is read anew: a rotated token is used.
	if err := os.WriteFile(file, []byte("ghp-file-2"), 0o600); err != nil {
		t.Fatal(err)
	}
	if token, _ := cfg.CopilotToken(); token != "ghp-file-2" {
		t.Errorf("rotated token %q", token)
	}
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.CopilotToken(); !errors.Is(err, ErrNoKey) {
		t.Errorf("empty file: %v, want ErrNoKey", err)
	}
	cfg.CopilotGitHubTokenFile = filepath.Join(t.TempDir(), "missing")
	if _, err := cfg.CopilotToken(); !errors.Is(err, ErrNoKey) {
		t.Errorf("missing file: %v, want ErrNoKey", err)
	}
}

func TestCopilotProfile(t *testing.T) {
	// As on a Lead or worker VM: the default sign-in share holds a different
	// token for the ref. The test sets its own share and must never read it.
	simulateHostSignIn(t, "github-token", map[string]string{"copilot-token": "ghp-host-share", "missing": "ghp-host-share", "empty": "ghp-host-share", "dir": "ghp-host-share"})
	secrets := t.TempDir()
	token := filepath.Join(secrets, "copilot-token")
	if err := os.WriteFile(token, []byte("ghp-shared"), 0o600); err != nil {
		t.Fatal(err)
	}
	tools := t.TempDir()
	if err := os.MkdirAll(filepath.Join(tools, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"copilot", "agy"} {
		if err := os.WriteFile(filepath.Join(tools, "bin", name), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	for _, tc := range []struct {
		name    string
		mode    string
		profile Profile
	}{
		{"harness", "claude", Profile{Harness: "copilot", Provider: "github-copilot", CredentialRef: "copilot-token"}},
		{"provider", "agy", Profile{Provider: "github-copilot", CredentialRef: "copilot-token"}},
		{"env mode", "copilot", Profile{CredentialRef: "copilot-token"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := loadCopilot(t, map[string]string{
				"ADJUTANT_ACP_MODE":    tc.mode,
				"ADJUTANT_TOOLS_DIR":   tools,
				"ADJUTANT_SECRETS_DIR": secrets,
				"ANTHROPIC_API_KEY":    "sk-ant-api-env",
				"COPILOT_GITHUB_TOKEN": "ghp-env",
			})
			p := tc.profile
			p.Model = "gpt-x"
			if err := cfg.ApplyProfile(&p); err != nil {
				t.Fatalf("ApplyProfile: %v", err)
			}
			if cfg.Harness() != HarnessCopilot || cfg.Provider != "github-copilot" || cfg.Model != "gpt-x" {
				t.Errorf("harness %q, provider %q, model %q", cfg.Harness(), cfg.Provider, cfg.Model)
			}
			if cfg.CopilotGitHubTokenFile != token || cfg.CopilotGitHubToken != "" || cfg.AnthropicAPIKey != "" {
				t.Errorf("credentials: file %q, token %q, anthropic %q", cfg.CopilotGitHubTokenFile, cfg.CopilotGitHubToken, cfg.AnthropicAPIKey)
			}
			if cfg.AuthSentinel != token {
				t.Errorf("AuthSentinel %q", cfg.AuthSentinel)
			}
			if !slices.Equal(cfg.AccountEnv(), []string{"COPILOT_GITHUB_TOKEN", "GH_TOKEN", "GITHUB_TOKEN"}) {
				t.Errorf("AccountEnv %v", cfg.AccountEnv())
			}
			if !slices.Contains(cfg.ModelEnv(), "COPILOT_MODEL") {
				t.Errorf("ModelEnv %v", cfg.ModelEnv())
			}
		})
	}

	// Without a credential_ref the CLI uses its own sign-in.
	cfg := loadCopilot(t, map[string]string{"ADJUTANT_TOOLS_DIR": tools, "COPILOT_GITHUB_TOKEN": "ghp-env"})
	if err := cfg.ApplyProfile(&Profile{Harness: "copilot"}); err != nil {
		t.Fatalf("ApplyProfile: %v", err)
	}
	if cfg.CopilotGitHubToken != "" || cfg.AuthSentinel != filepath.Join(cfg.CopilotConfigDir, "config.json") {
		t.Errorf("token %q, sentinel %q", cfg.CopilotGitHubToken, cfg.AuthSentinel)
	}

	// Another profile drops the Copilot credentials.
	cfg = loadCopilot(t, map[string]string{"ADJUTANT_TOOLS_DIR": tools, "COPILOT_GITHUB_TOKEN": "ghp-env", "ADJUTANT_SECRETS_DIR": secrets})
	if err := cfg.ApplyProfile(&Profile{Harness: "agy"}); err != nil {
		t.Fatalf("ApplyProfile: %v", err)
	}
	if cfg.CopilotGitHubToken != "" || cfg.CopilotGitHubTokenFile != "" {
		t.Errorf("copilot credentials kept: %q %q", cfg.CopilotGitHubToken, cfg.CopilotGitHubTokenFile)
	}

	// The next session can switch from a legacy secret to an account folder
	// without reapplying the profile. Invalid contents never fall back.
	share := t.TempDir()
	cfg = loadCopilot(t, map[string]string{"ADJUTANT_TOOLS_DIR": tools, "ADJUTANT_AUTH_SHARE_DIR": share, "ADJUTANT_SECRETS_DIR": secrets})
	p := &Profile{Harness: "copilot", CredentialRef: "copilot-token"}
	if err := cfg.ApplyProfile(p); err != nil {
		t.Fatal(err)
	}
	if got, err := cfg.CopilotToken(); err != nil || got != "ghp-shared" {
		t.Fatal("legacy secret not used")
	}
	folder := filepath.Join(share, p.CredentialRef)
	if err := os.Mkdir(folder, 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(folder, "github-token")
	for _, value := range []string{"first", "second", " ", "bad\nline"} {
		if err := os.WriteFile(file, []byte(value+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		got, err := cfg.CopilotToken()
		if value == "first" || value == "second" {
			if err != nil || got != value {
				t.Error("account token not refreshed")
			}
		} else if !errors.Is(err, drain.ErrNoSignIn) {
			t.Error("invalid account token did not block fallback")
		}
	}

	// Bad, missing or empty refs fail.
	if err := os.WriteFile(filepath.Join(secrets, "empty"), []byte(" \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(secrets, "dir"), 0o700); err != nil {
		t.Fatal(err)
	}
	for ref, want := range map[string]error{"../x": ErrProfile, "missing": drain.ErrNoSignIn, "empty": drain.ErrNoSignIn, "dir": drain.ErrNoSignIn} {
		cfg := loadCopilot(t, map[string]string{"ADJUTANT_TOOLS_DIR": tools, "ADJUTANT_SECRETS_DIR": secrets})
		if err := cfg.ApplyProfile(&Profile{Harness: "copilot", CredentialRef: ref}); !errors.Is(err, want) {
			t.Errorf("ref %q: %v, want %v", ref, err, want)
		}
	}
	if cfg := loadCopilot(t, map[string]string{}); cfg.SecretsDir != defaultSecretsDir {
		t.Errorf("SecretsDir default %q", cfg.SecretsDir)
	}

	if err := (&Config{}).ApplyProfile(&Profile{Harness: "nope"}); err == nil || !strings.Contains(err.Error(), "copilot") {
		t.Errorf("unknown harness error %v", err)
	}
}
