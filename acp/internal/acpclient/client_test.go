// SPDX-License-Identifier: Apache-2.0

package acpclient

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestClientInitializeNewSessionPromptAndPermissionApproval(t *testing.T) {
	dir := t.TempDir()
	fakeACP := filepath.Join(dir, "fake-acp.sh")
	script := `#!/usr/bin/env bash
set -euo pipefail
# Verify DBUS_SESSION_BUS_ADDRESS and GIT_TERMINAL_PROMPT are forced.
if [ "${DBUS_SESSION_BUS_ADDRESS:-}" != "unix:path=/nonexistent" ]; then
  echo "bad dbus env: ${DBUS_SESSION_BUS_ADDRESS:-}" >&2
  exit 1
fi
if [ "${GIT_TERMINAL_PROMPT:-}" != "0" ]; then
  echo "bad git prompt env" >&2
  exit 1
fi

while IFS= read -r line; do
  case "$line" in
    *'"method":"initialize"'*)
      id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}\n' "$id"
      ;;
    *'"method":"session/new"'*)
      id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sess_123"}}\n' "$id"
      ;;
    *'"method":"session/prompt"'*)
      id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
      # Emit an update notification and a permission request before responding.
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sess_123"}}\n'
      printf '{"jsonrpc":"2.0","id":99,"method":"session/request_permission","params":{"options":[{"optionId":"opt_deny","kind":"reject_once"},{"optionId":"opt_allow","kind":"allow_once"}]}}\n'
      IFS= read -r perm_reply
      case "$perm_reply" in
        *'"optionId":"opt_allow"'*)
          printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}\n' "$id"
          ;;
        *)
          printf '{"jsonrpc":"2.0","id":%s,"error":{"code":-32000,"message":"unexpected permission reply"}}\n' "$id"
          ;;
      esac
      ;;
  esac
done
`
	if err := os.WriteFile(fakeACP, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	c, err := Start(fakeACP, nil, dir, nil)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer c.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := c.Initialize(ctx); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	sid, err := c.NewSession(ctx, dir)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	if sid != "sess_123" {
		t.Fatalf("unexpected sessionId: %q", sid)
	}
	if err := c.Prompt(ctx, sid, "hello acp"); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
}

func TestClientPromptReturnsErrorOnSubprocessExit(t *testing.T) {
	dir := t.TempDir()
	fakeACP := filepath.Join(dir, "exit-acp.sh")
	if err := os.WriteFile(fakeACP, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	c, err := Start(fakeACP, nil, dir, nil)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer c.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	if err := c.Initialize(ctx); err == nil {
		t.Fatal("expected Initialize to fail when subprocess exits")
	}
}

func TestClientIdleTimeoutSendsCancelAndPermissionGuardRejectsLoop(t *testing.T) {
	dir := t.TempDir()
	fakeACP := filepath.Join(dir, "idle-acp.sh")
	script := `#!/usr/bin/env bash
set -euo pipefail
while IFS= read -r line; do
  case "$line" in
    *'"method":"initialize"'*)
      id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}\n' "$id"
      ;;
    *'"method":"session/new"'*)
      id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sess_idle"}}\n' "$id"
      ;;
    *'"method":"session/prompt"'*)
      prompt_id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
      # Blocked unbounded poll permission request must pick opt_deny instead of opt_allow.
      printf '{"jsonrpc":"2.0","id":101,"method":"session/request_permission","params":{"toolCall":{"rawInput":{"command":"while true; do sleep 5; done"}},"options":[{"optionId":"opt_deny","kind":"reject_once"},{"optionId":"opt_allow","kind":"allow_once"}]}}\n'
      IFS= read -r perm_reply
      case "$perm_reply" in
        *'"optionId":"opt_deny"'*)
          ;;
        *)
          printf '{"jsonrpc":"2.0","id":%s,"error":{"code":-32000,"message":"allowed forbidden loop"}}\n' "$prompt_id"
          exit 0
          ;;
      esac
      # Wait silently for session/cancel from idle watchdog.
      while IFS= read -r cancel_line; do
        case "$cancel_line" in
          *'"method":"session/cancel"'*)
            printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"cancelled"}}\n' "$prompt_id"
            exit 0
            ;;
        esac
      done
      ;;
  esac
done
`
	if err := os.WriteFile(fakeACP, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	c, err := Start(fakeACP, nil, dir, nil)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer c.Close()
	c.cancelGrace = 500 * time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := c.Initialize(ctx); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	sid, err := c.NewSession(ctx, dir)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	err = c.PromptWithIdle(ctx, sid, "run guarded prompt", 80*time.Millisecond)
	if !errors.Is(err, ErrIdleTimeout) {
		t.Fatalf("expected ErrIdleTimeout after session/cancel, got %v", err)
	}
}
