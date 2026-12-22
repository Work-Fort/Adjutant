// SPDX-License-Identifier: Apache-2.0

package privdrop

import (
	"bufio"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// ReaperArg is argv[1] of the runner binary when it runs as the teardown
// reaper. The runner starts it through spawn.Tool (as UID 1000), so its
// kill(-1) reaches only tool processes; main calls RunReaper first.
const ReaperArg = "__adjutant-reaper"

// MaxReapPasses bounds the reaper (design §7).
const MaxReapPasses = 10

// runReaper is the reaper helper. Its exit code is 0 when /proc shows no
// process of its UID but itself, 1 otherwise; it prints only the count of
// leftovers.
func runReaper() {
	self := os.Getpid()
	uid := os.Getuid()
	left := Reap(func() error { return syscall.Kill(-1, syscall.SIGKILL) },
		func() int { return CountUID("/proc", uid, self) }, MaxReapPasses, 50*time.Millisecond)
	if left > 0 {
		os.Stdout.WriteString(strconv.Itoa(left) + "\n")
		os.Exit(1)
	}
	os.Exit(0)
}

// Reap calls kill, waits, and counts the remaining processes, up to passes
// times, until count reports none. It returns the last count.
func Reap(kill func() error, count func() int, passes int, wait time.Duration) int {
	left := count()
	for i := 0; i < passes && left > 0; i++ {
		_ = kill() // ESRCH when nothing is left to signal
		time.Sleep(wait)
		left = count()
	}
	return left
}

// CountUID counts processes under procDir whose real UID is uid, skipping
// skip (the reaper itself) and zombies.
func CountUID(procDir string, uid, skip int) int {
	entries, err := os.ReadDir(procDir)
	if err != nil {
		return 0
	}
	n := 0
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == skip {
			continue
		}
		f, err := os.Open(filepath.Join(procDir, e.Name(), "status"))
		if err != nil {
			continue
		}
		owner, state := -1, ""
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			k, v, _ := strings.Cut(sc.Text(), ":")
			switch k {
			case "State":
				state = strings.TrimSpace(v)
			case "Uid":
				if fs := strings.Fields(v); len(fs) > 0 {
					owner, _ = strconv.Atoi(fs[0])
				}
			}
		}
		f.Close()
		if owner == uid && !strings.HasPrefix(state, "Z") {
			n++
		}
	}
	return n
}
