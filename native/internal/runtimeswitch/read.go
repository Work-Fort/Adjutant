// SPDX-License-Identifier: Apache-2.0

package runtimeswitch

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// TakeArg is argv[1] of adjutant-native when it reads the switch request for
// the supervisor: `adjutant-native __adjutant-take-switch <file>`. The root
// supervisor starts it as the runner user without capabilities: the runner can
// write the file's folder, so root itself never opens it (wi_fb723ad1).
const TakeArg = "__adjutant-take-switch"

// Take reads and deletes the request at path and returns the runtime it names,
// or "" without a file. The folder and the file are opened without following
// symlinks, and what is checked is what is read: a regular file of this user
// that holds exactly one canonical runtime name and a newline.
func Take(path string) (string, error) {
	dir, err := unix.Open(filepath.Dir(path), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return "", fmt.Errorf("switch folder: %w", err)
	}
	defer unix.Close(dir)
	name := filepath.Base(path)
	fd, err := unix.Openat(dir, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC|unix.O_NOCTTY, 0)
	if errors.Is(err, unix.ENOENT) {
		return "", nil
	}
	defer func() { _ = unix.Unlinkat(dir, name, 0) }() // also what is refused
	if err != nil {
		return "", fmt.Errorf("switch file: %w", err)
	}
	return readRequest(fd)
}

// readRequest reads the request from fd and closes it.
func readRequest(fd int) (string, error) {
	f := os.NewFile(uintptr(fd), "switch file")
	defer f.Close()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return "", fmt.Errorf("switch file: %w", err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG || int(st.Uid) != os.Geteuid() || st.Nlink > 1 {
		return "", errors.New("switch file: not a plain file of the runner")
	}
	const limit = 64
	data, err := io.ReadAll(io.LimitReader(f, limit))
	if err != nil {
		return "", fmt.Errorf("switch file: %w", err)
	}
	for _, r := range []string{Native, ACP} {
		if string(data) == r+"\n" {
			return r, nil
		}
	}
	return "", errors.New("switch file: not exactly one runtime name")
}

// RunTake handles TakeArg and returns the exit code. It refuses to run as root.
func RunTake(args []string, stdout, stderr io.Writer) (code int, handled bool) {
	if len(args) < 2 || args[1] != TakeArg {
		return 0, false
	}
	if len(args) != 3 || os.Geteuid() == 0 {
		fmt.Fprintln(stderr, "usage: "+TakeArg+" <file>, not as root")
		return 2, true
	}
	next, err := Take(args[2])
	if err != nil {
		fmt.Fprintf(stderr, "adjutant-native: %v\n", err)
		return 1, true
	}
	if next != "" {
		fmt.Fprintln(stdout, next)
	}
	return 0, true
}
