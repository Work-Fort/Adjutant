// SPDX-License-Identifier: Apache-2.0

package toolvm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/nexusexec"
	"github.com/Work-Fort/Adjutant/native/internal/shell"
	"github.com/Work-Fort/Adjutant/native/internal/spawn"
)

const (
	bundleTimeout = 5 * time.Minute
	maxBundle     = 256 << 20
	// maxDiff is the most that is checked for secrets; more is not pushed.
	maxDiff = 32 << 20

	remote = "origin"
	// inRef keeps what came from the tool VM in the runner's repository.
	inRef = "refs/adjutant/tool-vm"
)

// Repo is the runner's own clone, from which the tool VM is filled and to which
// its commits return.
type Repo struct {
	Dir string
	Env []string // of the tools beside the runner, with the git credentials
	// TempDir is for a bundle while git reads it, which runs as the tool user:
	// the files get TempMode.
	TempDir  string
	TempMode os.FileMode
	// Name and Email are the git author in the tool VM.
	Name, Email string
	// Secret tells whether a text has a secret.
	Secret func(string) bool
}

// command is git in the clone. No hook runs, and nothing of the content is
// checked out.
func (r Repo) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := spawn.Tool(ctx, r.Dir, append(spawn.ToolEnv(r.Env...), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C"),
		"git", append([]string{"-c", "core.hooksPath=/dev/null", "-c", "gc.auto=0"}, args...)...)
	cmd.WaitDelay = 2 * time.Second
	return cmd
}

// git runs git, tracked by the hold gate, and returns its output.
func (r Repo) git(ctx context.Context, args ...string) (string, error) {
	cmd := r.command(ctx, args...)
	stdout, stderr := &limited{max: maxDiff}, &clipped{max: maxErrorText}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	done, err := shell.Start(cmd, "git")
	if err != nil {
		return "", err
	}
	defer done()
	if err := cmd.Wait(); err != nil {
		return "", explain(fmt.Errorf("git %s: %w", args[0], err), stderr.String())
	}
	return strings.TrimSpace(string(stdout.b)), nil
}

// The bundle comes on stdin. An existing checkout, of an earlier start of the
// same attempt, stays as it is.
const fillScript = `set -eu
cd "$1"
[ -e .git ] || git init -q
f=$(git rev-parse --absolute-git-dir)/adjutant-in.bundle
trap 'rm -f "$f"' EXIT
cat >"$f"
git fetch -q --no-tags "$f" '+refs/remotes/origin/*:refs/remotes/origin/*' '+HEAD:refs/adjutant/base'
[ -z "$3" ] || git config user.name "$3"
[ -z "$4" ] || git config user.email "$4"
git rev-parse -q --verify 'HEAD^{commit}' >/dev/null || git checkout -q -f -B "$2" refs/adjutant/base`

// Fill puts HEAD and the branches of origin into Workspace of the tool VM, as a
// git bundle: no remote, no configuration and no credentials.
func (v *VM) Fill(ctx context.Context, r Repo) error {
	if _, err := r.git(ctx, "rev-parse", "-q", "--verify", "HEAD^{commit}"); err != nil {
		return fmt.Errorf("fill the tool VM: the workspace has no commit: %w", err)
	}
	branch, err := r.git(ctx, "symbolic-ref", "-q", "--short", "HEAD")
	if err != nil {
		branch = "work" // a detached HEAD
	}
	ctx, cancel := context.WithTimeout(ctx, bundleTimeout+timeoutGrace)
	defer cancel()
	stdin, w := io.Pipe()
	cmd := r.command(ctx, "bundle", "create", "-q", "-", "HEAD", "--remotes="+remote)
	gitErr := &clipped{max: maxErrorText}
	cmd.Stdout, cmd.Stderr = w, gitErr
	done, err := shell.Start(cmd, "git bundle")
	if err != nil {
		return fmt.Errorf("fill the tool VM: %w", err)
	}
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		err := cmd.Wait()
		done()
		if err != nil {
			err = explain(fmt.Errorf("git bundle: %w", err), gitErr.String())
		}
		_ = w.CloseWithError(err) // an error fails the stdin, nil is its end
	}()
	stderr := &clipped{max: maxErrorText}
	_, err = v.run(ctx, nexusexec.Command{
		Args:  script(fillScript, Workspace, branch, r.Name, r.Email),
		Stdin: stdin, Stdout: io.Discard, Stderr: stderr,
	}, bundleTimeout)
	_ = stdin.Close() // ends a git that still writes
	<-finished
	if err != nil {
		return fmt.Errorf("fill the tool VM: %w", explain(err, stderr.String()))
	}
	return nil
}

// The output is the commit on a line of its own and, if origin does not have
// it, a bundle. With $2 set, uncommitted changes go into a commit with that
// message, which no branch gets; without it, they are refused.
const takeScript = `set -eu
cd "$1"
tip=$(git rev-parse --verify 'HEAD^{commit}')
if [ -n "$2" ]; then
  if [ -n "$(git status --porcelain --untracked-files=all)" ]; then
    GIT_INDEX_FILE=$(git rev-parse --absolute-git-dir)/adjutant-index
    export GIT_INDEX_FILE
    trap 'rm -f "$GIT_INDEX_FILE"' EXIT
    git read-tree HEAD
    git add -A
    tip=$(git commit-tree "$(git write-tree)" -p "$tip" -m "$2")
  fi
elif [ -n "$(git status --porcelain --untracked-files=no)" ]; then
  echo "tracked files have uncommitted changes: commit or discard them" >&2
  exit 3
fi
git update-ref refs/adjutant/out "$tip"
echo "$tip"
[ "$(git rev-list --count "$tip" --not --remotes=origin)" = 0 ] || git bundle create -q - refs/adjutant/out --not --remotes=origin`

