// SPDX-License-Identifier: Apache-2.0

package usagelog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// AppendArg is argv[1] of the runner binary when it appends one line to a log
// as the tool user: `<exe> __adjutant-usage-append <state-dir> <subdir> <file>`,
// with the line on stdin.
const AppendArg = "__adjutant-usage-append"

const (
	// maxLine bounds one line with its newline.
	maxLine = 64 << 10
	// maxHelperError bounds what is read of the helper's error message.
	maxHelperError = 512
	// helperTimeout bounds one append: it runs between two model requests.
	helperTimeout = 10 * time.Second
)

// fileName is the only form of a log file's name.
var fileName = regexp.MustCompile(`^[0-9]{4}-(0[1-9]|1[0-2])\.jsonl$`)

// Starter builds a command that runs the runner binary as the tool user with
// args (spawn.Tool).
type Starter func(ctx context.Context, args ...string) *exec.Cmd

// UseHelper makes later lines go through a helper started by start. After the
// privilege drop the state directory belongs to the tool user, so the runner
// can neither write there nor may it open a path that a tool could replace.
func (l *Log) UseHelper(start Starter) { l.start = start }

// writeThroughHelper has the helper append line to stateDir/sub/name.
func writeThroughHelper(start Starter, stateDir, sub, name string, line []byte) error {
	if len(line) > maxLine {
		return fmt.Errorf("line larger than %d bytes", maxLine)
	}
	// Not the turn's context: the usage of a cancelled turn counts, too.
	ctx, cancel := context.WithTimeout(context.Background(), helperTimeout)
	defer cancel()
	cmd := start(ctx, AppendArg, stateDir, sub, name)
	stderr := &headBuffer{left: maxHelperError}
	cmd.Stdin = bytes.NewReader(line)
	cmd.Stdout = io.Discard
	cmd.Stderr = stderr
	cmd.WaitDelay = time.Second
	if err := cmd.Run(); err != nil {
		if msg := strings.TrimSpace(stderr.buf.String()); msg != "" {
			return fmt.Errorf("append helper: %w: %q", err, msg)
		}
		return fmt.Errorf("append helper: %w", err)
	}
	return nil
}

// headBuffer keeps the first left bytes and discards the rest.
type headBuffer struct {
	buf  bytes.Buffer
	left int
}

func (b *headBuffer) Write(p []byte) (int, error) {
	n := min(len(p), b.left)
	b.buf.Write(p[:n])
	b.left -= n
	return len(p), nil
}

// RunHelper appends one line and exits when args[1] (os.Args) is AppendArg;
// otherwise it returns at once. main calls it before the privilege drop. The
// helper is started through spawn.Tool and refuses to run as root.
func RunHelper(args []string) {
	if len(args) > 1 && args[1] == AppendArg {
		os.Exit(runAppend(args[2:], os.Geteuid(), os.Stdin, os.Stderr))
	}
}

func runAppend(args []string, euid int, stdin io.Reader, stderr io.Writer) int {
	if euid == 0 {
		fmt.Fprintln(stderr, "helpers do not run as root")
		return 2
	}
	if len(args) != 3 {
		fmt.Fprintln(stderr, "usage: <state-dir> <subdir> <file>, one line on stdin")
		return 2
	}
	stateDir, sub, name := args[0], args[1], args[2]
	if !filepath.IsAbs(stateDir) || (sub != Dir && sub != LimitsDir) || !fileName.MatchString(name) {
		fmt.Fprintln(stderr, "not a usage log path")
		return 2
	}
	line, err := io.ReadAll(io.LimitReader(stdin, maxLine+1))
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if err := checkLine(line); err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	if err := appendNoFollow(stateDir, sub, name, line); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

// checkLine accepts exactly one JSON value on one line that ends in a newline.
func checkLine(line []byte) error {
	switch {
	case len(line) > maxLine:
		return fmt.Errorf("line larger than %d bytes", maxLine)
	case bytes.IndexByte(line, '\n') != len(line)-1 || !json.Valid(line):
		return errors.New("not one JSON line")
	}
	return nil
}

// appendNoFollow appends line to stateDir/sub/name. Neither sub nor name may be
// a symlink, and name must be a regular file; it never blocks on a FIFO.
func appendNoFollow(stateDir, sub, name string, line []byte) error {
	dir := filepath.Join(stateDir, sub)
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	dirFD, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return &os.PathError{Op: "open", Path: dir, Err: err}
	}
	defer unix.Close(dirFD)
	path := filepath.Join(dir, name)
	fd, err := unix.Openat(dirFD, name, unix.O_WRONLY|unix.O_APPEND|unix.O_CREAT|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_NOCTTY|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return &os.PathError{Op: "open", Path: path, Err: err}
	}
	f := os.NewFile(uintptr(fd), path)
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = fmt.Errorf("%s: not a regular file", path)
	}
	if err == nil {
		_, err = f.Write(line) // one write, so that lines of two runners never mix
	}
	return errors.Join(err, f.Close())
}
