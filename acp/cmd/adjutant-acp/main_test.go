// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Work-Fort/Adjutant/acp/internal/config"
)

func TestSyncWorkerCredentialsAtomicClaudeAndGemini(t *testing.T) {
	root := t.TempDir()
	sharedClaude := filepath.Join(root, "workfort-auth", "claude", ".credentials.json")
	if err := os.MkdirAll(filepath.Dir(sharedClaude), 0o700); err != nil {
		t.Fatal(err)
	}
	claudePayload1 := `{"claudeAiOauth":{"accessToken":"tok-1"}}`
	if err := os.WriteFile(sharedClaude, []byte(claudePayload1), 0o600); err != nil {
		t.Fatal(err)
	}

	claudeDir := filepath.Join(root, "state", "claude")
	claudeCfg := config.Config{
		ACPMode:               "claude-agent-acp",
		ClaudeConfigDir:       claudeDir,
		ClaudeCredentialsFile: sharedClaude,
	}
	changed, err := syncWorkerCredentials(claudeCfg)
	if err != nil || !changed {
		t.Fatalf("syncWorkerCredentials(claude): got (%v, %v), want (true, nil)", changed, err)
	}
	claudeDst := filepath.Join(claudeDir, ".credentials.json")
	info, err := os.Lstat(claudeDst)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 regular file at %q, got mode=%v err=%v", claudeDst, info.Mode(), err)
	}
	got, err := os.ReadFile(claudeDst)
	if err != nil || string(got) != claudePayload1 {
		t.Fatalf("unexpected claude content %q (err=%v)", got, err)
	}

	// Identical repeat sync is a no-op.
	changed, err = syncWorkerCredentials(claudeCfg)
	if err != nil || changed {
		t.Fatalf("expected no-op repeat sync, got (%v, %v)", changed, err)
	}

	// Token rotation updates atomic copy and returns changed=true.
	claudePayload2 := `{"claudeAiOauth":{"accessToken":"tok-2"}}`
	if err := os.WriteFile(sharedClaude, []byte(claudePayload2), 0o600); err != nil {
		t.Fatal(err)
	}
	changed, err = syncWorkerCredentials(claudeCfg)
	if err != nil || !changed {
		t.Fatalf("expected changed=true on rotation, got (%v, %v)", changed, err)
	}
	got, err = os.ReadFile(claudeDst)
	if err != nil || string(got) != claudePayload2 {
		t.Fatalf("unexpected rotated claude content %q (err=%v)", got, err)
	}

	// Legacy v0.8.2 symlink is atomically replaced by regular file without mutating source.
	if err := os.Remove(claudeDst); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(sharedClaude, claudeDst); err != nil {
		t.Fatal(err)
	}
	changed, err = syncWorkerCredentials(claudeCfg)
	if err != nil || !changed {
		t.Fatalf("expected symlink replacement (true, nil), got (%v, %v)", changed, err)
	}
	info, err = os.Lstat(claudeDst)
	if err != nil || !info.Mode().IsRegular() {
		t.Fatalf("expected regular file replacing symlink, got mode=%v err=%v", info.Mode(), err)
	}

	// Same path as destination is a clean no-op.
	sameCfg := config.Config{
		ACPMode:               "claude-agent-acp",
		ClaudeConfigDir:       filepath.Dir(sharedClaude),
		ClaudeCredentialsFile: sharedClaude,
	}
	changed, err = syncWorkerCredentials(sameCfg)
	if err != nil || changed {
		t.Fatalf("syncWorkerCredentials(same path): got (%v, %v), want (false, nil)", changed, err)
	}

	// Antigravity shared token atomic sync.
	sharedGemini := filepath.Join(root, "workfort-auth", "gemini", "antigravity-oauth-token")
	if err := os.MkdirAll(filepath.Dir(sharedGemini), 0o700); err != nil {
		t.Fatal(err)
	}
	geminiPayload := `{"token":{"access_token":"g-tok-1"}}`
	if err := os.WriteFile(sharedGemini, []byte(geminiPayload), 0o600); err != nil {
		t.Fatal(err)
	}
	geminiDir := filepath.Join(root, "state", "gemini")
	agyCfg := config.Config{
		ACPMode:         "agy",
		GeminiDir:       geminiDir,
		GeminiTokenFile: sharedGemini,
	}
	changed, err = syncWorkerCredentials(agyCfg)
	if err != nil || !changed {
		t.Fatalf("syncWorkerCredentials(agy): got (%v, %v), want (true, nil)", changed, err)
	}
	agyDst := filepath.Join(geminiDir, "antigravity-cli", "antigravity-oauth-token")
	info, err = os.Lstat(agyDst)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 regular file at %q, got mode=%v err=%v", agyDst, info.Mode(), err)
	}
	got, err = os.ReadFile(agyDst)
	if err != nil || string(got) != geminiPayload {
		t.Fatalf("unexpected agy content %q (err=%v)", got, err)
	}

	if !hasSharedCredentials(claudeCfg) || !hasSharedCredentials(agyCfg) {
		t.Fatal("expected hasSharedCredentials true for claude and agy shared configs")
	}
	if hasSharedCredentials(config.Config{ACPMode: "claude-agent-acp", ClaudeCredentialsFile: sharedClaude, AnthropicAPIKey: "sk-ant-api-test"}) {
		t.Fatal("expected hasSharedCredentials false when AnthropicAPIKey is set")
	}
}
