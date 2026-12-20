// SPDX-License-Identifier: Apache-2.0

package auth

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/config"
)

// accountsDir holds one private directory per account in the state directory.
const accountsDir = "accounts"

// legacyRequest is an open request that the single-account mode left without a
// sign-in. It does not name its account, so it stays where it is until a
// delivery for it shows the account, or until it expires. nil has none.
type legacyRequest struct {
	path string

	mu  sync.Mutex
	req *pendingRequest
}

// get returns the request if it has this ID.
func (l *legacyRequest) get(id string) *pendingRequest {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.req == nil || l.req.RequestID != id {
		return nil
	}
	return l.req
}

// drop removes the request.
func (l *legacyRequest) drop() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, err := removeFile(l.path); err == nil {
		l.req = nil
	}
}

// expire drops the request when it is too old for a delivery.
func (l *legacyRequest) expire(now time.Time) {
	l.mu.Lock()
	expired := l.req != nil && !now.Before(l.req.ExpiresAt)
	l.mu.Unlock()
	if expired {
		l.drop()
	}
}

// migrate moves the sign-in and the open request of the single-account mode
// from state to the directory of their account. Every step is one rename, and
// the sign-in, which names the account, goes last: after a crash the next
// start continues. It never overwrites a sign-in.
func migrate(state, hostID string, logf func(string, ...any)) (*legacyRequest, error) {
	oldSignIn, oldRequest := filepath.Join(state, signInFile), filepath.Join(state, requestFile)
	legacy := &legacyRequest{path: oldRequest}

	var r pendingRequest
	hasRequest, err := loadJSON(oldRequest, &r)
	if err != nil || (hasRequest && (r.RequestID == "" || r.PrivateKey == "")) {
		logf("dropping an unreadable open request of the single-account mode")
		_, _ = removeFile(oldRequest)
		hasRequest = false
	}
	var s signIn
	found, err := loadJSON(oldSignIn, &s)
	if err != nil {
		return nil, fmt.Errorf("read the sign-in of the single-account mode: %w", err)
	}
	if !found {
		if hasRequest {
			legacy.req = &r
		}
		return legacy, nil
	}
	if s.HostID != hostID {
		return nil, fmt.Errorf("the sign-in in %s is for another host", oldSignIn)
	}
	if !config.ValidCredentialRef(s.AccountID) {
		logf("leaving the sign-in of account %q in %s: not a valid account name", s.AccountID, oldSignIn)
		return legacy, nil
	}

	dir := filepath.Join(state, accountsDir, s.AccountID)
	if err := mkdirPrivate(dir); err != nil {
		return nil, err
	}
	if hasRequest {
		var current pendingRequest
		target := filepath.Join(dir, requestFile)
		if ok, err := loadJSON(target, &current); err == nil && ok && current.ExpiresAt.After(r.ExpiresAt) {
			_, err = removeFile(oldRequest)
			if err != nil {
				return nil, err
			}
		} else if err := moveFile(oldRequest, target); err != nil {
			return nil, fmt.Errorf("move the open request: %w", err)
		}
	}
	if err := migrateSignIn(oldSignIn, filepath.Join(dir, signInFile), &s, logf); err != nil {
		return nil, fmt.Errorf("move the sign-in: %w", err)
	}
	logf("account %s: took over the sign-in of the single-account mode", s.AccountID)
	return legacy, nil
}

// migrateSignIn moves from to to. If to exists (the single-account mode was
// used again in between), the sign-in that is valid longer is used, and the
// other one is kept beside it.
func migrateSignIn(from, to string, s *signIn, logf func(string, ...any)) error {
	var current signIn
	exists, err := loadJSON(to, &current)
	if err != nil {
		return err
	}
	if !exists {
		return moveFile(from, to)
	}
	a, err := os.ReadFile(from)
	if err != nil {
		return err
	}
	b, err := os.ReadFile(to)
	if err != nil {
		return err
	}
	if bytes.Equal(a, b) {
		_, err := removeFile(from)
		return err
	}
	aside, err := freeName(to)
	if err != nil {
		return err
	}
	logf("account %s: two sign-ins found; keeping the older one as %s", s.AccountID, aside)
	if (current.usable() && !s.usable()) || (current.usable() == s.usable() && current.ExpiresAt.After(s.ExpiresAt)) {
		return moveFile(from, aside)
	}
	if err := moveFile(to, aside); err != nil {
		return err
	}
	return moveFile(from, to)
}

// freeName returns an unused name for a copy of path.
func freeName(path string) (string, error) {
	for i := 1; i < 1000; i++ {
		name := fmt.Sprintf("%s.old-%d", path, i)
		if _, err := os.Lstat(name); os.IsNotExist(err) {
			return name, nil
		} else if err != nil {
			return "", err
		}
	}
	return "", fmt.Errorf("no free name for a copy of %s", path)
}
