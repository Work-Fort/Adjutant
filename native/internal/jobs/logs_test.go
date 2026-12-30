// SPDX-License-Identifier: Apache-2.0

package jobs

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/toolsock"
)

func waitEnded(t *testing.T, f *fixture, id string) {
	t.Helper()
	waitFor(t, "job end", func() bool { return f.state(id) != Running })
}

func TestLogsBoundedTail(t *testing.T) {
	f := newFixture(t, nil)
	j := f.start("head -c 200000 /dev/zero | tr '\\0' x; echo END")
	waitEnded(t, f, j.ID)
	tail, err := f.Logs(j.ID, 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(tail.Text)) != maxLogTail || !tail.Truncated || tail.Size <= maxLogTail || !strings.HasSuffix(tail.Text, "END\n") {
		t.Fatalf("len %d truncated %v size %d", len(tail.Text), tail.Truncated, tail.Size)
	}
	if tail.Job.Log != "" {
		t.Fatal("tail leaks the log path")
	}
}

func TestLogsRejectsTraversalAndUnknown(t *testing.T) {
	f := newFixture(t, nil)
	for _, id := range []string{"../state", "bg-../../x", "bg-1/../../x", "/etc/passwd", "", "bg-zz", "bg-deadbeef"} {
		if _, err := f.Logs(id, 100); err == nil {
			t.Errorf("%q accepted", id)
		}
	}
}

func TestLogsRefusesSymlink(t *testing.T) {
	f := newFixture(t, nil)
	j := f.start("echo hi")
	waitEnded(t, f, j.ID)
	secret := filepath.Join(t.TempDir(), "secret")
	_ = os.WriteFile(secret, []byte("TOPSECRET"), 0o600)
	path := filepath.Join(filepath.Dir(j.Log), j.ID+".log")
	_ = os.Remove(path)
	if err := os.Symlink(secret, path); err != nil {
		t.Fatal(err)
	}
	tail, err := f.Logs(j.ID, 100)
	if err == nil || strings.Contains(tail.Text, "TOPSECRET") {
		t.Fatalf("symlink followed: %q %v", tail.Text, err)
	}
}

func TestLogsIgnoresPersistedPath(t *testing.T) {
	f := newFixture(t, nil)
	dir := filepath.Join(f.opts.StateDir, "jobs")
	if j := f.start("true"); j.Log != "" {
		dir = filepath.Dir(j.Log)
		waitEnded(t, f, j.ID)
	}
	f.Close()
	secret := filepath.Join(t.TempDir(), "secret.log")
	_ = os.WriteFile(secret, []byte("TOPSECRET"), 0o600)
	_ = os.WriteFile(filepath.Join(dir, "bg-0000abcd.log"), []byte("own output\n"), 0o600)
	if err := writeState(dir, []Job{{ID: "bg-0000abcd", State: Failed, Exit: "exit status 1", Log: secret, Reported: true}}); err != nil {
		t.Fatal(err)
	}
	f.reopen()
	tail, err := f.Logs("bg-0000abcd", 100)
	if err != nil || tail.Text != "own output\n" {
		t.Fatalf("got %q %v", tail.Text, err)
	}
}

func TestToolSocketBgNoPrivatePaths(t *testing.T) {
	f := newFixture(t, nil)
	sock := filepath.Join(f.opts.StateDir, "run", "adjutant-tools.sock")
	env := func(k string) string {
		if k == toolsock.EnvPath {
			return sock
		}
		return ""
	}
	srv, err := toolsock.Serve(toolsock.Options{Path: sock, MakeDir: true, AllowedUIDs: []int{os.Geteuid()}, OwnerUID: -1, OwnerGID: -1, Handlers: map[string]toolsock.Handler{Action: f.Handle}})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	bg := func(args ...string) (int, string) {
		var out, errOut bytes.Buffer
		code := RunCLI(args, env, &out, &errOut)
		return code, out.String() + errOut.String()
	}
	code, out := bg("--", "echo private-check")
	if code != 0 {
		t.Fatalf("start: %d %q", code, out)
	}
	id := strings.Fields(out)[0]
	waitFor(t, "end", func() bool { return f.state(id) != Running })
	all := out
	for _, args := range [][]string{{"list"}, {"logs", id}} {
		c, o := bg(args...)
		if c != 0 {
			t.Fatalf("%v: %d %q", args, c, o)
		}
		all += o
	}
	for _, op := range []string{"start", "get", "list", "logs"} {
		var raw json.RawMessage
		req := cliRequest{Op: op, ID: id, Command: "true", Timeout: time.Minute}
		if err := toolsock.Call(sock, Action, req, &raw); err != nil {
			t.Fatalf("%s: %v", op, err)
		}
		all += string(raw)
	}
	if strings.Contains(all, f.opts.StateDir) || strings.Contains(all, ".log") || strings.Contains(all, `"log"`) {
		t.Fatalf("private runner path leaked: %s", all)
	}
	if !strings.Contains(all, "private-check") {
		t.Fatalf("logs missing output: %s", all)
	}
}

