// SPDX-License-Identifier: Apache-2.0

package workrecord

import (
	"errors"
	"io"
	"os"
)

// This file differs from adjutant-acp's copy of the package, filter.go does not:
// the native runner keeps its sign-ins itself and has no helper to read files.

// toolFilesApart reports whether sign-ins belong to the tool user.
func toolFilesApart() bool { return false }

// readToolFile is not used without toolFilesApart.
func readToolFile(string) ([]byte, error) { return nil, errors.ErrUnsupported }

// readToolTail reads the last limit bytes of a regular file; cut reports that there
// is more before them.
func readToolTail(path string, limit int64) (data []byte, cut bool, err error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, false, err
	}
	if !info.Mode().IsRegular() {
		return nil, false, errors.New("not a regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	off := max(info.Size()-limit, 0)
	data, _ = io.ReadAll(io.NewSectionReader(f, off, limit))
	return data, off > 0, nil
}
