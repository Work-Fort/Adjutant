// SPDX-License-Identifier: GPL-3.0-or-later

package auth

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestWaitForReadyPollsUntilSentinelCreated(t *testing.T) {
	dir := t.TempDir()
	sentinel := filepath.Join(dir, "antigravity-cli", "antigravity-oauth-token")

	var pendingCalls atomic.Int32
	go func() {
		time.Sleep(30 * time.Millisecond)
		_ = os.MkdirAll(filepath.Dir(sentinel), 0o700)
		_ = os.WriteFile(sentinel, []byte(`{"token":"ok"}`), 0o600)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	err := WaitForReady(ctx, sentinel, 10*time.Millisecond, func() {
		pendingCalls.Add(1)
	})
	if err != nil {
		t.Fatalf("WaitForReady: %v", err)
	}
	if pendingCalls.Load() != 1 {
		t.Fatalf("expected onPending called once, got %d", pendingCalls.Load())
	}
}

func TestWaitForReadySkipsEmptySentinel(t *testing.T) {
	if err := WaitForReady(context.Background(), "", time.Millisecond, nil); err != nil {
		t.Fatalf("expected nil error for empty sentinel, got %v", err)
	}
}
