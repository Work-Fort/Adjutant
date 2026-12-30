// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/Work-Fort/Adjutant/acp/internal/claudebackup"
	"github.com/Work-Fort/Adjutant/acp/internal/config"
	"github.com/Work-Fort/Adjutant/acp/internal/privdrop"
)

// claudeBackupRoot is <state>/.adjutant-backup/claude, open since before the drop
// (prepareClaudeBackupDir). The tool user owns <state> and can move or replace what
// is in it at any time, so the runner never opens that path again. nil without a
// drop or when the folder could not be made.
var claudeBackupRoot *os.Root

// prepareClaudeBackupDir runs as root before the drop: it makes
// <state>/.adjutant-backup/claude a folder of the runner (999:999, 0700), so that
// the tool user cannot read or change it.
//
// The tool user owns <state> and can rename or replace anything in it, so root
// works only on open folders, reached one name at a time without following a
// symlink, and never on a path. A folder that is not the runner's or root's (a
// tool made it, or a runner from before the split) is not taken over: it is
// renamed to <name>.old-<time> and a new one is made. After an error the backup
// stays off.
func prepareClaudeBackupDir(state string) {
	root, err := makeRunnerDir(state, claudeBackupDir, privdrop.RunnerUID, privdrop.RunnerGID)
	if err != nil {
		log.Printf("adjutant-acp: claude backup: %v", err)
		return
	}
	claudeBackupRoot = root
}

const openDirFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC

// makeRunnerDir makes each folder of rel below base a private folder of uid:gid
// and returns the last one, open.
func makeRunnerDir(base, rel string, uid, gid int) (*os.Root, error) {
	if !filepath.IsAbs(base) {
		return nil, fmt.Errorf("%s is not an absolute path", base)
	}
	dir, err := unix.Open("/", openDirFlags, 0)
	if err != nil {
		return nil, err
	}
	defer func() { unix.Close(dir) }()
	enter := func(name string) error {
		next, err := unix.Openat(dir, name, openDirFlags, 0)
		if err != nil {
			return fmt.Errorf("%s in %s: %w", name, base, err)
		}
		unix.Close(dir)
		dir = next
		return nil
	}
	for _, name := range strings.FieldsFunc(filepath.Clean(base), func(r rune) bool { return r == '/' }) {
		if err := enter(name); err != nil {
			return nil, err
		}
	}
	for _, name := range strings.Split(rel, "/") {
		if err := setAside(dir, name, uid); err != nil {
			return nil, err
		}
		if err := unix.Mkdirat(dir, name, 0o700); err != nil && !errors.Is(err, unix.EEXIST) {
			return nil, fmt.Errorf("create %s: %w", name, err)
		}
		if err := enter(name); err != nil {
			return nil, err
		}
		// Again on what is open: it may have been swapped since.
		if own, err := ownedBy(dir, uid); err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		} else if !own {
			return nil, fmt.Errorf("%s is not the runner's folder", name)
		}
		if err := errors.Join(unix.Fchown(dir, uid, gid), unix.Fchmod(dir, 0o700)); err != nil {
			return nil, fmt.Errorf("own %s: %w", name, err)
		}
	}
	return openRootFD(dir)
}

// openRootFD returns the open folder dir as an os.Root of its own.
func openRootFD(dir int) (*os.Root, error) {
	root, err := os.OpenRoot(fmt.Sprintf("/proc/self/fd/%d", dir))
	if err != nil {
		return nil, err
	}
	var want, got unix.Stat_t
	info, err := root.Stat(".")
	if err == nil {
		err = unix.Fstat(dir, &want)
	}
	if err == nil {
		if st, ok := info.Sys().(*syscall.Stat_t); ok {
			got.Dev, got.Ino = st.Dev, st.Ino
		}
		if got.Dev != want.Dev || got.Ino != want.Ino {
			err = errors.New("opened another folder")
		}
	}
	if err != nil {
		_ = root.Close()
		return nil, err
	}
	return root, nil
}

// setAside renames name in dir if it is a folder of another user than uid or
// root. A symlink or file is left for the open to refuse.
func setAside(dir int, name string, uid int) error {
	fd, err := unix.Openat(dir, name, openDirFlags, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	defer unix.Close(fd)
	own, err := ownedBy(fd, uid)
	if err != nil || own {
		return err
	}
	old := fmt.Sprintf("%s.old-%d", name, time.Now().UnixNano())
	log.Printf("adjutant-acp: claude backup: %s is not the runner's folder; it is kept as %s", name, old)
	return unix.Renameat2(dir, name, dir, old, unix.RENAME_NOREPLACE)
}

func ownedBy(fd, uid int) (bool, error) {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return false, err
	}
	return st.Uid == 0 || int(st.Uid) == uid, nil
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
	if isolation.Dropped {
		if claudeBackupRoot == nil {
			logf("claude backup: off, there is no folder that only the runner can use")
			return nil
		}
		source := claudebackup.HelperSource{Root: src, Start: toolStarter}
		return &claudeBackup{b: claudebackup.NewIn(claudeBackupRoot, source, logf), logf: logf}
	}
	dir := filepath.Join(state, claudeBackupDir)
	if within(dir, src) {
		logf("claude backup: off, %s is inside CLAUDE_CONFIG_DIR, where Claude Code can change it", dir)
		return nil
	}
	logf("claude backup: the runner has not dropped to its own user, so %s is not protected from Claude Code and its tools", dir)
	return &claudeBackup{b: claudebackup.New(dir, claudebackup.DirSource{Root: src, Logf: logf}, logf), logf: logf}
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
