// SPDX-License-Identifier: Apache-2.0

package spawn

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// maxLinks bounds the symlinks on the way to a runner binary.
const maxLinks = 40

// resolveTrusted finds the binary of a runner helper in a split-UID run and
// returns its real path. A plain name is looked up in RunnerPATH only, never in
// the process's PATH, which is for tools and starts with folders they can write.
// The binary, every folder on the way to it and every symlink must be root's, and
// nobody else may write to them, or a tool could swap one after the check.
func resolveTrusted(name, path string) (string, error) {
	if filepath.IsAbs(name) {
		return trustedFile(name)
	}
	if name == "" || strings.ContainsRune(name, '/') {
		return "", fmt.Errorf("spawn: runner binary %q must be a plain name or an absolute path", name)
	}
	for _, dir := range filepath.SplitList(path) {
		bin, err := trustedFile(filepath.Join(dir, name))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		return bin, err
	}
	return "", fmt.Errorf("spawn: runner binary %s is not in %s: %w", name, path, fs.ErrNotExist)
}

// trustedFile walks path one name at a time and returns it without symlinks.
func trustedFile(path string) (string, error) {
	split := func(p string) []string {
		return strings.FieldsFunc(p, func(r rune) bool { return r == '/' })
	}
	cur, left := "/", split(filepath.Clean(path))
	if _, err := rootOnly(cur); err != nil {
		return "", err
	}
	for links := 0; len(left) > 0; {
		name := left[0]
		left = left[1:]
		if name == "." {
			continue
		}
		if name == ".." { // from a symlink; cur has no symlinks
			cur = filepath.Dir(cur)
			continue
		}
		next := filepath.Join(cur, name)
		info, err := rootOnly(next)
		if err != nil {
			return "", err
		}
		if info.Mode()&fs.ModeSymlink == 0 {
			cur = next
			continue
		}
		if links++; links > maxLinks {
			return "", fmt.Errorf("spawn: runner binary %s: too many symlinks", path)
		}
		target, err := os.Readlink(next)
		if err != nil {
			return "", err
		}
		if filepath.IsAbs(target) {
			cur = "/"
		}
		left = append(split(target), left...)
	}
	info, err := os.Lstat(cur)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return "", fmt.Errorf("spawn: runner binary %s is not an executable file", cur)
	}
	return cur, nil
}

// rootOnly returns the Lstat of path if only root can change it.
func rootOnly(path string) (fs.FileInfo, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	writable := info.Mode()&fs.ModeSymlink == 0 && info.Mode().Perm()&0o022 != 0 // a symlink has no mode of its own
	if !ok || st.Uid != 0 || writable {
		return nil, fmt.Errorf("spawn: runner binary: %s must be owned by root and not writable by group or others", path)
	}
	return info, nil
}
