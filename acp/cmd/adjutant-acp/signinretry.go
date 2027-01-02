// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/sha256"
	"log"

	"github.com/Work-Fort/Adjutant/acp/internal/config"
	"github.com/Work-Fort/Adjutant/acp/internal/retry"
	"github.com/Work-Fort/Adjutant/acp/internal/toolfs"
)

// maxSignInRotations is how many replaced credential files a worker tries after
// refused sign-ins, in total.
const maxSignInRotations = 2

// signInRotation lets a worker whose sign-in was refused wait for its shared
// credential file to be replaced: a rotation invalidates the old token before
// the new file reaches every node. It is nil for a persistent agent.
type signInRotation struct {
	watch   *retry.FileWatch
	path    string
	hash    [sha256.Size]byte // of the file when the session started
	retried bool              // since the last completed turn
	total   int
}

// credentialFile returns the mounted file cfg's agent gets its sign-in from,
// or "".
func credentialFile(cfg config.Config) string {
	switch {
	case cfg.Harness() == config.HarnessCopilot:
		return cfg.CopilotGitHubTokenFile
	case !hasSharedCredentials(cfg):
		return ""
	case cfg.ACPMode == config.HarnessAgy:
		return cfg.GeminiTokenFile
	case cfg.ACPMode == config.HarnessGrok:
		return cfg.GrokAuthFile
	}
	return cfg.ClaudeCredentialsFile
}

// sessionStarting remembers the credential file as it is before the session
// reads it, so that a replacement during the session counts as well.
func (r *signInRotation) sessionStarting(cfg config.Config) {
	if r == nil {
		return
	}
	r.path = credentialFile(cfg)
	r.watch = retry.NewFileWatch(r.path)
	r.hash, _ = r.read()
}

// read returns the hash of the file. It is read as the tool user: the runner
// itself may not be allowed to look at it.
func (r *signInRotation) read() (hash [sha256.Size]byte, ok bool) {
	if r.path == "" {
		return hash, false
	}
	data, err := toolfs.ReadFile(r.path)
	if err != nil || len(data) == 0 {
		return hash, false
	}
	return sha256.Sum256(data), true
}

// waits reports whether a refused sign-in is handled by next at all.
func (r *signInRotation) waits(cfg config.Config) bool {
	return r != nil && cfg.WorkerAuthRetryWait > 0 && credentialFile(cfg) != ""
}

// spent reports whether a refusal is final: the replaced sign-in was refused
// too, or the worker used up its retries.
func (r *signInRotation) spent() bool { return r.retried || r.total >= maxSignInRotations }

// next waits for the credential file to be replaced after a refused sign-in. It
// returns true if the worker is to try once more, in a new session, which
// copies the credentials again.
func (r *signInRotation) next(ctx context.Context, cfg config.Config) bool {
	if r.spent() || ctx.Err() != nil {
		return false
	}
	log.Printf("adjutant-acp: worker: the provider refused the sign-in; waiting at most %s for a replaced credential file", cfg.WorkerAuthRetryWait)
	if !r.watch.Await(ctx, cfg.WorkerAuthRetryWait, workerSignInPoll, func() bool {
		hash, ok := r.read()
		return ok && hash != r.hash
	}) {
		return false
	}
	r.retried = true
	r.total++
	log.Printf("adjutant-acp: worker: the credential file was replaced; re-syncing and retrying once")
	return true
}

// turnCompleted allows another retry: the sign-in worked.
func (r *signInRotation) turnCompleted() {
	if r != nil {
		r.retried = false
	}
}