// A persisted, unreported finished job whose log was replaced by a symlink:
// neither the replayed notice nor bg logs may read through it or name a path.
func TestReplayNoticeAndLogsRefuseSymlinkedLog(t *testing.T) {
	f := newFixture(t, nil)
	f.Close()
	dir := filepath.Join(f.opts.StateDir, Dir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(t.TempDir(), "sentinel")
	_ = os.WriteFile(sentinel, []byte("SENTINEL-CONTENTS"), 0o600)
	const id = "bg-0000beef"
	if err := os.Symlink(sentinel, filepath.Join(dir, id+".log")); err != nil {
		t.Fatal(err)
	}
	if err := writeState(dir, []Job{{ID: id, Command: "true", State: Succeeded, Exit: "exit status 0", StartedAt: time.Now(), EndedAt: time.Now(), Log: sentinel}}); err != nil {
		t.Fatal(err)
	}
	f.reopen()
	notices := f.waitNotices(1)
	all := strings.Join(notices, "\n")
	if !strings.Contains(all, "Log tail: adjutant bg logs "+id) {
		t.Fatalf("no replayed notice for %s: %q", id, all)
	}
	tail, err := f.Logs(id, 100)
	if err == nil {
		t.Fatalf("symlinked log read: %q", tail.Text)
	}
	all += tail.Text + err.Error()
	var out, errOut bytes.Buffer
	sock := filepath.Join(f.opts.StateDir, "run", "adjutant-tools.sock")
	srv, serr := toolsock.Serve(toolsock.Options{Path: sock, MakeDir: true, AllowedUIDs: []int{os.Geteuid()}, OwnerUID: -1, OwnerGID: -1, Handlers: map[string]toolsock.Handler{Action: f.Handle}})
	if serr != nil {
		t.Fatal(serr)
	}
	defer srv.Close()
	env := func(k string) string {
		if k == toolsock.EnvPath {
			return sock
		}
		return ""
	}
	if code := RunCLI([]string{"logs", id}, env, &out, &errOut); code == 0 {
		t.Fatalf("bg logs succeeded through a symlink: %q", out.String())
	}
	all += out.String() + errOut.String()
	for _, bad := range []string{"SENTINEL-CONTENTS", sentinel, f.opts.StateDir, dir} {
		if strings.Contains(all, bad) {
			t.Fatalf("leaked %q in %q", bad, all)
		}
	}
}

// A failed bg start over the tool socket returns an error without runner paths.
func TestToolSocketStartErrorPathFree(t *testing.T) {
	var logged []string
	f := newFixture(t, func(o *Options) {
		o.Logf = func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) }
	})
	// A regular file where the jobs directory belongs blocks the log, also for root.
	jobsDir := filepath.Join(f.opts.StateDir, Dir)
	_ = os.RemoveAll(jobsDir)
	if err := os.WriteFile(jobsDir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(t.TempDir(), "tools.sock")
	srv, err := toolsock.Serve(toolsock.Options{Path: sock, AllowedUIDs: []int{os.Geteuid()}, OwnerUID: -1, OwnerGID: -1, Handlers: map[string]toolsock.Handler{Action: f.Handle}})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	var raw json.RawMessage
	err = toolsock.Call(sock, Action, cliRequest{Op: "start", Command: "true"}, &raw)
	if err == nil {
		t.Fatal("start succeeded without a log directory")
	}
	if strings.Contains(err.Error(), f.opts.StateDir) || strings.Contains(err.Error(), "/") {
		t.Fatalf("socket error leaks a runner path: %v", err)
	}
	if !strings.Contains(strings.Join(logged, "\n"), jobsDir) {
		t.Fatalf("runner log lacks the cause: %q", logged)
	}
}
