// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/drain"
	"github.com/Work-Fort/Adjutant/native/internal/flowclient"
	"github.com/Work-Fort/Adjutant/native/internal/gitauthor"
	"github.com/Work-Fort/Adjutant/native/internal/guard"
	"github.com/Work-Fort/Adjutant/native/internal/handinreport"
	"github.com/Work-Fort/Adjutant/native/internal/hold"
	"github.com/Work-Fort/Adjutant/native/internal/jobs"
	"github.com/Work-Fort/Adjutant/native/internal/loop"
	"github.com/Work-Fort/Adjutant/native/internal/spawn"
	"github.com/Work-Fort/Adjutant/native/internal/toolsock"
	"github.com/Work-Fort/Adjutant/native/internal/watch"
	"github.com/Work-Fort/Adjutant/native/internal/worker"
	"github.com/Work-Fort/Adjutant/native/internal/workrecord"
	"github.com/Work-Fort/Adjutant/native/internal/wrapup"
)

// workerAuthor is the git author of a worker. If the VM has none (no
// GIT_AUTHOR_*/GIT_COMMITTER_* variable and no user.name/user.email that git
// reads in cfg.Workspace), its Env makes the bash tool commit as cfg.AgentName
// (ADJUTANT_AGENT_NAME, such as "pylon-dev"), never as the Hive display name
// (such as "Pylon Dev"), so that the first commit does not fail.
func workerAuthor(ctx context.Context, cfg config.Config, bashEnv []string) gitauthor.Author {
	a := gitauthor.Resolve(ctx, cfg.Workspace, cfg.AgentName, spawn.ToolEnv(bashEnv...))
	if len(a.Env) > 0 {
		log.Printf("adjutant-native: worker: no git author configured; committing as %s <%s>", a.Name, a.Email)
	}
	return a
}

// workerJobs are the background jobs (`adjutant bg`) of a one-shot worker.
type workerJobs struct {
	manager *jobs.Manager
	notices *watch.BurstInbox
	srv     *toolsock.Server
	drain   *drain.Server
}

// openWorkerJobs makes background jobs available until Close. The control
// socket refuses to drain a worker. With remote, the commands run in the tool VM.
func openWorkerJobs(cfg config.Config, env []string, record *workrecord.Recorder, remote *workerToolVM, logf func(string, ...any)) *workerJobs {
	w := &workerJobs{notices: watch.OpenBurstInbox(filepath.Join(cfg.StateDir, watch.PendingJobsFile), logf)}
	opts := jobs.Options{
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
		// The agent chooses the names, and Flow keeps the log.
		LogIDsOnly: true,
	}
	if remote != nil {
		opts.Run, opts.Refuse = remote.Run, holdGate.Refusal
	}
	w.manager = jobs.Open(opts)
	var err error
	w.srv, err = serveToolSocket(cfg, map[string]toolsock.Handler{jobs.Action: w.manager.Handle})
	if err != nil {
		logf("background jobs unavailable: tool socket: %v", err)
	}
	// The drain socket only refuses: a worker is not drained.
	if w.drain, err = drain.Serve(cfg.DrainSocket, nil, drain.WorkerRefusal, nil); err != nil {
		logf("drain control unavailable: %v", err)
	}
	return w
}

