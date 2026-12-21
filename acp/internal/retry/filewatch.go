// SPDX-License-Identifier: Apache-2.0

package retry

import (
	"fmt"
	"os"
)

// FileWatch notices that a file (a sign-in credential) changed, by its mtime
// and size. It never reads the file.
type FileWatch struct {
	path string
	last string
}

// NewFileWatch starts watching path ("" never changes).
func NewFileWatch(path string) *FileWatch {
	w := &FileWatch{path: path}
	w.last = w.stamp()
	return w
}

func (w *FileWatch) stamp() string {
	if w.path == "" {
		return ""
	}
	fi, err := os.Stat(w.path)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%d/%d", fi.ModTime().UnixNano(), fi.Size())
}

// Changed reports whether the file differs from the last call (or from
// NewFileWatch). A missing file counts as no stamp, not as a change to it.
func (w *FileWatch) Changed() bool {
	if w == nil {
		return false
	}
	now := w.stamp()
	if now == w.last {
		return false
	}
	w.last = now
	return now != ""
}
