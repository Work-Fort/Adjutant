// SPDX-License-Identifier: Apache-2.0

package runtimeswitch

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

func TestTakeWhatRequestWrote(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runtime-switch")
	env := func(string) string { return path }
	if got, err := Take(path); got != "" || err != nil {
		t.Fatalf("without a file: %q, %v", got, err)
	}
	for _, r := range []string{Native, ACP} { // both directions
		if err := Request(env, r); err != nil {
			t.Fatal(err)
		}
		if got, err := Take(path); got != r || err != nil {
			t.Fatalf("%q, %v, want %s", got, err, r)
		}
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("the request is still there: %v", err)
		}
	}
}

func TestTakeRefuses(t *testing.T) {
	good := Native + "\n"
	write := func(data string) func(string) error {
		return func(p string) error { return os.WriteFile(p, []byte(data), 0o600) }
	}
	for name, plant := range map[string]func(string) error{
		"fifo":      func(p string) error { return syscall.Mkfifo(p, 0o600) },
		"folder":    func(p string) error { return os.Mkdir(p, 0o700) },
		"empty":     write(""),
		"alias":     write("native\n"),
		"unknown":   write("sh\n"),
		"trailing":  write(good + "adjutant-acp\n"),
		"no end":    write(Native),
		"oversized": write(good + strings.Repeat("x", 1<<20)),
		"symlink": func(p string) error {
			if err := os.WriteFile(p+".real", []byte(good), 0o600); err != nil {
				return err
			}
			return os.Symlink(p+".real", p)
		},
		"hard link": func(p string) error {
			if err := os.WriteFile(p+".real", []byte(good), 0o600); err != nil {
				return err
			}
			return os.Link(p+".real", p)
		},
	} {
		path := filepath.Join(t.TempDir(), "runtime-switch")
		if err := plant(path); err != nil {
			t.Fatal(err)
		}
		if got, err := Take(path); got != "" || err == nil {
			t.Errorf("%s: %q, %v", name, got, err)
		}
	}
	// A symlinked folder.
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "real"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "real", "f"), []byte(good), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if got, err := Take(filepath.Join(dir, "link", "f")); got != "" || err == nil {
		t.Errorf("symlinked folder: %q, %v", got, err)
	}
}

// The file is replaced between the open and the read: what was opened counts.
func TestTakeReadsTheFileItOpened(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runtime-switch")
	if err := os.WriteFile(path, []byte(ACP+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	other := path + ".new"
	if err := os.WriteFile(other, []byte(Native+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(other, path); err != nil {
		t.Fatal(err)
	}
	// The opened file is unlinked now, its link count is 0: still one file.
	if got, err := readRequest(fd); got != ACP || err != nil {
		t.Fatalf("%q, %v", got, err)
	}
}

func TestRunTake(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("refuses to run as root")
	}
	path := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(path, []byte(ACP+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if code, ok := RunTake([]string{"x", TakeArg, path}, &out, &errOut); !ok || code != 0 || out.String() != ACP+"\n" {
		t.Fatalf("%d %v %q %q", code, ok, out.String(), errOut.String())
	}
	if _, ok := RunTake([]string{"x", "--check"}, &out, &errOut); ok {
		t.Fatal("handled another command")
	}
}
