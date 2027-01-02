// SPDX-License-Identifier: Apache-2.0

// Package wrapup is what a Flow worker does as its time limit comes: the
// warning before it, the prompt of the last turn, and the runner's own save of
// the work that is left in the workspace.
//
// The modules are separate, so each has its own copy of this package.
package wrapup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"
	"sync"
	"time"
)

// EnvName is the variable with the time of the last turn; 0 turns it and the
// runner's save off.
const EnvName = "ADJUTANT_WORKER_WRAPUP"

// WarnShare is the part of the time limit after which the agent is warned.
const WarnShare = 0.8

// Prompt is the last turn, after the time limit.
const Prompt = "Time is up. " + savePrompt
const savePrompt = "Commit and push what you have to the item's branch now, and say in one or two sentences what is left. Do not hand in."

// PromptNoGit is Prompt for a work item without a git repository.
const PromptNoGit = "Time is up. " + deliverPrompt
const deliverPrompt = "Deliver what you have now, the way the work item says, and say in one or two sentences what is left. Do not hand in."

// TurnLimitPrompt asks for a checkpoint after the burst budget runs out.
func TurnLimitPrompt(noGit bool) string {
	if noGit {
		return "Turn limit reached. " + deliverPrompt
	}
	return "Turn limit reached. " + savePrompt
}

// Warning is what the agent is told when left is what remains of its time.
func Warning(left time.Duration) string {
	return warning(left, "Commit and push your work to the item's branch now.")
}

// WarningNoGit is Warning for a work item without a git repository.
func WarningNoGit(left time.Duration) string {
	return warning(left, "Deliver your work now, the way the work item says: everything left in this VM is lost.")
}

func warning(left time.Duration, save string) string {
	n := max(1, int(math.Round(left.Minutes())))
	unit := "minutes"
	if n == 1 {
		unit = "minute"
	}
	return fmt.Sprintf("About %d %s left before this worker is stopped. %s Hand in only if the work is done.", n, unit, save)
}

// FinishBy names the time the worker is stopped, as an ISO 8601 time in UTC.
func FinishBy(deadline time.Time) string {
	return "Finish by " + deadline.UTC().Format(time.RFC3339) + "."
}

// DeadlineNote is the part of the first prompt of a worker that says when it is
// stopped.
func DeadlineNote(deadline time.Time) string {
	return "## Deadline\n\n" + FinishBy(deadline) + " This worker is stopped at that time, whatever its state: save your work as you go, and hand in only when the work is done.\n"
}

// MinItemLimit is the least time a worker gets when the time budget of its
// work item is shorter.
const MinItemLimit = 5 * time.Minute

// Limit is the time limit of a worker that starts at start: limit (0:
// unlimited), or less if the deadline of its work item comes earlier (zero:
// none), but at least MinItemLimit unless limit is less.
func Limit(limit time.Duration, start, deadline time.Time) time.Duration {
	if deadline.IsZero() {
		return limit
	}
	item := max(deadline.Sub(start), MinItemLimit)
	if limit <= 0 {
		return item
	}
	return min(limit, item)
}

// LimitText is a time limit for the log: "unlimited" if there is none.
func LimitText(limit time.Duration) string {
	if limit <= 0 {
		return "unlimited"
	}
	return limit.String()
}

// Warner gives the warning once, as soon as it is due. It is safe for
// concurrent use.
type Warner struct {
	// NoGit gives WarningNoGit. It must be set before the first use.
	NoGit bool
	// Now is the clock, replaced by tests before the first use.
	Now func() time.Time

	at, deadline time.Time

	mu   sync.Mutex
	sent bool
}

// NewWarner warns at WarnShare of limit from start. limit is the time limit;
// without one (0) the Warner never warns, and its Deadline is zero.
func NewWarner(start time.Time, limit time.Duration) *Warner {
	if limit <= 0 {
		return &Warner{Now: time.Now, sent: true}
	}
	return &Warner{Now: time.Now, at: start.Add(time.Duration(float64(limit) * WarnShare)), deadline: start.Add(limit)}
}

