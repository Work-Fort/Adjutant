// SPDX-License-Identifier: Apache-2.0

package privdrop

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// ReadArg is argv[1] of the runner binary when it runs as the old-state
// reader: `<exe> __adjutant-state-read <path> <max-bytes>`.
const ReadArg = "__adjutant-state-read"

// RunHelper runs the reaper or the old-state reader and exits when args[1]
// (os.Args) names one; otherwise it returns at once. main calls it first. Both
// helpers are started through spawn.Tool, so they run as the tool identity.
func RunHelper(args []string) {
	if len(args) < 2 {
		return
	}
	switch args[1] {
	case ReaperArg:
		runReaper()
	case ReadArg:
		os.Exit(runRead(args[2:], os.Stdout, os.Stderr))
	}
}

func runRead(args []string, stdout, stderr io.Writer) int {
	if len(args) != 2 {
		fmt.Fprintln(stderr, "usage: <path> <max-bytes>")
		return 2
	}
	max, err := strconv.ParseInt(args[1], 10, 64)
	if err != nil || max < 0 {
		fmt.Fprintln(stderr, "bad size limit")
		return 2
	}
	data, err := readRegular(args[0], max)
	if err != nil {
		fmt.Fprintln(stderr, err.Error())
		return 1
	}
	_, err = stdout.Write(data)
	if err != nil {
		return 1
	}
	return 0
}

// errNotRegular is returned for anything but a regular file.
var errNotRegular = errors.New("not a regular file")

// readRegular reads at most max+1 bytes of one regular file, refusing a final
// symlink (O_NOFOLLOW) and never blocking on a FIFO.
func readRegular(path string, max int64) ([]byte, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC|syscall.O_NOCTTY, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s: %w", path, errNotRegular)
	}
	return io.ReadAll(io.LimitReader(f, max+1))
}

// Starter builds a spawn.Tool command for the runner binary with args.
type Starter func(ctx context.Context, args ...string) *exec.Cmd

// ToolReader returns a reader for Migrate that reads dir/<name> through the
// old-state reader started by start (as UID 1000). The runner never opens the
// file itself; it only reads the helper's stdout, capped at max+1 bytes.
func ToolReader(ctx context.Context, start Starter, dir string) func(name string, max int64) ([]byte, error) {
	return func(name string, max int64) ([]byte, error) {
		if strings.ContainsRune(name, '/') {
			return nil, fmt.Errorf("bad name %q", name)
		}
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		cmd := start(ctx, ReadArg, filepath.Join(dir, name), strconv.FormatInt(max, 10))
		var out bytes.Buffer
		cmd.Stdin = nil
		cmd.Stdout = &capWriter{w: &out, n: max + 1}
		cmd.Stderr = io.Discard
		cmd.WaitDelay = time.Second
		if err := cmd.Run(); err != nil {
			return nil, err
		}
		if int64(out.Len()) > max {
			return nil, fmt.Errorf("%s: larger than %d bytes", name, max)
		}
		return out.Bytes(), nil
	}
}

// Reaper runs the teardown reaper through start and reports whether /proc
// showed no tool process afterwards and how many were left (count only).
func Reaper(ctx context.Context, start Starter) (clean bool, left int) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := start(ctx, ReaperArg)
	var out bytes.Buffer
	cmd.Stdin = nil
	cmd.Stdout = &capWriter{w: &out, n: 32}
	cmd.Stderr = io.Discard
	cmd.WaitDelay = time.Second
	if err := cmd.Run(); err == nil {
		return true, 0
	}
	n, err := strconv.Atoi(strings.TrimSpace(out.String()))
	if err != nil {
		return false, -1
	}
	return false, n
}

type capWriter struct {
	w io.Writer
	n int64
}

func (c *capWriter) Write(p []byte) (int, error) {
	if c.n > 0 {
		k := min(int64(len(p)), c.n)
		if _, err := c.w.Write(p[:k]); err != nil {
			return 0, err
		}
		c.n -= k
	}
	return len(p), nil
}
