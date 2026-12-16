// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/acpclient"
	"github.com/Work-Fort/Adjutant/acp/internal/hook"
)

const (
	// maxWorkerReprompts is how often a worker that ended its turn without
	// handing in its work item is told to continue.
	maxWorkerReprompts = 5
	// backgroundPoll is how often the running background tasks are checked.
	backgroundPoll = 250 * time.Millisecond
	// selfTurnGrace is how long after its last background task ended the agent
	// may take to start a turn by itself.
	selfTurnGrace = 3 * time.Second
)

// awaitSelfTurn waits while the agent has background tasks, for at most limit.
// It returns true as soon as the agent started a turn by itself, and false if
// there is nothing (more) to wait for.
func awaitSelfTurn(ctx context.Context, client *acpclient.Client, limit time.Duration) bool {
	if client.SelfTurnPending() {
		return true
	}
	if len(client.BackgroundTasks()) == 0 {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	tick := time.NewTicker(backgroundPoll)
	defer tick.Stop()
	lastBusy := time.Now()
	for {
		select {
		case <-ctx.Done():
			return client.SelfTurnPending()
		case <-client.SelfTurnStarted():
		case <-tick.C:
		}
		switch {
		case client.SelfTurnPending():
			return true
		case len(client.BackgroundTasks()) > 0:
			lastBusy = time.Now()
		case time.Since(lastBusy) >= selfTurnGrace:
			return false
		}
	}
}

// runningTasks describes the agent's background tasks for a prompt.
func runningTasks(client *acpclient.Client) []string {
	var out []string
	for i, t := range client.BackgroundTasks() {
		if i == maxListedTasks {
			break
		}
		line := taskField(t.Name) + " (" + taskField(t.Type) + ")"
		if t.OutputFile != "" {
			line += ", output: " + taskField(t.OutputFile)
		}
		out = append(out, line)
	}
	return out
}

// workerTurnStatus is acpTurnStatus for a worker, whose turns are cancelled
// when the worker timeout (work) ends.
func workerTurnStatus(ctx, work context.Context, err error) string {
	if err != nil && ctx.Err() == nil && work.Err() != nil {
		return hook.StatusTimeout
	}
	return acpTurnStatus(ctx, err, false)
}

// errStoppedWaiting ends the wait for background tasks at the warning or at
// the time limit. The agent is not in a turn then.
var errStoppedWaiting = errors.New("stopped waiting for background tasks")

// sessionKept tells whether the session can be prompted again after a turn
// that ended with err: the agent stopped the cancelled turn, or there was none.
func sessionKept(err error) bool {
	return err == nil || errors.Is(err, acpclient.ErrPromptCancelled) || errors.Is(err, errStoppedWaiting)
}
