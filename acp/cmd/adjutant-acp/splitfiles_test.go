// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/acp/internal/auth"
	"github.com/Work-Fort/Adjutant/acp/internal/config"
	"github.com/Work-Fort/Adjutant/acp/internal/privdrop"
	"github.com/Work-Fort/Adjutant/acp/internal/toolfs"
)

// useFileHelper runs toolfs operations in a helper process, as after the drop
// (but of the same user), and counts them.
func useFileHelper(t *testing.T) *int {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("the helper refuses to run as root")
	}
	n := new(int)
	toolfs.Use(func(ctx context.Context, args ...string) *exec.Cmd {
		*n++
		return exec.CommandContext(ctx, os.Args[0], args...)
	})
	t.Cleanup(func() { toolfs.Use(nil) })
	return n
}

func TestProviderFoldersThroughHelper(t *testing.T) {
	calls := useFileHelper(t)
	dir := t.TempDir()
	overlay := map[string]any{"model": "opus", "env": map[string]any{"X": "1"}}
	if err := ensureClaudeSettings(filepath.Join(dir, "claude"), "/bin/runner", 1000, 2000, overlay, 0); err != nil {
		t.Fatal(err)
	}
	if err := ensureCopilotHooks(filepath.Join(dir, "copilot"), "/bin/runner"); err != nil {
		t.Fatal(err)
	}
	if err := ensureAgyHooks(filepath.Join(dir, "gemini"), "/bin/runner"); err != nil {
		t.Fatal(err)
	}
	if err := ensureGrokHooks(filepath.Join(dir, "grok"), "/bin/runner"); err != nil {
		t.Fatal(err)
	}
	if *calls != 4 {
		t.Fatalf("%d helper calls, want 4", *calls)
	}
	for path, want := range map[string]string{
		"claude/settings.json":             `"model": "opus"`,
		"copilot/hooks/" + copilotHookFile: "/bin/runner --guard-bash",
		"gemini/config/hooks.json":         "/bin/runner --guard-bash",
		"grok/hooks/" + grokHookFile:       "/bin/runner --guard-bash",
	} {
		data, err := os.ReadFile(filepath.Join(dir, path))
		if err != nil || !strings.Contains(string(data), want) {
			t.Errorf("%s: %v\n%s", path, err, data)
		}
		if info, err := os.Stat(filepath.Join(dir, path)); err != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("%s: mode %v, %v", path, info, err)
		}
	}
	// A tool cannot make the runner work on another file through a symlink. The
	// Copilot hook is that CLI's only guard, so its session must not start.
	hook := filepath.Join(dir, "copilot", "hooks", copilotHookFile)
	other := filepath.Join(dir, "other.json")
	if err := errors.Join(os.Rename(hook, other), os.Symlink(other, hook)); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(other)
	if _, err := prepareCopilot(config.Config{CopilotConfigDir: filepath.Join(dir, "copilot")}); err == nil {
		t.Error("a symlink in place of the hook file was accepted")
	}
	if after, _ := os.ReadFile(other); !bytes.Equal(before, after) {
		t.Error("the target of the symlink changed")
	}
}

