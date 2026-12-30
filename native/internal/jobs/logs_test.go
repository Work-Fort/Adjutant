// SPDX-License-Identifier: Apache-2.0

package jobs

import (
	"bytes"
	"encoding/json"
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
