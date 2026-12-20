// SPDX-License-Identifier: Apache-2.0

package auth

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// tokenFile is the access token file in an account's folder below the share.
const tokenFile = "access-token"

// share holds the token folders of all accounts: <dir>/<credential_ref>. All
// changes go through its lock, so a folder that passes from one account to
// another never ends up with the token of the former one.
type share struct {
	dir  string
	mode os.FileMode // of the token files
	now  func() time.Time

	mu       sync.Mutex
	accounts map[string]*shareEntry
	// folders are the folders that may hold a token file of this keeper, with
	// the account that had each last.
	folders map[string]string
}

type shareEntry struct {
	ref    string // "" = the account has no folder now
	token  string // "" = no valid token
	until  time.Time
	failed bool // the folder does not hold the token yet
}

func newShare(dir string, mode os.FileMode, now func() time.Time, folders map[string]string) *share {
	s := &share{dir: dir, mode: mode, now: now, accounts: map[string]*shareEntry{}, folders: map[string]string{}}
	maps.Copy(s.folders, folders)
	return s
}

// dirMode gives search permission to everyone who may read the token files.
func (s *share) dirMode() os.FileMode { return s.mode | (s.mode&0o444)>>2 | 0o700 }

func (s *share) path(ref string) string { return filepath.Join(s.dir, ref, tokenFile) }

// accountOutput is the output of one account's keeper.
type accountOutput struct {
	s       *share
	account string
}

func (o accountOutput) publish(token string, expires time.Time) (string, bool, error) {
	return o.s.set(o.account, token, expires)
}

func (o accountOutput) remove() (string, bool, error) {
	return o.s.set(o.account, "", time.Time{})
}

// set notes the account's token ("" for none) and updates its folder, if it
// has one now.
func (s *share) set(account, token string, until time.Time) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.entry(account)
	e.token, e.until = token, until
	if e.ref == "" {
		return "", false, nil
	}
	changed, err := s.update(e)
	return s.path(e.ref), changed, err
}

func (s *share) entry(account string) *shareEntry {
	e := s.accounts[account]
	if e == nil {
		e = &shareEntry{}
		s.accounts[account] = e
	}
	return e
}

// update brings the folder of e in step with its token.
func (s *share) update(e *shareEntry) (changed bool, err error) {
	if !s.now().Before(e.until) {
		e.token = ""
	}
	if err = s.makeFolder(e.ref); err == nil {
		if e.token != "" {
			changed, err = writeIfChanged(s.path(e.ref), []byte(e.token), s.mode)
		} else {
			changed, err = s.clear(e.ref)
		}
	}
	e.failed = err != nil
	return changed, err
}

// makeFolder creates a folder with its final mode in one step. The mode of an
// existing folder is the operator's.
func (s *share) makeFolder(ref string) error {
	dir := filepath.Join(s.dir, ref)
	info, err := os.Lstat(dir)
	switch {
	case err == nil && info.IsDir():
		return nil
	case err == nil:
		return fmt.Errorf("%s is not a directory", dir)
	case !os.IsNotExist(err):
		return err
	}
	tmp, err := os.MkdirTemp(s.dir, tempPrefix+"*")
	if err != nil {
		return err
	}
	if err = os.Chmod(tmp, s.dirMode()); err == nil {
		err = moveFile(tmp, dir)
	}
	if err != nil {
		_ = os.Remove(tmp)
	}
	return err
}

// errFolderTaken: a folder belongs to something other than this keeper.
var errFolderTaken = errors.New("it belongs to something else")

// claim reports why the keeper must not use the folder ref. The share also
// holds folders of other sign-ins, such as those of Claude. A folder that the
// keeper does not use yet must be missing, empty, or hold nothing but an
// access token file, as the single-account mode leaves it. Otherwise the error
// is an errFolderTaken, unless the folder could not be checked.
func (s *share) claim(ref string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ours := s.folders[ref]; ours {
		return nil
	}
	dir := filepath.Join(s.dir, ref)
	info, err := os.Lstat(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory: %w", dir, errFolderTaken)
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrPermission) { // a private folder of another user
		return fmt.Errorf("%w: %w", err, errFolderTaken)
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !e.Type().IsRegular() || (e.Name() != tokenFile && !strings.HasPrefix(e.Name(), tempPrefix)) {
			return fmt.Errorf("the folder %s holds other files: %w", dir, errFolderTaken)
		}
	}
	return nil
}

// clear removes the token file of a folder, and temporary files that a crash
// left there. The folder stays: a VM may have it mounted. It never follows a
// symbolic link that took the folder's place.
func (s *share) clear(ref string) (bool, error) {
	if info, err := os.Lstat(filepath.Join(s.dir, ref)); os.IsNotExist(err) || (err == nil && !info.IsDir()) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	left, _ := filepath.Glob(filepath.Join(s.dir, ref, tempPrefix+"*"))
	for _, f := range left {
		_, _ = removeFile(f)
	}
	return removeFile(s.path(ref))
}

// assign gives every account in refs its folder and takes it from all others.
// The files follow with apply.
func (s *share) assign(refs map[string]string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.accounts {
		e.ref = ""
	}
	for account, ref := range refs {
		s.entry(account).ref = ref
		s.folders[ref] = account
	}
}

// forget drops an account that has no folder any more.
func (s *share) forget(account string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.accounts, account)
}

// used returns a copy of folders.
func (s *share) used() map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.folders)
}

// shareEvent is a change or an error of apply.
type shareEvent struct {
	account, path  string
	written, wiped bool
	err            error
}

// apply brings all folders in step: first it writes every token to the
// account's folder, then it removes the token files of folders that nobody has
// any more. A folder that an account left is kept until its new one is written.
func (s *share) apply() []shareEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	var events []shareEvent
	assigned := map[string]bool{}
	for _, account := range slices.Sorted(maps.Keys(s.accounts)) {
		e := s.accounts[account]
		if e.ref == "" {
			continue
		}
		assigned[e.ref] = true
		changed, err := s.update(e)
		if changed || err != nil {
			events = append(events, shareEvent{account, s.path(e.ref), changed && e.token != "", changed && e.token == "", err})
		}
	}
	for _, ref := range slices.Sorted(maps.Keys(s.folders)) {
		if assigned[ref] {
			continue
		}
		account := s.folders[ref]
		if e := s.accounts[account]; e != nil && e.ref != "" && e.failed {
			continue
		}
		removed, err := s.clear(ref)
		if err == nil {
			delete(s.folders, ref)
		}
		if removed || err != nil {
			events = append(events, shareEvent{account, s.path(ref), false, removed, err})
		}
	}
	return events
}
