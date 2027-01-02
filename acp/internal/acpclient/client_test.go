// SPDX-License-Identifier: Apache-2.0

package acpclient

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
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

	if err := c.Initialize(ctx, nil); err != nil {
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

	if err := c.Initialize(ctx, nil); err == nil {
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

	if err := c.Initialize(ctx, nil); err != nil {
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

func TestClientCancelPreservesLiveSessionForRedirect(t *testing.T) {
	dir := t.TempDir()
	fakeACP := filepath.Join(dir, "redirect-acp.sh")
	script := `#!/usr/bin/env bash
set -euo pipefail
prompt_count=0
while IFS= read -r line; do
  case "$line" in
    *'"method":"initialize"'*)
      id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}\n' "$id"
      ;;
    *'"method":"session/new"'*)
      id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sess_keep"}}\n' "$id"
      ;;
    *'"method":"session/prompt"'*)
      prompt_id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
      prompt_count=$((prompt_count + 1))
      if [ "$prompt_count" -eq 1 ]; then
        printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sess_keep","ready":true}}\n'
        while IFS= read -r next_line; do
          case "$next_line" in
            *'"method":"session/cancel"'*'"sessionId":"sess_keep"'*)
              printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"cancelled"}}\n' "$prompt_id"
              break
              ;;
          esac
        done
      else
        case "$line" in
          *'"sessionId":"sess_keep"'*)
            printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}\n' "$prompt_id"
            ;;
          *)
            printf '{"jsonrpc":"2.0","id":%s,"error":{"code":-32000,"message":"unexpected sessionId"}}\n' "$prompt_id"
            ;;
        esac
      fi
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

	initCtx, initCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer initCancel()
	if err := c.Initialize(initCtx, nil); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	sid, err := c.NewSession(initCtx, dir)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	if sid != "sess_keep" {
		t.Fatalf("unexpected sid %q", sid)
	}

	turn1Ctx, turn1Cancel := context.WithCancel(context.Background())
	time.AfterFunc(80*time.Millisecond, turn1Cancel)
	err = c.PromptWithIdle(turn1Ctx, sid, "first long turn", 5*time.Second)
	if !errors.Is(err, ErrPromptCancelled) {
		t.Fatalf("expected ErrPromptCancelled on clean cancel, got %v", err)
	}

	turn2Ctx, turn2Cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer turn2Cancel()
	if err := c.PromptWithIdle(turn2Ctx, sid, "immediate redirect turn", 5*time.Second); err != nil {
		t.Fatalf("expected reused live sessionID to succeed immediately, got %v", err)
	}
}

func TestClientCancelGraceExpiryReturnsCtxErr(t *testing.T) {
	dir := t.TempDir()
	fakeACP := filepath.Join(dir, "hang-cancel-acp.sh")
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
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sess_hang"}}\n' "$id"
      ;;
    *'"method":"session/prompt"'*)
      # Deliberately ignore session/cancel forever until killed.
      while IFS= read -r _; do :; done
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
	c.cancelGrace = 80 * time.Millisecond

	initCtx, initCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer initCancel()
	if err := c.Initialize(initCtx, nil); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	sid, err := c.NewSession(initCtx, dir)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	turnCtx, turnCancel := context.WithCancel(context.Background())
	time.AfterFunc(40*time.Millisecond, turnCancel)
	err = c.PromptWithIdle(turnCtx, sid, "hung turn", 5*time.Second)
	if !errors.Is(err, context.Canceled) || errors.Is(err, ErrPromptCancelled) {
		t.Fatalf("expected context.Canceled when cancel grace expires, got %v", err)
	}
}

func TestCallErrorKind(t *testing.T) {
	for data, want := range map[string]CallError{
		`{"errorKind":"rate_limit","details":"later"}`: {Message: "Internal error: later", Kind: "rate_limit"},
		`{"errorKind":"unknown","details":{"a":1}}`:    {Message: "Internal error", Kind: "unknown"},
		`{"details":"later","errorKind":7}`:            {Message: "Internal error: later"},
		`{"message":"later","http_status":401}`:        {Message: "Internal error: later"},
		`{"details":"later","message":"other"}`:        {Message: "Internal error: later"},
		`"text"`:                                       {Message: "Internal error: text"},
		`[1]`:                                          {Message: "Internal error"},
	} {
		var e rpcError
		if err := json.Unmarshal([]byte(`{"code":-32603,"message":"Internal error","data":`+data+`}`), &e); err != nil {
			t.Fatal(err)
		}
		if e.Message != want.Message || e.Kind != want.Kind || e.Code != -32603 {
			t.Errorf("data %s: got %+v, want %+v", data, e, want)
		}
	}
}

func TestSelectPermissionOutcomeHoldsCommand(t *testing.T) {
	params := []byte(`{"toolCall":{"rawInput":{"command":"flow items transition wi_1 --transition trn_df_review"}},"options":[{"optionId":"no","kind":"reject_once"},{"optionId":"yes","kind":"allow_once"}]}`)
	var held []string
	hold := func(cmd string) bool { held = append(held, cmd); return true }
	if got := selectPermissionOutcome(params, hold); got["optionId"] != "no" {
		t.Fatalf("held command got %v, want the reject option", got)
	}
	if len(held) != 1 || !strings.Contains(held[0], "trn_df_review") {
		t.Fatalf("hold asked with %q", held)
	}
	allow := func(string) bool { return false }
	if got := selectPermissionOutcome(params, allow); got["optionId"] != "yes" {
		t.Fatalf("allowed command got %v, want the allow option", got)
	}
}

// The agent inherits the phone variables the runner sets at startup
// (internal/device), also when other variables are dropped, but not the ADB key.
func TestStartPassesDeviceEnv(t *testing.T) {
	t.Setenv("NEXUS_DEVICE_ADB", "10.0.0.1:5555")
	t.Setenv("ANDROID_SERIAL", "10.0.0.1:5555")
	t.Setenv("ADB_VENDOR_KEYS", "/run/workfort-adb/adbkey")
	dir := t.TempDir()
	out := filepath.Join(dir, "env")
	fakeACP := filepath.Join(dir, "env-acp.sh")
	script := "#!/bin/sh\necho \"$NEXUS_DEVICE_ADB|$ANDROID_SERIAL|$ADB_VENDOR_KEYS\" > " + out + ".tmp && mv " + out + ".tmp " + out + "\nexit 0\n"
	if err := os.WriteFile(fakeACP, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	c, err := Start(fakeACP, nil, dir, nil, "ANTHROPIC_MODEL")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer c.Close()
	deadline := time.Now().Add(5 * time.Second)
	for {
		data, err := os.ReadFile(out)
		if err == nil {
			if got, want := strings.TrimSpace(string(data)), "10.0.0.1:5555|10.0.0.1:5555|"; got != want {
				t.Fatalf("agent env %q, want %q", got, want)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("fake agent did not write its environment")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
