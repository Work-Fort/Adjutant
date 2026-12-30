// SPDX-License-Identifier: Apache-2.0

package claudebackup

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// bump moves the mtime so that a change of the same size is seen.
func bump(t *testing.T, path string, d time.Duration) {
	t.Helper()
	at := time.Now().Add(d)
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

func prevCopies(t *testing.T, target string) []string {
	t.Helper()
	m, err := filepath.Glob(target + PrevMarker + "*")
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func run(t *testing.T, b *Backup) Stats {
	t.Helper()
	st, err := b.Run(context.Background())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	return st
}

type fixture struct {
	src, dst string
	b        *Backup
}

func newFixture(t *testing.T, src func(root string) Source) fixture {
	t.Helper()
	root := t.TempDir()
	f := fixture{src: filepath.Join(root, "claude"), dst: filepath.Join(root, "state", "claude-backup")}
	if err := os.MkdirAll(f.src, 0o700); err != nil {
		t.Fatal(err)
	}
	f.b = New(f.dst, src(f.src), t.Logf)
	return f
}

func dirSource(root string) Source { return DirSource{Root: root} }

const session = "projects/-workspace/0b6c.jsonl"

func TestBackupSurvivesDeletionAndTruncation(t *testing.T) {
	for name, src := range map[string]func(string) Source{"direct": dirSource, "helper": helperSource} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, src)
			s := filepath.Join(f.src, filepath.FromSlash(session))
			c := filepath.Join(f.dst, FilesDir, filepath.FromSlash(session))
			write(t, s, "line 1\nline 2\n")
			write(t, filepath.Join(f.src, "history.jsonl"), "{\"display\":\"hi\"}\n")
			if st := run(t, f.b); st.Copied != 2 {
				t.Fatalf("first pass: %+v", st)
			}
			if got := read(t, c); got != "line 1\nline 2\n" {
				t.Fatalf("copy = %q", got)
			}

			// Unchanged: nothing is copied again.
			if st := run(t, f.b); st.Copied != 0 {
				t.Fatalf("unchanged pass copied: %+v", st)
			}

			// Grown at its end: replaced, no earlier copy.
			write(t, s, "line 1\nline 2\nline 3\n")
			bump(t, s, time.Second)
			if st := run(t, f.b); st.Copied != 1 || st.Kept != 0 {
				t.Fatalf("append pass: %+v", st)
			}
			if got := read(t, c); got != "line 1\nline 2\nline 3\n" {
				t.Fatalf("copy after append = %q", got)
			}

			// Truncated: the new content is copied and the old one kept.
			write(t, s, "")
			bump(t, s, 2*time.Second)
			if st := run(t, f.b); st.Copied != 1 || st.Kept != 1 {
				t.Fatalf("truncate pass: %+v", st)
			}
			prev := prevCopies(t, c)
			if len(prev) != 1 || read(t, prev[0]) != "line 1\nline 2\nline 3\n" {
				t.Fatalf("earlier copy after truncation: %v", prev)
			}

			// Deleted (Claude Code's cleanup): the backup stays.
			if err := os.RemoveAll(filepath.Join(f.src, "projects")); err != nil {
				t.Fatal(err)
			}
			run(t, f.b)
			if _, err := os.Stat(c); err != nil {
				t.Fatalf("copy gone after the source was deleted: %v", err)
			}
			if len(prevCopies(t, c)) != 1 {
				t.Fatal("earlier copy gone after the source was deleted")
			}
		})
	}
}

