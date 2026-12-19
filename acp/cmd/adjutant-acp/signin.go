// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/auth"
	"github.com/Work-Fort/Adjutant/acp/internal/config"
	"github.com/Work-Fort/Adjutant/acp/internal/drain"
)

// How long a worker waits for a missing sign-in, in total, and how often it
// looks. The wait covers a file that is being replaced. Variables for tests.
var (
	workerSignInWait = 30 * time.Second
	workerSignInPoll = time.Second
)

// signInWait is what is left of a worker's workerSignInWait. It is nil for a
// persistent agent, which does not give up.
type signInWait struct{ left time.Duration }

// next waits until it is time to look again. It returns false if the time is
// used up or ctx ended.
func (w *signInWait) next(ctx context.Context) bool {
	if w == nil || w.left <= 0 || ctx.Err() != nil {
		return false
	}
	d := min(w.left, workerSignInPoll)
	w.left -= d
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// sync copies the shared credentials. A worker waits for them if they are missing.
func (w *signInWait) sync(ctx context.Context, cfg config.Config, creds *auth.SyncTracker) error {
	_, err := syncWorkerCredentials(cfg, creds)
	for errors.Is(err, auth.ErrNoCredentials) && w.next(ctx) {
		_, err = syncWorkerCredentials(cfg, creds)
	}
	return err
}

// signInMissing reports whether err is that a sign-in file is missing or empty.
func signInMissing(err error) bool {
	return errors.Is(err, auth.ErrNoCredentials) || errors.Is(err, drain.ErrNoSignIn)
}
