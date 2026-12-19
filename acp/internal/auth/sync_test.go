// SPDX-License-Identifier: Apache-2.0

package auth

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestSyncFileAtomic(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "workfort-auth", "claude", ".credentials.json")
	dst := filepath.Join(root, "state", "claude", ".credentials.json")

	// Missing source returns error.
	if _, err := SyncFileAtomic(src, dst, 0o600); err == nil {
		t.Fatal("expected error for missing source")
	}

	// Empty source returns error.
	if err := os.MkdirAll(filepath.Dir(src), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := SyncFileAtomic(src, dst, 0o600); err == nil {
		t.Fatal("expected error for empty source")
	}

	// Initial copy writes 0600 regular file and reports changed=true.
	first := []byte(`{"claudeAiOauth":{"accessToken":"tok-1"}}`)
	if err := os.WriteFile(src, first, 0o644); err != nil {
		t.Fatal(err)
	}
	changed, err := SyncFileAtomic(src, dst, 0o600)
	if err != nil || !changed {
		t.Fatalf("first sync expected (true, nil), got (%v, %v)", changed, err)
	}
	info, err := os.Lstat(dst)
	if err != nil {
		t.Fatalf("Lstat(dst): %v", err)
	}
	if !info.Mode().IsRegular() {
		t.Fatalf("expected regular file, got mode %v", info.Mode())
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 mode, got %o", info.Mode().Perm())
	}

	// Second identical sync is a no-op (changed=false).
	changed, err = SyncFileAtomic(src, dst, 0o600)
	if err != nil || changed {
		t.Fatalf("second identical sync expected (false, nil), got (%v, %v)", changed, err)
	}

	// Updated content atomically replaces dst (changed=true).
	second := []byte(`{"claudeAiOauth":{"accessToken":"tok-2"}}`)
	if err := os.WriteFile(src, second, 0o644); err != nil {
		t.Fatal(err)
	}
	changed, err = SyncFileAtomic(src, dst, 0o600)
	if err != nil || !changed {
		t.Fatalf("updated sync expected (true, nil), got (%v, %v)", changed, err)
	}
	got, err := os.ReadFile(dst)
	if err != nil || string(got) != string(second) {
		t.Fatalf("unexpected dst contents %q (err=%v)", got, err)
	}

	// Pre-existing symlink at dst is replaced with a regular file without modifying src.
	if err := os.Remove(dst); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(src, dst); err != nil {
		t.Fatal(err)
	}
	changed, err = SyncFileAtomic(src, dst, 0o600)
	if err != nil || !changed {
		t.Fatalf("symlink replacement expected (true, nil), got (%v, %v)", changed, err)
	}
	info, err = os.Lstat(dst)
	if err != nil || !info.Mode().IsRegular() {
		t.Fatalf("expected symlink replaced by regular file, got mode %v (err=%v)", info.Mode(), err)
	}

	// Same path is a no-op.
	changed, err = SyncFileAtomic(src, src, 0o600)
	if err != nil || changed {
		t.Fatalf("same-path sync expected (false, nil), got (%v, %v)", changed, err)
	}
}

func writeFile(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func wantSync(t *testing.T, tr *SyncTracker, src, dst string, want bool) {
	t.Helper()
	got, err := tr.Sync(src, dst, 0o600)
	if err != nil || got != want {
		t.Fatalf("Sync(%s, %s): got (%v, %v), want (%v, nil)", src, dst, got, err, want)
	}
}

func wantRegular0600(t *testing.T, path string) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		t.Fatalf("%s: want a 0600 regular file, got %v (%v)", path, info, err)
	}
}

func TestSyncTracker(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "shared", "token")
	dst := filepath.Join(root, "state", "token")
	tr := NewSyncTracker()

	// Missing and empty sources.
	if _, err := tr.Sync(src, dst, 0o600); !errors.Is(err, ErrNoCredentials) {
		t.Fatalf("missing source: got %v, want ErrNoCredentials", err)
	}
	writeFile(t, src, "")
	if _, err := tr.Sync(src, dst, 0o600); !errors.Is(err, ErrNoCredentials) {
		t.Fatalf("empty source: got %v, want ErrNoCredentials", err)
	}

	// Initial sync, then a no-op.
	writeFile(t, src, "shared-1")
	wantSync(t, tr, src, dst, true)
	wantRegular0600(t, dst)
	wantSync(t, tr, src, dst, false)

	// A local rewrite of dst is kept while src is unchanged.
	writeFile(t, dst, "local-refresh-longer")
	wantSync(t, tr, src, dst, false)
	if got := readFile(t, dst); got != "local-refresh-longer" {
		t.Fatalf("local rewrite replaced: %q", got)
	}

	// Its mode is still enforced.
	if err := os.Chmod(dst, 0o644); err != nil {
		t.Fatal(err)
	}
	wantSync(t, tr, src, dst, false)
	wantRegular0600(t, dst)

	// A rotation of src replaces it.
	writeFile(t, src, "shared-2")
	wantSync(t, tr, src, dst, true)
	if got := readFile(t, dst); got != "shared-2" {
		t.Fatalf("rotation not applied: %q", got)
	}

	// Deleted, empty or symlinked dst is restored.
	if err := os.Remove(dst); err != nil {
		t.Fatal(err)
	}
	wantSync(t, tr, src, dst, true)
	wantRegular0600(t, dst)

	writeFile(t, dst, "")
	wantSync(t, tr, src, dst, true)
	wantRegular0600(t, dst)

	if err := os.Remove(dst); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(src, dst); err != nil {
		t.Fatal(err)
	}
	wantSync(t, tr, src, dst, true)
	wantRegular0600(t, dst)
	if got := readFile(t, src); got != "shared-2" {
		t.Fatalf("source changed through the symlink: %q", got)
	}

	// src == dst is a no-op.
	wantSync(t, tr, src, src, false)
}

func TestSyncTrackerSourceSwitch(t *testing.T) {
	root := t.TempDir()
	srcA := filepath.Join(root, "a", "token")
	srcB := filepath.Join(root, "b", "token")
	dst := filepath.Join(root, "state", "token")
	writeFile(t, srcA, "account-a")
	writeFile(t, srcB, "account-b")
	tr := NewSyncTracker()

	wantSync(t, tr, srcA, dst, true)
	wantSync(t, tr, srcB, dst, true) // profile reload
	if got := readFile(t, dst); got != "account-b" {
		t.Fatalf("after switch to B: %q", got)
	}
	wantSync(t, tr, srcA, dst, true) // rollback
	if got := readFile(t, dst); got != "account-a" {
		t.Fatalf("after rollback to A: %q", got)
	}
}

func TestSyncTrackerForget(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "shared", "token")
	dst := filepath.Join(root, "state", "token")
	writeFile(t, src, "shared-1")
	tr := NewSyncTracker()

	wantSync(t, tr, src, dst, true)
	writeFile(t, dst, "own-login")
	wantSync(t, tr, src, dst, false)
	tr.Forget(dst + "/") // cleaned like Sync's paths
	wantSync(t, tr, src, dst, true)
	if got := readFile(t, dst); got != "shared-1" {
		t.Fatalf("after Forget: %q", got)
	}
	var nilTracker *SyncTracker
	nilTracker.Forget(dst) // no panic
}
