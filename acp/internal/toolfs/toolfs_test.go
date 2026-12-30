// SPDX-License-Identifier: Apache-2.0

package toolfs

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

var errTest = errors.New("test sentinel")

var (
	_        = RegisterError("test", errTest)
	pidOp    = NewOp("test.pid", func(string) (int, error) { return os.Getpid(), nil })
	failOp   = NewOp("test.fail", func(string) (int, error) { return 7, errors.Join(errTest, fs.ErrNotExist) })
	ownOp    = NewOp("test.own", func(p string) ([]byte, error) { return ReadOwn(p) })
	bigOp    = NewOp("test.big", func(string) ([]byte, error) { return make([]byte, maxMessage), nil })
	argsOp   = NewOp("test.args", func(string) (string, error) { return strings.Join(os.Args, " "), nil })
	numberOp = NewOp("test.number", func(m map[string]any) (map[string]any, error) { return m, nil })
)

func TestMain(m *testing.M) {
	RunHelper(os.Args)
	os.Exit(m.Run())
}

// split runs operations in a helper process of the same user.
func split(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("the helper refuses to run as root")
	}
	Use(func(ctx context.Context, args ...string) *exec.Cmd {
		return exec.CommandContext(ctx, os.Args[0], args...)
	})
	t.Cleanup(func() { Use(nil) })
}

func TestDispatch(t *testing.T) {
	if pid, err := pidOp.Do(""); err != nil || pid != os.Getpid() {
		t.Fatalf("without the split: pid %d, %v", pid, err)
	}
	split(t)
	if pid, err := pidOp.Do(""); err != nil || pid == os.Getpid() || pid == 0 {
		t.Fatalf("with the split: pid %d, %v", pid, err)
	}
	// The request is never in the arguments, which everyone can read.
	if args, err := argsOp.Do("s3cret"); err != nil || strings.Contains(args, "s3cret") {
		t.Fatalf("arguments %q, %v", args, err)
	}
	if m, err := numberOp.Do(map[string]any{"n": 1234567890123456789}); err != nil {
		t.Fatalf("%v %v", m, err)
	}
}

func TestErrorsSurviveTheHelper(t *testing.T) {
	split(t)
	n, err := failOp.Do("")
	if n != 7 || !errors.Is(err, errTest) || !errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) {
		t.Fatalf("%d, %v", n, err)
	}
	if _, err := ReadFile(filepath.Join(t.TempDir(), "missing")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing file: %v", err)
	}
}

func TestAnswerIsBoundedAndUntrusted(t *testing.T) {
	split(t)
	if _, err := bigOp.Do(""); err == nil || !strings.Contains(err.Error(), "unusable answer") {
		t.Fatalf("too long answer: %v", err)
	}
	for _, script := range []string{"echo nonsense", "exit 3", `echo '{"result":"text"}'`} {
		Use(func(ctx context.Context, _ ...string) *exec.Cmd { return exec.CommandContext(ctx, "sh", "-c", script) })
		if _, err := pidOp.Do(""); err == nil {
			t.Errorf("%s: accepted", script)
		}
	}
}

func TestReadsOnlyRegularFiles(t *testing.T) {
	split(t)
	dir := t.TempDir()
	file, link, fifo, big := filepath.Join(dir, "f"), filepath.Join(dir, "l"), filepath.Join(dir, "p"), filepath.Join(dir, "b")
	if err := errors.Join(os.WriteFile(file, []byte("0123456789"), 0o600), os.Symlink(file, link),
		syscall.Mkfifo(fifo, 0o600), os.WriteFile(big, make([]byte, MaxFile+1), 0o600)); err != nil {
		t.Fatal(err)
	}
	if got, err := ownOp.Do(file); err != nil || string(got) != "0123456789" {
		t.Fatalf("own file: %q, %v", got, err)
	}
	if _, err := ownOp.Do(link); err == nil {
		t.Error("a symlink in place of an own file was followed")
	}
	if got, err := ReadFile(link); err != nil || string(got) != "0123456789" {
		t.Errorf("shared file through a symlink: %q, %v", got, err)
	}
	start := time.Now()
	for _, p := range []string{fifo, dir, big} {
		if _, err := ReadFile(p); err == nil {
			t.Errorf("%s was read", p)
		}
	}
	if time.Since(start) > 10*time.Second {
		t.Error("a FIFO blocked the read")
	}
	if tail, err := ReadTail(file, 4); err != nil || !bytes.Equal(tail.Data, []byte("6789")) || !tail.Cut {
		t.Errorf("tail %+v, %v", tail, err)
	}
	if st, err := Stat(file); err != nil || !st.Regular || st.Size != 10 {
		t.Errorf("stat %+v, %v", st, err)
	}
	sub := filepath.Join(dir, "x", "y")
	if err := MkdirAll(sub); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(sub); err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("mkdir: %v %v", info, err)
	}
}
