// SPDX-License-Identifier: Apache-2.0

// Package privdrop is the runner's startup privilege drop (design wi_b3fc4cb1
// rev 2 section 3, path A, as amended by amendment 3). The image starts the
// runner as root; before any goroutine does work the runner checks the trace
// capability file, creates its private home and drops to the runner identity
// (999:999) keeping only CAP_SETUID, CAP_SETGID and CAP_KILL. Every change is
// applied to every thread through psx. A self-check over /proc/self/task/*
// then proves the result; if it fails, the caller must refuse to spawn tools.
package privdrop

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"kernel.org/pub/linux/libs/security/libcap/cap"
	"kernel.org/pub/linux/libs/security/libcap/psx"
)

const (
	// RunnerUID and RunnerGID are the runner identity (`adjutant`).
	RunnerUID = 999
	RunnerGID = 999
	// Home is the runner's private directory (owner 999, mode 0700).
	Home = "/var/lib/adjutant"
	// TmpDir is the runner's temporary directory; the runner never uses /tmp.
	TmpDir = Home + "/tmp"
	// CapabilityFile is the per-spawn trace capability delivered by Nexus
	// secret_files (owner 999, mode 0400).
	CapabilityFile = "/run/nexus/secrets/flow-trace-capability"
	// FailureNote is what the hand-in notes carry when the drop or the
	// self-check fails.
	FailureNote = "isolation_setup_failed"
)

// Kept are the only capabilities the runner keeps (bounding, permitted and
// effective).
var Kept = []cap.Value{cap.SETUID, cap.SETGID, cap.KILL}

// KeptMask is Kept as a CapEff/CapPrm/CapBnd bit mask.
const KeptMask uint64 = 1<<6 | 1<<7 | 1<<5 // SETGID, SETUID, KILL

// securebits (linux/securebits.h).
const (
	secbitNoroot            = 1 << 0
	secbitNorootLocked      = 1 << 1
	secbitNoSetuidFixupLock = 1 << 3
	secbitKeepCapsLocked    = 1 << 5
	finalSecurebits         = secbitNoroot | secbitNorootLocked | secbitNoSetuidFixupLock | secbitKeepCapsLocked
	prSetKeepCaps           = 8
	prSetSecurebits         = 28
	prCapbsetDrop           = 24
	prSetNoNewPrivs         = 38
	prSetDumpable           = 4
	prCapAmbient            = 47
	prCapAmbientClearAll    = 4
)

// Result is the outcome of Setup.
type Result struct {
	// Dropped is true when the runner started as root and attempted the drop.
	Dropped bool
	// Capture is true when the trace capability file is present with the
	// expected owner and mode. A false Capture turns trace capture off for the
	// attempt and leaves the task unaffected.
	Capture bool
	// Capability is the file's content when Capture is true. It must only ever
	// go into the X-Flow-Trace-Capability header.
	Capability []byte
	// Err is set when the drop or the self-check failed: no tool may spawn.
	Err error
}

// Setup runs the startup sequence when the process is root and does nothing
// (Dropped false) otherwise, so a runner started as an ordinary user behaves
// as before. It must run before the runner starts goroutines that do work.
func Setup() Result {
	if os.Geteuid() != 0 {
		return Result{}
	}
	r := Result{Dropped: true}
	r.Capability, r.Capture = ReadCapability(CapabilityFile)
	if err := PrepareHome(Home, RunnerUID, RunnerGID); err != nil {
		r.Err = err
		return r
	}
	if err := Drop(RunnerUID, RunnerGID); err != nil {
		r.Err = err
		return r
	}
	if err := SelfCheck("/proc/self/task", RunnerUID, RunnerGID); err != nil {
		r.Err = err
	}
	return r
}

// maxCapability bounds the capability file read (Flow issues 32 bytes).
const maxCapability = 4096

// ReadCapability reads the trace capability file when it is a regular file
// (not a symlink) owned by 999:999 with mode 0400. Anything else, including a
// missing file, returns ok false: capture is off and the task is unaffected.
func ReadCapability(path string) (data []byte, ok bool) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC|syscall.O_NOCTTY, 0)
	if err != nil {
		return nil, false
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		return nil, false
	}
	if !capabilityStatOK(st) {
		return nil, false
	}
	buf := make([]byte, maxCapability+1)
	n, _ := f.Read(buf)
	if n == 0 || n > maxCapability {
		return nil, false
	}
	return buf[:n], true
}

func capabilityStatOK(st syscall.Stat_t) bool {
	return st.Mode&syscall.S_IFMT == syscall.S_IFREG &&
		st.Mode&0o7777 == 0o400 &&
		st.Uid == RunnerUID && st.Gid == RunnerGID
}

