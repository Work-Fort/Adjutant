// SPDX-License-Identifier: Apache-2.0

package main

import (
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/acp/internal/config"
)

func windowProfile(window string, revision int) string {
	return strings.Replace(claudeProfile("opus-y", "claude", revision), `"settings":{}`, `"settings":{"context_window":`+window+`}`, 1)
}

func agentEnvHas(d *profileDaemon, line string) bool {
	for _, l := range strings.Split(d.file("fake-acp.env"), "\n") {
		if l == line {
			return true
		}
	}
	return false
}

func TestContextWindowReachesClaudeCode(t *testing.T) {
	d := newProfileDaemon(t, windowProfile("400000", 4), map[string]string{"ADJUTANT_ACP_MODE": "claude"})
	d.start()
	d.waitReady(4)
	if !agentEnvHas(d, "CLAUDE_CODE_AUTO_COMPACT_WINDOW=400000") {
		t.Errorf("agent env lacks the window:\n%s", d.file("fake-acp.env"))
	}
	logs := d.logs.String()
	if want := "claude context window: 400000 tokens (Hive profile settings.context_window)"; !strings.Contains(logs, want) {
		t.Errorf("log lacks %q", want)
	}
	if strings.Contains(logs, "settings.context_window") && strings.Contains(logs, "ignored by ACP agents: settings.context_window") {
		t.Error("the applied window is reported as ignored")
	}
}

func TestContextWindowBelowMinimumIsRaised(t *testing.T) {
	d := newProfileDaemon(t, windowProfile("50000", 4), map[string]string{"ADJUTANT_ACP_MODE": "claude"})
	d.start()
	d.waitReady(4)
	if !agentEnvHas(d, "CLAUDE_CODE_AUTO_COMPACT_WINDOW=100000") {
		t.Errorf("agent env lacks the raised window:\n%s", d.file("fake-acp.env"))
	}
	if want := "raised to Claude Code's minimum"; !strings.Contains(d.logs.String(), want) {
		t.Errorf("log lacks %q", want)
	}
}

func TestNoContextWindowChangesNothing(t *testing.T) {
	d := newProfileDaemon(t, claudeProfile("opus-y", "claude", 4), map[string]string{"ADJUTANT_ACP_MODE": "claude"})
	d.start()
	d.waitReady(4)
	d.requireNoEnv("fake-acp", config.ClaudeContextWindowEnv)
	if want := "Claude Code's own default for the model"; !strings.Contains(d.logs.String(), want) {
		t.Errorf("log lacks %q", want)
	}
}

func TestContextWindowChangeRestartsSession(t *testing.T) {
	d := reloadDaemon(t)
	d.requireNoEnv("fake-acp", config.ClaudeContextWindowEnv)
	d.hive.set(windowProfile("300000", 5))
	d.turn("second")
	d.waitReady(5)
	if d.starts() != 2 {
		t.Errorf("agent started %d times, want 2", d.starts())
	}
	if !agentEnvHas(d, "CLAUDE_CODE_AUTO_COMPACT_WINDOW=300000") {
		t.Errorf("agent env lacks the new window:\n%s", d.file("fake-acp.env"))
	}
	if want := "changes the context window (0 to 300000"; !strings.Contains(d.logs.String(), want) {
		t.Errorf("log lacks %q", want)
	}
}

// The check starts the agent through the same environment.
func TestPrepareAgentContextWindow(t *testing.T) {
	cfg := config.Config{ACPMode: "claude", ClaudeConfigDir: t.TempDir(), ClaudeContextWindow: 400000}
	env, err := prepareAgent(cfg)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range env {
		found = found || e == "CLAUDE_CODE_AUTO_COMPACT_WINDOW=400000"
	}
	if !found {
		t.Errorf("env %v", env)
	}
}

// An env entry of settings.json would win over the variable.
func TestHiveWindowDropsSettingsEnvEntry(t *testing.T) {
	dir := t.TempDir()
	overlay := overlayOf(t, `{"env":{"CLAUDE_CODE_AUTO_COMPACT_WINDOW":"250000","KEEP":"1"}}`)
	if err := ensureClaudeSettings(dir, testSelfBin, 0, 0, overlay, 400000); err != nil {
		t.Fatal(err)
	}
	env, _ := readSettings(t, dir)["env"].(map[string]any)
	if _, ok := env["CLAUDE_CODE_AUTO_COMPACT_WINDOW"]; ok || env["KEEP"] != "1" {
		t.Errorf("env %v", env)
	}
	// Without a Hive value nothing changes.
	if err := ensureClaudeSettings(t.TempDir(), testSelfBin, 0, 0, overlay, 0); err != nil {
		t.Fatal(err)
	}
}
