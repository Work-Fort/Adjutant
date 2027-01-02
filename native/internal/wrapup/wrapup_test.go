// SPDX-License-Identifier: Apache-2.0

package wrapup

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestWarning(t *testing.T) {
	if got := Warning(9 * time.Minute); got != "About 9 minutes left before this worker is stopped. Commit and push your work to the item's branch now. Hand in only if the work is done." {
		t.Errorf("%q", got)
	}
	if got := Warning(time.Second); !strings.HasPrefix(got, "About 1 minute left ") {
		t.Errorf("%q", got)
	}
}

func TestWarnerOnce(t *testing.T) {
	w := NewWarner(time.Now(), 100*time.Millisecond)
	if got := w.Take(); got != "" || w.Sent() {
		t.Fatalf("warned too early: %q", got)
	}
	if got := w.Add("go on"); got != "go on" {
		t.Fatalf("%q", got)
	}
	time.Sleep(time.Until(w.At()))
	if got := w.Add("go on"); !strings.HasPrefix(got, "go on\n\nAbout 1 minute left") {
		t.Fatalf("%q", got)
	}
	if !w.Sent() || w.Take() != "" {
		t.Fatal("warned twice")
	}
	if (*Warner)(nil).Take() != "" {
		t.Fatal("nil Warner warned")
	}
}

