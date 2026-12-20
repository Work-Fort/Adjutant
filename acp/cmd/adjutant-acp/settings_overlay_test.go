// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/config"
)

const testSelfBin = "/usr/local/bin/adjutant-acp"

func readSettings(t *testing.T, dir string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("decode settings.json: %v", err)
	}
	return parsed
}

func overlayOf(t *testing.T, s string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func guardHookCount(settings map[string]any) int {
	hooks, _ := settings["hooks"].(map[string]any)
	pre, _ := hooks["PreToolUse"].([]any)
	n := 0
	for _, e := range pre {
		entry, _ := e.(map[string]any)
		inner, _ := entry["hooks"].([]any)
		for _, h := range inner {
			hm, _ := h.(map[string]any)
			if cmd, _ := hm["command"].(string); strings.Contains(cmd, "--guard-bash") && entry["matcher"] == "Bash" {
				n++
			}
		}
	}
	return n
}

func TestEnsureClaudeSettingsOverlayEmpty(t *testing.T) {
	dir := t.TempDir()
	overlay := overlayOf(t, `{"attribution":{"commit":"","pr":""}}`)
	if err := ensureClaudeSettings(dir, testSelfBin, 120000, 300000, overlay, 0); err != nil {
		t.Fatal(err)
	}
	got := readSettings(t, dir)
	attr, _ := got["attribution"].(map[string]any)
	if attr["commit"] != "" || attr["pr"] != "" || len(attr) != 2 {
		t.Fatalf("attribution = %#v", got["attribution"])
	}
	env, _ := got["env"].(map[string]any)
	if env["BASH_DEFAULT_TIMEOUT_MS"] != "120000" || env["BASH_MAX_TIMEOUT_MS"] != "300000" {
		t.Fatalf("env = %#v", env)
	}
	if guardHookCount(got) != 1 {
		t.Fatalf("guard hook missing: %#v", got["hooks"])
	}
}

func TestEnsureClaudeSettingsOverlayDeepMerge(t *testing.T) {
	dir := t.TempDir()
	existing := `{"model":"sonnet","attribution":{"commit":"old","keep":"x"},"env":{"CUSTOM_FLAG":"yes","BASH_MAX_TIMEOUT_MS":"1"},"permissions":{"allow":["Bash(ls)"]}}`
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(existing), 0o600); err != nil {
		t.Fatal(err)
	}
	overlay := overlayOf(t, `{"attribution":{"commit":"","pr":""},"env":{"BASH_DEFAULT_TIMEOUT_MS":"60000","OTHER":"1"},"permissions":{"allow":["Bash(pwd)"]},"includeCoAuthoredBy":false}`)
	if err := ensureClaudeSettings(dir, testSelfBin, 120000, 300000, overlay, 0); err != nil {
		t.Fatal(err)
	}
	got := readSettings(t, dir)
	if got["model"] != "sonnet" || got["includeCoAuthoredBy"] != false {
		t.Fatalf("top level = %#v", got)
	}
	attr, _ := got["attribution"].(map[string]any)
	if attr["commit"] != "" || attr["pr"] != "" || attr["keep"] != "x" {
		t.Fatalf("attribution = %#v", attr)
	}
	env, _ := got["env"].(map[string]any)
	// The overlay's timeout wins; the one it does not set gets Adjutant's.
	if env["CUSTOM_FLAG"] != "yes" || env["OTHER"] != "1" ||
		env["BASH_DEFAULT_TIMEOUT_MS"] != "60000" || env["BASH_MAX_TIMEOUT_MS"] != "300000" {
		t.Fatalf("env = %#v", env)
	}
	perms, _ := got["permissions"].(map[string]any)
	allow, _ := perms["allow"].([]any)
	if len(allow) != 1 || allow[0] != "Bash(pwd)" {
		t.Fatalf("arrays of the overlay should replace: %#v", allow)
	}
	if guardHookCount(got) != 1 {
		t.Fatalf("guard hook missing: %#v", got["hooks"])
	}
}

func TestEnsureClaudeSettingsOverlayKeepsGuardHook(t *testing.T) {
	for name, overlay := range map[string]string{
		"empty list":   `{"hooks":{"PreToolUse":[]}}`,
		"other hook":   `{"hooks":{"PreToolUse":[{"matcher":"Bash","hooks":[{"type":"command","command":"/bin/true"}]}]}}`,
		"hooks null":   `{"hooks":null}`,
		"hooks scalar": `{"hooks":"none"}`,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := ensureClaudeSettings(dir, testSelfBin, 120000, 300000, nil, 0); err != nil {
				t.Fatal(err)
			}
			if err := ensureClaudeSettings(dir, testSelfBin, 120000, 300000, overlayOf(t, overlay), 0); err != nil {
				t.Fatal(err)
			}
			if n := guardHookCount(readSettings(t, dir)); n != 1 {
				t.Fatalf("guard hooks = %d", n)
			}
		})
	}
}

func TestEnsureClaudeSettingsOverlayIdempotent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	if err := os.WriteFile(path, []byte(`{"model":"opus"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	overlay := overlayOf(t, `{"attribution":{"commit":"","pr":""},"hooks":{"PreToolUse":[]}}`)
	if err := ensureClaudeSettings(dir, testSelfBin, 120000, 300000, overlay, 0); err != nil {
		t.Fatal(err)
	}
	first, _ := os.ReadFile(path)
	old := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	for range 2 { // restarts
		if err := ensureClaudeSettings(dir, testSelfBin, 120000, 300000, overlay, 0); err != nil {
			t.Fatal(err)
		}
	}
	second, _ := os.ReadFile(path)
	if string(first) != string(second) {
		t.Fatalf("settings changed:\n%s\n%s", first, second)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !info.ModTime().Equal(old) {
		t.Fatalf("settings.json was rewritten (mtime %v, want %v)", info.ModTime(), old)
	}
	// The overlay itself is not changed by the merge.
	if hooks, _ := overlay["hooks"].(map[string]any); len(hooks["PreToolUse"].([]any)) != 0 {
		t.Fatalf("overlay was modified: %#v", overlay)
	}
}

func TestPrepareAgentLogsUnusableOverlay(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	cfg := config.Config{
		ACPMode:                  config.HarnessClaude,
		ClaudeConfigDir:          filepath.Join(t.TempDir(), "claude"),
		BashDefaultTimeoutMS:     120000,
		ClaudeSettingsOverlayErr: errors.New("ADJUTANT_CLAUDE_SETTINGS_JSON: not a JSON object"),
	}
	if _, err := prepareAgent(cfg); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "claude settings overlay ignored: ADJUTANT_CLAUDE_SETTINGS_JSON: not a JSON object") {
		t.Fatalf("log %q", buf.String())
	}
	if guardHookCount(readSettings(t, cfg.ClaudeConfigDir)) != 1 {
		t.Fatal("settings.json not written without the overlay")
	}
}
