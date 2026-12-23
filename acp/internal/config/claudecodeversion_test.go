// SPDX-License-Identifier: Apache-2.0

package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestProfileClaudeCodeVersion(t *testing.T) {
	for _, tc := range []struct {
		settings, want string
		note           bool
	}{
		{``, "", false},
		{`{}`, "", false},
		{`{"claude_code_version":null}`, "", false},
		{`{"claude_code_version":""}`, "", false},
		{`{"claude_code_version":"  "}`, "", false},
		{`{"claude_code_version":"2.1.356"}`, "2.1.356", false},
		{`{"claude_code_version":" 2.1.356 "}`, "2.1.356", false},
		{`{"claude_code_version":"2.2.0-beta.1"}`, "2.2.0-beta.1", false},
		{`{"claude_code_version":"latest"}`, "", true},
		{`{"claude_code_version":"../2.1.356"}`, "", true},
		{`{"claude_code_version":"2.1.356/claude"}`, "", true},
		{`{"claude_code_version":"2"}`, "", true},
		{`{"claude_code_version":2.1}`, "", true},
		{`{"claude_code_version":["2.1.356"]}`, "", true},
		{`{"claude_code_version":"` + strings.Repeat("1.", 40) + `1"}`, "", true},
	} {
		p := &Profile{Settings: json.RawMessage(tc.settings)}
		got, note := p.ClaudeCodeVersion()
		if got != tc.want || (note != "") != tc.note {
			t.Errorf("%q: got %q, note %q", tc.settings, got, note)
		}
	}
}

func TestIgnoredKeysClaudeCodeVersion(t *testing.T) {
	p := &Profile{Settings: json.RawMessage(`{"claude_code_version":"2.1.356"}`)}
	if got := p.IgnoredKeys(HarnessClaude); len(got) != 0 {
		t.Errorf("claude: %v", got)
	}
	if got := p.IgnoredKeys(HarnessAgy); len(got) != 1 || got[0] != "settings.claude_code_version" {
		t.Errorf("agy: %v", got)
	}
}

func writeExec(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestClaudeCodeVersionSelection(t *testing.T) {
	tools := t.TempDir()
	writeExec(t, filepath.Join(tools, "bin", "claude"))
	writeExec(t, filepath.Join(tools, "bin", HarnessClaude))
	writeExec(t, filepath.Join(tools, "versions", "2.1.356", "claude"))
	writeExec(t, filepath.Join(tools, "versions", "2.1.357", "claude"))
	writeExec(t, filepath.Join(tools, "versions", "2.1.357", HarnessClaude))
	defaultClaude := filepath.Join(tools, "bin", "claude")
	defaultACP := filepath.Join(tools, "bin", HarnessClaude)

	for _, tc := range []struct {
		name, settings, mode, explicit string
		claude, acp, version, note     string
	}{
		{"unset", `{}`, HarnessClaude, "", defaultClaude, defaultACP, "", ""},
		{"empty", `{"claude_code_version":""}`, HarnessClaude, "", defaultClaude, defaultACP, "", ""},
		{"installed, default connector", `{"claude_code_version":"2.1.356"}`, HarnessClaude, "",
			filepath.Join(tools, "versions", "2.1.356", "claude"), defaultACP, "2.1.356", ""},
		{"installed with its connector", `{"claude_code_version":"2.1.357"}`, HarnessClaude, "",
			filepath.Join(tools, "versions", "2.1.357", "claude"), filepath.Join(tools, "versions", "2.1.357", HarnessClaude), "2.1.357", ""},
		{"missing", `{"claude_code_version":"2.1.400"}`, HarnessClaude, "", defaultClaude, defaultACP, "",
			"claude_code_version 2.1.400 is not installed: using the default"},
		{"malformed", `{"claude_code_version":"../bin"}`, HarnessClaude, "", defaultClaude, defaultACP, "", "is not a plain version string"},
		{"explicit executable wins", `{"claude_code_version":"2.1.356"}`, HarnessClaude, "/custom/claude", "/custom/claude", defaultACP, "", "CLAUDE_CODE_EXECUTABLE is set"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := Config{ACPMode: tc.mode, ToolsDir: tools, explicit: explicitAgent{claudeExec: tc.explicit}}
			c.claudeCodePin, c.claudeCodePinNote = (&Profile{Settings: json.RawMessage(tc.settings)}).ClaudeCodeVersion()
			c.resolveAgent()
			if c.ClaudeCodeExecutable != tc.claude || c.ACPBin != tc.acp || c.ClaudeCodeVersion != tc.version {
				t.Errorf("claude %q, connector %q, version %q", c.ClaudeCodeExecutable, c.ACPBin, c.ClaudeCodeVersion)
			}
			if (tc.note == "") != (c.ClaudeCodeVersionNote == "") || !strings.Contains(c.ClaudeCodeVersionNote, tc.note) {
				t.Errorf("note %q, want %q", c.ClaudeCodeVersionNote, tc.note)
			}
		})
	}

	// Other harnesses never use the pin.
	c := Config{ACPMode: HarnessAgy, ToolsDir: tools, claudeCodePin: "2.1.356"}
	c.resolveAgent()
	if c.ClaudeCodeVersion != "" || c.ClaudeCodeVersionNote != "" || c.ClaudeCodeExecutable != "" {
		t.Errorf("agy: %+v", c)
	}
}