func gitT(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// clone returns a work tree whose branch feat/x tracks origin, a bare
// repository, and the bare one.
func clone(t *testing.T) (work, bare string) {
	t.Helper()
	root := t.TempDir()
	bare = filepath.Join(root, "remote.git")
	gitT(t, root, "init", "-q", "--bare", "-b", "master", bare)
	work = filepath.Join(root, "work")
	gitT(t, root, "clone", "-q", bare, work)
	gitT(t, work, "config", "user.name", "Test")
	gitT(t, work, "config", "user.email", "test@example.com")
	write(t, work, ".gitignore", "*.log\n")
	write(t, work, "a.txt", "one\n")
	gitT(t, work, "add", "-A")
	gitT(t, work, "commit", "-q", "-m", "init")
	gitT(t, work, "push", "-q", "origin", "HEAD:master")
	gitT(t, work, "checkout", "-q", "-b", "feat/x")
	gitT(t, work, "push", "-q", "-u", "origin", "feat/x")
	return work, bare
}

func write(t *testing.T, dir, name, text string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func noSecret(string) bool { return false }

func save(work string, secret func(string) bool) Result {
	return Save(context.Background(), Options{
		Dir: work, ItemID: "wi_1", Branch: "feat/x", Secret: secret,
		Env: append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1"),
	})
}

func TestSavePushesWip(t *testing.T) {
	work, bare := clone(t)
	write(t, work, "a.txt", "two\n")
	write(t, work, "new.txt", "new\n")
	write(t, work, "debug.log", "ignored\n")
	res := save(work, noSecret)
	if !res.Pushed || res.Branch != "wip/wi_1" || res.Reason != "" {
		t.Fatalf("%+v", res)
	}
	if want := "wip pushed: branch wip/wi_1, commit " + res.Commit; res.RecordLine() != want {
		t.Errorf("%q", res.RecordLine())
	}
	if got := gitT(t, bare, "log", "-1", "--format=%s", "wip/wi_1"); got != "wip(wi_1): auto-save before worker timeout" {
		t.Errorf("commit message %q", got)
	}
	if got := gitT(t, bare, "rev-parse", "wip/wi_1"); !strings.HasPrefix(got, res.Commit) {
		t.Errorf("pushed %s, reported %s", got, res.Commit)
	}
	files := gitT(t, bare, "ls-tree", "--name-only", "wip/wi_1")
	if !strings.Contains(files, "new.txt") || strings.Contains(files, "debug.log") {
		t.Errorf("files: %s", files)
	}
	// The item's branch and master are left alone.
	if gitT(t, bare, "rev-parse", "feat/x") != gitT(t, bare, "rev-parse", "master") {
		t.Error("the item's branch was changed")
	}
}

func TestSavePushesUnpushedCommits(t *testing.T) {
	work, bare := clone(t)
	write(t, work, "a.txt", "three\n")
	gitT(t, work, "commit", "-q", "-am", "work")
	res := save(work, noSecret)
	if !res.Pushed {
		t.Fatalf("%+v", res)
	}
	if got := gitT(t, bare, "log", "-1", "--format=%s", "wip/wi_1"); got != "work" {
		t.Errorf("pushed %q", got)
	}
}

func TestSaveCleanTree(t *testing.T) {
	work, bare := clone(t)
	write(t, work, "debug.log", "ignored\n")
	res := save(work, noSecret)
	if !res.Clean || res.Pushed || res.RecordLine() != NothingToSave {
		t.Fatalf("%+v", res)
	}
	if out := gitT(t, bare, "branch", "--list", "wip/*"); out != "" {
		t.Errorf("pushed: %s", out)
	}
}

// Commits in a repository without a remote are nowhere else.
func TestSaveWithoutRemoteIsNotClean(t *testing.T) {
	work, _ := clone(t)
	gitT(t, work, "remote", "remove", "origin")
	if res := save(work, noSecret); res.Clean || res.Pushed || res.Reason != "no remote to push to" {
		t.Fatalf("%+v", res)
	}
}

func TestSaveSecretIsNotPushed(t *testing.T) {
	work, bare := clone(t)
	write(t, work, "config.env", "API_KEY=abcdef123456\n")
	var checked string
	res := save(work, func(s string) bool { checked = s; return strings.Contains(s, "API_KEY=") })
	if res.Pushed || res.Clean || !strings.Contains(res.RecordLine(), "wip not pushed: ") || !strings.Contains(res.Reason, "secret") {
		t.Fatalf("%+v", res)
	}
	if !strings.Contains(checked, "+API_KEY=abcdef123456") {
		t.Errorf("checked %q", checked)
	}
	if out := gitT(t, bare, "branch", "--list", "wip/*"); out != "" {
		t.Errorf("pushed: %s", out)
	}
}

func TestSaveNeverForces(t *testing.T) {
	work, bare := clone(t)
	write(t, work, "a.txt", "x\n")
	if res := save(work, noSecret); !res.Pushed {
		t.Fatalf("%+v", res)
	}
	// Another history on the same wip branch is not overwritten.
	gitT(t, work, "reset", "-q", "--hard", "origin/feat/x")
	before := gitT(t, bare, "rev-parse", "wip/wi_1")
	write(t, work, "a.txt", "y\n")
	res := save(work, noSecret)
	if res.Pushed || !strings.Contains(res.Reason, "git push to origin wip/wi_1 failed") {
		t.Fatalf("%+v", res)
	}
	if gitT(t, bare, "rev-parse", "wip/wi_1") != before {
		t.Error("the wip branch was overwritten")
	}
}

func TestSaveWithoutRepository(t *testing.T) {
	res := save(t.TempDir(), noSecret)
	if res.Pushed || res.Clean || res.Reason != "the workspace is not a git repository" {
		t.Fatalf("%+v", res)
	}
}

func TestSaveIsBounded(t *testing.T) {
	work, _ := clone(t)
	write(t, work, "a.txt", "x\n")
	// A push that never ends.
	if err := os.WriteFile(filepath.Join(work, ".git", "hooks", "pre-push"), []byte("#!/bin/sh\nsleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	res := Save(context.Background(), Options{
		Dir: work, ItemID: "wi_1", Branch: "feat/x", Secret: noSecret, Timeout: time.Second,
		Env: append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1"),
	})
	if res.Pushed || res.Reason != "git took longer than 1s" {
		t.Fatalf("%+v", res)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("took %s", d)
	}
	// The partial result: the commit was made, only the push was cut off.
	head := gitT(t, work, "rev-parse", "HEAD")
	if res.Commit == "" || !strings.HasPrefix(head, res.Commit) {
		t.Fatalf("commit %q, HEAD %s", res.Commit, head)
	}
	if want := "wip not pushed: git took longer than 1s (committed in the workspace as " + res.Commit + ")"; res.RecordLine() != want {
		t.Errorf("%q", res.RecordLine())
	}
}

func TestSaveAfterStopSignal(t *testing.T) {
	work, bare := clone(t)
	write(t, work, "a.txt", "two\n")
	res := Save(context.Background(), Options{
		Stop: true, Dir: work, ItemID: "wi_1", Branch: "feat/x", Secret: noSecret,
		Env: append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1"),
	})
	if !res.Pushed {
		t.Fatalf("%+v", res)
	}
	if got := gitT(t, bare, "log", "-1", "--format=%s", "wip/wi_1"); got != "wip(wi_1): auto-save after worker stop signal" {
		t.Errorf("commit message %q", got)
	}
}

func TestSaveCommitsAsWorkerWithoutAuthor(t *testing.T) {
	work, bare := clone(t)
	gitT(t, work, "config", "--unset", "user.name")
	gitT(t, work, "config", "--unset", "user.email")
	write(t, work, "a.txt", "two\n")
	env := slices.DeleteFunc(os.Environ(), func(kv string) bool {
		return strings.HasPrefix(kv, "GIT_AUTHOR_") || strings.HasPrefix(kv, "GIT_COMMITTER_") || strings.HasPrefix(kv, "EMAIL=")
	})
	res := Save(context.Background(), Options{
		Dir: work, ItemID: "wi_1", Branch: "feat/x", Secret: noSecret,
		Env:  append(env, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1"),
		Name: "combine-dev", Email: "combine-dev@users.noreply.invalid",
	})
	if !res.Pushed {
		t.Fatalf("%+v", res)
	}
	want := "combine-dev <combine-dev@users.noreply.invalid> combine-dev <combine-dev@users.noreply.invalid>"
	if got := gitT(t, bare, "log", "-1", "--format=%an <%ae> %cn <%ce>", "wip/wi_1"); got != want {
		t.Errorf("author %q, want %q", got, want)
	}
}

func TestNoreplyEmail(t *testing.T) {
	for name, want := range map[string]string{
		"pylon-dev": "pylon-dev@users.noreply.invalid",
		"Pylon Dev": "pylon-dev@users.noreply.invalid",
		"-a..b-":    "a.b@users.noreply.invalid",
		" @<> ":     "adjutant-worker@users.noreply.invalid",
	} {
		if got := noreplyEmail(name); got != want {
			t.Errorf("noreplyEmail(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestPending(t *testing.T) {
	work, _ := clone(t)
	env := append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	pending := func() bool { return Pending(context.Background(), work, "feat/x", env) }
	if pending() {
		t.Fatal("pending in a clean clone")
	}
	write(t, work, "debug.log", "ignored\n")
	if pending() {
		t.Fatal("pending with an ignored file")
	}
	write(t, work, "a.txt", "two\n")
	if !pending() {
		t.Fatal("not pending with a changed file")
	}
	gitT(t, work, "commit", "-q", "-am", "work")
	if !pending() {
		t.Fatal("not pending with an unpushed commit")
	}
	if Pending(context.Background(), t.TempDir(), "", env) {
		t.Fatal("pending without a repository")
	}
}

func TestFinishBy(t *testing.T) {
	at := time.Date(2026, 12, 23, 5, 30, 0, 0, time.FixedZone("x", -5*3600))
	if got := FinishBy(at); got != "Finish by 2026-12-23T10:30:00Z." {
		t.Fatalf("%q", got)
	}
	if got := DeadlineNote(at); !strings.HasPrefix(got, "## Deadline\n\nFinish by 2026-12-23T10:30:00Z. This worker is stopped at that time") {
		t.Fatalf("%q", got)
	}
}

func TestLimit(t *testing.T) {
	start := time.Date(2026, 12, 23, 4, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name     string
		limit    time.Duration
		deadline time.Time
		want     time.Duration
	}{
		{"no deadline", 45 * time.Minute, time.Time{}, 45 * time.Minute},
		{"later deadline", 45 * time.Minute, start.Add(2 * time.Hour), 45 * time.Minute},
		{"earlier deadline", 45 * time.Minute, start.Add(20 * time.Minute), 20 * time.Minute},
		{"near deadline", 45 * time.Minute, start.Add(time.Minute), MinItemLimit},
		{"past deadline", 45 * time.Minute, start.Add(-time.Hour), MinItemLimit},
		{"short env limit", 2 * time.Minute, start.Add(time.Minute), 2 * time.Minute},
		{"unlimited", 0, time.Time{}, 0},
		{"unlimited with a deadline", 0, start.Add(3 * time.Hour), 3 * time.Hour},
		{"unlimited with a near deadline", 0, start.Add(time.Minute), MinItemLimit},
	} {
		if got := Limit(tc.limit, start, tc.deadline); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestLimitText(t *testing.T) {
	for limit, want := range map[time.Duration]string{0: "unlimited", 2 * time.Hour: "2h0m0s"} {
		if got := LimitText(limit); got != want {
			t.Errorf("LimitText(%d) = %q, want %q", limit, got, want)
		}
	}
}

// Without a time limit there is no deadline and never a warning.
func TestWarnerUnlimited(t *testing.T) {
	start := time.Date(2026, 12, 23, 4, 0, 0, 0, time.UTC)
	w := NewWarner(start, 0)
	w.Now = func() time.Time { return start.Add(1000 * time.Hour) }
	if !w.Deadline().IsZero() || !w.At().IsZero() || !w.Sent() || w.Due() {
		t.Fatalf("deadline %v, at %v, sent %t, due %t", w.Deadline(), w.At(), w.Sent(), w.Due())
	}
	if got := w.Add("go on"); got != "go on" || w.Take() != "" {
		t.Fatalf("warned: %q", got)
	}
}

func TestWarnerFinishBy(t *testing.T) {
	start := time.Date(2026, 12, 23, 4, 0, 0, 0, time.UTC)
	w := NewWarner(start, 10*time.Minute)
	w.Now = func() time.Time { return start.Add(8 * time.Minute) }
	if got, want := w.Take(), Warning(2*time.Minute)+" Finish by 2026-12-23T04:10:00Z."; got != want {
		t.Fatalf("%q, want %q", got, want)
	}
	if got := w.Deadline(); !got.Equal(start.Add(10 * time.Minute)) {
		t.Fatalf("deadline %v", got)
	}
}
