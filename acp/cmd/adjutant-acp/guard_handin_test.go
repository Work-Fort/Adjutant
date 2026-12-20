// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"net"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Work-Fort/Adjutant/acp/internal/watch"
)

func noEnv(string) string { return "" }

// fakeHandInRunner answers every question on a socket with answer and counts
// the questions.
func fakeHandInRunner(t *testing.T, answer string) (path string, asked *atomic.Int32) {
	t.Helper()
	path = filepath.Join(t.TempDir(), watch.HandInSocketFile)
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	asked = new(atomic.Int32)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			asked.Add(1)
			buf := make([]byte, 16)
			_, _ = conn.Read(buf)
			_, _ = conn.Write([]byte(answer))
			_ = conn.Close()
		}
	}()
	return path, asked
}

func guardInput(command string) string {
	data, _ := json.Marshal(map[string]any{"hook_event_name": "PreToolUse", "tool_name": "Bash", "tool_input": map[string]string{"command": command}})
	return string(data)
}

func TestRunGuardBashHoldsHandIn(t *testing.T) {
	const handIn = "git push && flow items transition wi_1 --transition trn_df_review"
	path, asked := fakeHandInRunner(t, "The runner held this hand-in: Message #adjutant#4 from lead")
	env := func(k string) string {
		if k == watch.HandInSocketEnv {
			return path
		}
		return ""
	}

	var out, errBuf bytes.Buffer
	if code := runGuardBash(strings.NewReader(guardInput(handIn)), &out, &errBuf, env); code != 0 {
		t.Fatalf("exit %d (stderr %q)", code, errBuf.String())
	}
	var resp struct {
		HookSpecificOutput struct {
			PermissionDecision       string `json:"permissionDecision"`
			PermissionDecisionReason string `json:"permissionDecisionReason"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
		t.Fatalf("output %q: %v", out.String(), err)
	}
	if resp.HookSpecificOutput.PermissionDecision != "deny" || !strings.Contains(resp.HookSpecificOutput.PermissionDecisionReason, "#adjutant#4") {
		t.Fatalf("response %+v", resp)
	}

	// Other commands do not ask the runner.
	out.Reset()
	if code := runGuardBash(strings.NewReader(guardInput(`echo "flow items transition wi_1 --transition trn_df_review"`)), &out, &errBuf, env); code != 0 || out.Len() != 0 {
		t.Fatalf("code %d, out %q", code, out.String())
	}
	if asked.Load() != 1 {
		t.Errorf("runner asked %d times, want 1", asked.Load())
	}
}

func TestRunGuardBashHandInWithoutRunner(t *testing.T) {
	const handIn = "flow items transition wi_1 --transition trn_df_review"
	// Not a worker: no socket.
	var out, errBuf bytes.Buffer
	if code := runGuardBash(strings.NewReader(guardInput(handIn)), &out, &errBuf, noEnv); code != 0 || out.Len() != 0 {
		t.Fatalf("code %d, out %q", code, out.String())
	}
	// No runner answers: the hand-in goes ahead.
	missing := func(k string) string {
		if k == watch.HandInSocketEnv {
			return filepath.Join(t.TempDir(), "none.sock")
		}
		return ""
	}
	if code := runGuardBash(strings.NewReader(guardInput(handIn)), &out, &errBuf, missing); code != 0 || out.Len() != 0 {
		t.Fatalf("code %d, out %q", code, out.String())
	}
	// The runner has no messages.
	path, _ := fakeHandInRunner(t, "")
	empty := func(k string) string {
		if k == watch.HandInSocketEnv {
			return path
		}
		return ""
	}
	if code := runGuardBash(strings.NewReader(guardInput(handIn)), &out, &errBuf, empty); code != 0 || out.Len() != 0 {
		t.Fatalf("code %d, out %q", code, out.String())
	}
}

func TestRunGuardBashHoldsAgyHandIn(t *testing.T) {
	path, asked := fakeHandInRunner(t, "The runner held this hand-in: Message #adjutant#4 from lead")
	env := func(k string) string {
		if k == watch.HandInSocketEnv {
			return path
		}
		return ""
	}
	in := `{"toolCall":{"name":"run_command","args":{"CommandLine":"git push && flow items transition wi_1 --transition trn_df_review"}}}`
	var out, errBuf bytes.Buffer
	if code := runGuardBash(strings.NewReader(in), &out, &errBuf, env); code != 0 {
		t.Fatalf("exit %d (stderr %q)", code, errBuf.String())
	}
	var resp struct{ Decision, Reason string }
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
		t.Fatalf("output %q: %v", out.String(), err)
	}
	if resp.Decision != "deny" || !strings.Contains(resp.Reason, "#adjutant#4") || asked.Load() != 1 {
		t.Fatalf("response %+v, runner asked %d times", resp, asked.Load())
	}
}
