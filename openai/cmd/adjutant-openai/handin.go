// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"path/filepath"
	"strings"
	"time"

	"github.com/Work-Fort/Adjutant/openai/internal/config"
	"github.com/Work-Fort/Adjutant/openai/internal/drain"
	"github.com/Work-Fort/Adjutant/openai/internal/jobs"
	"github.com/Work-Fort/Adjutant/openai/internal/watch"
	"github.com/Work-Fort/Adjutant/openai/internal/worker"
	"github.com/Work-Fort/Adjutant/openai/internal/workrecord"
)

// workerJobs are the background jobs (`adjutant bg`) of a one-shot worker.
type workerJobs struct {
	manager *jobs.Manager
	notices *watch.BurstInbox
	srv     *drain.Server
}

// openWorkerJobs makes background jobs available until Close. The control
// socket refuses to drain a worker.
func openWorkerJobs(cfg config.Config, env []string, record *workrecord.Recorder, logf func(string, ...any)) *workerJobs {
	w := &workerJobs{notices: watch.OpenBurstInbox(filepath.Join(cfg.StateDir, watch.PendingJobsFile), logf)}
	w.manager = jobs.Open(jobs.Options{
		StateDir:    cfg.StateDir,
		Workspace:   cfg.Workspace,
		Env:         env,
		MaxJobs:     cfg.BgMaxJobs,
		Timeout:     cfg.BgTimeout,
		MaxTimeout:  cfg.BgMaxTimeout,
		LogMaxBytes: int64(cfg.BgLogMaxBytes),
		Notify:      w.notices.Push,
		Started:     func(j jobs.Job) { record.Command(jobRecordID(j), j.Command) },
		Ended:       func(j jobs.Job) { recordJob(record, j) },
		Logf:        logf,
	})
	var err error
	w.srv, err = drain.Serve(cfg.DrainSocket, nil, drain.WorkerRefusal, map[string]drain.Handler{jobs.Action: w.manager.Handle})
	if err != nil {
		logf("background jobs unavailable: %v", err)
	}
	return w
}

func (w *workerJobs) Close() {
	w.srv.Close()
	w.manager.Close()
}

// await waits while jobs are running, for at most limit, and returns the
// notices of those that ended. Without any it returns "" and the jobs that
// are still running.
func (w *workerJobs) await(ctx context.Context, limit time.Duration) (notices string, running []string) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	tick := time.NewTicker(time.Second) // a cancelled job gives no notice
	defer tick.Stop()
	for {
		// In this order: a job queues its notice before it stops running.
		running = w.manager.Running()
		if notices = w.notices.Drain(); notices != "" || len(running) == 0 || ctx.Err() != nil {
			return notices, running
		}
		select {
		case <-ctx.Done():
		case <-w.notices.Notify():
		case <-tick.C:
		}
	}
}

// maxWorkerReprompts is how often a worker that ended its turn without handing
// in its work item is told to continue.
const maxWorkerReprompts = 5

