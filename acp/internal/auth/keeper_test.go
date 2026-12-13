// SPDX-License-Identifier: Apache-2.0

package auth

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestNewKeeperValidation(t *testing.T) {
	if _, err := NewKeeper(KeeperConfig{}); err == nil {
		t.Fatal("expected error when private path is empty")
	}

	tmp := t.TempDir()
	same := filepath.Join(tmp, "creds.json")
	if _, err := NewKeeper(KeeperConfig{
		ClaudePrivatePath: same,
	}); err == nil {
		t.Fatal("expected error when output path is empty")
	}
	if _, err := NewKeeper(KeeperConfig{
		ClaudePrivatePath: same,
		ClaudeOutputPath:  same,
	}); err == nil {
		t.Fatal("expected error when claude output equals private path")
	}
}

func TestKeeperClaudePublishAndCLIProactiveRefresh(t *testing.T) {
	root := t.TempDir()
	privatePath := filepath.Join(root, "state", "claude", ".credentials.json")
	outputPath := filepath.Join(root, "workfort-auth-rw", "claude", ".credentials.json")
	if err := os.MkdirAll(filepath.Dir(privatePath), 0o700); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 13, 1, 0, 0, 0, time.UTC)
	freshExp := now.Add(2 * time.Hour).UnixMilli()
	initialJSON := fmt.Sprintf(`{
  "claudeAiOauth": {
    "accessToken": "at-initial",
    "refreshToken": "rt-old",
    "expiresAt": %d,
    "refreshTokenExpiresAt": %d,
    "scopes": ["user:inference"],
    "subscriptionType": "max",
    "rateLimitTier": "default_claude_max_20x",
    "accountUuid": "acct-123",
    "organizationUuid": "org-456"
  }
}`, freshExp, now.Add(30*24*time.Hour).UnixMilli())
	if err := os.WriteFile(privatePath, []byte(initialJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	var refreshCalls atomic.Int32
	var gotDir string
	var gotBin string
	var logs []string

	k, err := NewKeeper(KeeperConfig{
		RefreshLead:       5 * time.Minute,
		OutputMode:        0o600,
		ClaudePrivatePath: privatePath,
		ClaudeOutputPath:  outputPath,
		ClaudeBin:         "/opt/workfort/tools/bin/claude",
		RefreshFunc: func(_ context.Context, claudeBin string, _ []string, claudeConfigDir string) error {
			refreshCalls.Add(1)
			gotBin = claudeBin
			gotDir = claudeConfigDir
			newExp := now.Add(8 * time.Hour).UnixMilli()
			refreshed := fmt.Sprintf(`{
  "claudeAiOauth": {
    "accessToken": "at-new",
    "refreshToken": "rt-rotated",
    "expiresAt": %d,
    "refreshTokenExpiresAt": %d,
    "scopes": ["user:inference"],
    "subscriptionType": "max",
    "rateLimitTier": "default_claude_max_20x",
    "accountUuid": "acct-123",
    "organizationUuid": "org-456"
  }
}`, newExp, now.Add(30*24*time.Hour).UnixMilli())
			return WriteFileAtomic(privatePath, []byte(refreshed), 0o600)
		},
		Now:  func() time.Time { return now },
		Logf: func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) },
	})
	if err != nil {
		t.Fatalf("NewKeeper: %v", err)
	}

	// Step 1: far-future token -> no CLI invocation, strips refreshToken/refreshTokenExpiresAt.
	k.Step(t.Context())
	if refreshCalls.Load() != 0 {
		t.Fatalf("expected 0 CLI calls while fresh, got %d", refreshCalls.Load())
	}

	workerData, err := os.ReadFile(outputPath)
	if err != nil {
		t.Fatalf("read worker output: %v", err)
	}
	if strings.Contains(string(workerData), "rt-old") || strings.Contains(string(workerData), "refreshToken") {
		t.Fatalf("worker file leaked refreshToken: %s", workerData)
	}
	if !strings.Contains(string(workerData), `"subscriptionType": "max"`) || !strings.Contains(string(workerData), `"organizationUuid": "org-456"`) {
		t.Fatalf("worker file lost expected metadata: %s", workerData)
	}

	// Second step while unchanged is a clean no-op.
	k.Step(t.Context())
	if refreshCalls.Load() != 0 {
		t.Fatalf("expected 0 CLI calls on second step, got %d", refreshCalls.Load())
	}

	// Step 2: advance clock within RefreshLead -> invokes unmodified claude CLI and republishes stripped output.
	now = now.Add(118 * time.Minute)
	k.Step(t.Context())
	if refreshCalls.Load() != 1 {
		t.Fatalf("expected 1 CLI refresh call, got %d", refreshCalls.Load())
	}
	if gotBin != "/opt/workfort/tools/bin/claude" || gotDir != filepath.Dir(privatePath) {
		t.Fatalf("unexpected refresh args: bin=%q dir=%q", gotBin, gotDir)
	}

	workerAfter, err := os.ReadFile(outputPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(workerAfter), `"accessToken": "at-new"`) || strings.Contains(string(workerAfter), "refreshToken") {
		t.Fatalf("worker file not updated cleanly: %s", workerAfter)
	}

	joinedLogs := strings.Join(logs, "\n")
	for _, secret := range []string{"at-initial", "at-new", "rt-old", "rt-rotated"} {
		if strings.Contains(joinedLogs, secret) {
			t.Fatalf("secret %q leaked into logs: %s", secret, joinedLogs)
		}
	}
}

