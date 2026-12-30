// SPDX-License-Identifier: Apache-2.0

package claudebackup

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"time"
)

// Layout of the backup folder.
const (
	// FilesDir holds the copies, at the same relative paths as in
	// CLAUDE_CONFIG_DIR.
	FilesDir = "files"
	// IndexFile records what each copy was made from.
	IndexFile = "index.json"
	// PrevMarker separates a file name from the time of an earlier copy:
	// <name>.prev-<UTC time>. An earlier copy is kept when the source shrank
	// or changed other than by growing at its end.
	PrevMarker = ".prev-"
	prevLayout = "20060102T150405.000000000Z"
)

// entry is what the index records for one copy.
type entry struct {
	Size    int64  `json:"size"`     // source size at the copy
	MtimeNS int64  `json:"mtime_ns"` // source mtime at the copy
	Bytes   int64  `json:"bytes"`    // bytes stored
	SHA256  string `json:"sha256"`   // of the bytes stored
}

// Stats is the outcome of one pass.
type Stats struct {
	Copied int // files written or updated
	Kept   int // earlier copies kept because the source shrank or changed
	Failed int // files that could not be copied (logged)
}

// Backup mirrors a Source into a folder. One pass runs at a time.
//
// All file work goes through an os.Root, an open folder: whatever happens to the
// path of the folder meanwhile, and whatever symlinks are in it, a pass reads and
// writes nothing outside the folder it opened.
type Backup struct {
	Dir string // opened for each pass; not used by NewIn
	// root is the folder of NewIn, open for as long as the Backup is used.
	root   *os.Root
	Source Source
	// Logf gets errors with paths only, never contents; may be nil.
	Logf func(string, ...any)
	// Now is a seam for tests.
	Now func() time.Time

	sem chan struct{}
}

// New returns a Backup of src into dir.
func New(dir string, src Source, logf func(string, ...any)) *Backup {
	return &Backup{Dir: dir, Source: src, Logf: logf, sem: make(chan struct{}, 1)}
}

// NewIn is New for a folder that is already open, for a folder whose parents
// another user can change. The caller checked it; it must have mode 0700.
func NewIn(root *os.Root, src Source, logf func(string, ...any)) *Backup {
	b := New("", src, logf)
	b.root = root
	return b
}

// open returns the folder of this pass and what closes it.
func (b *Backup) open() (*os.Root, func(), error) {
	if b.root != nil {
		return b.root, func() {}, nil
	}
	if err := os.MkdirAll(b.Dir, 0o700); err != nil {
		return nil, nil, err
	}
	root, err := os.OpenRoot(b.Dir)
	if err != nil {
		return nil, nil, err
	}
	return root, func() { _ = root.Close() }, nil
}

func (b *Backup) logf(format string, args ...any) {
	if b.Logf != nil {
		b.Logf(format, args...)
	}
}

func (b *Backup) now() time.Time {
	if b.Now != nil {
		return b.Now()
	}
	return time.Now()
}

// Run makes one pass: every file of the source that is new or changed since
// the last pass is copied; nothing is ever removed. It waits for a pass that
// is already running, at most until ctx ends.
func (b *Backup) Run(ctx context.Context) (Stats, error) {
	if b.sem == nil {
		b.sem = make(chan struct{}, 1)
	}
	select {
	case b.sem <- struct{}{}:
	case <-ctx.Done():
		return Stats{}, ctx.Err()
	}
	defer func() { <-b.sem }()

	var st Stats
	root, done, err := b.open()
	if err != nil {
		return st, err
	}
	defer done()
	if err := root.MkdirAll(FilesDir, 0o700); err != nil {
		return st, err
	}
	for _, d := range []string{".", FilesDir} {
		if err := root.Chmod(d, 0o700); err != nil {
			return st, err
		}
	}
	index := b.loadIndex(root)
	known := make(map[string]FileInfo, len(index))
	for p, e := range index {
		known[p] = FileInfo{Path: p, Size: e.Size, MtimeNS: e.MtimeNS}
	}
	dirty := false
	err = b.Source.Changed(ctx, known, func(fi FileInfo, r io.Reader) error {
		e, kept, err := b.store(root, fi, index[fi.Path], index, r)
		if err != nil {
			if errors.Is(err, errStream) {
				return err
			}
			st.Failed++
			b.logf("claude backup: %q: %v", fi.Path, err)
			_, _ = io.Copy(io.Discard, r)
			return nil
		}
		index[fi.Path] = e
		dirty = true
		st.Copied++
		if kept {
			st.Kept++
		}
		return nil
	})
	if dirty {
		if serr := saveIndex(root, index); serr != nil {
			b.logf("claude backup: index: %v", serr)
		}
	}
	return st, err
}

