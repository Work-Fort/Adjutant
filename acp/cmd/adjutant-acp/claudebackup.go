// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"path/filepath"
	"strings"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/claudebackup"
	"github.com/Work-Fort/Adjutant/acp/internal/config"
)

const (
	// claudeBackupDir is the backup of Claude Code's conversations in runner
	// state (/var/lib/adjutant/state/claude-backup after the drop).
	claudeBackupDir = "claude-backup"
	// claudeBackupInterval is the time between two passes besides the one
	// before every start of Claude Code.
	claudeBackupInterval = time.Hour
	// claudeBackupStartTimeout bounds the pass before a start, so that it
	// never holds a turn for long; a cut pass goes on at the next one.
	claudeBackupStartTimeout = 30 * time.Second
)

// claudeBackup mirrors Claude Code's conversation files into runner state.
type claudeBackup struct {
	b    *claudebackup.Backup
	logf func(string, ...any)
}

// newClaudeBackup returns the backup of cfg's Claude config folder, or nil
// when there is nowhere to keep it. With the privilege drop the source is
// read by a helper of the tool identity and the backup is out of its reach;
// without it, the backup is logged once as not protected from the binary.
func newClaudeBackup(cfg config.Config, logf func(string, ...any)) *claudeBackup {
	src, state := strings.TrimSpace(cfg.ClaudeConfigDir), strings.TrimSpace(cfg.StateDir)
	if src == "" || state == "" {
		return nil
	}
	dir := filepath.Join(state, claudeBackupDir)
	if within(dir, src) {
		logf("claude backup: off, %s is inside CLAUDE_CONFIG_DIR, where Claude Code can change it", dir)
		return nil
	}
	var source claudebackup.Source
	if isolation.Dropped && isolation.Err == nil && selfExe != "" {
		source = claudebackup.HelperSource{Root: src, Start: toolStarter}
	} else {
		source = claudebackup.DirSource{Root: src, Logf: logf}
		logf("claude backup: the runner has not dropped to its own user, so %s is not protected from Claude Code and its tools", dir)
	}
	return &claudeBackup{b: claudebackup.New(dir, source, logf), logf: logf}
}

// within reports whether path is dir or below it.
func within(path, dir string) bool {
	rel, err := filepath.Rel(filepath.Clean(dir), filepath.Clean(path))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
}

// beforeStart runs a pass right before Claude Code starts (it deletes old
// transcripts when it starts), at most claudeBackupStartTimeout.
func (c *claudeBackup) beforeStart(ctx context.Context, cfg config.Config) {
	if c == nil || cfg.Harness() != config.HarnessClaude {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, claudeBackupStartTimeout)
	defer cancel()
	c.pass(ctx, "before start")
}

func (c *claudeBackup) pass(ctx context.Context, why string) {
	st, err := c.b.Run(ctx)
	if err != nil {
		c.logf("claude backup %s: %v (copied %d)", why, err, st.Copied)
		return
	}
	if st.Copied > 0 || st.Failed > 0 {
		c.logf("claude backup %s: copied %d file(s), kept %d earlier copy(ies), %d failed", why, st.Copied, st.Kept, st.Failed)
	}
}

// loop runs a pass every hour while ctx lasts.
func (c *claudeBackup) loop(ctx context.Context) {
	if c == nil {
		return
	}
	t := time.NewTicker(claudeBackupInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			c.pass(ctx, "hourly")
		}
	}
}
