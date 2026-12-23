// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/claudebackup"
	"github.com/Work-Fort/Adjutant/acp/internal/config"
	"github.com/Work-Fort/Adjutant/acp/internal/privdrop"
)

// claudeBackupState is the state drive (ADJUTANT_STATE_DIR before the drop
// moved runner state); "" without a drop.
var claudeBackupState string

// prepareClaudeBackupDir runs as root before the drop: it creates
// <state>/.adjutant-backup/claude as 999:999, 0700, so that the tool user
// cannot read or change it. A symlink or other non-folder is left alone and
// the backup stays off.
func prepareClaudeBackupDir(state string) {
	parent := filepath.Join(state, filepath.Dir(claudeBackupDir))
	for _, d := range []string{parent, filepath.Join(state, claudeBackupDir)} {
		if err := os.Mkdir(d, 0o700); err != nil && !os.IsExist(err) {
			log.Printf("adjutant-acp: claude backup: create %s: %v", d, err)
			return
		}
		info, err := os.Lstat(d)
		if err != nil || !info.IsDir() {
			log.Printf("adjutant-acp: claude backup: %s is not a folder", d)
			return
		}
		if err := os.Lchown(d, privdrop.RunnerUID, privdrop.RunnerGID); err != nil {
			log.Printf("adjutant-acp: claude backup: chown %s: %v", d, err)
			return
		}
		if err := os.Chmod(d, 0o700); err != nil {
			log.Printf("adjutant-acp: claude backup: chmod %s: %v", d, err)
			return
		}
	}
}

// ownedPrivate reports whether dir and its parent are folders of this user
// with mode 0700 (not symlinks).
func ownedPrivate(dir string) bool {
	for _, d := range []string{filepath.Dir(dir), dir} {
		info, err := os.Lstat(d)
		if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
			return false
		}
		if st, ok := info.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != os.Geteuid() {
			return false
		}
	}
	return true
}

const (
	// claudeBackupDir is the backup of Claude Code's conversations, on the
	// state drive (so it survives image updates and VM replacement):
	// <state>/.adjutant-backup/claude, 999:999 0700 after the drop.
	claudeBackupDir = ".adjutant-backup/claude"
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
	dropped := isolation.Dropped && isolation.Err == nil && selfExe != ""
	if dropped && claudeBackupState != "" {
		state = claudeBackupState
	}
	dir := filepath.Join(state, claudeBackupDir)
	if dropped && !ownedPrivate(dir) {
		logf("claude backup: off, %s is not a 0700 folder of the runner", dir)
		return nil
	}
	if within(dir, src) {
		logf("claude backup: off, %s is inside CLAUDE_CONFIG_DIR, where Claude Code can change it", dir)
		return nil
	}
	var source claudebackup.Source
	if dropped {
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
