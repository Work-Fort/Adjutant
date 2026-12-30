// SPDX-License-Identifier: Apache-2.0

package usagelog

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

	"github.com/Work-Fort/Adjutant/native/internal/llm"
)

func TestMain(m *testing.M) {
	RunHelper(os.Args)
	os.Exit(m.Run())
}

func selfStarter(ctx context.Context, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, os.Args[0], args...)
}

func skipRoot(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("the helper does not run as root")
	}
}

// The helper writes the same files as the runner itself does without a split.
func TestAppendThroughHelper(t *testing.T) {
	skipRoot(t)
	direct, helped := t.TempDir(), t.TempDir()
	for _, state := range []string{direct, helped} {
		l := New(state, "p", "acct", "m", t.Errorf)
		l.base.SessionID = "s"
		l.now = func() time.Time { return time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC) }
		if state == helped {
			l.UseHelper(selfStarter)
		}
		l.Append(llm.ChatResponse{ID: "r1"})
		l.Append(llm.ChatResponse{ID: "r2", PlanLimit: &llm.PlanLimit{ErrorCode: "limit"}, Usage: llm.Usage{Reported: true, PromptTokens: 4}})
	}
	for sub, lines := range map[string]int{Dir: 2, LimitsDir: 1} {
		file := filepath.Join(sub, "2027-01.jsonl")
		want, err := os.ReadFile(filepath.Join(direct, file))
		if err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(filepath.Join(helped, file))
		if err != nil || !bytes.Equal(got, want) || bytes.Count(got, []byte("\n")) != lines {
			t.Errorf("%s = %s, %v; want %s", file, got, err, want)
		}
		for path, mode := range map[string]os.FileMode{sub: 0o700, file: 0o600} {
			if info, err := os.Stat(filepath.Join(helped, path)); err != nil || info.Mode().Perm() != mode {
				t.Errorf("%s: %v, %v", path, info, err)
			}
		}
	}
}

func TestHelperFailureIsLogged(t *testing.T) {
	skipRoot(t)
	state := t.TempDir()
	if err := os.WriteFile(filepath.Join(state, Dir), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	logged := 0
	l := New(state, "p", "", "m", func(string, ...any) { logged++ })
	l.UseHelper(selfStarter)
	l.Append(llm.ChatResponse{})
	l.Append(llm.ChatResponse{ID: strings.Repeat("x", maxLine)}) // refused before a helper starts
	if logged != 2 {
		t.Errorf("logged %d failures, want 2", logged)
	}
}

func TestRunAppendRejects(t *testing.T) {
	const file, line = "2027-01.jsonl", "{}\n"
	for name, c := range map[string]struct {
		euid int
		args []string // after the state directory
		line string
	}{
		"root":              {0, []string{Dir, file}, line},
		"no file":           {1000, []string{Dir}, line},
		"extra argument":    {1000, []string{Dir, file, "x"}, line},
		"unknown folder":    {1000, []string{"claude", file}, line},
		"no folder":         {1000, []string{"", file}, line},
		"folder traversal":  {1000, []string{"../usage", file}, line},
		"folder suffix":     {1000, []string{"usage/", file}, line},
		"file traversal":    {1000, []string{Dir, "../2027-01.jsonl"}, line},
		"file with newline": {1000, []string{Dir, file + "\n"}, line},
		"other file":        {1000, []string{Dir, "settings.json"}, line},
		"bad month":         {1000, []string{Dir, "2027-13.jsonl"}, line},
		"empty":             {1000, []string{Dir, file}, ""},
		"no newline":        {1000, []string{Dir, file}, "{}"},
		"two lines":         {1000, []string{Dir, file}, "{}\n{}\n"},
		"not JSON":          {1000, []string{Dir, file}, "x\n"},
		"too large":         {1000, []string{Dir, file}, `"` + strings.Repeat("x", maxLine) + "\"\n"},
	} {
		state := t.TempDir()
		if code := runAppend(append([]string{state}, c.args...), c.euid, strings.NewReader(c.line), io.Discard); code != 2 {
			t.Errorf("%s: exit %d, want 2", name, code)
		}
		if entries, _ := os.ReadDir(state); len(entries) != 0 {
			t.Errorf("%s: wrote %v", name, entries)
		}
	}
	if code := runAppend([]string{"relative", Dir, file}, 1000, strings.NewReader(line), io.Discard); code != 2 {
		t.Errorf("relative state directory: exit %d", code)
	}
}

// A symlink at the folder or the file, or a FIFO, is refused at once.
func TestRunAppendFollowsNoLink(t *testing.T) {
	const file = "2027-01.jsonl"
	for name, plant := range map[string]func(state, target string) error{
		"folder link": func(state, target string) error {
			return os.Symlink(filepath.Dir(target), filepath.Join(state, Dir))
		},
		"file link": func(state, target string) error {
			if err := os.Mkdir(filepath.Join(state, Dir), 0o700); err != nil {
				return err
			}
			return os.Symlink(target, filepath.Join(state, Dir, file))
		},
		"fifo": func(state, _ string) error {
			if err := os.Mkdir(filepath.Join(state, Dir), 0o700); err != nil {
				return err
			}
			return syscall.Mkfifo(filepath.Join(state, Dir, file), 0o600)
		},
	} {
		state, target := t.TempDir(), filepath.Join(t.TempDir(), file)
		if err := os.WriteFile(target, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := plant(state, target); err != nil {
			t.Fatal(err)
		}
		if code := runAppend([]string{state, Dir, file}, 1000, strings.NewReader("{}\n"), io.Discard); code != 1 {
			t.Errorf("%s: exit %d, want 1", name, code)
		}
		if got, _ := os.ReadFile(target); string(got) != "keep" {
			t.Errorf("%s: target = %q", name, got)
		}
	}
}
