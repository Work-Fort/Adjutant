// SPDX-License-Identifier: Apache-2.0

package login

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func prog(t *testing.T, dir, name string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestFindPerProgram(t *testing.T) {
	for _, name := range []string{"claude", "agy"} {
		t.Run(name, func(t *testing.T) {
			tools, empty := t.TempDir(), t.TempDir()
			t.Setenv("PATH", empty)
			// Missing at the start.
			if _, err := Find("", tools, name); !errors.Is(err, ErrProgramMissing) {
				t.Fatalf("err %v", err)
			}
			// Added to the tools folder later, not on PATH: found without a restart.
			want := prog(t, filepath.Join(tools, "bin"), name)
			if got, err := Find("", tools, name); err != nil || got != want {
				t.Fatalf("got %q, %v", got, err)
			}
		})
	}
}

func TestFindOnlyOnPath(t *testing.T) {
	for _, name := range []string{"claude", "agy"} {
		bin := t.TempDir()
		want := prog(t, bin, name)
		t.Setenv("PATH", bin)
		if got, err := Find("", t.TempDir(), name); err != nil || got != want {
			t.Fatalf("%s: got %q, %v", name, got, err)
		}
	}
}

func TestFindToolsBeforePath(t *testing.T) {
	bin, tools := t.TempDir(), t.TempDir()
	prog(t, bin, "agy")
	want := prog(t, filepath.Join(tools, "bin"), "agy")
	t.Setenv("PATH", bin)
	if got, _ := Find("", tools, "agy"); got != want {
		t.Fatalf("got %q", got)
	}
}

// An explicit path is never replaced by another program.
func TestFindExplicitMissingFails(t *testing.T) {
	tools, bin := t.TempDir(), t.TempDir()
	prog(t, filepath.Join(tools, "bin"), "claude")
	prog(t, bin, "claude")
	t.Setenv("PATH", bin)
	if _, err := Find(filepath.Join(t.TempDir(), "nope"), tools, "claude"); !errors.Is(err, ErrProgramMissing) {
		t.Fatalf("err %v", err)
	}
	want := prog(t, t.TempDir(), "mine")
	if got, err := Find(want, tools, "claude"); err != nil || got != want {
		t.Fatalf("got %q, %v", got, err)
	}
}

// A bare explicit name is looked up in PATH only, never in the current folder.
func TestFindBareExplicitIgnoresCurrentFolder(t *testing.T) {
	cwd, bin := t.TempDir(), t.TempDir()
	prog(t, cwd, "claude")
	want := prog(t, bin, "claude")
	t.Setenv("PATH", bin)
	t.Chdir(cwd)
	got, err := Find("claude", "", "claude")
	if err != nil || got != want {
		t.Fatalf("got %q, %v; want %q", got, err, want)
	}
	if !filepath.IsAbs(got) {
		t.Fatalf("not absolute: %q", got)
	}
	// Not on PATH: fails, although the current folder has it.
	t.Setenv("PATH", t.TempDir())
	if _, err := Find("claude", "", "claude"); !errors.Is(err, ErrProgramMissing) {
		t.Fatalf("err %v", err)
	}
}
