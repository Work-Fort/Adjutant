// SPDX-License-Identifier: Apache-2.0

package spawn

import (
	"os"
	"strconv"

	"golang.org/x/sys/unix"
)

// closeStrayFDs marks every descriptor above 2 close-on-exec, so a child only
// gets Stdin, Stdout, Stderr and ExtraFiles (Go dup2s those in the child).
// Go opens its own descriptors close-on-exec, but a runner can inherit stray
// ones from whatever started it (a CI runner, a supervisor) and C code or raw
// syscalls can open more. It runs before every spawn, so a descriptor opened
// after an earlier spawn is covered too; close_range makes that one syscall.
func closeStrayFDs() {
	if closeRange() == nil {
		return
	}
	walkFDs()
}

// closeRange is a variable so tests can force the /proc fallback.
var closeRange = func() error {
	return unix.CloseRange(3, ^uint(0), unix.CLOSE_RANGE_CLOEXEC)
}

// walkFDs is the fallback for kernels without CLOSE_RANGE_CLOEXEC (before 5.11).
func walkFDs() {
	d, err := os.Open("/proc/self/fd")
	if err != nil {
		return
	}
	names, err := d.Readdirnames(-1)
	self := int(d.Fd())
	d.Close()
	if err != nil {
		return
	}
	for _, name := range names {
		fd, err := strconv.Atoi(name)
		if err != nil || fd <= 2 || fd == self {
			continue
		}
		_, _ = unix.FcntlInt(uintptr(fd), unix.F_SETFD, unix.FD_CLOEXEC)
	}
}
