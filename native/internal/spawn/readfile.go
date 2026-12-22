// SPDX-License-Identifier: Apache-2.0

package spawn

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// HelperArg is argv[1] of the runner binary when it runs as a spawn.Tool
// helper. main (and TestMain of packages that read files) calls RunHelper first.
const HelperArg = "__adjutant-spawn-helper"

const helperRead = "read-file"

// ErrNotRegular is returned for a path that is not a regular file.
var ErrNotRegular = errors.New("not a regular file")

// helperExe is the binary that runs the helper (a test seam).
var helperExe = "/proc/self/exe"

// RunHelper runs the helper named by args (os.Args) and exits when args[1] is
// HelperArg; otherwise it returns at once.
func RunHelper(args []string) {
	if len(args) < 2 || args[1] != HelperArg {
		return
	}
	os.Exit(runHelper(args[2:], os.Stdout, os.Stderr))
}

func runHelper(args []string, stdout, stderr io.Writer) int {
	if len(args) != 3 || args[0] != helperRead {
		fmt.Fprintln(stderr, "usage: read-file <path> <max-bytes>")
		return 2
	}
	max, err := strconv.ParseInt(args[2], 10, 64)
	if err != nil || max < 0 {
		fmt.Fprintln(stderr, "bad size limit")
		return 2
	}
	data, err := readRegular(args[1], max)
	if err != nil {
		fmt.Fprintln(stderr, err.Error())
		return 1
	}
	if _, err := stdout.Write(data); err != nil {
		return 1
	}
	return 0
}

// readRegular reads up to max+1 bytes of one regular file without following a
// final symlink and without blocking on a FIFO.
func readRegular(path string, max int64) ([]byte, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC|syscall.O_NOCTTY, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, fmt.Errorf("%s: is a symlink", path)
		}
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s: %w", path, ErrNotRegular)
	}
	return io.ReadAll(io.LimitReader(f, max+1))
}

// ReadFile reads one regular file at path as the tool identity, through a
// spawn.Tool helper: the final component is not followed if it is a symlink,
// anything but a regular file is refused, and at most max+1 bytes come back
// over a pipe (so a caller can tell that the file is larger than max).
func ReadFile(ctx context.Context, dir, path string, max int64) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := Tool(ctx, dir, ToolEnv(), helperExe, HelperArg, helperRead, path, strconv.FormatInt(max, 10))
	var out bytes.Buffer
	var errOut bytes.Buffer
	cmd.Stdin = nil
	cmd.Stdout = &limitWriter{w: &out, n: max + 1}
	cmd.Stderr = &limitWriter{w: &errOut, n: 1024}
	cmd.WaitDelay = time.Second
	if err := cmd.Run(); err != nil {
		if msg := strings.TrimSpace(errOut.String()); msg != "" {
			if strings.Contains(msg, ErrNotRegular.Error()) {
				return nil, fmt.Errorf("%s: %w", path, ErrNotRegular)
			}
			return nil, errors.New(msg)
		}
		return nil, err
	}
	return out.Bytes(), nil
}

// limitWriter keeps the first n bytes and discards the rest, so a helper can
// never make the runner buffer more than it asked for.
type limitWriter struct {
	w io.Writer
	n int64
}

func (l *limitWriter) Write(p []byte) (int, error) {
	if l.n > 0 {
		k := min(int64(len(p)), l.n)
		if _, err := l.w.Write(p[:k]); err != nil {
			return 0, err
		}
		l.n -= k
	}
	return len(p), nil
}
