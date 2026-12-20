// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func agyModelProfile(model string, revision int) string {
	return fmt.Sprintf(`{"account":"google-work","account_kind":"agy-acp","runtime":"adjutant-acp","harness":"agy","provider":"google","model":%q,"credential_ref":"gemini","settings":{},"profile_revision":%d}`, model, revision)
}

func agyStarts(d *profileDaemon) int { return strings.Count(d.file("fake-acp.args"), "\n") }

func agyDefaultDaemon(t *testing.T, model string) *profileDaemon {
	t.Helper()
	d := newProfileDaemon(t, agyModelProfile(model, 4), map[string]string{
		"ADJUTANT_ACP_MODE": "agy",
		"AGY_CLI_MODEL":     "inherited-model", // must never choose the model
	})
	d.write("auth/gemini/antigravity-oauth-token", "SHARED-TOKEN-gemini")
	d.start()
	d.waitReady(4)
	d.turn("first")
	return d
}

// "default" on Antigravity sets no model, and an inherited AGY_CLI_MODEL is dropped.
func TestAgyDefaultModelSetsNone(t *testing.T) {
	d := agyDefaultDaemon(t, "default")
	if got := d.file("fake-acp.models"); got != "" {
		t.Errorf("models %q, want none", got)
	}
	d.requireNoEnv("fake-acp", "AGY_CLI_MODEL")
	d.waitFor("the report", func() bool { return strings.HasPrefix(d.hive.reported(), "4 agy default") })
	if !strings.Contains(d.logs.String(), "no model set") {
		t.Errorf("log %q", d.logs.String())
	}
}

// A named model changed to "default" needs a new session; back again works live.
func TestAgyDefaultModelChange(t *testing.T) {
	d := agyDefaultDaemon(t, "Gemini X")
	if agyStarts(d) != 1 {
		t.Fatalf("starts %d", agyStarts(d))
	}
	d.hive.set(agyModelProfile("default", 5))
	d.turn("second")
	d.waitReady(5)
	if agyStarts(d) != 2 {
		t.Errorf("agent started %d times, want 2 (a new session)", agyStarts(d))
	}
	if got := d.file("fake-acp.models"); got != "gemini-x\n" {
		t.Errorf("models %q, want only the first session's", got)
	}
	d.hive.set(agyModelProfile("Gemini X", 6))
	d.turn("third")
	d.waitReady(6)
	if agyStarts(d) != 2 {
		t.Errorf("agent started %d times, want the live session kept", agyStarts(d))
	}
	if got := d.file("fake-acp.models"); got != "gemini-x\ngemini-x\n" {
		t.Errorf("models %q", got)
	}
	d.requireNoEnv("fake-acp", "AGY_CLI_MODEL")
}

// Claude's own "default" is a real alias and is still set.
func TestClaudeDefaultModelIsSet(t *testing.T) {
	d := newProfileDaemon(t, claudeProfile("default", "claude", 4), map[string]string{"ADJUTANT_ACP_MODE": "claude"})
	d.start()
	d.waitReady(4)
	if got := d.file("fake-acp.models"); got != "default\n" {
		t.Errorf("models %q", got)
	}
}

// A check with "default" on Antigravity sets no model either.
func TestCheckAgyDefaultModelSetsNone(t *testing.T) {
	d := newProfileDaemon(t, agyModelProfile("default", 3), nil)
	d.write("auth/gemini/antigravity-oauth-token", "SHARED-TOKEN-gemini")
	env := map[string]string{
		"HIVE_URL": os.Getenv("HIVE_URL"), "ADJUTANT_AUTH_SHARE_DIR": os.Getenv("ADJUTANT_AUTH_SHARE_DIR"), "HIVE_TOKEN_FILE": "",
		"ADJUTANT_TOOLS_DIR": filepath.Join(d.root, "tools"), "ADJUTANT_ACP_BIN": filepath.Join(d.root, "tools/bin/agy"),
		"FAKE_DIR": d.root, "ADJUTANT_STATE_DIR": filepath.Join(d.root, "state"),
	}
	d.write("update", `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"OK"}}}}`+"\n")
	h := newCheckHarness(t, env)
	h.require(t, 0, "ok")
	if d.file("agy.args") == "" {
		t.Fatal("the agent was not started")
	}
	if got := d.file("agy.models"); got != "" {
		t.Errorf("models %q, want none", got)
	}
}