// errStream marks a failure to read the source stream, which ends the pass.
var errStream = errors.New("source stream")

// store writes the content of fi from r to its copy. When the copy holds
// something that the new content does not start with, the copy is renamed
// to <name>.prev-<time> first (kept reports that).
func (b *Backup) store(root *os.Root, fi FileInfo, old entry, index map[string]entry, r io.Reader) (entry, bool, error) {
	target := filepath.Join(FilesDir, filepath.FromSlash(fi.Path))
	if err := root.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return entry{}, false, err
	}
	// The copy may exist without an index entry (a lost index): learn it.
	_, indexed := index[fi.Path]
	if info, err := root.Lstat(target); err == nil {
		if !info.Mode().IsRegular() {
			return entry{}, false, fmt.Errorf("copy is not a regular file")
		}
		if !indexed || old.Bytes != info.Size() {
			n, sum, err := hashFile(root, target)
			if err != nil {
				return entry{}, false, err
			}
			old = entry{Bytes: n, SHA256: sum}
		}
		indexed = true
	} else {
		indexed = false
	}

	tmp, tmpName, err := createTemp(root, filepath.Dir(target))
	if err != nil {
		return entry{}, false, err
	}
	defer root.Remove(tmpName) // after a rename there is nothing left to remove
	full := sha256.New()
	prefix := &prefixHash{h: sha256.New(), left: old.Bytes}
	n, err := io.Copy(io.MultiWriter(tmp, full, prefix), r)
	if err != nil {
		tmp.Close()
		return entry{}, false, fmt.Errorf("%w: %v", errStream, err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return entry{}, false, err
	}
	if err := tmp.Close(); err != nil {
		return entry{}, false, err
	}
	e := entry{Size: fi.Size, MtimeNS: fi.MtimeNS, Bytes: n, SHA256: hex.EncodeToString(full.Sum(nil))}

	kept := false
	if indexed {
		switch {
		case n == old.Bytes && e.SHA256 == old.SHA256:
			return e, false, nil // same content, only the mtime changed
		case n >= old.Bytes && hex.EncodeToString(prefix.h.Sum(nil)) == old.SHA256:
			// Grew at its end (a transcript gets lines appended): the new
			// copy holds all of the old one.
		default:
			prev := target + PrevMarker + b.now().UTC().Format(prevLayout)
			if err := root.Rename(target, prev); err != nil {
				return entry{}, false, err
			}
			kept = true
		}
	}
	if err := root.Rename(tmpName, target); err != nil {
		return entry{}, false, err
	}
	syncDir(root, filepath.Dir(target))
	return e, kept, nil
}

// prefixHash hashes the first left bytes written to it.
type prefixHash struct {
	h    hash.Hash
	left int64
}

func (p *prefixHash) Write(b []byte) (int, error) {
	if p.left > 0 {
		k := min(int64(len(b)), p.left)
		p.h.Write(b[:k])
		p.left -= k
	}
	return len(b), nil
}

// createTemp makes a new file with mode 0600 in dir and returns its name in root.
func createTemp(root *os.Root, dir string) (*os.File, string, error) {
	name := filepath.Join(dir, ".tmp-"+rand.Text())
	f, err := root.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	return f, name, err
}

func hashFile(root *os.Root, path string) (int64, string, error) {
	f, err := root.Open(path)
	if err != nil {
		return 0, "", err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return 0, "", err
	}
	return n, hex.EncodeToString(h.Sum(nil)), nil
}

func (b *Backup) loadIndex(root *os.Root) map[string]entry {
	index := map[string]entry{}
	data, err := root.ReadFile(IndexFile)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			b.logf("claude backup: read index: %v", err)
		}
		return index
	}
	if err := json.Unmarshal(data, &index); err != nil {
		// The copies stay; they are learned again file by file.
		b.logf("claude backup: index is not valid JSON, starting a new one")
		return map[string]entry{}
	}
	for p := range index {
		if !Included(p) {
			delete(index, p)
		}
	}
	return index
}

func saveIndex(root *os.Root, index map[string]entry) error {
	data, err := json.Marshal(index)
	if err != nil {
		return err
	}
	return writeAtomic(root, IndexFile, data)
}

func writeAtomic(root *os.Root, path string, data []byte) error {
	tmp, name, err := createTemp(root, filepath.Dir(path))
	if err != nil {
		return err
	}
	defer root.Remove(name)
	if _, err := io.Copy(tmp, bytes.NewReader(data)); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := root.Rename(name, path); err != nil {
		return err
	}
	syncDir(root, filepath.Dir(path))
	return nil
}

func syncDir(root *os.Root, dir string) {
	if d, err := root.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
}
