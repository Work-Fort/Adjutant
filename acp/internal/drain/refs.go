// SPDX-License-Identifier: Apache-2.0

package drain

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// Default mount points of the credential shares, used when Options leaves
// them empty and the environment does not name them.
const (
	DefaultAuthShareDir = "/run/workfort-auth"
	DefaultSecretsDir   = "/run/secrets"
)

// refName is the allowlist for reported ref names, the same contract as the
// Hive credential_ref.
var refName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

// dirOrEnv returns dir, else the environment variable key, else def.
func dirOrEnv(dir, key, def string) string {
	if dir = strings.TrimSpace(dir); dir != "" {
		return dir
	}
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

// ScanRefs lists the credential refs mounted right now (see scanRefs). It never
// fails: missing or unreadable directories report no refs.
func (c *Controller) ScanRefs() (authRefs, secretRefs []string) {
	return scanRefs(c.opts.AuthShareDir, c.opts.SecretsDir)
}

// scanRefs returns the names, never the contents, of the usable credential
// refs: auth_refs are directories under authDir holding at least one readable
// non-empty file (dotfiles included), secret_refs are readable non-empty files
// under secretsDir. Symlinks are followed, names outside the allowlist are
// skipped, and both results are sorted and never nil.
func scanRefs(authDir, secretsDir string) (authRefs, secretRefs []string) {
	authRefs, secretRefs = []string{}, []string{}
	for _, name := range refNames(authDir) {
		if usableAuthDir(filepath.Join(authDir, name)) {
			authRefs = append(authRefs, name)
		}
	}
	for _, name := range refNames(secretsDir) {
		if usableFile(filepath.Join(secretsDir, name)) {
			secretRefs = append(secretRefs, name)
		}
	}
	sort.Strings(authRefs)
	sort.Strings(secretRefs)
	return authRefs, secretRefs
}

// refNames returns the allowlisted entry names directly under dir.
func refNames(dir string) []string {
	if dir == "" {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range entries {
		if refName.MatchString(e.Name()) {
			names = append(names, e.Name())
		}
	}
	return names
}

// usableAuthDir reports whether path (symlinks followed) is a readable
// directory with at least one usable file directly in it.
func usableAuthDir(path string) bool {
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() {
		return false
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if usableFile(filepath.Join(path, e.Name())) {
			return true
		}
	}
	return false
}

// usableFile reports whether path (symlinks followed) is a non-empty regular
// file that can be opened. It reads no bytes.
func usableFile(path string) bool {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	_ = f.Close()
	return true
}
