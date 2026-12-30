// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"golang.org/x/sys/unix"
)

const markerSchema = "adjutant-kata-fixture/v1"

// marker is the success marker. The same pinned argv and port always give the
// same bytes: no time, no IDs, and no prompt or response text.
type marker struct {
	Schema          string `json:"schema"`
	Mode            string `json:"mode"`
	Result          string `json:"result"`
	Harness         string `json:"harness"`
	Model           string `json:"model"`
	MaxOutputTokens int    `json:"max_output_tokens"`
	HostCID         uint32 `json:"vsock_host_cid"`
	Port            uint32 `json:"vsock_port"`
	Response        string `json:"response,omitempty"`      // allow
	DeniedRoute     string `json:"denied_route,omitempty"`  // off-route
	DeniedStatus    int    `json:"denied_status,omitempty"` // off-route
}

// outNameRE allows one plain file name: no separator, no leading dot.
var outNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// outFile is a marker file still to be written, in an open output directory.
type outFile struct {
	root *os.Root
	name string
}

// openOut checks that path is <dir>/<name>, that dir is a real, writable
// directory and that nothing exists at path. It writes nothing.
func openOut(dir, path string) (_ *outFile, err error) {
	name, ok := strings.CutPrefix(path, dir+"/")
	if !ok || !outNameRE.MatchString(name) {
		return nil, fmt.Errorf("--out must be %s/<name>, a plain file name directly under %s", dir, dir)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, fmt.Errorf("output directory: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("output directory %s is not a real directory", dir)
	}
	// The host mounts dir; its owner there may not be this user.
	if err := unix.Access(dir, unix.W_OK|unix.X_OK); err != nil {
		return nil, fmt.Errorf("output directory %s is not writable by uid %d: %w", dir, os.Getuid(), err)
	}
	if _, err := os.Lstat(filepath.Join(dir, name)); !errors.Is(err, fs.ErrNotExist) {
		return nil, errors.New("--out already exists")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("output directory: %w", err)
	}
	return &outFile{root: root, name: name}, nil
}

func (o *outFile) Close() { _ = o.root.Close() }

// write publishes m under its name in one step, or leaves nothing behind.
func (o *outFile) write(m marker) (err error) {
	data, err := json.Marshal(m)
	if err != nil {
		return fmt.Errorf("marker: %w", err)
	}
	tmp := "." + o.name + ".tmp"
	// O_EXCL never follows a symlink and never reuses a file.
	file, err := o.root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return fmt.Errorf("marker: %w", err)
	}
	defer func() {
		if err != nil {
			_ = o.root.Remove(tmp)
		}
	}()
	_, err = file.Write(append(data, '\n'))
	if err == nil {
		err = file.Sync()
	}
	if err = errors.Join(err, file.Close()); err != nil {
		return fmt.Errorf("marker: %w", err)
	}
	if err = o.root.Rename(tmp, o.name); err != nil {
		return fmt.Errorf("marker: %w", err)
	}
	return nil
}
