package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// TestToolWorkspaceLeavesParentUntouched: a pre-existing parent and
// same-name fixtures and PID files in it survive a run unchanged.
func TestToolWorkspaceLeavesParentUntouched(t *testing.T) {
	parent := t.TempDir()
	if err := os.Chmod(parent, 0o751); err != nil {
		t.Fatal(err)
	}
	sentinels := []string{"canary-repo/f", "canary-remote.git/HEAD", ".canary-cancel.pid", ".canary-setsid.pid", ".canary-daemon.out"}
	for _, s := range sentinels {
		p := filepath.Join(parent, s)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte("sentinel "+s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	before, _ := os.Stat(parent)

	uid, gid := os.Getuid(), os.Getgid()
	w, err := newToolWorkspace(parent, uid, gid, uid, gid)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(w.Root) != parent || filepath.Dir(w.Dir) != w.Root {
		t.Fatalf("workspace not beneath parent: %+v", w)
	}
	if fi, err := os.Stat(w.Dir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("tool dir: %v %v", fi, err)
	}
	// What a run does inside its workspace, with the same fixed names.
	for _, s := range sentinels {
		p := filepath.Join(w.Dir, s)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte("run"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.remove(nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(w.Root); !os.IsNotExist(err) {
		t.Fatalf("workspace root left behind: %v", err)
	}
	after, _ := os.Stat(parent)
	if after.Mode() != before.Mode() {
		t.Errorf("parent mode changed: %v -> %v", before.Mode(), after.Mode())
	}
	for _, s := range sentinels {
		b, err := os.ReadFile(filepath.Join(parent, s))
		if err != nil || !bytes.Equal(b, []byte("sentinel "+s)) {
			t.Errorf("sentinel %s changed: %q %v", s, b, err)
		}
	}
	ents, _ := os.ReadDir(parent)
	if len(ents) != 5 { // canary-repo, canary-remote.git and 3 files
		t.Errorf("parent entries changed: %d", len(ents))
	}
}
