// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/acp/internal/config"
)

// cleanupPeriodDays wins over settings.json and the overlay, also when they
// set 0 (which current Claude Code rejects and older ones took as "save no
// transcripts").
func TestEnsureClaudeSettingsForcesCleanupPeriod(t *testing.T) {
	for name, tc := range map[string]struct{ file, overlay string }{
		"unset":         {},
		"settings file": {file: `{"cleanupPeriodDays": 30}`},
		"overlay":       {overlay: `{"cleanupPeriodDays": 7}`},
		"overlay zero":  {file: `{"cleanupPeriodDays": 30}`, overlay: `{"cleanupPeriodDays": 0}`},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.file != "" {
				if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(tc.file), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			var overlay map[string]any
			if tc.overlay != "" {
				overlay = overlayOf(t, tc.overlay)
			}
			if err := ensureClaudeSettings(dir, testSelfBin, 0, 0, overlay, 0); err != nil {
				t.Fatal(err)
			}
			if got := readSettings(t, dir)["cleanupPeriodDays"]; got != float64(claudeCleanupPeriodDays) {
				t.Fatalf("cleanupPeriodDays = %v, want %d", got, claudeCleanupPeriodDays)
			}
		})
	}
	if claudeCleanupPeriodDays < 3650 {
		t.Fatalf("claudeCleanupPeriodDays = %d is not very large", claudeCleanupPeriodDays)
	}
}

// prepareAgent, which runs before every start of Claude Code, writes it.
func TestPrepareAgentForcesCleanupPeriod(t *testing.T) {
	cfg := config.Config{ACPMode: config.HarnessClaude, ClaudeConfigDir: filepath.Join(t.TempDir(), "claude")}
	if _, err := prepareAgent(cfg); err != nil {
		t.Fatal(err)
	}
	if got := readSettings(t, cfg.ClaudeConfigDir)["cleanupPeriodDays"]; got != float64(claudeCleanupPeriodDays) {
		t.Fatalf("cleanupPeriodDays = %v", got)
	}
}

func TestClaudeBackupBeforeStart(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	root := t.TempDir()
	cfg := config.Config{ACPMode: config.HarnessClaude, StateDir: filepath.Join(root, "state"), ClaudeConfigDir: filepath.Join(root, "claude")}
	transcript := filepath.Join(cfg.ClaudeConfigDir, "projects", "-workspace", "s.jsonl")
	if err := os.MkdirAll(filepath.Dir(transcript), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(transcript, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	b := newClaudeBackup(cfg, log.Printf)
	if b == nil {
		t.Fatal("no backup")
	}
	if !strings.Contains(buf.String(), "not protected") {
		t.Fatalf("missing the unprotected note: %q", buf.String())
	}
	b.beforeStart(context.Background(), cfg)
	copyPath := filepath.Join(cfg.StateDir, ".adjutant-backup", "claude", "files", "projects", "-workspace", "s.jsonl")
	if got, err := os.ReadFile(copyPath); err != nil || string(got) != "{}\n" {
		t.Fatalf("copy = %q, %v", got, err)
	}

	// Another harness: no pass.
	if err := os.Remove(copyPath); err != nil {
		t.Fatal(err)
	}
	other := cfg
	other.ACPMode = config.HarnessCopilot
	b.beforeStart(context.Background(), other)
	if _, err := os.Stat(copyPath); err == nil {
		t.Fatal("pass ran for another harness")
	}
}

func TestClaudeBackupRefusesDirInsideConfig(t *testing.T) {
	root := t.TempDir()
	cfg := config.Config{StateDir: root, ClaudeConfigDir: root}
	if newClaudeBackup(cfg, func(string, ...any) {}) != nil {
		t.Fatal("backup inside CLAUDE_CONFIG_DIR accepted")
	}
}
