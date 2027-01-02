// SPDX-License-Identifier: Apache-2.0

package sharedhost

import (
	"github.com/Work-Fort/Adjutant/native/internal/hold"
	"github.com/Work-Fort/Adjutant/native/internal/sharedhost"
)

// The stores in this file write to the local disk. They are strictly for a
// self-hosted process on a single host and MUST NOT be used in a stateless
// (Cloud) deployment. Nothing else in this package uses them.
type (
	// FilePendingStore is a PendingStore on the local disk.
	FilePendingStore = sharedhost.FilePendingStore
	// FileHandoffStore is a HandoffStore on the local disk.
	FileHandoffStore = sharedhost.FileHandoffStore
	// FileCursorStore is a CursorStore on the local disk.
	FileCursorStore = sharedhost.FileCursorStore
	// FileGateStore keeps the state of one Gate on the local disk.
	FileGateStore = hold.Store
)

// NewFilePendingStore returns a store in dir, for self-hosted use only. Every
// store needs a directory of its own.
func NewFilePendingStore(dir string) *FilePendingStore { return sharedhost.NewFilePendingStore(dir) }

// NewFileHandoffStore returns a store in dir, for self-hosted use only. Every
// store needs a directory of its own.
func NewFileHandoffStore(dir string) *FileHandoffStore { return sharedhost.NewFileHandoffStore(dir) }

// NewFileCursorStore returns a store in dir, for self-hosted use only. Every
// store needs a directory of its own.
func NewFileCursorStore(dir string) *FileCursorStore { return sharedhost.NewFileCursorStore(dir) }

// NewFileGateStore returns a store for GateOptions.Store at path, for
// self-hosted use only. It also writes a second file beside path, so every gate
// needs a directory of its own. Call Gate.Restore to load it.
func NewFileGateStore(path string) *FileGateStore { return hold.NewStore(path) }
