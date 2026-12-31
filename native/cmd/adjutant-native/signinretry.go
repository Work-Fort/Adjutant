// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/sha256"
	"log"
	"os"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/retry"
)

// maxSignInRotations is how many replaced key files a worker tries after
// refused sign-ins, in total.
const maxSignInRotations = 2

// workerAuthRetryPoll is how often a worker looks for a replaced key file. A
// variable for tests.
var workerAuthRetryPoll = time.Second

// signInContinuePrompt goes on with a turn that a refused sign-in interrupted
// after the model had answered in it.
const signInContinuePrompt = "The model provider refused the sign-in in the middle of your turn. The sign-in was replaced. Continue where you stopped."

// signInRotation lets a worker whose key was refused wait for its key file to
// be replaced: a rotation invalidates the old token before the new file reaches
// every node. The client reads the file again before every request.
type signInRotation struct {
	withdraw func() // drops the messages of the failed turn that no model call answered
	watch    *retry.FileWatch
	hash     [sha256.Size]byte // of the key file, taken with watch
	answered bool              // the model answered in the last turn
	retried  bool              // no model call has succeeded since the last retry
	total    int
}

// turnStarting and accepted follow the model calls of a turn. Both remember the
// key file as it is before the next request reads it, so that a replacement
// while that request is in flight counts as well.
func (r *signInRotation) turnStarting(cfg config.Config) {
	r.answered = false
	r.snapshot(cfg)
}

func (r *signInRotation) accepted(cfg config.Config) {
	r.answered, r.retried = true, false
	r.snapshot(cfg)
}

func (r *signInRotation) snapshot(cfg config.Config) {
	r.watch = retry.NewFileWatch(cfg.OpenAIAPIKeyFile)
	r.hash, _ = hashKeyFile(cfg.OpenAIAPIKeyFile)
}

// hashKeyFile returns the hash of a key file; ok is false if there is no key.
func hashKeyFile(path string) (hash [sha256.Size]byte, ok bool) {
	if path == "" {
		return hash, false
	}
	data, err := os.ReadFile(path)
	if err != nil || len(data) == 0 {
		return hash, false
	}
	return sha256.Sum256(data), true
}

// next waits for the key file to be replaced after a refused sign-in. If it was,
// it returns what to prompt the agent with to retry the turn of prompt.
func (r *signInRotation) next(ctx context.Context, cfg config.Config, prompt string) (string, bool) {
	if cfg.WorkerAuthRetryWait <= 0 || cfg.OpenAIAPIKeyFile == "" || r.retried || r.total >= maxSignInRotations || ctx.Err() != nil {
		return "", false
	}
	log.Printf("adjutant-native: worker: the provider refused the sign-in; waiting at most %s for a replaced key file", cfg.WorkerAuthRetryWait)
	if !r.watch.Await(ctx, cfg.WorkerAuthRetryWait, workerAuthRetryPoll, func() bool {
		hash, ok := hashKeyFile(cfg.OpenAIAPIKeyFile)
		return ok && hash != r.hash
	}) {
		return "", false
	}
	r.retried = true
	r.total++
	log.Printf("adjutant-native: worker: the key file was replaced; retrying once")
	if r.answered {
		return signInContinuePrompt, true
	}
	r.withdraw()
	return prompt, true
}
