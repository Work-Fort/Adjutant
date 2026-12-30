// SPDX-License-Identifier: Apache-2.0

package workspace

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestSyncCloneFetchAndGitEnv(t *testing.T) {
	dir := t.TempDir()
	bare := filepath.Join(dir, "origin.git")
	seed := filepath.Join(dir, "seed")
	work := filepath.Join(dir, "workspace")
	state := filepath.Join(dir, "state")
	tokFile := filepath.Join(dir, "git.token")

	if err := os.WriteFile(tokFile, []byte("secret-git-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}

	run("init", "--bare", bare)
	run("clone", bare, seed)
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("-C", seed, "config", "user.email", "test@example.com")
	run("-C", seed, "config", "user.name", "Test")
	run("-C", seed, "add", "README.md")
	run("-C", seed, "commit", "-m", "init")
	run("-C", seed, "push", "origin", "HEAD")

	ctx := context.Background()
	if err := Sync(ctx, work, bare, "", state, "", tokFile); err != nil {
		t.Fatalf("Sync clone: %v", err)
	}
	if _, err := os.Stat(filepath.Join(work, "README.md")); err != nil {
		t.Fatalf("expected cloned README.md: %v", err)
	}

	// Second Sync should fetch cleanly without error.
	if err := Sync(ctx, work, bare, "", state, "", tokFile); err != nil {
		t.Fatalf("Sync fetch: %v", err)
	}

	// Verify askpass helper does not embed the token literal.
	scriptBytes, err := os.ReadFile(filepath.Join(state, "git-askpass.sh"))
	if err != nil {
		t.Fatalf("read askpass helper: %v", err)
	}
	if strings.Contains(string(scriptBytes), "secret-git-token") {
		t.Fatal("git-askpass.sh must reference token file path, not embed token literal")
	}
	// The tool user runs it from a runner:tool-group directory in a split-UID run.
	if info, err := os.Stat(filepath.Join(state, "git-askpass.sh")); err != nil || info.Mode().Perm() != 0o750 {
		t.Fatalf("askpass helper mode: %v %v", info, err)
	}
}
