// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/gitauthor"
	"github.com/Work-Fort/Adjutant/native/internal/hold"
	"github.com/Work-Fort/Adjutant/native/internal/toolvm"
	"github.com/Work-Fort/Adjutant/native/internal/worker"
	"github.com/Work-Fort/Adjutant/native/internal/workrecord"
	"github.com/Work-Fort/Adjutant/native/internal/wrapup"
)

// toolVMReady is how long a new tool VM may take to boot.
const toolVMReady = 3 * time.Minute

// workerToolVM is the tool VM of a worker and the runner's clone that its work
// goes through. nil: the tools run beside the runner.
type workerToolVM struct {
	*toolvm.VM
	repo  toolvm.Repo
	noGit bool
}

func newWorkerToolVM(vm *toolvm.VM, cfg config.Config, bashEnv []string, author gitauthor.Author) *workerToolVM {
	if vm == nil {
		return nil
	}
	return &workerToolVM{VM: vm, noGit: cfg.FlowTemplate.NoGit, repo: toolvm.Repo{
		Dir: cfg.Workspace, Env: bashEnv,
		TempDir: toolHelperDir(cfg.StateDir), TempMode: toolFileMode(),
		Name: author.Name, Email: author.Email,
	}}
}

// prepare waits for the VM and fills its workspace. A hold or pause makes it
// wait, and an emergency stop makes it start again after the resume.
func (w *workerToolVM) prepare(ctx context.Context) error {
	for {
		if err := holdWait(ctx, "tool VM"); errors.Is(err, hold.ErrReleased) && !errors.Is(err, hold.ErrResumed) {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		err := w.WaitReady(ctx, toolVMReady)
		if err == nil && !w.noGit {
			err = w.Fill(ctx, w.repo)
		}
		if err == nil || !holdGate.Closed() && !stoppedByHive(err) {
			return err
		}
	}
}

// handIn pushes the work to the item's branch before the hand-in command runs.
// It returns why the command must not run, or "".
func (w *workerToolVM) handIn(ctx context.Context, opts worker.Options, record *workrecord.Recorder, logf func(string, ...any)) string {
	if w.noGit {
		return ""
	}
	refuse := func(format string, args ...any) string {
		text := record.Filter(fmt.Sprintf(format, args...))
		logf("hand-in not run: %s", text)
		return "error: the hand-in was not run, and nothing was handed in: " + text
	}
	if why := holdGate.Refusal(); why != "" {
		return refuse("%s", why)
	}
	wc, err := worker.FetchContext(ctx, opts)
	if err != nil {
		return refuse("the item's combine_branch cannot be read: %v", err)
	}
	branch, _ := wc.Item.Fields["combine_branch"].(string)
	base, _ := wc.Item.Fields["base_branch"].(string)
	switch branch = strings.TrimSpace(branch); branch {
	case "":
		return refuse("the item has no combine_branch, to which the runner pushes your commits. Set it (`flow items update %s --fields-patch '{\"combine_branch\":\"<branch>\"}'`), then run the hand-in again", opts.WorkItemID)
	case strings.TrimSpace(base), "master", "main":
		return refuse("combine_branch is %s, not a branch of its own", branch)
	}
	repo := w.repo
	repo.Secret = record.Secret
	p, err := w.TakeAndPush(ctx, repo, toolvm.TakeOptions{Branch: branch, PushClean: true})
	if err != nil {
		return refuse("the runner could not push your commits to %s: %v", branch, err)
	}
	line := fmt.Sprintf("the runner pushed the tool VM's commits: branch %s, commit %.12s", branch, p.Commit)
	logf("%s", record.Filter(line))
	record.Note(line)
	return ""
}

// save is wrapup.Save for the work in the tool VM, also what is not committed.
func (w *workerToolVM) save(ctx context.Context, opts wrapup.Options) wrapup.Result {
	if opts.Timeout <= 0 {
		opts.Timeout = wrapup.SaveTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()
	repo := w.repo
	repo.Secret = opts.Secret
	branch := "wip/" + opts.ItemID
	p, err := w.TakeAndPush(ctx, repo, toolvm.TakeOptions{
		Branch: branch, Snapshot: fmt.Sprintf("wip(%s): auto-save from the tool VM", opts.ItemID),
	})
	res := wrapup.Result{Clean: err == nil && p.Clean, Pushed: p.Pushed, Branch: branch}
	switch {
	case p.Pushed:
		res.Commit, res.FullCommit = fmt.Sprintf("%.12s", p.Commit), p.Commit
	case err != nil && ctx.Err() != nil:
		res.Reason = fmt.Sprintf("it took longer than %s", opts.Timeout)
	case err != nil:
		res.Reason = err.Error()
	}
	return res
}
