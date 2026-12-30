// SPDX-License-Identifier: Apache-2.0

package spawn

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// testRunnerPath leaves out /usr/local/bin, which is not root-only on every host
// that runs the tests, such as GitHub's.
const testRunnerPath = "/usr/bin:/bin"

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

// A writable folder early in the path stops the lookup, with or without the
// binary in it: going on to the next folder would hide the wrong setup.
func TestTrustedBinaryFailsClosedOnAWritableFolder(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o777); err != nil { // also when root runs the tests
		t.Fatal(err)
	}
	check := func(state string) {
		t.Helper()
		got, err := resolveTrusted("sh", dir+":"+testRunnerPath)
		if err == nil || got != "" || !strings.Contains(err.Error(), "must be owned by root and not writable by group or others") {
			t.Errorf("%s: sh is %q (%v), want the root-only error", state, got, err)
		}
	}
	check("empty folder")
	if err := os.WriteFile(filepath.Join(dir, "sh"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	check("folder with sh")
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
