// SPDX-License-Identifier: Apache-2.0

package auth

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/Work-Fort/Adjutant/acp/internal/toolfs"
)

// ErrNoCredentials means that a credential file to copy is missing or empty.
var ErrNoCredentials = errors.New("no credentials")

var _ = toolfs.RegisterError("no_credentials", ErrNoCredentials)

// WriteFileAtomic creates parent directories (0700), writes data to a temporary
// file in the destination directory with perm mode, fsyncs, and atomically renames
// it onto dst (replacing any existing regular file or symlink without following links).
func WriteFileAtomic(dst string, data []byte, perm os.FileMode) error {
	cleanDst := filepath.Clean(dst)
	dir := filepath.Dir(cleanDst)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create dir %s: %w", dir, err)
	}

	tmp, err := os.CreateTemp(dir, ".adjutant-auth-*")
	if err != nil {
		return fmt.Errorf("create temp file in %s: %w", dir, err)
	}
	tmpPath := tmp.Name()
	keepTmp := false
	defer func() {
		if !keepTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}
	if err := os.Rename(tmpPath, cleanDst); err != nil {
		return fmt.Errorf("rename temp file to %s: %w", cleanDst, err)
	}
	keepTmp = true
	return nil
}

// SyncFileAtomic copies non-empty regular credential bytes from src to dst using
// an atomic write + rename whenever dst does not exist, is a symlink, or differs
// in SHA-256 content. Returns true if dst was written.
func SyncFileAtomic(src, dst string, perm os.FileMode) (bool, error) {
	cleanSrc := filepath.Clean(src)
	cleanDst := filepath.Clean(dst)
	if cleanSrc == cleanDst {
		return false, nil
	}

	srcData, err := os.ReadFile(cleanSrc)
	if errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("%w: %w", ErrNoCredentials, err)
	}
	if err != nil {
		return false, fmt.Errorf("read %s: %w", cleanSrc, err)
	}
	if len(srcData) == 0 {
		return false, fmt.Errorf("%w: credential file is empty: %s", ErrNoCredentials, cleanSrc)
	}

	return writeIfChanged(cleanDst, srcData, perm)
}

// SyncTracker copies shared credential files like SyncFileAtomic, but compares
// the shared source with the bytes it last copied instead of with the
// destination. A harness that rewrites its local copy (agy refreshes its token
// on every run) then keeps it until the shared source itself changes, instead of
// having it replaced, and reported as changed, on every sync. It is safe for
// concurrent use.
type SyncTracker struct {
	mu     sync.Mutex
	synced map[string]syncedSource // by clean destination path
}

type syncedSource struct {
	src  string
	hash [sha256.Size]byte
}

// NewSyncTracker returns a SyncTracker that has not synced anything yet.
func NewSyncTracker() *SyncTracker {
	return &SyncTracker{synced: map[string]syncedSource{}}
}

// Sync copies src to dst (as a regular file with perm mode) unless dst was
// synced from the same src path with the same bytes before and is still a
// non-empty regular file. It returns true if dst was written, and an error
// wrapping ErrNoCredentials if src is missing or empty.
func (t *SyncTracker) Sync(src, dst string, perm os.FileMode) (bool, error) {
	return t.SyncMarked(src, dst, perm, "")
}

// SyncMarked binds a private marker to the source bytes installed at dst.
// A nil tracker compares against dst on every call, like SyncFileAtomic.
//
// src and dst belong to the tool user, so the copy is a toolfs operation: after
// the privilege drop, the runner never opens either file and only keeps the
// hash of what was copied.
func (t *SyncTracker) SyncMarked(src, dst string, perm os.FileMode, marker string) (bool, error) {
	if t == nil {
		t = NewSyncTracker()
	}
	cleanSrc := filepath.Clean(src)
	cleanDst := filepath.Clean(dst)
	if cleanSrc == cleanDst {
		return false, nil
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	req := syncRequest{Src: cleanSrc, Dst: cleanDst, Marker: marker, Perm: perm}
	if prev, ok := t.synced[cleanDst]; ok && prev.src == cleanSrc {
		req.Prev = prev.hash[:]
	}
	res, err := syncOp.Do(req)
	if err != nil {
		if res.MarkerFailed {
			delete(t.synced, cleanDst)
		}
		return res.Wrote, err
	}
	if len(res.Hash) != sha256.Size {
		return false, fmt.Errorf("copy %s: unusable answer", cleanSrc)
	}
	t.synced[cleanDst] = syncedSource{src: cleanSrc, hash: [sha256.Size]byte(res.Hash)}
	return res.Wrote, nil
}

type syncRequest struct {
	Src, Dst, Marker string
	Perm             os.FileMode
	Prev             []byte // hash of what was copied to Dst before, if from Src
}

type syncResult struct {
	Wrote        bool
	Hash         []byte
	MarkerFailed bool
}

var syncOp = toolfs.NewOp("auth.sync", syncOnce)

// syncOnce is one SyncMarked, without the memory of the tracker.
func syncOnce(r syncRequest) (syncResult, error) {
	srcData, err := os.ReadFile(r.Src)
	if errors.Is(err, os.ErrNotExist) {
		return syncResult{}, fmt.Errorf("%w: %w", ErrNoCredentials, err)
	}
	if err != nil {
		return syncResult{}, fmt.Errorf("read %s: %w", r.Src, err)
	}
	if len(srcData) == 0 {
		return syncResult{}, fmt.Errorf("%w: credential file is empty: %s", ErrNoCredentials, r.Src)
	}
	srcHash := sha256.Sum256(srcData)
	res := syncResult{Hash: srcHash[:]}

	info, statErr := os.Lstat(r.Dst)
	dstUsable := statErr == nil && info.Mode().IsRegular() && info.Size() > 0
	if bytes.Equal(r.Prev, srcHash[:]) && dstUsable {
		if info.Mode().Perm() != r.Perm {
			if err := os.Chmod(r.Dst, r.Perm); err != nil {
				return syncResult{}, fmt.Errorf("chmod %s: %w", r.Dst, err)
			}
		}
		return res, nil
	}

	if res.Wrote, err = writeIfChanged(r.Dst, srcData, r.Perm); err != nil {
		return syncResult{}, err
	}
	if r.Marker != "" {
		// Commit tracking only after the marker succeeds. Retry even when
		// the previous attempt already installed these bytes at dst.
		if err := WriteFileAtomic(r.Marker, srcHash[:], 0o600); err != nil {
			res.MarkerFailed = true
			return res, err
		}
	}
	return res, nil
}

// Forget drops what was synced to dst, so that the next Sync to it copies the
// source again if dst differs from it. Use it when dst stops being a copy of a
// shared file.
func (t *SyncTracker) Forget(dst string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.synced, filepath.Clean(dst))
}

func writeIfChanged(dst string, data []byte, perm os.FileMode) (bool, error) {
	cleanDst := filepath.Clean(dst)
	targetHash := sha256.Sum256(data)

	if info, err := os.Lstat(cleanDst); err == nil && info.Mode().IsRegular() {
		if existing, readErr := os.ReadFile(cleanDst); readErr == nil {
			if sha256.Sum256(existing) == targetHash {
				if info.Mode().Perm() != perm {
					if err := os.Chmod(cleanDst, perm); err != nil {
						return false, fmt.Errorf("chmod %s: %w", cleanDst, err)
					}
				}
				return false, nil
			}
		}
	}

	if err := WriteFileAtomic(cleanDst, data, perm); err != nil {
		return false, err
	}
	return true, nil
}
