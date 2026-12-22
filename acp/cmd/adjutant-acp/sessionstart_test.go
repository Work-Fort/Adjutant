// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/acpclient"
	"github.com/Work-Fort/Adjutant/acp/internal/config"
)

// slowStartAgent answers initialize at once and session/new after
// $SLOW_NEW_SESSION seconds, like a cold claude-agent-acp on a slow VM.
const slowStartAgent = `#!/usr/bin/env bash
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*) printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}\n' "$id" ;;
    *'"method":"session/new"'*) sleep "$SLOW_NEW_SESSION"; printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sess_slow"}}\n' "$id" ;;
  esac
done
`

// startSlowSession runs initialize and session/new the way startSession does,
// each with its own limit, against an agent that is slow in session/new.
func startSlowSession(t *testing.T, delay string, limit time.Duration) (string, error) {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "agent.sh")
	if err := os.WriteFile(bin, []byte(slowStartAgent), 0o755); err != nil {
		t.Fatal(err)
	}
	c, err := acpclient.Start(bin, nil, dir, []string{"SLOW_NEW_SESSION=" + delay})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ctx := context.Background()
	if _, err := callWithin(ctx, "initialize", limit, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, c.Initialize(ctx, nil)
	}); err != nil {
		t.Fatal(err)
	}
	return callWithin(ctx, "session/new", limit, func(ctx context.Context) (string, error) {
		return c.NewSession(ctx, dir)
	})
}

// A healthy session/new that takes longer than the old 30 s bound gets through
// under the default limit.
func TestSlowSessionNewPassesUnderDefault(t *testing.T) {
	if testing.Short() {
		t.Skip("takes over 30 s")
	}
	t.Parallel() // waits on a sleeping agent; overlap it with the rest of the package
	cfg, err := config.LoadFromEnv(func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	sid, err := startSlowSession(t, "31", cfg.SessionStartTimeout)
	if err != nil {
		t.Fatalf("session start failed after %s: %v", time.Since(started), err)
	}
	if sid != "sess_slow" {
		t.Fatalf("session id %q", sid)
	}
}

// A session/new that outlasts a short limit fails with an error naming the step
// and the wait.
func TestSlowSessionNewNamesTheStep(t *testing.T) {
	started := time.Now()
	_, err := startSlowSession(t, "10", 500*time.Millisecond)
	if err == nil {
		t.Fatal("session start succeeded")
	}
	if want := "session/new did not answer within 500ms"; !strings.Contains(err.Error(), want) {
		t.Fatalf("error %q does not contain %q", err, want)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error %q does not wrap context.DeadlineExceeded", err)
	}
	if d := time.Since(started); d > 5*time.Second {
		t.Fatalf("gave up after %s", d)
	}
}

// When the caller's context ends first, the error is not blamed on the step.
func TestCallWithinCallerCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := callWithin(ctx, "session/new", time.Minute, func(ctx context.Context) (struct{}, error) {
		<-ctx.Done()
		return struct{}{}, ctx.Err()
	})
	if !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "did not answer") {
		t.Fatalf("error %v", err)
	}
}

// An error that merely wraps DeadlineExceeded, while the step limit has not
// run out, is not blamed on the step.
func TestCallWithinMessageFormat(t *testing.T) {
	_, err := callWithin(context.Background(), "session/new", config.DefaultSessionStartTimeout, func(context.Context) (struct{}, error) {
		return struct{}{}, context.DeadlineExceeded
	})
	// The limit itself did not expire, so the error stays as it was.
	if err == nil || strings.Contains(err.Error(), "did not answer") {
		t.Fatalf("error %v", err)
	}
}