func (w *workerJobs) Close() {
	w.srv.Close()
	w.drain.Close()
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

// label names the report of a worker that reached a limit.
func label(limit *loop.TurnLimitError) string {
	if limit != nil {
		return "Turn-limit"
	}
	return "Timeout"
}

// maxWorkerReprompts is how often a worker that ended its turn without handing
// in its work item is told to continue.
const maxWorkerReprompts = 5

// runFlowWorker runs a one-shot prompt that belongs to a Flow work item. An
// empty prompt means the item itself, fetched with the flow CLI. turn runs one
// turn of the conversation. The exit code is 0 once the item was
// handed in, or on SIGTERM/SIGINT teardown, worker.ExitSignIn if the provider
// refused the credentials, and 1 on any other failure. The agent's last answer
// is only in the record: Flow also keeps stdout, where nothing would filter it.
// setNotice registers what the agent is told before its next model call.
// setHold registers what refuses a bash command (a hand-in held for Sharkfin
// messages). rotation waits for a replaced key file after a refused sign-in.
// reporter delivers the hand-in report (nil: none). author is the
// git author the runner saves the workspace as. remote is the VM of the tools
// (nil: they run beside the runner).
func runFlowWorker(ctx context.Context, cfg config.Config, itemID, prompt, model string, author gitauthor.Author, background *workerJobs, remote *workerToolVM, record *workrecord.Recorder, trace *flowclient.Trace, reporter *handinreport.Sender, rotation *signInRotation, turn func(context.Context, string) (string, error), setNotice func(func(int) string), setHold func(func(string) string)) int {
	logf := func(format string, args ...any) { log.Printf("adjutant-native: worker: "+format, args...) }
	tpl := cfg.FlowTemplate
	flowOpts := worker.Options{
		FlowBin:    cfg.FlowBin,
		WorkItemID: itemID,
		InstanceID: cfg.FlowInstanceID,
		Attempts:   cfg.FlowRetryAttempts,
		Interval:   cfg.FlowRetryInterval,
		Logf:       logf,
	}
	var startStep, itemBranch string
	saveWork := wrapup.Save
	// The current branch: itemBranch is written by the worker's goroutine.
	pending := func() bool { return wrapup.Pending(context.Background(), cfg.Workspace, "", nil) }
	if remote != nil {
		saveWork, pending = remote.save, nil // only the tool VM knows
	}
	// A stop signal before the hand-in saves the work that is left, once the
	// turn has ended, on a context of its own (shutdown).
	saver := &stopSaver{
		Timeout: cfg.StopSaveTimeout,
		NoGit:   tpl.NoGit,
		HandedIn: func(ctx context.Context) (bool, error) {
			step, err := worker.CurrentStep(ctx, flowOpts)
			return err == nil && tpl.HandedIn(startStep, step), err
		},
		Prepare: background.Close, // no job may change the workspace while it is saved
		Save: func(ctx context.Context, timeout time.Duration) wrapup.Result {
			return saveWork(ctx, wrapup.Options{Stop: true, Timeout: timeout, Dir: cfg.Workspace, ItemID: itemID, Branch: itemBranch, Secret: record.Secret, Name: author.Name, Email: author.Email})
		},
		Receipt: receiptWriter(cfg.CheckpointReceiptFile, itemID, record.Filter, logf),
		Note: func(line string) {
			logf("%s", record.Filter(line))
			record.Note(line)
		},
		Pending: pending,
		Logf:    logf,
	}
	// Flow stops the worker right after the hand-in, usually in the middle of a
	// turn. Everything after the signal can take longer than the time that is
	// left, so the record waits only for the stop save, and at most its grace.
	defer context.AfterFunc(ctx, func() {
		if grace := saver.Grace(); grace > 0 {
			time.AfterFunc(grace, record.Finish)
			return
		}
		record.Finish()
	})()
	// Mentions of the worker's Sharkfin identity and its direct messages wait
	// for the end of each turn. The follower ends with the worker.
	follower := startWorkerFollower(ctx, cfg, itemID)
	defer follower.Stop()
	// While messages wait, the hand-in is refused with them, so that the agent
	// answers them before Flow stops the worker.
	// report delivers the hand-in report once per hand-in; label says which.
	report := func(label string) {
		if reporter == nil {
			return
		}
		if how := reporter.Deliver(ctx, record.Report(label)); how != "" {
			logf("delivered the hand-in report (%s)", how)
		}
	}
	var allowed func()
	if reporter != nil {
		allowed = func() { report("Hand-in report") }
	}
	handInCtx := ctx // the worker's time limit, once it runs
	if gate := watch.NewLatchedHandInGate(follower, holdGate.Refusal, logf, allowed); gate != nil || remote != nil {
		setHold(func(command string) string {
			if !guard.RunsTransition(command, tpl.HandIn) {
				return ""
			}
			if remote != nil {
				if text := remote.handIn(handInCtx, flowOpts, record, logf); text != "" || gate == nil {
					return text
				}
			}
			return gate.Hold()
		})
		defer setHold(nil)
	}
	// messages are the waiting messages that no turn has taken yet.
	messages := ""
	takeMessages := func(handedIn bool) string {
		msgs, dropped := follower.Take()
		if text := watch.FormatMessages(follower.Identity(), follower.WorkItemID(), msgs, dropped, handedIn); text != "" {
			logf("giving the agent %d Sharkfin message(s)", len(msgs))
			messages = strings.TrimSpace(messages + "\n\n" + text)
		}
		return messages
	}
	// exit prints the record and stops the jobs first, so that the reason is the
	// last log line.
	exit := func(code int, format string, args ...any) int {
		record.Finish()
		background.Close()
		logf(format, args...)
		return code
	}
	shutdown := func() int {
		if startStep != "" { // the agent has started
			saver.Run()
		}
		return exit(0, "stopped by a shutdown signal (normal after a hand-in); work item %s", itemID)
	}
	// Both limits end normal work. The last burst runs directly, never
	// through the recovery path, even if it also exhausts its iterations.
	finishLimit := func(limit *loop.TurnLimitError) int {
		if ctx.Err() != nil {
			return shutdown()
		}
		setNotice(nil)
		cause := fmt.Sprintf("worker timeout (%s)", cfg.WorkerTimeout)
		if limit != nil {
			cause = fmt.Sprintf("worker turn limit (%d)", limit.Limit)
		}
		record.Note(cause + " exceeded")
		if cfg.WorkerWrapup > 0 {
			logf("%s reached; giving the agent a last turn of at most %s to save its work", cause, cfg.WorkerWrapup)
			wrapCtx, cancelWrap := context.WithTimeout(ctx, cfg.WorkerWrapup)
			record.TurnStarted()
			text := wrapup.Prompt
			if limit != nil {
				text = wrapup.TurnLimitPrompt(tpl.NoGit)
			} else if tpl.NoGit {
				text = wrapup.PromptNoGit
			}
			setHold(func(command string) string {
				if guard.RunsTransition(command, tpl.HandIn) {
					return "This last turn is only for saving progress. Do not hand in."
				}
				return ""
			})
			defer setHold(nil)
			_, err := turn(wrapCtx, text)
			record.TurnEnded(err == nil)
			cancelWrap()
			if ctx.Err() != nil {
				return shutdown()
			}
			if err != nil {
				logf("the last turn did not end by itself: %s", record.Filter(err.Error()))
			}
		}
		if cfg.WorkerWrapup > 0 && !tpl.NoGit {
			background.Close() // no job may change the workspace while it is saved
			res := saveWork(ctx, wrapup.Options{TurnLimit: limit != nil, Dir: cfg.Workspace, ItemID: itemID, Branch: itemBranch, Secret: record.Secret, Name: author.Name, Email: author.Email})
			if ctx.Err() != nil {
				return shutdown()
			}
			line := res.RecordLine()
			logf("%s", record.Filter(line))
			record.Note(line)
		} else if !tpl.NoGit {
			record.Note(wrapup.SaveOff)
		}
		report(fmt.Sprintf("%s report: the %s was exceeded and the item was NOT handed in", label(limit), cause))
		return exit(1, "%s exceeded; work item %s was NOT handed in", cause, itemID)
	}

	var err error
	if prompt == "" {
		var wc worker.Context
		wc, err = worker.FetchContext(ctx, flowOpts)
		if err == nil {
			trace.Start("native", cfg.Provider, model, wc.Item.Title+"\n"+wc.Item.Description)
		}
		wc.Template = tpl
		if err == nil {
			wc.Attachments, wc.AttachmentsUnavailable = itemAttachments(ctx, wc.Item.ID, logf)
		}
		startStep, prompt = wc.Item.CurrentStepID, worker.FormatPrompt(wc)
		itemBranch, _ = wc.Item.Fields["combine_branch"].(string)
		if err == nil {
			cfg.WorkerTimeout = itemTimeout(cfg.WorkerTimeout, wc.Item, time.Now(), logf)
		}
	} else {
		startStep, err = worker.CurrentStep(ctx, flowOpts)
	}
	if ctx.Err() != nil {
		return shutdown()
	}
	if err != nil {
		return exit(1, "fetch work item %s failed: %v", itemID, err)
	}
	logf("executing work item %s (step=%s, timeout=%s)", itemID, startStep, wrapup.LimitText(cfg.WorkerTimeout))
	if follower != nil {
		prompt = watch.FollowerNote(follower.Identity()) + "\n\n" + prompt
	}

	// One time limit for the whole worker, however many turns it takes, or none.
	// The agent is warned before the limit: before its next model call, or
	// with its next prompt.
	limits := startLimits(ctx, cfg.WorkerTimeout)
	defer limits.Cancel()
	workCtx, warnCtx, warner := limits.Work, limits.Warn, limits.Warner
	warner.NoGit = tpl.NoGit
	handInCtx = workCtx
	if deadline := warner.Deadline(); !deadline.IsZero() {
		prompt = strings.TrimRight(prompt, "\n") + "\n\n" + wrapup.DeadlineNote(deadline)
	}
	setNotice(func(completed int) string {
		text := warner.Take()
		if text != "" {
			logf("80%% of the worker timeout (%s) passed; warning the agent", cfg.WorkerTimeout)
		}
		// Leave ceil(20%) of the budget, including the upcoming call.
		remaining := cfg.MaxTurns - completed
		if cfg.MaxTurns > 0 && remaining == 1+(cfg.MaxTurns-1)/5 {
			checkpoint := "Commit and push your progress to the item's branch now."
			if tpl.NoGit {
				checkpoint = "Save your progress now as the work item directs."
			}
			warning := fmt.Sprintf("Model calls remaining in this burst: %d (including this call). %s Hand in only if the work is done.", remaining, checkpoint)
			logf("turn limit (%d): warning the agent with %d calls remaining", cfg.MaxTurns, remaining)
			text = strings.TrimSpace(text + "\n\n" + warning)
		}
		return text
	})
	defer setNotice(nil)
	// answerMessages gives the agent the waiting messages in turns of their
	// own before the worker exits, checking for new ones after each turn, for
	// at most maxMessageRounds turns and within the worker timeout.
	answerMessages := func() {
		for round := 1; ; round++ {
			text := takeMessages(true)
			if text == "" {
				return
			}
			if round > maxMessageRounds || workCtx.Err() != nil {
				logf("exiting with Sharkfin messages the agent did not get (after %d turn(s) for them)", round-1)
				return
			}
			logf("giving the agent a turn to answer its Sharkfin messages before exiting (%d/%d)", round, maxMessageRounds)
			record.TurnStarted()
			_, err := turn(workCtx, text)
			record.TurnEnded(err == nil)
			messages = ""
			if err != nil {
				if ctx.Err() == nil {
					logf("the turn for Sharkfin messages failed: %s", record.Filter(err.Error()))
				}
				return
			}
		}
	}
	for reprompts := 0; ; {
		// A pause: the turn starts after it, or not at all if the time is up.
		if err := holdWait(workCtx, "worker turn"); errors.Is(err, hold.ErrReleased) && !errors.Is(err, hold.ErrResumed) {
			return exit(1, "turn failed; work item %s was NOT handed in: %s", itemID, record.Filter(err.Error()))
		}
		if warner.Due() {
			logf("80%% of the worker timeout (%s) passed; warning the agent", cfg.WorkerTimeout)
		}
		prompt = warner.Add(strings.TrimSpace(takeMessages(false) + "\n\n" + prompt))
		messages = "" // a failed turn ends the worker, or is retried with the same prompt
		record.TurnStarted()
		answer, err := turn(workCtx, prompt)
		record.TurnEnded(err == nil)
		if ctx.Err() != nil {
			return shutdown()
		}
		step, stepErr := worker.CurrentStep(ctx, flowOpts)
		var limit *loop.TurnLimitError
		switch {
		case ctx.Err() != nil:
			return shutdown()
		case stepErr == nil && tpl.HandedIn(startStep, step):
			if err == nil {
				trace.Finish(answer)
				answerMessages()
				if ctx.Err() != nil {
					return shutdown()
				}
			}
			return exit(0, "work item %s handed in (step %s -> %s); exiting", itemID, startStep, step)
		case errors.Is(workCtx.Err(), context.DeadlineExceeded):
			return finishLimit(nil)
		case errors.As(err, &limit):
			return finishLimit(limit)
		case stoppedByHive(err):
			logf("turn cancelled by an emergency stop; starting again once agents are resumed")
			rotation.withdraw() // what the model has not seen is in prompt again
			if !strings.HasPrefix(prompt, emergencyStopNotice) {
				prompt = emergencyStopNotice + "\n\n" + prompt
			}
			continue
		case failureReason(err) == drain.ReasonSignIn:
			if again, ok := rotation.next(workCtx, cfg, prompt); ok {
				prompt = again
				continue
			}
			if ctx.Err() != nil {
				return shutdown()
			}
			record.Finish()
			// The last line has no provider output.
			logf("the provider answered: %s", record.Filter(healthDetail(cfg, err)))
			return exit(worker.ExitSignIn, "the provider rejected the sign-in or API key; work item %s was NOT handed in; exiting with code %d", itemID, worker.ExitSignIn)
		case failureReason(err) == drain.ReasonProviderLimit:
			// Flow can give the work item to a worker on another account.
			record.Finish()
			// The last line has no provider output.
			logf("the provider answered: %s", record.Filter(healthDetail(cfg, err)))
			return exit(worker.ExitLimitReached, "the provider's rate limit or quota is used up; work item %s was NOT handed in; exiting with code %d", itemID, worker.ExitLimitReached)
		case err != nil:
			return exit(1, "turn failed; work item %s was NOT handed in: %s", itemID, record.Filter(err.Error()))
		case stepErr != nil:
			return exit(1, "cannot tell whether work item %s was handed in; exiting with an error: %v", itemID, stepErr)
		}

		// The result of a background job is what the agent waits for, so it
		// does not count as a reminder.
		if n := len(background.manager.Running()); n > 0 {
			logf("turn ended with %d background job(s) running; waiting for a result (at most %s)", n, cfg.WorkerTaskWait)
		}
		waitCtx := workCtx
		if !warner.Sent() {
			waitCtx = warnCtx // the agent is warned at once
		}
		notices, running := background.await(waitCtx, cfg.WorkerTaskWait)
		switch {
		case ctx.Err() != nil:
			return shutdown()
		case workCtx.Err() != nil:
			return finishLimit(nil)
		case notices != "":
			prompt = notices
			continue
		case len(running) > 0 && !warner.Sent() && warnCtx.Err() != nil:
			prompt = "" // the jobs still run: only the warning, which is not a reminder
			continue
		case reprompts == maxWorkerReprompts:
			answerMessages()
			if ctx.Err() != nil {
				return shutdown()
			}
			return exit(1, "work item %s was NOT handed in: still at step %s after %d reminders; exiting with an error", itemID, step, reprompts)
		}
		reprompts++
		logf("turn ended but work item %s is still at step %s; prompting the agent to continue (%d/%d)", itemID, step, reprompts, maxWorkerReprompts)
		prompt = tpl.ContinuePrompt(itemID, step, reprompts, maxWorkerReprompts, running)
	}
}

// maxMessageRounds bounds the turns a worker gets to answer Sharkfin messages
// after its work item turn, before it exits.
const maxMessageRounds = 5

// startWorkerFollower starts following the Sharkfin messages for the worker's
// own identity, the one its sharkfin CLI uses. Without one, it logs that and
// returns nil. It never uses the role handle (ADJUTANT_SHARKFIN_HANDLE).
func startWorkerFollower(ctx context.Context, cfg config.Config, itemID string) *watch.Follower {
	// The agent runs its sharkfin CLI in the workspace: look there first, so
	// that the follower listens as the identity the agent sends as.
	cwd, _ := os.Getwd()
	identity, source := watch.WorkerIdentity(os.Getenv, cfg.Workspace, cwd)
	if identity == "" {
		log.Printf("adjutant-native: worker: no Sharkfin identity found (SHARKFIN_IDENTITY, .sharkfin/config.yaml, SHARKFIN_CLIENT_CERT); Sharkfin mentions are not followed")
		return nil
	}
	log.Printf("adjutant-native: worker: following Sharkfin mentions of @%s and direct messages (identity from %s)", identity, source)
	return watch.StartFollower(ctx, watch.FollowerOptions{
		SharkfinBin: cfg.SharkfinBin,
		Identity:    identity,
		Dir:         cfg.Workspace,
		WorkItemID:  itemID,
		Logf: func(format string, args ...any) {
			log.Printf("adjutant-native: worker: "+format, args...)
		},
	})
}
