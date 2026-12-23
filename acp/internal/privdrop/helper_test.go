// SPDX-License-Identifier: Apache-2.0

package privdrop

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestMain(m *testing.M) {
	RunHelper(os.Args)
	os.Exit(m.Run())
}

func selfStarter(ctx context.Context, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, os.Args[0], args...)
}

func TestToolReader(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "cron.json"), []byte(`{"a":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "big"), []byte(strings.Repeat("x", 100)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "cron.json"), filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	read := ToolReader(context.Background(), selfStarter, dir)
	if b, err := read("cron.json", 64); err != nil || string(b) != `{"a":1}` {
		t.Fatalf("read %q %v", b, err)
	}
	for _, name := range []string{"link", "sub", "missing", "../etc/passwd"} {
		if _, err := read(name, 64); err == nil {
			t.Errorf("%s read", name)
		}
	}
	if _, err := read("big", 10); err == nil {
		t.Error("oversized file read")
	}
}

func TestMigrateThroughToolReader(t *testing.T) {
	old, dst := t.TempDir(), t.TempDir()
	os.WriteFile(filepath.Join(old, "cron.json"), []byte(`{"schedules":[]}`), 0o600)
	os.WriteFile(filepath.Join(old, "handoff-resume.json"), []byte(`{}`), 0o600)
	os.Symlink("/etc/shadow", filepath.Join(old, "retry-messages.json"))
	kept, err := Migrate(ToolReader(context.Background(), selfStarter, old), dst)
	if err != nil || len(kept) != 1 || kept[0] != "cron.json" {
		t.Fatalf("kept %v %v", kept, err)
	}
	entries, _ := os.ReadDir(dst)
	if len(entries) != 1 {
		t.Fatalf("dst has %d entries", len(entries))
	}
}

// TestReaperHelperLive runs the real reaper. It sends SIGKILL to every process
// of this UID (the test included), so it only runs on request; the kill loop
// and its pass cap are covered by TestReapPassCap.
func TestReaperHelperLive(t *testing.T) {
	if os.Getenv("ADJUTANT_REAPER_LIVE") != "1" {
		t.Skip("kills every process of this UID; set ADJUTANT_REAPER_LIVE=1 in a throwaway container")
	}
	clean, left := Reaper(context.Background(), selfStarter)
	t.Logf("clean %v left %d", clean, left)
}