var commitID = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)

// take brings the tool VM's HEAD into the clone and returns the commit. A
// stream that did not end as a complete one changes nothing there.
func (v *VM) take(ctx context.Context, r Repo, snapshot string) (string, error) {
	file, err := os.CreateTemp(r.TempDir, "tool-vm-*.bundle")
	if err != nil {
		return "", errors.New("create a file for the bundle: " + cause(err))
	}
	defer os.Remove(file.Name())
	defer file.Close()
	out, stderr := &bundleWriter{file: file}, &clipped{max: maxErrorText}
	res, err := v.run(ctx, nexusexec.Command{
		Args:   script(takeScript, Workspace, snapshot),
		Stdout: out, Stderr: stderr,
	}, bundleTimeout)
	if err != nil || !res.Complete() {
		return "", fmt.Errorf("read the commits from the tool VM: %w", explain(errOr(err), stderr.String()))
	}
	tip := string(out.line)
	if !out.started || !commitID.MatchString(tip) {
		return "", errors.New("read the commits from the tool VM: the answer names no commit")
	}
	if out.size > 0 {
		if err := errors.Join(file.Chmod(r.TempMode), file.Close()); err != nil {
			return "", errors.New("write the bundle: " + cause(err))
		}
		if _, err := r.git(ctx, "-c", "fetch.fsckObjects=true", "fetch", "-q", "--no-tags", "--no-write-fetch-head",
			"--no-recurse-submodules", file.Name(), "+refs/adjutant/out:"+inRef); err != nil {
			return "", fmt.Errorf("unpack the bundle: %w", err)
		}
		if got, err := r.git(ctx, "rev-parse", "--verify", inRef); err != nil || got != tip {
			return "", errors.New("unpack the bundle: it does not have the commit it should")
		}
	}
	if _, err := r.git(ctx, "cat-file", "-e", tip+"^{commit}"); err != nil {
		return "", errors.New("the commit from the tool VM is not in the bundle, and the runner does not have it")
	}
	return tip, nil
}

// cause is err without the path of a runner's file.
func cause(err error) string {
	var pe *os.PathError
	if errors.As(err, &pe) {
		return pe.Err.Error()
	}
	return err.Error()
}

// bundleWriter splits the first line off and writes the rest to file.
type bundleWriter struct {
	file    io.Writer
	line    []byte
	started bool // the line is complete
	size    int64
}

func (w *bundleWriter) Write(p []byte) (int, error) {
	n := len(p)
	if !w.started {
		line, rest, ok := bytes.Cut(p, []byte("\n"))
		w.line = append(w.line, line...)
		if len(w.line) > 64 {
			return 0, errors.New("the answer names no commit")
		}
		if !ok {
			return n, nil
		}
		w.started, p = true, rest
	}
	if w.size += int64(len(p)); w.size > maxBundle {
		return 0, fmt.Errorf("the bundle has more than %d bytes", maxBundle)
	}
	if _, err := w.file.Write(p); err != nil {
		return 0, errors.New(cause(err))
	}
	return n, nil
}

// Push is what TakeAndPush did.
type Push struct {
	Commit string // "" if none came
	Clean  bool   // origin had everything already; pushed only with PushClean
	Pushed bool
}

// TakeOptions configures TakeAndPush.
type TakeOptions struct {
	Branch string // on origin
	// Snapshot is the message of a commit for uncommitted changes. Empty: such
	// changes in tracked files are an error.
	Snapshot string
	// PushClean pushes to Branch also if origin has the commit on another one.
	PushClean bool
}

// TakeAndPush brings the work back from the tool VM, checks it for secrets and
// pushes it to a branch of origin, never with force.
func (v *VM) TakeAndPush(ctx context.Context, r Repo, opts TakeOptions) (Push, error) {
	ref := "refs/heads/" + opts.Branch
	if _, err := r.git(ctx, "check-ref-format", ref); err != nil {
		return Push{}, fmt.Errorf("%q is not a branch name", opts.Branch)
	}
	tip, err := v.take(ctx, r, opts.Snapshot)
	if err != nil {
		return Push{}, err
	}
	p := Push{Commit: tip}
	// What origin has is what the runner knows of it, not what the tool VM says.
	n, err := r.git(ctx, "rev-list", "--count", tip, "--not", "--remotes="+remote)
	if err != nil {
		return p, err
	}
	if p.Clean = n == "0"; p.Clean && !opts.PushClean {
		return p, nil
	}
	if !p.Clean {
		changes, err := r.git(ctx, "log", "-p", "--cc", "--no-color", "--no-ext-diff", "--no-textconv", "--format=%an %ae%n%B", tip, "--not", "--remotes="+remote)
		if err != nil {
			return p, fmt.Errorf("check the changes for secrets: %w", err)
		}
		if r.Secret == nil || r.Secret(changes) {
			return p, errors.New("the changes look like they contain a secret (the work record filter matched); not pushed")
		}
	}
	if _, err := r.git(ctx, "push", "-q", remote, tip+":"+ref); err != nil {
		return p, fmt.Errorf("push to %s: %w", opts.Branch, err)
	}
	p.Pushed = true
	return p, nil
}