func TestBackupKeepsRewrittenContent(t *testing.T) {
	f := newFixture(t, dirSource)
	s := filepath.Join(f.src, filepath.FromSlash(session))
	c := filepath.Join(f.dst, FilesDir, filepath.FromSlash(session))
	write(t, s, "aaaa\n")
	run(t, f.b)
	write(t, s, "bbbb\n") // same size, other content
	bump(t, s, time.Second)
	if st := run(t, f.b); st.Kept != 1 {
		t.Fatalf("rewrite pass: %+v", st)
	}
	if read(t, c) != "bbbb\n" {
		t.Fatal("copy not updated")
	}
	if prev := prevCopies(t, c); len(prev) != 1 || read(t, prev[0]) != "aaaa\n" {
		t.Fatalf("earlier copy: %v", prev)
	}

	// Only the mtime changes: no new copy is kept.
	bump(t, s, 2*time.Second)
	if st := run(t, f.b); st.Kept != 0 {
		t.Fatalf("touch pass: %+v", st)
	}
}

func TestBackupLearnsCopiesWithoutIndex(t *testing.T) {
	f := newFixture(t, dirSource)
	s := filepath.Join(f.src, filepath.FromSlash(session))
	c := filepath.Join(f.dst, FilesDir, filepath.FromSlash(session))
	write(t, s, "one\ntwo\n")
	run(t, f.b)
	if err := os.Remove(filepath.Join(f.dst, IndexFile)); err != nil {
		t.Fatal(err)
	}
	write(t, s, "one\n") // shrank while the index was lost
	bump(t, s, time.Second)
	if st := run(t, f.b); st.Kept != 1 {
		t.Fatalf("pass without index: %+v", st)
	}
	if prev := prevCopies(t, c); len(prev) != 1 || read(t, prev[0]) != "one\ntwo\n" {
		t.Fatalf("earlier copy: %v", prev)
	}
}

func TestBackupSkipsCredentialsAndSymlinks(t *testing.T) {
	f := newFixture(t, dirSource)
	outside := filepath.Join(t.TempDir(), "secret.jsonl")
	write(t, outside, "outside")
	write(t, filepath.Join(f.src, ".credentials.json"), `{"token":"x"}`)
	write(t, filepath.Join(f.src, "settings.json"), `{}`)
	write(t, filepath.Join(f.src, "projects", "p", ".credentials.json"), `{}`)
	write(t, filepath.Join(f.src, "projects", "p", "s.jsonl"), "ok\n")
	if err := os.Symlink(outside, filepath.Join(f.src, "projects", "p", "link.jsonl")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Dir(outside), filepath.Join(f.src, "projects", "linkdir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Dir(outside), filepath.Join(f.src, "todos")); err != nil {
		t.Fatal(err)
	}
	if st := run(t, f.b); st.Copied != 1 {
		t.Fatalf("pass: %+v", st)
	}
	var got []string
	_ = filepath.WalkDir(filepath.Join(f.dst, FilesDir), func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			rel, _ := filepath.Rel(filepath.Join(f.dst, FilesDir), p)
			got = append(got, filepath.ToSlash(rel))
		}
		return nil
	})
	if len(got) != 1 || got[0] != "projects/p/s.jsonl" {
		t.Fatalf("backed up %v, want only projects/p/s.jsonl", got)
	}
}

func TestBackupModes(t *testing.T) {
	f := newFixture(t, dirSource)
	write(t, filepath.Join(f.src, filepath.FromSlash(session)), "x\n")
	run(t, f.b)
	check := func(p string, want os.FileMode) {
		t.Helper()
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != want {
			t.Fatalf("%s: mode %v, want %v", p, info.Mode().Perm(), want)
		}
	}
	check(f.dst, 0o700)
	check(filepath.Join(f.dst, FilesDir), 0o700)
	check(filepath.Join(f.dst, FilesDir, "projects"), 0o700)
	check(filepath.Join(f.dst, FilesDir, filepath.FromSlash(session)), 0o600)
	check(filepath.Join(f.dst, IndexFile), 0o600)
}

