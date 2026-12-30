// SPDX-License-Identifier: Apache-2.0

package workspace

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func git(t *testing.T, args ...string) string {
	t.Helper()
	args = append([]string{"-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "init.defaultBranch=main"}, args...)
	out, err := exec.Command("git", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// newOrigin makes a bare origin with one commit and a clone to push more from.
func newOrigin(t *testing.T, dir string) (origin, seed string) {
	t.Helper()
	origin, seed = filepath.Join(dir, "origin.git"), filepath.Join(dir, "seed")
	git(t, "init", "--bare", origin)
	git(t, "init", seed)
	git(t, "-C", seed, "remote", "add", "origin", origin)
	pushCommit(t, seed)
	return origin, seed
}

func pushCommit(t *testing.T, seed string) string {
	t.Helper()
	git(t, "-C", seed, "commit", "--allow-empty", "-m", "change")
	git(t, "-C", seed, "push", "origin", "HEAD:main")
	return git(t, "-C", seed, "rev-parse", "HEAD")
}

// Whether there is a repository is git's answer, given as the tool user: the
// runner may be unable to see the workspace at all.
func TestSyncAsksGitForTheRepository(t *testing.T) {
	for name, c := range map[string]struct{ exit, want string }{
		"repository": {"0", "fetch"},
		"none":       {"128", "clone"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			calls := filepath.Join(dir, "calls")
			fake := "#!/bin/sh\necho \"$*\" >> '" + calls + "'\n[ \"$1\" != rev-parse ] || exit " + c.exit + "\n"
			if err := os.WriteFile(filepath.Join(dir, "git"), []byte(fake), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
			work := filepath.Join(dir, "work")
			if err := Sync(t.Context(), work, "https://git.example/repo.git", "", dir, "", ""); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(calls)
			if err != nil {
				t.Fatal(err)
			}
			got := strings.Split(strings.TrimSpace(string(data)), "\n")
			want := map[string]string{
				"fetch": "-C " + work + " fetch --prune origin",
				"clone": "clone https://git.example/repo.git " + work,
			}[c.want]
			if len(got) != 2 || got[0] != "rev-parse --resolve-git-dir "+filepath.Join(work, ".git") || got[1] != want {
				t.Fatalf("git calls: %q, want a check, then %q", got, want)
			}
		})
	}
}

// The .git of a worktree is a file.
func TestSyncFetchesInWorktree(t *testing.T) {
	dir := t.TempDir()
	origin, seed := newOrigin(t, dir)
	main, work := filepath.Join(dir, "main"), filepath.Join(dir, "work")
	git(t, "clone", "--branch", "main", origin, main)
	git(t, "-C", main, "worktree", "add", "-b", "side", work)
	want := pushCommit(t, seed)
	if err := Sync(t.Context(), work, origin, "", dir, "", ""); err != nil {
		t.Fatal(err)
	}
	if got := git(t, "-C", work, "rev-parse", "origin/main"); got != want {
		t.Fatalf("origin/main is %s, want %s", got, want)
	}
}

// A repository around the workspace is not the workspace's own.
func TestSyncIgnoresParentRepository(t *testing.T) {
	dir := t.TempDir()
	origin, _ := newOrigin(t, dir)
	outer := filepath.Join(dir, "outer")
	git(t, "init", outer)
	work := filepath.Join(outer, "a", "work") // a is missing, too
	if err := Sync(t.Context(), work, origin, "main", dir, "", ""); err != nil {
		t.Fatal(err)
	}
	if got := git(t, "-C", work, "rev-parse", "--show-toplevel"); filepath.Base(got) != "work" {
		t.Fatalf("not cloned: the repository is %s", got)
	}
}

func TestSyncWithoutRepositoryMakesFolder(t *testing.T) {
	work := filepath.Join(t.TempDir(), "a", "work")
	for range 2 { // missing, then existing
		if err := Sync(t.Context(), work, "", "", "", "", ""); err != nil {
			t.Fatal(err)
		}
		if info, err := os.Stat(work); err != nil || !info.IsDir() {
			t.Fatalf("%v, %v", info, err)
		}
	}
	file := filepath.Join(work, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Sync(t.Context(), file, "", "", "", "", ""); err == nil {
		t.Fatal("a file passes for a workspace")
	}
}
