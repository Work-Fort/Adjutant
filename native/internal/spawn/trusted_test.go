// SPDX-License-Identifier: Apache-2.0

package spawn

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

const testRunnerPath = "/usr/local/bin:/usr/bin:/bin"

func TestTrustedBinaryIgnoresThePath(t *testing.T) {
	want, err := filepath.EvalSymlinks("/bin/sh")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for _, name := range []string{"sh", "only-in-tool-path"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	if got, err := resolveTrusted("sh", testRunnerPath); err != nil || got != want {
		t.Errorf("sh is %q (%v), want %q", got, err, want)
	}
	if got, err := resolveTrusted("/bin/sh", testRunnerPath); err != nil || got != want {
		t.Errorf("/bin/sh is %q (%v), want %q", got, err, want)
	}
	if got, err := resolveTrusted("only-in-tool-path", testRunnerPath); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("found %q in the tools' PATH (%v)", got, err)
	}
}

func TestTrustedBinaryChecksEveryFolder(t *testing.T) {
	dir := t.TempDir() // below /tmp, which others can write
	own := filepath.Join(dir, "own")
	if err := os.WriteFile(own, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// The binary is root's, but the link to it can be replaced.
	link, folder := filepath.Join(dir, "link"), filepath.Join(dir, "folder")
	if err := errors.Join(os.Symlink("/bin/sh", link), os.Symlink("/usr/bin", folder)); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{own, link, filepath.Join(folder, "env"), "./sh", "bin/sh", "", "/usr/bin", "/etc/passwd"} {
		if got, err := resolveTrusted(name, testRunnerPath); err == nil {
			t.Errorf("%q accepted as %s", name, got)
		}
	}
}
