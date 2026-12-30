// SPDX-License-Identifier: Apache-2.0

package workspace

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/Work-Fort/Adjutant/native/internal/privdrop"
	"github.com/Work-Fort/Adjutant/native/internal/spawn"
)

const rootSyncChildEnv = "ADJUTANT_ROOT_SYNC_CHILD"

// TestRootSyncClosedWorkspace drops to 999:999 for real and syncs workspaces
// that only the tool user (1000:1000, mode 0700) can enter: an existing
// repository is fetched, not cloned over, and new folders belong to the tool
// user (wi_5fd45ffd). It changes /var/lib/adjutant, so it runs only as root with
// ADJUTANT_ROOT_TEST=1, on a disposable machine.
func TestRootSyncClosedWorkspace(t *testing.T) {
	if dir := os.Getenv(rootSyncChildEnv); dir != "" {
		rootSyncChild(t, dir)
		return
	}
	if os.Geteuid() != 0 || os.Getenv("ADJUTANT_ROOT_TEST") != "1" {
		t.Skip("needs root and ADJUTANT_ROOT_TEST=1 on a disposable machine")
	}
	dir, err := os.MkdirTemp("/tmp", "adjutant-root-sync-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	origin, seed := newOrigin(t, dir)
	work, closed := filepath.Join(dir, "work"), filepath.Join(dir, "closed")
	git(t, "clone", "--branch", "main", origin, work)
	want := pushCommit(t, seed) // work does not have this one yet
	if err := os.Mkdir(closed, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tree := range []string{origin, work, closed} {
		err := filepath.WalkDir(tree, func(path string, _ fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			return os.Lchown(path, spawn.ToolUID, spawn.ToolGID)
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(work, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestRootSyncClosedWorkspace$", "-test.v")
	cmd.Dir = "/"
	cmd.Env = append(os.Environ(), rootSyncChildEnv+"="+dir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("child: %v\n%s", err, out)
	}
	t.Logf("%s", out)

	for _, repo := range []string{work, filepath.Join(closed, "a", "clone")} {
		// Root is not the owner, so git needs to be told that this is fine.
		if got := git(t, "-c", "safe.directory=*", "--git-dir", filepath.Join(repo, ".git"), "rev-parse", "origin/main"); got != want {
			t.Errorf("%s: origin/main is %s, want %s", repo, got, want)
		}
	}
	for _, path := range []string{"work", "work/.git/FETCH_HEAD", "closed", "closed/a", "closed/a/clone", "closed/a/clone/.git", "closed/b", "closed/b/empty"} {
		info, err := os.Lstat(filepath.Join(dir, path))
		if err != nil {
			t.Error(err)
			continue
		}
		if st := info.Sys().(*syscall.Stat_t); st.Uid != spawn.ToolUID || st.Gid != spawn.ToolGID {
			t.Errorf("%s belongs to %d:%d, want the tool user", path, st.Uid, st.Gid)
		}
	}
}

func rootSyncChild(t *testing.T, dir string) {
	if r := privdrop.Setup(); !r.Dropped || r.Err != nil {
		t.Fatalf("drop: %+v", r)
	}
	if !spawn.Split() || os.Geteuid() != privdrop.RunnerUID {
		t.Fatalf("no UID split: uid %d", os.Geteuid())
	}
	origin, work, closed := filepath.Join(dir, "origin.git"), filepath.Join(dir, "work"), filepath.Join(dir, "closed")
	if _, err := os.Stat(filepath.Join(work, ".git")); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("the runner looks into the workspace: %v, want permission denied", err)
	}
	for _, c := range []struct{ name, workspace, repo string }{
		{"existing repository", work, origin},
		{"existing folder, no repository URL", work, ""},
		{"new clone in a closed folder", filepath.Join(closed, "a", "clone"), origin},
		{"new folder in a closed folder", filepath.Join(closed, "b", "empty"), ""},
	} {
		if err := Sync(t.Context(), c.workspace, c.repo, "", privdrop.TmpDir, "", ""); err != nil {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}
