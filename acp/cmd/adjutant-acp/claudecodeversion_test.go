// SPDX-License-Identifier: Apache-2.0

package main

import (
	"path/filepath"
	"strings"
	"testing"
)

func versionProfile(version string, revision int) string {
	return strings.Replace(claudeProfile("opus-y", "claude", revision), `"settings":{}`, `"settings":{"claude_code_version":`+version+`}`, 1)
}

func claudeEnv(d *profileDaemon) string {
	for _, l := range strings.Split(d.file("fake-acp.env"), "\n") {
		if v, ok := strings.CutPrefix(l, "CLAUDE_CODE_EXECUTABLE="); ok {
			return v
		}
	}
	return ""
}

func versionDaemon(t *testing.T, profile string) *profileDaemon {
	t.Helper()
	// The harness sets CLAUDE_CODE_EXECUTABLE, which wins over a pin.
	d := newProfileDaemon(t, profile, map[string]string{"ADJUTANT_ACP_MODE": "claude", "CLAUDE_CODE_EXECUTABLE": ""})
	d.script("tools/bin/claude", "#!/bin/sh\n")
	d.script("tools/versions/2.1.356/claude", "#!/bin/sh\n")
	return d
}

func TestClaudeCodeVersionInstalled(t *testing.T) {
	d := versionDaemon(t, versionProfile(`"2.1.356"`, 4))
	d.start()
	d.waitReady(4)
	if got, want := claudeEnv(d), filepath.Join(d.root, "tools/versions/2.1.356/claude"); got != want {
		t.Errorf("CLAUDE_CODE_EXECUTABLE %q, want %q", got, want)
	}
	logs := d.logs.String()
	if want := "Claude Code 2.1.356 (Hive profile settings.claude_code_version)"; !strings.Contains(logs, want) {
		t.Errorf("log lacks %q", want)
	}
	if strings.Contains(logs, "settings.claude_code_version\n") || strings.Contains(logs, "ignored by ACP agents: settings.claude_code_version") {
		t.Error("the pin is reported as ignored")
	}
}

func TestClaudeCodeVersionFallsBackToDefault(t *testing.T) {
	for _, tc := range []struct{ name, value, log string }{
		{"missing", `"2.1.400"`, "claude_code_version 2.1.400 is not installed: using the default"},
		{"malformed", `"latest"`, `claude_code_version "latest" is not a plain version string: ignored, using the default`},
		{"not a string", `2.1`, "claude_code_version is not a plain version string"},
		{"empty", `""`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := versionDaemon(t, versionProfile(tc.value, 4))
			d.start()
			d.waitReady(4) // never a profile error
			if got, want := claudeEnv(d), filepath.Join(d.root, "tools/bin/claude"); got != want {
				t.Errorf("CLAUDE_CODE_EXECUTABLE %q, want %q", got, want)
			}
			logs := d.logs.String()
			if tc.log != "" && !strings.Contains(logs, tc.log) {
				t.Errorf("log lacks %q", tc.log)
			}
			if tc.log == "" && strings.Contains(logs, "claude_code_version") {
				t.Errorf("an empty pin is logged:\n%s", logs)
			}
		})
	}
}

// A new pin restarts Claude Code at the next turn, between turns, on the new
// version; clearing it goes back to the default.
func TestClaudeCodeVersionChangeRestartsBetweenTurns(t *testing.T) {
	d := versionDaemon(t, claudeProfile("opus-y", "claude", 4))
	d.start()
	d.waitReady(4)
	d.turn("first")
	if got := claudeEnv(d); got != filepath.Join(d.root, "tools/bin/claude") {
		t.Fatalf("CLAUDE_CODE_EXECUTABLE %q", got)
	}

	d.hive.set(versionProfile(`"2.1.356"`, 5))
	if d.starts() != 1 {
		t.Fatalf("restarted before the next turn: %d starts", d.starts())
	}
	d.turn("second")
	d.waitReady(5)
	if d.starts() != 2 {
		t.Errorf("agent started %d times, want 2", d.starts())
	}
	if got := claudeEnv(d); got != filepath.Join(d.root, "tools/versions/2.1.356/claude") {
		t.Errorf("CLAUDE_CODE_EXECUTABLE %q", got)
	}
	if want := "changes the Claude Code version (the default to 2.1.356); restarting Claude Code between turns"; !strings.Contains(d.logs.String(), want) {
		t.Errorf("log lacks %q", want)
	}
	// The second turn went to the new process.
	if p := d.prompts(); len(p) != 2 || !strings.Contains(p[1], "second") {
		t.Errorf("prompts %q", p)
	}

	d.hive.set(claudeProfile("opus-y", "claude", 6))
	d.turn("third")
	d.waitReady(6)
	if d.starts() != 3 {
		t.Errorf("agent started %d times, want 3", d.starts())
	}
	if got := claudeEnv(d); got != filepath.Join(d.root, "tools/bin/claude") {
		t.Errorf("CLAUDE_CODE_EXECUTABLE %q after clearing the pin", got)
	}

	// Another revision with the same version keeps the session.
	d.hive.set(strings.Replace(claudeProfile("opus-y", "claude", 7), `"settings":{}`, `"settings":{"claude_code_version":"2.1.400"}`, 1))
	d.turn("fourth")
	d.waitReady(7)
	if d.starts() != 3 {
		t.Errorf("a pin that is not installed restarted the agent: %d starts", d.starts())
	}
}
