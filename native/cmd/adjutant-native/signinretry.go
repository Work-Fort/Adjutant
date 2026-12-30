// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"log"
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
	answered bool // the model answered in the last turn
	retried  bool // no model call has succeeded since the last retry
	total    int
}

// turnStarting and accepted follow the model calls of a turn.
func (r *signInRotation) turnStarting() { r.answered = false }
func (r *signInRotation) accepted()     { r.answered, r.retried = true, false }

// turnFailed remembers the key file as it was when the provider refused it.
func (r *signInRotation) turnFailed(cfg config.Config) {
	r.watch = retry.NewFileWatch(cfg.OpenAIAPIKeyFile)
}

// next waits for the key file to be replaced after a refused sign-in. If it was,
// it returns what to prompt the agent with to retry the turn of prompt.
func (r *signInRotation) next(ctx context.Context, cfg config.Config, prompt string) (string, bool) {
	if cfg.WorkerAuthRetryWait <= 0 || cfg.OpenAIAPIKeyFile == "" || r.retried || r.total >= maxSignInRotations || ctx.Err() != nil {
		return "", false
	}
	log.Printf("adjutant-native: worker: the provider refused the sign-in; waiting at most %s for a replaced key file", cfg.WorkerAuthRetryWait)
	if !r.watch.Await(ctx, cfg.WorkerAuthRetryWait, workerAuthRetryPoll, nil) {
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