// At is when the warning is due, zero without a time limit.
func (w *Warner) At() time.Time { return w.at }

// Due tells whether the warning is due and was not given yet.
func (w *Warner) Due() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return !w.sent && !w.Now().Before(w.at)
}

// Take returns the warning if it is due and was not given yet, and "" otherwise.
func (w *Warner) Take() string {
	if w == nil {
		return ""
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	now := w.Now()
	if w.sent || now.Before(w.at) {
		return ""
	}
	w.sent = true
	if w.NoGit {
		return WarningNoGit(w.deadline.Sub(now)) + " " + FinishBy(w.deadline)
	}
	return Warning(w.deadline.Sub(now)) + " " + FinishBy(w.deadline)
}

// Deadline is when the worker is stopped, zero without a time limit.
func (w *Warner) Deadline() time.Time { return w.deadline }

// Sent tells whether the warning was given, or never will be as there is no time
// limit.
func (w *Warner) Sent() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.sent
}

// Add puts the warning, if it is due, after a prompt.
func (w *Warner) Add(prompt string) string {
	if text := w.Take(); text != "" {
		return strings.TrimSpace(prompt + "\n\n" + text)
	}
	return prompt
}

// SaveTimeout limits all git commands of Save together.
const SaveTimeout = 60 * time.Second

// maxDiffBytes is the most that is checked for secrets; larger changes are not
// pushed.
const maxDiffBytes = 8 << 20

// Options configures Save.
type Options struct {
	TurnLimit bool   // saving after burst exhaustion rather than timeout
	Stop      bool   // saving after a stop signal (SIGTERM/SIGINT) rather than timeout
	Dir       string // the workspace
	ItemID    string
	// Branch is the item's branch; its remote is the one that is pushed to. If
	// it is empty or has none, it is the remote of the current branch, then
	// "origin", then the only remote.
	Branch string
	// Secret tells whether a text, the changes to be pushed, has a secret.
	Secret  func(string) bool
	Timeout time.Duration // SaveTimeout if 0
	Env     []string      // of git, defaultEnv() if nil (command.go)
	// Name and Email are the git author of the commit if git has none: the
	// worker's (gitauthor.Resolve). "adjutant-worker" if empty.
	Name  string
	Email string
}

// Result is what Save did.
type Result struct {
	Clean  bool // nothing to save
	Pushed bool
	Branch string // pushed to
	Commit string // short; pushed, or, if Pushed is false, only committed in the workspace
	// FullCommit is the whole SHA of Commit.
	FullCommit string
	Reason     string // why nothing was pushed
}

// NothingToSave is the record line of a save that found nothing to save.
const NothingToSave = "wip: nothing to save, everything was on the remote"

// SaveOff is the record line of a timeout when the runner does not save
// (ADJUTANT_WORKER_WRAPUP=0).
const SaveOff = "wip: not saved, the runner's save at the time limit is off (ADJUTANT_WORKER_WRAPUP=0)"

// RecordLine is the line for the work record and the report.
func (r Result) RecordLine() string {
	switch {
	case r.Clean:
		return NothingToSave
	case r.Pushed:
		return fmt.Sprintf("wip pushed: branch %s, commit %s", r.Branch, r.Commit)
	}
	if r.Commit != "" {
		return fmt.Sprintf("wip not pushed: %s (committed in the workspace as %s)", r.Reason, r.Commit)
	}
	return "wip not pushed: " + r.Reason
}

// StopTimeoutEnv is the variable with the time limit of the runner's save when
// a worker is stopped before its hand-in; 0 turns that save off.
const StopTimeoutEnv = "ADJUTANT_STOP_SAVE_TIMEOUT"

// StopTimeout is the default of StopTimeoutEnv. It fits in the time Flow
// waits between SIGTERM and the end of the VM (90 s by default).
const StopTimeout = 45 * time.Second

