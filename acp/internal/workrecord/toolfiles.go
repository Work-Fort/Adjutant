// SPDX-License-Identifier: Apache-2.0

package workrecord

import "github.com/Work-Fort/Adjutant/acp/internal/toolfs"

// This file differs from adjutant-native's copy of the package, filter.go does
// not: ACP's sign-ins belong to the tool user, and a helper reads them.

// toolFilesApart reports whether the runner cannot read the tool user's files.
func toolFilesApart() bool { return toolfs.Split() }

// readToolFile reads a small regular file as the tool user.
func readToolFile(path string) ([]byte, error) { return toolfs.ReadFile(path) }

// readToolTail reads the last limit bytes of a tool's file as the tool user; cut
// reports that there is more before them.
func readToolTail(path string, limit int64) (data []byte, cut bool, err error) {
	tail, err := toolfs.ReadTail(path, limit)
	return tail.Data, tail.Cut, err
}