// PrepareHome creates dir, dir/tmp and dir/state owned by uid:gid with mode
// 0700. An existing dir must be a real directory, not a symlink; its owner and
// mode are corrected. dir/state may be a mounted volume (Flow mounts each
// local-mode agent's state volume there), so a fresh volume owned by root
// becomes the runner's. Only the directories themselves are changed, never
// their contents. Root only ever touches this path, never one a tool can write.
func PrepareHome(dir string, uid, gid int) error {
	for _, d := range []string{dir, filepath.Join(dir, "tmp"), filepath.Join(dir, "state")} {
		if err := os.Mkdir(d, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return fmt.Errorf("create %s: %w", d, err)
		}
		info, err := os.Lstat(d)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("%s: not a directory", d)
		}
		if err := os.Lchown(d, uid, gid); err != nil {
			return fmt.Errorf("chown %s: %w", d, err)
		}
		if err := os.Chmod(d, 0o700); err != nil {
			return fmt.Errorf("chmod %s: %w", d, err)
		}
	}
	return nil
}

func allThreads(trap, a1, a2, a3 uintptr) error {
	if _, _, errno := psx.Syscall3(trap, a1, a2, a3); errno != 0 {
		return errno
	}
	return nil
}

func prctl(option, arg uintptr) error {
	if _, _, errno := psx.Syscall6(syscall.SYS_PRCTL, option, arg, 0, 0, 0, 0); errno != 0 {
		return errno
	}
	return nil
}

// Drop performs the drop on every thread. Securebits need CAP_SETPCAP, so
// SETPCAP is kept through the identity switch and removed last:
//
//  1. bounding set lowered to Kept+SETPCAP, ambient cleared;
//  2. KEEP_CAPS, setgroups([]), setresgid/setresuid(uid);
//  3. permitted+effective = Kept+SETPCAP, inheritable empty;
//  4. KEEP_CAPS cleared, securebits locked (NOROOT|NOROOT_LOCKED|
//     NO_SETUID_FIXUP_LOCKED|KEEP_CAPS_LOCKED);
//  5. SETPCAP dropped from the bounding set, permitted+effective = Kept;
//  6. NO_NEW_PRIVS=1 and DUMPABLE=0, set explicitly.
func Drop(uid, gid int) error {
	keepB := map[cap.Value]bool{cap.SETPCAP: true}
	for _, v := range Kept {
		keepB[v] = true
	}
	for v := cap.Value(0); v < cap.MaxBits(); v++ {
		if keepB[v] {
			continue
		}
		if err := prctl(prCapbsetDrop, uintptr(v)); err != nil {
			return fmt.Errorf("drop bounding %s: %w", v, err)
		}
	}
	if _, _, errno := psx.Syscall6(syscall.SYS_PRCTL, prCapAmbient, prCapAmbientClearAll, 0, 0, 0, 0); errno != 0 {
		return fmt.Errorf("clear ambient: %w", errno)
	}
	if err := prctl(prSetKeepCaps, 1); err != nil {
		return fmt.Errorf("keep caps: %w", err)
	}
	if err := allThreads(syscall.SYS_SETGROUPS, 0, 0, 0); err != nil {
		return fmt.Errorf("setgroups: %w", err)
	}
	if err := allThreads(syscall.SYS_SETRESGID, uintptr(gid), uintptr(gid), uintptr(gid)); err != nil {
		return fmt.Errorf("setresgid: %w", err)
	}
	if err := allThreads(syscall.SYS_SETRESUID, uintptr(uid), uintptr(uid), uintptr(uid)); err != nil {
		return fmt.Errorf("setresuid: %w", err)
	}
	if err := setCaps(append([]cap.Value{cap.SETPCAP}, Kept...)); err != nil {
		return fmt.Errorf("set caps: %w", err)
	}
	if err := prctl(prSetKeepCaps, 0); err != nil {
		return fmt.Errorf("clear keep caps: %w", err)
	}
	if err := prctl(prSetSecurebits, finalSecurebits); err != nil {
		return fmt.Errorf("securebits: %w", err)
	}
	if err := prctl(prCapbsetDrop, uintptr(cap.SETPCAP)); err != nil {
		return fmt.Errorf("drop bounding setpcap: %w", err)
	}
	if err := setCaps(Kept); err != nil {
		return fmt.Errorf("set caps: %w", err)
	}
	if _, _, errno := psx.Syscall6(syscall.SYS_PRCTL, prSetNoNewPrivs, 1, 0, 0, 0, 0); errno != 0 {
		return fmt.Errorf("no_new_privs: %w", errno)
	}
	if err := prctl(prSetDumpable, 0); err != nil {
		return fmt.Errorf("dumpable: %w", err)
	}
	return nil
}

// setCaps sets permitted and effective to vals and inheritable to empty on all
// threads (cap.Set.SetProc uses psx).
func setCaps(vals []cap.Value) error {
	c := cap.NewSet()
	if err := c.SetFlag(cap.Permitted, true, vals...); err != nil {
		return err
	}
	if err := c.SetFlag(cap.Effective, true, vals...); err != nil {
		return err
	}
	return c.SetProc()
}