func TestKeeperClaudeNoopThrottleAndErrorBackoffReset(t *testing.T) {
	root := t.TempDir()
	privatePath := filepath.Join(root, "state", "claude", ".credentials.json")
	outputPath := filepath.Join(root, "workfort-auth-rw", "claude", ".credentials.json")
	if err := os.MkdirAll(filepath.Dir(privatePath), 0o700); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 13, 1, 0, 0, 0, time.UTC)
	expSoon := now.Add(2 * time.Minute).UnixMilli()
	writeCreds := func(tok, rt string, exp int64) {
		payload := fmt.Sprintf(`{"claudeAiOauth":{"accessToken":%q,"refreshToken":%q,"expiresAt":%d}}`, tok, rt, exp)
		if err := os.WriteFile(privatePath, []byte(payload), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeCreds("at-1", "rt-1", expSoon)

	var mode atomic.Int32 // 0 = exit 0 without extending expiresAt; 1 = return error; 2 = refresh expiresAt
	var calls atomic.Int32

	k, err := NewKeeper(KeeperConfig{
		RefreshLead:       5 * time.Minute,
		ClaudePrivatePath: privatePath,
		ClaudeOutputPath:  outputPath,
		RefreshFunc: func(_ context.Context, _ string, _ []string, _ string) error {
			calls.Add(1)
			switch mode.Load() {
			case 0:
				return nil
			case 1:
				return errors.New("exit status 1")
			default:
				writeCreds("at-fresh", "rt-fresh", now.Add(4*time.Hour).UnixMilli())
				return nil
			}
		},
		Now:  func() time.Time { return now },
		Logf: func(string, ...any) {},
	})
	if err != nil {
		t.Fatalf("NewKeeper: %v", err)
	}

	// Mode 0: CLI exited 0 while token still has 2m remaining without advancing expiresAt -> throttles for >= 15s.
	k.Step(t.Context())
	if calls.Load() != 1 {
		t.Fatalf("expected 1 call, got %d", calls.Load())
	}
	now = now.Add(5 * time.Second)
	k.Step(t.Context())
	if calls.Load() != 1 {
		t.Fatalf("expected noop throttle to suppress immediate re-run, got %d calls", calls.Load())
	}

	// After token expiry + 1m spacing, next attempt runs and fails (mode 1) -> 30s backoff.
	mode.Store(1)
	now = now.Add(3 * time.Minute)
	k.Step(t.Context())
	if calls.Load() != 2 {
		t.Fatalf("expected second call after throttle window, got %d", calls.Load())
	}
	now = now.Add(10 * time.Second)
	k.Step(t.Context())
	if calls.Load() != 2 {
		t.Fatalf("expected error backoff to suppress immediate retry, got %d calls", calls.Load())
	}

	// Rewriting private file (human /login) resets backoff immediately.
	mode.Store(2)
	writeCreds("at-relogin", "rt-2", now.Add(-1*time.Minute).UnixMilli())
	k.Step(t.Context())
	if calls.Load() != 3 {
		t.Fatalf("expected immediate retry after private file change, got %d calls", calls.Load())
	}

	workerAfter, err := os.ReadFile(outputPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(workerAfter), `"accessToken": "at-fresh"`) {
		t.Fatalf("expected updated worker token after recovery, got %s", workerAfter)
	}
}
