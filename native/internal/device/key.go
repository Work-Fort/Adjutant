// SPDX-License-Identifier: Apache-2.0

package device

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"github.com/Work-Fort/Adjutant/native/internal/spawn"
)

const maxKeySize = 64 << 10

// keyID tells whether the persistent key changed since the server loaded it.
type keyID [sha256.Size]byte

// split is a seam for tests.
var split = spawn.Split

// keyReady checks the persistent key pair and makes it the default user key of
// the runner's adb. Without it no phone may be attached: adb would make a
// temporary key, and the phone would ask for approval again in every new VM.
func (w *watcher) keyReady() bool {
	id, err := w.o.linkKey()
	if err != nil {
		if msg := err.Error(); msg != w.keyErr {
			w.keyErr = msg
			w.o.Logf("device: persistent ADB key %s missing or unreadable; deferring managed attach: %v", w.o.KeyFile, err)
		}
		return false
	}
	if w.keyErr != "" {
		w.keyErr = ""
		w.o.Logf("device: persistent ADB key %s is available", w.o.KeyFile)
	}
	w.key = id
	return true
}

// linkKey points $HOME/.android/{adbkey,adbkey.pub} of the runner's adb at the
// persistent key pair. adb 37 reads its user key only from there; it ignores
// ANDROID_USER_HOME.
func (o *Options) linkKey() (keyID, error) {
	key, err := readKey(o.KeyFile)
	if err != nil {
		return keyID{}, err
	}
	if _, err := readKey(o.KeyFile + ".pub"); err != nil {
		return keyID{}, err
	}
	if o.ADBHome == "" {
		if o.ADBHome, err = adbHome(); err != nil {
			return keyID{}, err
		}
	}
	dir := filepath.Join(o.ADBHome, ".android")
	if err := privateDir(dir); err != nil {
		return keyID{}, err
	}
	for name, target := range map[string]string{"adbkey": o.KeyFile, "adbkey.pub": o.KeyFile + ".pub"} {
		if err := replaceLink(target, filepath.Join(dir, name)); err != nil {
			return keyID{}, err
		}
	}
	return sha256.Sum256(key), nil
}

// adbHome returns HOME for the runner's adb. With the UID split that is the
// runner's own HOME, which spawn.Runner sets anyway. Before the split the
// runner shares HOME with the tools, so adb gets a new private directory.
func adbHome() (string, error) {
	if split() {
		return spawn.RunnerHome, nil
	}
	return os.MkdirTemp("", "adjutant-adb-") // mode 0700
}

// readKey reads a key file. Reading it, not only looking at it, also finds a
// file the runner has no permission for.
func readKey(path string) ([]byte, error) {
	// O_NONBLOCK: opening a FIFO must not hang.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxKeySize))
	if err == nil && len(data) == 0 {
		err = fmt.Errorf("%s is empty", path)
	}
	return data, err
}

// privateDir makes dir a real directory with mode 0700.
func privateDir(dir string) error {
	fi, err := os.Lstat(dir)
	if err == nil && !fi.IsDir() {
		if err := os.Remove(dir); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err == nil && fi.Mode().Perm() == 0o700 {
		return nil
	}
	return os.Chmod(dir, 0o700)
}

// replaceLink makes path a symlink to target, replacing a file or another link
// in one step.
func replaceLink(target, path string) error {
	if got, err := os.Readlink(path); err == nil && got == target {
		return nil
	}
	tmp := path + ".new"
	if err := os.Remove(tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Symlink(target, tmp); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
