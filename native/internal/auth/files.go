// SPDX-License-Identifier: Apache-2.0

package auth

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// tempPrefix starts the names of the keeper's temporary files and folders.
const tempPrefix = ".adjutant-keeper-"

// writeFileAtomic writes data to a temporary file in the directory of dst with
// mode perm, syncs it and renames it onto dst, so a reader sees either the old
// or the new content, never a part of it.
func writeFileAtomic(dst string, data []byte, perm os.FileMode) error {
	dst = filepath.Clean(dst)
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create dir %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, tempPrefix+"*")
	if err != nil {
		return fmt.Errorf("create temp file in %s: %w", dir, err)
	}
	tmpPath := tmp.Name()
	done := false
	defer func() {
		if !done {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(perm); err != nil {
		return fmt.Errorf("chmod temp file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("sync temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		return fmt.Errorf("rename temp file to %s: %w", dst, err)
	}
	done = true
	syncDir(dir)
	return nil
}

// writeIfChanged writes data atomically unless dst already holds it; it then
// only corrects the mode. It reports whether dst was written.
func writeIfChanged(dst string, data []byte, perm os.FileMode) (bool, error) {
	if info, err := os.Lstat(dst); err == nil && info.Mode().IsRegular() {
		if old, err := os.ReadFile(dst); err == nil && bytes.Equal(old, data) {
			if info.Mode().Perm() != perm {
				if err := os.Chmod(dst, perm); err != nil {
					return false, fmt.Errorf("chmod %s: %w", dst, err)
				}
			}
			return false, nil
		}
	}
	if err := writeFileAtomic(dst, data, perm); err != nil {
		return false, err
	}
	return true, nil
}

// saveJSON writes v as a private (0600) file.
func saveJSON(path string, v any) error {
	data, err := encodeJSON(v)
	if err != nil {
		return err
	}
	return writeFileAtomic(path, data, 0o600)
}

func encodeJSON(v any) ([]byte, error) {
	data, err := json.MarshalIndent(v, "", "  ")
	return append(data, '\n'), err
}

// loadJSON reads path into v; found is false when it does not exist.
func loadJSON(path string, v any) (found bool, err error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := json.Unmarshal(data, v); err != nil {
		return false, fmt.Errorf("decode %s: %w", path, err)
	}
	return true, nil
}

// removeFile removes path; a missing file is no error. It reports whether a
// file was removed.
func removeFile(path string) (bool, error) {
	err := os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// mkdirPrivate creates dir (0700) below an existing directory.
func mkdirPrivate(dir string) error {
	err := os.Mkdir(dir, 0o700)
	if err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	if chmodErr := os.Chmod(dir, 0o700); chmodErr != nil {
		return chmodErr
	}
	if err == nil {
		syncDir(filepath.Dir(dir))
	}
	return nil
}

// moveFile renames from to to, on the same drive, and syncs both directories.
func moveFile(from, to string) error {
	if err := os.Rename(from, to); err != nil {
		return err
	}
	syncDir(filepath.Dir(to))
	syncDir(filepath.Dir(from))
	return nil
}

func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
}

// lockDir takes an exclusive lock on dir, so that only one keeper renews a
// sign-in: two would use the same rotating refresh token, and OpenAI revokes
// the sign-in when one is used twice.
func lockDir(dir string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("another keeper uses %s: %w", dir, err)
	}
	return f, nil
}
