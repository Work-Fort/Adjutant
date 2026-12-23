// SPDX-License-Identifier: Apache-2.0

// Package claudebackup mirrors Claude Code's conversation files (transcripts
// under projects/, history.jsonl, todos, plans) out of CLAUDE_CONFIG_DIR into
// a backup folder in the runner's own state. Claude Code deletes old
// transcripts when it starts (cleanupPeriodDays); the backup only ever adds
// and updates, so a deleted or truncated transcript stays recoverable.
//
// When the runner has dropped to its own identity, the backup belongs to it
// (0700) and the source is read by a helper started as the tool identity, so
// neither Claude Code nor its tools can read or change the backup, and the
// runner never opens a file that a tool can swap.
package claudebackup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"syscall"
)

// FileInfo is one source file: its slash-separated path relative to the
// source root, its size and its modification time.
type FileInfo struct {
	Path    string `json:"path"`
	Size    int64  `json:"size"`
	MtimeNS int64  `json:"mtime_ns"`
}

// Source yields the files of the source root that differ (size or mtime)
// from known. fn gets each file's content; it must read r to its end or
// return an error.
type Source interface {
	Changed(ctx context.Context, known map[string]FileInfo, fn func(fi FileInfo, r io.Reader) error) error
}

// Limits bound one pass.
const (
	// MaxFileBytes caps one backed-up file; a larger one is skipped.
	MaxFileBytes = 1 << 30
	// maxDepth caps the directory depth of the walk.
	maxDepth = 16
	// maxFiles caps the files looked at in one pass.
	maxFiles = 200000
)

// topLevel lists what is backed up: names directly in the source root, a
// directory meaning everything under it. Everything else (credentials,
// settings, caches, sign-in markers) is never read.
var topLevel = map[string]bool{
	"projects":      true, // the transcripts, <project>/<session>.jsonl
	"history.jsonl": true, // the prompt history
	"todos":         true,
	"plans":         true,
}

// Included reports whether the slash-separated relative path rel is backed
// up: under an allowed top-level name and with no credential-like part.
func Included(rel string) bool {
	if rel == "" || strings.HasPrefix(rel, "/") || path.Clean(rel) != rel {
		return false
	}
	parts := strings.Split(rel, "/")
	if !topLevel[parts[0]] {
		return false
	}
	for _, p := range parts {
		if p == "." || p == ".." || secretName(p) {
			return false
		}
	}
	return true
}

// secretName reports names that may hold credentials (.credentials.json,
// keys, Adjutant's sign-in markers); they are skipped even under an allowed
// folder. Folder names under projects/ come from working directories, so the
// patterns stay narrow.
func secretName(name string) bool {
	n := strings.ToLower(name)
	return strings.Contains(n, "credentials") ||
		strings.HasPrefix(n, ".adjutant") ||
		strings.HasSuffix(n, ".pem") || strings.HasSuffix(n, ".key")
}

// DirSource reads the source root directly. Every directory and file is
// opened relative to its parent's descriptor with O_NOFOLLOW, so a symlink
// anywhere in the tree is never followed out of it.
type DirSource struct {
	Root string
	// Logf gets errors (paths only, never contents); may be nil.
	Logf func(string, ...any)
}

func (s DirSource) logf(format string, args ...any) {
	if s.Logf != nil {
		s.Logf(format, args...)
	}
}

const dirFlags = syscall.O_RDONLY | syscall.O_DIRECTORY | syscall.O_NOFOLLOW | syscall.O_CLOEXEC

// Changed implements Source.
func (s DirSource) Changed(ctx context.Context, known map[string]FileInfo, fn func(FileInfo, io.Reader) error) error {
	fd, err := syscall.Open(s.Root, dirFlags, 0)
	if err != nil {
		if errors.Is(err, syscall.ENOENT) {
			return nil
		}
		return &os.PathError{Op: "open", Path: s.Root, Err: err}
	}
	w := walker{ctx: ctx, src: s, known: known, fn: fn}
	return w.dir(fd, "", 0)
}

type walker struct {
	ctx   context.Context
	src   DirSource
	known map[string]FileInfo
	fn    func(FileInfo, io.Reader) error
	files int
}

// dir walks the open directory fd (closed here) holding rel.
func (w *walker) dir(fd int, rel string, depth int) error {
	d := os.NewFile(uintptr(fd), rel)
	defer d.Close()
	entries, err := d.ReadDir(-1)
	if err != nil {
		w.src.logf("claude backup: read folder %q: %v", rel, err)
		return nil
	}
	for _, e := range entries {
		if err := w.ctx.Err(); err != nil {
			return err
		}
		child := e.Name()
		if rel != "" {
			child = rel + "/" + child
		}
		if !Included(child) {
			continue
		}
		switch {
		case e.Type().IsDir():
			if depth+1 >= maxDepth {
				continue
			}
			cfd, err := syscall.Openat(fd, e.Name(), dirFlags, 0)
			if err != nil {
				w.src.logf("claude backup: open folder %q: %v", child, err)
				continue
			}
			if err := w.dir(cfd, child, depth+1); err != nil {
				return err
			}
		case e.Type().IsRegular():
			if w.files++; w.files > maxFiles {
				return fmt.Errorf("more than %d files", maxFiles)
			}
			if err := w.file(fd, e.Name(), child); err != nil {
				return err
			}
		}
		// Symlinks, FIFOs, sockets and devices are skipped.
	}
	return nil
}

// file hands one regular file to fn if it changed. Only errors of fn stop
// the walk.
func (w *walker) file(dirfd int, name, rel string) error {
	fd, err := syscall.Openat(dirfd, name, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC|syscall.O_NOCTTY, 0)
	if err != nil {
		w.src.logf("claude backup: open %q: %v", rel, err)
		return nil
	}
	f := os.NewFile(uintptr(fd), rel)
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return nil
	}
	fi := FileInfo{Path: rel, Size: st.Size(), MtimeNS: st.ModTime().UnixNano()}
	if old, ok := w.known[rel]; ok && old.Size == fi.Size && old.MtimeNS == fi.MtimeNS {
		return nil
	}
	if fi.Size > MaxFileBytes {
		w.src.logf("claude backup: %q is larger than %d bytes, skipped", rel, MaxFileBytes)
		return nil
	}
	// The file may grow meanwhile: read what was there at the stat.
	return w.fn(fi, io.LimitReader(f, fi.Size))
}
