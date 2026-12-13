// SPDX-License-Identifier: Apache-2.0

package auth

import (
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