// The tool user can replace the parent of the backup folder at any time. A pass
// goes on in the folder that was opened and touches nothing at the old path.
func TestBackupStaysInTheOpenFolder(t *testing.T) {
	base := t.TempDir()
	src, parent := filepath.Join(base, "claude"), filepath.Join(base, "backup")
	dst := filepath.Join(parent, "claude")
	victim := filepath.Join(base, "victim")
	if err := os.MkdirAll(dst, 0o700); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	b := NewIn(root, dirSource(src), t.Logf)
	s := filepath.Join(src, filepath.FromSlash(session))
	write(t, s, "one\n")
	run(t, b)

	// What a pass would read, change and overwrite at the old path.
	write(t, filepath.Join(victim, "claude", IndexFile), "not the index")
	write(t, filepath.Join(victim, "claude", FilesDir, filepath.FromSlash(session)), "victim")
	for _, d := range []string{"claude", "claude/" + FilesDir} {
		if err := os.Chmod(filepath.Join(victim, filepath.FromSlash(d)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	moved := parent + ".moved"
	if err := os.Rename(parent, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, parent); err != nil {
		t.Fatal(err)
	}
	write(t, s, "one\ntwo\n")
	bump(t, s, time.Second)
	if st := run(t, b); st.Copied != 1 || st.Kept != 0 || st.Failed != 0 {
		t.Fatalf("pass after the move: %+v (the index was not found?)", st)
	}
	if got := read(t, filepath.Join(moved, "claude", FilesDir, filepath.FromSlash(session))); got != "one\ntwo\n" {
		t.Errorf("copy = %q", got)
	}
	if got := read(t, filepath.Join(victim, "claude", IndexFile)); got != "not the index" {
		t.Errorf("index at the old path changed: %q", got)
	}
	if got := read(t, filepath.Join(victim, "claude", FilesDir, filepath.FromSlash(session))); got != "victim" {
		t.Errorf("file at the old path changed: %q", got)
	}
	for _, d := range []string{"claude", "claude/" + FilesDir} {
		if info, err := os.Stat(filepath.Join(victim, filepath.FromSlash(d))); err != nil || info.Mode().Perm() != 0o755 {
			t.Errorf("mode of %s at the old path changed: %v %v", d, info.Mode(), err)
		}
	}
}

// Symlinks inside the folder lead nowhere outside it.
func TestBackupFollowsNoLinkOut(t *testing.T) {
	f := newFixture(t, dirSource)
	s := filepath.Join(f.src, filepath.FromSlash(session))
	write(t, s, "one\n")
	run(t, f.b)
	outside := filepath.Join(t.TempDir(), "outside")
	write(t, filepath.Join(outside, "index"), "{}")
	projects, index := filepath.Join(f.dst, FilesDir, "projects"), filepath.Join(f.dst, IndexFile)
	for link, target := range map[string]string{projects: outside, index: filepath.Join(outside, "index")} {
		if err := os.RemoveAll(link); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}
	write(t, s, "one\ntwo\n")
	bump(t, s, time.Second)
	if st := run(t, f.b); st.Failed != 1 || st.Copied != 0 {
		t.Errorf("pass: %+v, want one failed file", st)
	}
	if left, _ := os.ReadDir(outside); len(left) != 1 || read(t, filepath.Join(outside, "index")) != "{}" {
		t.Errorf("changed outside the folder: %v", left)
	}
}

func TestIncluded(t *testing.T) {
	for p, want := range map[string]bool{
		"projects":                          true,
		"projects/-workspace-auth/s.jsonl":  true,
		"history.jsonl":                     true,
		"todos/a.json":                      true,
		".credentials.json":                 false,
		"projects/x/.credentials.json":      false,
		"projects/x/id.pem":                 false,
		"settings.json":                     false,
		"statsig/x":                         false,
		"projects/../.credentials.json":     false,
		"/projects/x":                       false,
		"projects//x":                       false,
		"projects/x/.adjutant-shared-token": false,
	} {
		if got := Included(p); got != want {
			t.Errorf("Included(%q) = %v, want %v", p, got, want)
		}
	}
}

func TestReadStreamRefusesBadFrames(t *testing.T) {
	frame := func(b []byte) []byte {
		var buf bytes.Buffer
		_ = writeFrame(&buf, b)
		return buf.Bytes()
	}
	drain := func(_ FileInfo, r io.Reader) error { _, err := io.Copy(io.Discard, r); return err }
	cases := map[string][]byte{
		"path outside": append(frame([]byte(`{"path":"../x","size":1}`)), frame(nil)...),
		"credentials":  append(frame([]byte(`{"path":".credentials.json","size":1}`)), frame(nil)...),
		"too long": bytes.Join([][]byte{
			frame([]byte(`{"path":"history.jsonl","size":1}`)), frame([]byte("toolong")), frame(nil), frame(nil),
		}, nil),
		"cut off": frame([]byte(`{"path":"history.jsonl","size":5}`)),
	}
	for name, stream := range cases {
		if err := readStream(bytes.NewReader(stream), drain); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

// The helper source runs this test binary as the source reader.
func TestMain(m *testing.M) {
	if os.Getenv("CLAUDEBACKUP_HELPER") == "1" {
		RunHelper(os.Args)
		os.Exit(3)
	}
	os.Exit(m.Run())
}

func helperSource(root string) Source {
	return HelperSource{Root: root, Start: func(ctx context.Context, args ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, os.Args[0], args...)
		cmd.Env = append(os.Environ(), "CLAUDEBACKUP_HELPER=1")
		return cmd
	}}
}

// TestToolUserCannotTouchBackup is the dropped mode: the backup belongs to
// the runner (here root, then handed to 999 like /var/lib/adjutant) and the
// source to the tool user (1000), read through the helper as 1000. A process
// of the tool user can neither delete nor change the backup. It needs root,
// so it runs in CI under sudo (or skips).
func TestToolUserCannotTouchBackup(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root (run in a container or under sudo)")
	}
	const tool, runner = 1000, 999
	// t.TempDir's parent is 0700, which the tool user cannot pass.
	root, err := os.MkdirTemp("", "claudebackup-root-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	if err := os.Chmod(root, 0o755); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(root, "claude")
	write(t, filepath.Join(src, filepath.FromSlash(session)), "keep me\n")
	_ = filepath.WalkDir(src, func(p string, _ os.DirEntry, _ error) error { return os.Lchown(p, tool, tool) })
	if err := os.Chmod(src, 0o700); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(root, "state")
	if err := os.Mkdir(state, 0o700); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(state, "claude-backup")
	// The test binary may sit in a folder that the tool user cannot pass.
	self, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	helper := filepath.Join(root, "helper.test")
	if err := os.WriteFile(helper, self, 0o755); err != nil {
		t.Fatal(err)
	}
	b := New(dst, HelperSource{Root: src, Start: func(ctx context.Context, args ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, helper, args...)
		cmd.Env = append(os.Environ(), "CLAUDEBACKUP_HELPER=1")
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: tool, Gid: tool, Groups: []uint32{}}}
		return cmd
	}}, t.Logf)
	if st := run(t, b); st.Copied != 1 {
		t.Fatalf("pass: %+v", st)
	}
	_ = filepath.WalkDir(state, func(p string, _ os.DirEntry, _ error) error { return os.Lchown(p, runner, runner) })

	copyPath := filepath.Join(dst, FilesDir, filepath.FromSlash(session))
	attack := exec.Command("/bin/sh", "-c", `rm -rf "$1"; rm -f "$2"; echo gone > "$2"; : > "$2"; mv "$1" "$1.x"`, "sh", dst, copyPath)
	attack.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: tool, Gid: tool, Groups: []uint32{}}}
	out, _ := attack.CombinedOutput()
	if !strings.Contains(string(out), "Permission denied") {
		t.Errorf("attack output does not show a refusal: %s", out)
	}
	if got := read(t, copyPath); got != "keep me\n" {
		t.Fatalf("copy changed by the tool user: %q", got)
	}
}
