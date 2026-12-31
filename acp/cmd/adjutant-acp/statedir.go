// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/Work-Fort/Adjutant/acp/internal/drain"
	"github.com/Work-Fort/Adjutant/acp/internal/privdrop"
	"github.com/Work-Fort/Adjutant/acp/internal/statefile"
)

// migratedMarker in the runner's folder on the state drive says that the state
// from before the user split was read. A file the runner has removed since (no
// messages are waiting any more) must not come back from there.
const migratedMarker = ".migrated"

// maxSocketPath is the longest path of a Unix socket on Linux.
const maxSocketPath = 107

// privateStateDir is the runner's state folder in its own home.
func privateStateDir() string { return filepath.Join(privdrop.Home, "state") }

// runnerStateDir is where runner state goes after the drop.
type runnerStateDir struct {
	path string
	// root is path, open since before the drop, if it is on the state drive;
	// nil for the folder in the runner's home.
	root *os.Root
}

// prepareRunnerStateDir runs as root before the drop and chooses the folder of
// runner state. private (/var/lib/adjutant/state) is used if a drive is mounted
// there. Otherwise it is on the root filesystem, which an image update
// discards, so runner state goes to <state>/.adjutant-state on the state drive,
// made like the backup folder: 999:999, 0700 (see makeRunnerDir).
func prepareRunnerStateDir(state, private string, uid, gid int) runnerStateDir {
	home := runnerStateDir{path: private}
	if within(state, filepath.Dir(private)) || separateMount(private) {
		return home
	}
	state = filepath.Clean(state)
	root, err := makeRunnerDir(state, drain.StateDriveDir, uid, gid)
	if err != nil {
		log.Printf("adjutant-acp: runner state is not kept across image updates: no private folder in %s: %v", state, err)
		return home
	}
	return runnerStateDir{path: filepath.Join(state, drain.StateDriveDir), root: root}
}

// separateMount reports whether path is on another filesystem than /. If path
// does not exist yet, the folder that will hold it decides.
func separateMount(path string) bool {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		path = filepath.Dir(path)
		info, err = os.Lstat(path)
	}
	if err != nil {
		return false
	}
	rootInfo, err := os.Lstat("/")
	if err != nil {
		return false
	}
	dev, err := deviceOf(path, info)
	rootDev, rootErr := deviceOf("/", rootInfo)
	return err == nil && rootErr == nil && dev != rootDev
}

// afterDrop returns the folder to use, checked as the runner: a folder on the
// state drive must be the one made before the drop (the tool user owns the drive
// and can rename it) and reachable, which it is not if the drive's own folder is
// closed to other users. Else runner state goes to private.
func (d runnerStateDir) afterDrop(private string) runnerStateDir {
	if d.root == nil {
		return d
	}
	want, err := d.root.Stat(".")
	if err == nil {
		var got fs.FileInfo
		if got, err = os.Lstat(d.path); err == nil && !os.SameFile(want, got) {
			err = errors.New("it was replaced")
		}
	}
	if err == nil {
		return d
	}
	log.Printf("adjutant-acp: runner state is not kept across image updates: cannot use %s (the state drive must be 0755, or 0711): %v", d.path, err)
	_ = d.root.Close()
	return runnerStateDir{path: private}
}

// migrate copies the state from before the user split, once per state drive.
func (d runnerStateDir) migrate(read func(name string, max int64) ([]byte, error)) {
	marker := filepath.Join(d.path, migratedMarker)
	if d.root != nil {
		if _, err := os.Lstat(marker); err == nil {
			return
		}
	}
	kept, err := privdrop.Migrate(read, d.path)
	if err != nil {
		log.Printf("adjutant-acp: state migration: %v", err)
	} else if d.root != nil {
		if err := statefile.Write(marker, nil); err != nil {
			log.Printf("adjutant-acp: state migration: %v", err)
		}
	}
	log.Printf("adjutant-acp: state migration kept %d file(s)", len(kept))
}

// shortDrainSocket returns the private drain socket if the one in stateDir
// would have too long a path, else "". `adjutant drain` looks there first.
func shortDrainSocket(stateDir string) string {
	if len(drain.SocketIn(stateDir)) > maxSocketPath {
		return drain.IsolatedSocketPath
	}
	return ""
}

// The combined image runs adjutant-native and adjutant-acp in turn, and
// adjutant-native keeps its state in the runner's home. takeSwitchedState and
// giveSwitchedState move it along with a runtime switch, so that messages, the
// watch cursor and schedules follow. Without a switch there is nothing to move.

// takeSwitchedState runs before the runner starts. What is in private is newer
// than the state drive: only another runtime of this container wrote it there.
func takeSwitchedState(stateDir, private string) {
	if stateDir != private {
		moveState(private, stateDir)
	}
}

// giveSwitchedState runs after the runner stopped for another runtime.
func giveSwitchedState(stateDir, private string) {
	if stateDir != private {
		moveState(stateDir, private)
	}
}

// moveState moves the state files, not folders, sockets or hidden files, from
// one private folder of the runner to another. The ACP session stays: no other
// runtime can use it.
func moveState(from, to string) {
	entries, err := os.ReadDir(from)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			log.Printf("adjutant-acp: runtime switch: runner state: %v", err)
		}
		return
	}
	for _, e := range entries {
		if !e.Type().IsRegular() || strings.HasPrefix(e.Name(), ".") || e.Name() == sessionStateFile {
			continue
		}
		if err := moveFile(filepath.Join(from, e.Name()), filepath.Join(to, e.Name())); err != nil {
			log.Printf("adjutant-acp: runtime switch: runner state: %v", err)
		}
	}
}

func moveFile(from, to string) error {
	data, err := os.ReadFile(from)
	if err != nil {
		return err
	}
	if err := statefile.Write(to, data); err != nil {
		return fmt.Errorf("move %s: %w", from, err)
	}
	return os.Remove(from)
}
