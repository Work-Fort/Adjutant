// SPDX-License-Identifier: Apache-2.0

package auth

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// ErrNoCredentials means that a credential file to copy is missing or empty.
var ErrNoCredentials = errors.New("no credentials")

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