// runFlowWorker runs a one-shot prompt that belongs to a Flow work item. An
// empty prompt means the item itself, fetched with the flow CLI. turn runs one
// turn of the conversation. The exit code is 0 once the item was
// handed in, or on SIGTERM/SIGINT teardown, worker.ExitSignIn if the provider
// refused the credentials, and 1 on any other failure. The agent's last answer
// goes to stdout.
func runFlowWorker(ctx context.Context, cfg config.Config, itemID, prompt string, background *workerJobs, record *workrecord.Recorder, stdout io.Writer, turn func(context.Context, string) (string, error)) int {
	logf := func(format string, args ...any) { log.Printf("adjutant-openai: worker: "+format, args...) }
	flowOpts := worker.Options{
		FlowBin:    cfg.FlowBin,
		WorkItemID: itemID,
		InstanceID: cfg.FlowInstanceID,
		Attempts:   cfg.FlowRetryAttempts,
		Interval:   cfg.FlowRetryInterval,
		Logf:       logf,
	}
	// Flow stops the worker right after the hand-in, usually in the middle of a
	// turn. Everything after the signal can take longer than the time that is
	// left, so the record does not wait for it.
	defer context.AfterFunc(ctx, record.Finish)()
	// exit prints the record and stops the jobs first, so that the reason is the
	// last log line.
	exit := func(code int, format string, args ...any) int {
		record.Finish()
		background.Close()
		logf(format, args...)
		return code
	}
	shutdown := func() int {
		return exit(0, "shutdown signal received; stopping without having seen work item %s handed in", itemID)
	}
	timedOut := func() int {
		return exit(1, "worker timeout (%s) exceeded; work item %s was NOT handed in", cfg.WorkerTimeout, itemID)
	}

	var startStep string
	var err error
	if prompt == "" {
		var wc worker.Context
		wc, err = worker.FetchContext(ctx, flowOpts)
		startStep, prompt = wc.Item.CurrentStepID, worker.FormatPrompt(wc)
	} else {
		startStep, err = worker.CurrentStep(ctx, flowOpts)
	}
	if ctx.Err() != nil {
		return shutdown()
	}
	if err != nil {
		return exit(1, "fetch work item %s failed: %v", itemID, err)
	}
	logf("executing work item %s (step=%s, timeout=%s)", itemID, startStep, cfg.WorkerTimeout)

	lastReply := ""
	defer func() {
		if lastReply != "" {
			_, _ = fmt.Fprintln(stdout, lastReply)
		}
	}()

	// One time limit for the whole worker, however many turns it takes.
	workCtx, cancel := context.WithTimeout(ctx, cfg.WorkerTimeout)
	defer cancel()
	for reprompts := 0; ; {
		record.TurnStarted()
		reply, err := turn(workCtx, prompt)
		record.TurnEnded(err == nil)
		if reply = strings.TrimSpace(reply); reply != "" {
			lastReply = reply
		}
		if ctx.Err() != nil {
			return shutdown()
		}
		step, stepErr := worker.CurrentStep(ctx, flowOpts)
		switch {
		case ctx.Err() != nil:
			return shutdown()
		case stepErr == nil && worker.HandedIn(startStep, step):
			return exit(0, "work item %s handed in (step %s -> %s); exiting", itemID, startStep, step)
		case errors.Is(workCtx.Err(), context.DeadlineExceeded):
			return timedOut()
		case failureReason(err) == drain.ReasonSignIn:
			record.Finish()
			// The last line has no provider output.
			logf("the provider answered: %s", healthDetail(cfg, err))
			return exit(worker.ExitSignIn, "the provider rejected the sign-in or API key; work item %s was NOT handed in; exiting with code %d", itemID, worker.ExitSignIn)
		case err != nil:
			return exit(1, "turn failed; work item %s was NOT handed in: %v", itemID, err)
		case stepErr != nil:
			return exit(1, "cannot tell whether work item %s was handed in; exiting with an error: %v", itemID, stepErr)
		}

		// The result of a background job is what the agent waits for, so it
		// does not count as a reminder.
		if n := len(background.manager.Running()); n > 0 {
			logf("turn ended with %d background job(s) running; waiting for a result (at most %s)", n, cfg.WorkerTaskWait)
		}
		notices, running := background.await(workCtx, cfg.WorkerTaskWait)
		switch {
		case ctx.Err() != nil:
			return shutdown()
		case workCtx.Err() != nil:
			return timedOut()
		case notices != "":
			prompt = notices
			continue
		case reprompts == maxWorkerReprompts:
			return exit(1, "work item %s was NOT handed in: still at step %s after %d reminders; exiting with an error", itemID, step, reprompts)
		}
		reprompts++
		logf("turn ended but work item %s is still at step %s; prompting the agent to continue (%d/%d)", itemID, step, reprompts, maxWorkerReprompts)
		prompt = worker.ContinuePrompt(itemID, step, reprompts, maxWorkerReprompts, running)
	}
}
