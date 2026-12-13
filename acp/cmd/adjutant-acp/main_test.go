// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Work-Fort/Adjutant/acp/internal/config"
)

func TestSyncCredentialLinksClaudeAndGemini(t *testing.T) {
	root := t.TempDir()
	sharedClaude := filepath.Join(root, "workfort-auth", "claude", ".credentials.json")
	if err := os.MkdirAll(filepath.Dir(sharedClaude), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sharedClaude, []byte(`{"claudeAiOauth":{"accessToken":"tok"}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	claudeDir := filepath.Join(root, "state", "claude")
	claudeCfg := config.Config{
		ACPMode:               "claude-agent-acp",
		ClaudeConfigDir:       claudeDir,
		ClaudeCredentialsFile: sharedClaude,
	}
	if err := syncCredentialLinks(claudeCfg); err != nil {
		t.Fatalf("syncCredentialLinks(claude): %v", err)
	}
	claudeDst := filepath.Join(claudeDir, ".credentials.json")
	gotLink, err := os.Readlink(claudeDst)
	if err != nil || gotLink != sharedClaude {
		t.Fatalf("expected symlink %q -> %q, got %q (err=%v)", claudeDst, sharedClaude, gotLink, err)
	}

	// Replacing a stale regular file restores the symlink idempotently.
	if err := os.Remove(claudeDst); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(claudeDst, []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := syncCredentialLinks(claudeCfg); err != nil {
		t.Fatalf("syncCredentialLinks(claude replace): %v", err)
	}
	gotLink, err = os.Readlink(claudeDst)
	if err != nil || gotLink != sharedClaude {
		t.Fatalf("expected restored symlink %q, got %q (err=%v)", sharedClaude, gotLink, err)
	}

	// Same path as destination is a clean no-op.
	sameCfg := config.Config{
		ACPMode:               "claude-agent-acp",
		ClaudeConfigDir:       filepath.Dir(sharedClaude),
		ClaudeCredentialsFile: sharedClaude,
	}
	if err := syncCredentialLinks(sameCfg); err != nil {
		t.Fatalf("syncCredentialLinks(same path): %v", err)
	}
	if _, err := os.Readlink(sharedClaude); err == nil {
		t.Fatal("same-path target must remain a regular file, not a symlink")
	}

	// Antigravity shared token link.
	sharedGemini := filepath.Join(root, "workfort-auth", "gemini", "antigravity-oauth-token")
	geminiDir := filepath.Join(root, "state", "gemini")
	agyCfg := config.Config{
		ACPMode:         "agy",
		GeminiDir:       geminiDir,
		GeminiTokenFile: sharedGemini,
	}
	if err := syncCredentialLinks(agyCfg); err != nil {
		t.Fatalf("syncCredentialLinks(agy): %v", err)
	}
	agyDst := filepath.Join(geminiDir, "antigravity-cli", "antigravity-oauth-token")
	gotLink, err = os.Readlink(agyDst)
	if err != nil || gotLink != sharedGemini {
		t.Fatalf("expected agy symlink %q -> %q, got %q (err=%v)", agyDst, sharedGemini, gotLink, err)
	}
}
