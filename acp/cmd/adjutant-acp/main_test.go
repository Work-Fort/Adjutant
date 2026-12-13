// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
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

func TestRunGuardBashPreToolUseAndSettings(t *testing.T) {
	// Blocked polling loop emits PreToolUse permissionDecision: deny.
	var out, errBuf bytes.Buffer
	badIn := `{"hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":{"command":"until false; do sleep 10; done"}}`
	code := runGuardBash(strings.NewReader(badIn), &out, &errBuf)
	if code != 0 {
		t.Fatalf("expected exit 0 with deny JSON, got %d (stderr=%q)", code, errBuf.String())
	}
	if !strings.Contains(out.String(), `"permissionDecision":"deny"`) {
		t.Fatalf("expected deny JSON output, got %q", out.String())
	}

	// Safe command produces empty stdout and exit 0.
	out.Reset()
	errBuf.Reset()
	okIn := `{"hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":{"command":"go test -count=1 ./..."}}`
	code = runGuardBash(strings.NewReader(okIn), &out, &errBuf)
	if code != 0 || out.Len() != 0 {
		t.Fatalf("expected empty allow output with exit 0, got code=%d out=%q", code, out.String())
	}

	// Corrupted hook payload fails closed with exit 2.
	out.Reset()
	errBuf.Reset()
	if code := runGuardBash(strings.NewReader("{bad"), &out, &errBuf); code != 2 {
		t.Fatalf("expected exit 2 on invalid JSON, got %d", code)
	}

	// ensureClaudeSettings preserves existing keys and stays idempotent across calls.
	claudeDir := t.TempDir()
	settingsPath := filepath.Join(claudeDir, "settings.json")
	if err := os.WriteFile(settingsPath, []byte(`{"model":"sonnet","env":{"CUSTOM_FLAG":"yes"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ensureClaudeSettings(claudeDir, "/usr/local/bin/adjutant-acp", 120000, 300000); err != nil {
		t.Fatalf("ensureClaudeSettings(first): %v", err)
	}
	if err := ensureClaudeSettings(claudeDir, "/usr/local/bin/adjutant-acp", 120000, 300000); err != nil {
		t.Fatalf("ensureClaudeSettings(second): %v", err)
	}

	raw, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("decode settings.json: %v", err)
	}
	if parsed["model"] != "sonnet" {
		t.Fatalf("lost preserved top-level setting model: %v", parsed)
	}
	envMap, _ := parsed["env"].(map[string]any)
	if envMap["CUSTOM_FLAG"] != "yes" || envMap["BASH_DEFAULT_TIMEOUT_MS"] != "120000" || envMap["BASH_MAX_TIMEOUT_MS"] != "300000" {
		t.Fatalf("unexpected env map: %+v", envMap)
	}
	hooksMap, _ := parsed["hooks"].(map[string]any)
	preList, _ := hooksMap["PreToolUse"].([]any)
	if len(preList) != 1 {
		t.Fatalf("expected exactly 1 PreToolUse entry, got %d (%s)", len(preList), raw)
	}
}