func TestSharedSignInThroughHelper(t *testing.T) {
	calls := useFileHelper(t)
	dir := t.TempDir()
	share, dst := filepath.Join(dir, "share"), filepath.Join(dir, "gemini", "antigravity-cli", "token")
	marker := filepath.Join(filepath.Dir(dst), agyMarker)
	write := func(path, s string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	tracker := auth.NewSyncTracker()
	if _, err := tracker.SyncMarked(share, dst, 0o600, marker); !errors.Is(err, auth.ErrNoCredentials) || !signInMissing(err) {
		t.Fatalf("missing source: %v", err)
	}
	write(share, "one")
	sync := func(want bool, content string) {
		t.Helper()
		wrote, err := tracker.SyncMarked(share, dst, 0o600, marker)
		got, _ := os.ReadFile(dst)
		if err != nil || wrote != want || string(got) != content {
			t.Fatalf("wrote %v, %v, content %q; want %v, %q", wrote, err, got, want, content)
		}
	}
	sync(true, "one")
	write(dst, "refreshed by the CLI")
	sync(false, "refreshed by the CLI") // kept until the shared file changes
	write(share, "two")
	sync(true, "two")
	if *calls != 4 {
		t.Errorf("%d helper calls, want 4", *calls)
	}
	if !auth.Ready(dst) || auth.Ready(filepath.Join(dir, "none")) {
		t.Error("Ready")
	}
	if ok, err := dropCopyOp.Do(copyRequest{Dst: dst, Marker: agyMarker, EnvShared: share}); err != nil || !ok {
		t.Fatalf("drop: %v %v", ok, err)
	}
	if _, err := os.Lstat(dst); !errors.Is(err, os.ErrNotExist) {
		t.Error("the copy is still there")
	}
	if _, err := os.Lstat(share); err != nil {
		t.Error("the shared file is gone")
	}
}

func TestSettingsAccountCheckFailsClosedAfterDrop(t *testing.T) {
	useFileHelper(t)
	dir := t.TempDir()
	cfg := config.Config{ClaudeConfigDir: dir}
	if err := checkClaudeSettingsAccount(cfg); err != nil {
		t.Fatalf("no settings: %v", err)
	}
	// Too long to check, so it may hide an apiKeyHelper.
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), make([]byte, toolfs.MaxFile+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := checkClaudeSettingsAccount(cfg); err == nil {
		t.Fatal("unchecked settings accepted")
	}
}

func TestKeepProviderDirs(t *testing.T) {
	for _, c := range []struct{ old, own, want, claude string }{
		{"/state", "", "/state", "/state/claude"},
		{"/data/st/", "", "/data/st", "/data/st/claude"},
		// Only runner state is mounted there: the CLIs could not enter it.
		{privdrop.Home + "/state", "", "/state", "/state/claude"},
		{"/state", "/mine", "/state", "/mine"},
	} {
		t.Setenv("ADJUTANT_CLAUDE_CONFIG_DIR", c.own)
		t.Setenv("ADJUTANT_GEMINI_DIR", "")
		t.Setenv("ADJUTANT_COPILOT_CONFIG_DIR", "")
		t.Setenv("ADJUTANT_GROK_CONFIG_DIR", "")
		if got := keepProviderDirs(c.old); got != c.want {
			t.Errorf("%s: %s, want %s", c.old, got, c.want)
		}
		if got := os.Getenv("ADJUTANT_CLAUDE_CONFIG_DIR"); got != c.claude {
			t.Errorf("%s: claude in %s, want %s", c.old, got, c.claude)
		}
		// Runner state moves; the folders of the CLIs do not.
		t.Setenv("ADJUTANT_STATE_DIR", privdrop.Home+"/state")
		cfg, err := config.Load()
		if err != nil {
			t.Fatal(err)
		}
		if cfg.GeminiDir != c.want+"/gemini" || cfg.CopilotConfigDir != c.want+"/copilot" || cfg.GrokConfigDir != c.want+"/grok" || cfg.ClaudeConfigDir != c.claude {
			t.Errorf("%s: %s %s %s %s", c.old, cfg.GeminiDir, cfg.CopilotConfigDir, cfg.GrokConfigDir, cfg.ClaudeConfigDir)
		}
	}
}

func TestKeeperRequested(t *testing.T) {
	for _, c := range []struct {
		env  string
		args []string
		want bool
	}{
		{"", nil, false},
		{"true", nil, true},
		{"on", nil, true},
		{"false", nil, false},
		{"", []string{"--auth-keeper"}, true},
		{"", []string{"-auth-keeper=1"}, true},
		{"", []string{"--auth-keeper=false"}, false},
		{"", []string{"--work-item", "wi_1"}, false},
		{"", []string{"--", "--auth-keeper"}, false},
		{"", []string{"--auth-keeper", "--no-such-flag"}, false},
		{"true", []string{"--check"}, false},
		{"true", []string{"check"}, false},
		{"true", []string{"--guard-bash"}, false},
		{"", []string{"--work-item", "--auth-keeper"}, false}, // the item's value
	} {
		if got := keeperRequested(c.args, func(string) string { return c.env }); got != c.want {
			t.Errorf("env %q args %q: %v", c.env, c.args, got)
		}
	}
}

func TestStartModeMismatchIsRefused(t *testing.T) {
	t.Cleanup(func() { isolation, startedAsToolUser = privdrop.Result{}, false })
	for _, c := range []struct{ keeper, dropped, asTool, ok bool }{
		{false, false, false, true}, {true, false, false, true}, // not root
		{false, true, false, true}, {true, false, true, true},
		{true, true, false, false}, {false, false, true, false},
	} {
		isolation, startedAsToolUser = privdrop.Result{Dropped: c.dropped}, c.asTool
		if err := checkStartMode(c.keeper); (err == nil) != c.ok {
			t.Errorf("%+v: %v", c, err)
		}
	}
}

// A drop that fails stops the keeper (its caller exits) and the runner.
func TestFailedDropStopsEveryMode(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("the drop works as root")
	}
	t.Cleanup(func() { geteuid, isolation = os.Geteuid, privdrop.Result{} })
	geteuid = func() int { return 0 }
	if err := becomeToolUser(); err == nil || startedAsToolUser {
		t.Error("keeper: a drop without privileges passed")
	}
	isolation = privdrop.Result{Dropped: true, Err: errors.New("test")}
	// With a work item, too: nothing is started to report the failure to Flow.
	started := filepath.Join(t.TempDir(), "started")
	flow := filepath.Join(t.TempDir(), "flow")
	if err := os.WriteFile(flow, []byte("#!/bin/sh\ntouch '"+started+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ADJUTANT_FLOW_BIN", flow)
	t.Setenv("PATH", filepath.Dir(flow)+":"+os.Getenv("PATH"))
	for _, item := range []string{"", "wi_1"} {
		t.Setenv("FLOW_WORK_ITEM_ID", item)
		if code := run(); code != 1 {
			t.Errorf("runner: exit %d after a failed drop", code)
		}
	}
	if _, err := os.Stat(started); err == nil {
		t.Error("a program was started after a failed drop")
	}
}

// Without its folder the backup is off in a split-UID run; it never falls back to
// a path or to reading the tool user's files itself.
func TestBackupOffWithoutItsFolder(t *testing.T) {
	t.Cleanup(func() { isolation = privdrop.Result{} })
	isolation = privdrop.Result{Dropped: true}
	state := t.TempDir()
	if newClaudeBackup(config.Config{StateDir: state, ClaudeConfigDir: t.TempDir()}, t.Logf) != nil {
		t.Error("a backup without the runner's folder")
	}
	if left, _ := os.ReadDir(state); len(left) != 0 {
		t.Errorf("wrote %v", left)
	}
}

func TestBackupFolderSetup(t *testing.T) {
	uid, gid := os.Geteuid(), os.Getegid()
	state := t.TempDir()
	dir := filepath.Join(state, claudeBackupDir)
	for range 2 { // new, then its own from an earlier start
		root, err := makeRunnerDir(state, claudeBackupDir, uid, gid)
		if err != nil {
			t.Fatal(err)
		}
		opened, err := root.Stat(".")
		if err != nil {
			t.Fatal(err)
		}
		if info, err := os.Lstat(dir); err != nil || !os.SameFile(info, opened) || info.Mode().Perm() != 0o700 {
			t.Fatalf("opened another folder or not a private one: %v %v", info, err)
		}
		if err := root.Close(); err != nil {
			t.Fatal(err)
		}
	}
	// Symlinks at any level are not followed.
	target := t.TempDir()
	if err := os.Chmod(target, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, link := range []string{dir, filepath.Dir(dir)} {
		if err := errors.Join(os.RemoveAll(link), os.Symlink(target, link)); err != nil {
			t.Fatal(err)
		}
		if _, err := makeRunnerDir(state, claudeBackupDir, uid, gid); err == nil {
			t.Errorf("followed %s", link)
		}
	}
	linked := filepath.Join(t.TempDir(), "state")
	if err := os.Symlink(target, linked); err != nil {
		t.Fatal(err)
	}
	if _, err := makeRunnerDir(linked, claudeBackupDir, uid, gid); err == nil {
		t.Error("followed a symlinked state folder")
	}
	if info, _ := os.Stat(target); info.Mode().Perm() != 0o755 {
		t.Error("the target of a symlink changed")
	}
	if left, _ := os.ReadDir(target); len(left) != 0 {
		t.Errorf("wrote into the target: %v", left)
	}
	// Another user's folder is set aside, not taken over (uid+1 is the runner).
	if uid == 0 {
		return
	}
	state = t.TempDir()
	kept := filepath.Join(state, ".adjutant-backup", "claude", "kept")
	if err := os.MkdirAll(kept, 0o700); err != nil {
		t.Fatal(err)
	}
	_, _ = makeRunnerDir(state, claudeBackupDir, uid+1, gid) // cannot chown here
	if old, _ := filepath.Glob(filepath.Join(state, ".adjutant-backup.old-*", "claude", "kept")); len(old) != 1 {
		t.Errorf("the earlier backup is not kept: %v", old)
	}
}
