// SPDX-License-Identifier: Apache-2.0

package privdrop

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"kernel.org/pub/linux/libs/security/libcap/cap"
	"kernel.org/pub/linux/libs/security/libcap/psx"
)

// DropAll turns the whole process into uid:gid for good: no groups, no
// capabilities (also none in the bounding set) and no_new_privs, on every
// thread. It checks the result. It is for the parts of the runner binary that
// have no tools to be kept apart from (the sign-in keeper).
func DropAll(uid, gid int) error {
	for v := cap.Value(0); v < cap.MaxBits(); v++ {
		if err := prctl(prCapbsetDrop, uintptr(v)); err != nil {
			return fmt.Errorf("drop bounding %s: %w", v, err)
		}
	}
	if _, _, errno := psx.Syscall6(syscall.SYS_PRCTL, prCapAmbient, prCapAmbientClearAll, 0, 0, 0, 0); errno != 0 {
		return fmt.Errorf("clear ambient: %w", errno)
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
	if err := cap.NewSet().SetProc(); err != nil {
		return fmt.Errorf("clear caps: %w", err)
	}
	if err := prctl(prSetNoNewPrivs, 1); err != nil {
		return fmt.Errorf("no_new_privs: %w", err)
	}
	return checkDroppedAll("/proc/self/task", uid, gid)
}

// checkDroppedAll is SelfCheck for DropAll: no capability is left.
func checkDroppedAll(taskDir string, uid, gid int) error {
	threads, err := filepath.Glob(filepath.Join(taskDir, "*", "status"))
	if err != nil || len(threads) == 0 {
		return fmt.Errorf("self-check: no threads under %s", taskDir)
	}
	for _, path := range threads {
		f, err := os.Open(path)
		if os.IsNotExist(err) {
			continue // the thread exited
		}
		if err != nil {
			return fmt.Errorf("self-check: %w", err)
		}
		st, err := ParseStatus(f)
		_ = f.Close()
		if err != nil {
			return fmt.Errorf("self-check: %w", err)
		}
		want := ThreadStatus{UIDs: [4]int{uid, uid, uid, uid}, GIDs: [4]int{gid, gid, gid, gid}}
		if st.UIDs != want.UIDs || st.GIDs != want.GIDs || len(st.Groups) != 0 || st.NoNewPrivs != 1 ||
			st.CapInh|st.CapPrm|st.CapEff|st.CapBnd|st.CapAmb != 0 {
			return fmt.Errorf("self-check: a thread is not fully dropped to %d:%d", uid, gid)
		}
	}
	return nil
}
