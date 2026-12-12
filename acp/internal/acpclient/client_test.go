// SPDX-License-Identifier: GPL-3.0-or-later

package acpclient

import (
	"context"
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
