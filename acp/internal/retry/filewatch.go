// SPDX-License-Identifier: Apache-2.0

package retry

import (
	"context"
	"fmt"
	"os"
	"time"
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
	if err != nil || fi.Size() == 0 {
		return ""
	}
	return fmt.Sprintf("%d/%d", fi.ModTime().UnixNano(), fi.Size())
}

// Changed reports whether the file differs from the last call (or from
// NewFileWatch). A missing or empty file counts as no stamp, not as
// a change to it.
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

// Await looks every poll, for at most wait, until the file changed or also (if
// not nil) reports a change. It returns false when the time is used up or ctx
// ended.
func (w *FileWatch) Await(ctx context.Context, wait, poll time.Duration, also func() bool) bool {
	deadline := time.Now().Add(wait)
	for ctx.Err() == nil {
		if w.Changed() || also != nil && also() {
			return true
		}
		left := time.Until(deadline)
		if left <= 0 {
			return false
		}
		select {
		case <-ctx.Done():
		case <-time.After(min(left, poll)):
		}
	}
	return false
}