// CommitMessage is the message of the commit Save makes.
func CommitMessage(itemID string) string {
	return fmt.Sprintf("wip(%s): auto-save before worker timeout", itemID)
}

// Pending tells quickly whether Save would have anything to save: whether dir
// is a git repository with changes, or with commits that are not on the
// remote of branch. It is false if git fails or takes longer than a few
// seconds. env is that of git, defaultEnv() if nil (command.go).
func Pending(ctx context.Context, dir, branch string, env []string) bool {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	g := &git{ctx: ctx, dir: dir, env: env}
	if g.env == nil {
		g.env = defaultEnv()
	}
	g.env = append(g.env, "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0", "LC_ALL=C")
	status, err := g.run("status", "--porcelain", "--untracked-files=all")
	if err != nil {
		return false
	}
	if strings.TrimSpace(status) != "" {
		return true
	}
	remote := g.remote(branch)
	if remote == "" {
		return false
	}
	n, err := g.run("rev-list", "--count", "HEAD", "--not", "--remotes="+remote)
	return err == nil && strings.TrimSpace(n) != "0"
}

var itemName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// Save commits what is left in the workspace and pushes it, with the commits
// that are not on the remote, to wip/<item> on the remote of the item's
// branch. It never pushes to another branch, never forces, and pushes nothing
// if Secret finds a secret in the changes.
func Save(ctx context.Context, opts Options) Result {
	if opts.Timeout <= 0 {
		opts.Timeout = SaveTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()
	g := &git{ctx: ctx, dir: opts.Dir, env: opts.Env}
	if g.env == nil {
		g.env = defaultEnv()
	}
	g.env = append(g.env, "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0", "LC_ALL=C")
	commit := "" // once committed, a partial result names it
	fail := func(format string, args ...any) Result {
		if ctx.Err() != nil {
			return Result{Commit: shortCommit(commit), FullCommit: commit, Reason: fmt.Sprintf("git took longer than %s", opts.Timeout)}
		}
		return Result{Commit: shortCommit(commit), FullCommit: commit, Reason: fmt.Sprintf(format, args...)}
	}

	if _, err := g.run("rev-parse", "--show-toplevel"); err != nil {
		return fail("the workspace is not a git repository")
	}
	status, err := g.run("status", "--porcelain", "--untracked-files=all")
	if err != nil {
		return fail("git status failed: %v", err)
	}
	dirty := strings.TrimSpace(status) != ""
	_, headErr := g.run("rev-parse", "-q", "--verify", "HEAD")
	hasHead := headErr == nil
	remote := g.remote(opts.Branch)
	unpushed := false
	if hasHead && remote != "" {
		n, err := g.run("rev-list", "--count", "HEAD", "--not", "--remotes="+remote)
		if err != nil {
			return fail("git rev-list failed: %v", err)
		}
		unpushed = strings.TrimSpace(n) != "0"
	}
	if !dirty && hasHead && remote == "" {
		return fail("no remote to push to") // the commits are only here
	}
	if !dirty && !unpushed {
		return Result{Clean: true}
	}
	if !itemName.MatchString(opts.ItemID) {
		return fail("no usable work item ID")
	}
	branch := "wip/" + opts.ItemID
	if remote == "" {
		return fail("no remote to push to")
	}

	var changes strings.Builder
	if dirty {
		if _, err := g.run("add", "-A"); err != nil {
			return fail("git add failed: %v", err)
		}
		diff, err := g.run("diff", "--cached", "--no-color", "--no-ext-diff", "--no-textconv")
		if err != nil {
			return fail("git diff failed: %v", err)
		}
		changes.WriteString(diff)
	}
	if hasHead {
		log, err := g.run("log", "-p", "--no-color", "--no-ext-diff", "--no-textconv", "--format=%B", "HEAD", "--not", "--remotes="+remote)
		if err != nil {
			return fail("git log failed: %v", err)
		}
		changes.WriteString(log)
	}
	if changes.Len() > maxDiffBytes {
		return fail("the changes are too large to check for secrets (%d bytes)", changes.Len())
	}
	if opts.Secret == nil || opts.Secret(changes.String()) {
		return fail("the changes look like they contain a secret (the work record filter matched); not pushed")
	}

	if dirty {
		args := []string{"-c", "commit.gpgsign=false"}
		name, email := opts.Name, opts.Email
		if name == "" {
			name = "adjutant-worker"
		}
		if email == "" {
			email = noreplyEmail(name)
		}
		if v, _ := g.run("config", "user.name"); strings.TrimSpace(v) == "" {
			args = append(args, "-c", "user.name="+name)
		}
		if v, _ := g.run("config", "user.email"); strings.TrimSpace(v) == "" {
			args = append(args, "-c", "user.email="+email)
		}
		message := CommitMessage(opts.ItemID)
		if opts.TurnLimit {
			message = fmt.Sprintf("wip(%s): auto-save after worker turn limit", opts.ItemID)
		} else if opts.Stop {
			message = fmt.Sprintf("wip(%s): auto-save after worker stop signal", opts.ItemID)
		}
		args = append(args, "commit", "-q", "--no-verify", "-m", message)
		if _, err := g.run(args...); err != nil {
			return fail("git commit failed: %v", err)
		}
	}
	head, err := g.run("rev-parse", "HEAD")
	if err != nil {
		return fail("git rev-parse failed: %v", err)
	}
	commit = strings.TrimSpace(head)
	if _, err := g.run("push", "--porcelain", remote, "HEAD:refs/heads/"+branch); err != nil {
		return fail("git push to %s %s failed: %v", remote, branch, err)
	}
	return Result{Pushed: true, Branch: branch, Commit: shortCommit(commit), FullCommit: commit}
}

func shortCommit(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}

type git struct {
	ctx context.Context
	dir string
	env []string
}

// run returns the output. Its error has the last line git wrote.
func (g *git) run(args ...string) (string, error) {
	cmd := gitCommand(g.ctx, g.dir, g.env, args...)
	cmd.WaitDelay = 2 * time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if err != nil {
		if line := lastLine(stderr.String()); line != "" {
			err = errors.New(line)
		} else if line := lastLine(stdout.String()); line != "" && args[0] == "push" {
			err = errors.New(line)
		}
	}
	return stdout.String(), err
}

// remote is the remote of branch or of the current branch, then "origin",
// then the only one; "" if none.
func (g *git) remote(branch string) string {
	remotes, _ := g.run("remote")
	list := strings.Fields(remotes)
	known := func(name string) bool {
		for _, r := range list {
			if r == name {
				return true
			}
		}
		return false
	}
	current, _ := g.run("symbolic-ref", "-q", "--short", "HEAD")
	for _, b := range []string{branch, strings.TrimSpace(current)} {
		if b == "" {
			continue
		}
		if name, _ := g.run("config", "branch."+b+".remote"); known(strings.TrimSpace(name)) {
			return strings.TrimSpace(name)
		}
	}
	if known("origin") {
		return "origin"
	}
	if len(list) == 1 {
		return list[0]
	}
	return ""
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

// noreplyEmail is the address of a worker that has no configured one, made as
// gitauthor.Email makes it (that package is not imported so that this one
// stays the same in both modules): name lowercased, with whitespace and
// characters not valid in an email local part replaced by "-" and leading and
// trailing "-" trimmed; "adjutant-worker" if nothing is left.
func noreplyEmail(name string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		if strings.ContainsRune("!#$%&'*+/=?^_`{|}~.-", r) || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	s := strings.Trim(b.String(), "-")
	for strings.Contains(s, "..") {
		s = strings.ReplaceAll(s, "..", ".")
	}
	if s = strings.Trim(s, ".-"); s == "" {
		s = "adjutant-worker"
	}
	return s + "@users.noreply.invalid"
}
