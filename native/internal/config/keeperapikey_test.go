// SPDX-License-Identifier: Apache-2.0

package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/native/internal/drain"
)

// TestKeeperAPIKeyCredentialRef: for the API key providers a folder
// <AuthShareDir>/<ref> of the keeper holds the only key that counts; without
// the folder the key comes from the secrets directory as before.
func TestKeeperAPIKeyCredentialRef(t *testing.T) {
	for _, provider := range []string{ProviderAnthropic, ProviderGoogle, ProviderOpenAICompatible, ProviderXAI} {
		apply := func(t *testing.T, secrets, share string) (Config, error) {
			t.Helper()
			cfg := Config{SecretsDir: secrets, AuthShareDir: share, Provider: provider, OpenAIBaseURL: "http://x/v1"}
			return cfg, cfg.useCredentialRef("acct-key")
		}
		t.Run(provider+"/folder with key wins over the secret", func(t *testing.T) {
			secrets, share := t.TempDir(), t.TempDir()
			writeSecret(t, secrets, "acct-key", "old-secret")
			dir := filepath.Join(share, "acct-key")
			_ = os.MkdirAll(dir, 0o700)
			writeSecret(t, dir, "api-key", "keeper-key\n")
			cfg, err := apply(t, secrets, share)
			if err != nil || cfg.OpenAIAPIKey != "keeper-key" || cfg.OpenAIAPIKeyFile != filepath.Join(dir, "api-key") {
				t.Fatalf("key=%q file=%q err=%v", cfg.OpenAIAPIKey, cfg.OpenAIAPIKeyFile, err)
			}
		})
		t.Run(provider+"/folder without key never falls back", func(t *testing.T) {
			secrets, share := t.TempDir(), t.TempDir()
			writeSecret(t, secrets, "acct-key", "old-secret")
			dir := filepath.Join(share, "acct-key")
			_ = os.MkdirAll(dir, 0o700)
			// A ChatGPT token in the folder is no API key either.
			writeSecret(t, dir, "access-token", "x")
			cfg, err := apply(t, secrets, share)
			if !errors.Is(err, drain.ErrNoSignIn) || cfg.OpenAIAPIKey != "" || strings.Contains(err.Error(), "old-secret") {
				t.Fatalf("key=%q err=%v", cfg.OpenAIAPIKey, err)
			}
		})
		t.Run(provider+"/empty key file is a missing sign-in", func(t *testing.T) {
			secrets, share := t.TempDir(), t.TempDir()
			writeSecret(t, secrets, "acct-key", "old-secret")
			dir := filepath.Join(share, "acct-key")
			_ = os.MkdirAll(dir, 0o700)
			writeSecret(t, dir, "api-key", "\n")
			if _, err := apply(t, secrets, share); !errors.Is(err, drain.ErrNoSignIn) {
				t.Fatalf("err=%v", err)
			}
		})
		t.Run(provider+"/no folder reads the secrets directory", func(t *testing.T) {
			secrets := t.TempDir()
			writeSecret(t, secrets, "acct-key", "old-secret")
			cfg, err := apply(t, secrets, t.TempDir())
			if err != nil || cfg.OpenAIAPIKey != "old-secret" || cfg.OpenAIAPIKeyFile != filepath.Join(secrets, "acct-key") {
				t.Fatalf("key=%q file=%q err=%v", cfg.OpenAIAPIKey, cfg.OpenAIAPIKeyFile, err)
			}
		})
		t.Run(provider+"/no share directory configured", func(t *testing.T) {
			secrets := t.TempDir()
			writeSecret(t, secrets, "acct-key", "old-secret")
			if cfg, err := apply(t, secrets, ""); err != nil || cfg.OpenAIAPIKey != "old-secret" {
				t.Fatalf("key=%q err=%v", cfg.OpenAIAPIKey, err)
			}
		})
	}
}
