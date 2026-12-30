package main

import (
	"fmt"
	"os"
	"path/filepath"
)

// toolWorkspace is a fresh, private per-run tool workspace beneath a
// caller-supplied parent. The parent is never chowned, chmodded or cleaned:
// only Root, created by this run, changes ownership and is removed.
//
// Root belongs to the runner so that, after the privilege drop, the runner can
// still remove the (tool-emptied) Dir; Dir belongs to the tool identity and is
// where every tool runs and writes its fixtures. Dir is group-owned by the
// runner GID (mode 0750) so the runner, after the drop, can still traverse it
// to Lstat and read tool-written outputs; the tool still owns and writes it.
type toolWorkspace struct {
	Root string // parent/.canary-ws-*, runner-owned, mode 0755
	Dir  string // Root/ws, tool:runner-group, mode 0750
}

func newToolWorkspace(parent string, runnerUID, runnerGID, toolUID int) (*toolWorkspace, error) {
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return nil, err
	}
	root, err := os.MkdirTemp(parent, ".canary-ws-")
	if err != nil {
		return nil, err
	}
	w := &toolWorkspace{Root: root, Dir: filepath.Join(root, "ws")}
	for _, step := range []func() error{
		func() error { return os.Chmod(root, 0o755) },
		func() error { return os.Mkdir(w.Dir, 0o750) },
		func() error { return os.Chown(w.Dir, toolUID, runnerGID) },
		func() error { return os.Chmod(w.Dir, 0o750) },
		func() error { return os.Chown(root, runnerUID, runnerGID) },
	} {
		if err := step(); err != nil {
			os.RemoveAll(root)
			return nil, fmt.Errorf("tool workspace: %w", err)
		}
	}
	return w, nil
}

// remove empties Dir as the tool identity (asTool may be nil when the caller
// can remove tool files itself), then removes Root. Nothing outside Root is
// touched.
func (w *toolWorkspace) remove(asTool func(dir string)) error {
	if asTool != nil {
		asTool(w.Dir)
	}
	return os.RemoveAll(w.Root)
}
