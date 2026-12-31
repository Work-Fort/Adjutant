// SPDX-License-Identifier: Apache-2.0

// Package toolvm runs the tools of a one-shot Flow worker in a VM of their own,
// through nexusexec. The runner keeps every credential: the tool VM gets the
// repository as a git bundle and gives the work back as one, and the runner
// checks it and pushes.
package toolvm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/flowclient"
	"github.com/Work-Fort/Adjutant/native/internal/hold"
	"github.com/Work-Fort/Adjutant/native/internal/jobs"
	"github.com/Work-Fort/Adjutant/native/internal/nexusexec"
)

const (
	// BackendEnv selects where the tools of a worker run: "local" (the default)
	// or "nexus-exec".
	BackendEnv = "ADJUTANT_TOOL_BACKEND"
	// FlowEnv is how Flow asks for nexus-exec ("1").
	FlowEnv = "FLOW_TOOL_VM"

	backendLocal = "local"
	backendNexus = "nexus-exec"

	// Workspace is the working directory in the tool VM.
	Workspace = "/workspace"

	maxTimeout = 24 * time.Hour
	// timeoutGrace is how much later than Nexus the runner itself ends a command.
	timeoutGrace = 15 * time.Second
	readTimeout  = 30 * time.Second
	maxErrorText = 2 << 10
)

// Prompt tells the agent how its tools differ from its other instructions.
const Prompt = `## Tool VM

Your bash, view_image and background commands run in a separate VM, in /workspace, which has no credentials and no git remote.
- Commit your work there, on any branch. Do not run git push, git fetch or git pull: wherever your instructions say to push, commit instead. origin/<branch> has the state from your start. When you hand in, the runner checks your commits (HEAD) for secrets and pushes them to the item's combine_branch, so set that field first and commit everything.
- flow, sharkfin, hive, combine, adjutant (bg, cron, skills) and websearch run beside the runner. Run each in a bash call of its own, as one plain command without pipes, redirections, && or variables. They do not see the files of the tool VM.`

// Enabled reports whether the environment asks for a tool VM.
func Enabled(getenv func(string) string) (bool, error) {
	backend := strings.TrimSpace(getenv(BackendEnv))
	flag := strings.TrimSpace(getenv(FlowEnv))
	var flow bool
	switch flag {
	case "", "0", "false":
	case "1", "true":
		flow = true
	default:
		return false, fmt.Errorf("%s must be 1 or 0", FlowEnv)
	}
	switch backend {
	case "":
		return flow, nil
	case backendNexus:
		return true, nil
	case backendLocal:
		if flow {
			return false, fmt.Errorf("%s=%s contradicts %s=%s", BackendEnv, backendLocal, FlowEnv, flag)
		}
		return false, nil
	}
	return false, fmt.Errorf("%s must be %s or %s", BackendEnv, backendLocal, backendNexus)
}

// session is nexusexec.Session.
type session interface {
	Run(ctx context.Context, cmd nexusexec.Command) (*nexusexec.Result, error)
}

// VM is the tool VM of this worker attempt. It is safe for concurrent use.
type VM struct {
	session session
	logf    func(string, ...any)

	mu    sync.Mutex
	ended chan struct{} // closed, and replaced, when a command ends
}

// FromEnv returns the tool VM that the environment asks for, nil for local
// tools. It contacts nothing. gate cancels all commands on a hold or an
// emergency stop and refuses new ones.
func FromEnv(getenv func(string) string, gate *hold.Gate, logf func(string, ...any)) (*VM, error) {
	on, err := Enabled(getenv)
	if err != nil || !on {
		return nil, err
	}
	item := strings.TrimSpace(getenv("FLOW_WORK_ITEM_ID"))
	attempt := strings.TrimSpace(getenv("FLOW_SPAWN_ATTEMPT_ID"))
	switch {
	case item == "":
		return nil, errors.New("a tool VM is only for Flow workers: FLOW_WORK_ITEM_ID is not set")
	case attempt == "":
		return nil, errors.New("a tool VM needs FLOW_SPAWN_ATTEMPT_ID")
	case !flowclient.Enabled(getenv):
		return nil, errors.New("a tool VM needs FLOW_URL")
	}
	tls, err := nexusexec.TLSConfigFromEnv(getenv)
	if err != nil {
		return nil, err
	}
	flow, err := flowclient.NewFromEnv(getenv)
	if err != nil {
		return nil, err
	}
	client := nexusexec.New(nexusexec.Options{TLS: tls, Gate: gate})
	return newVM(nexusexec.NewSession(client, nexusexec.NewTokenManager(flow, item, attempt)), logf), nil
}

func newVM(s session, logf func(string, ...any)) *VM {
	return &VM{session: s, logf: logf, ended: make(chan struct{})}
}

// run runs cmd for at most timeout. If the exec token has ended while another
// command still uses it, run waits for that one, also for at most timeout.
func (v *VM) run(ctx context.Context, cmd nexusexec.Command, timeout time.Duration) (*nexusexec.Result, error) {
	timeout = min(max(timeout, time.Second), maxTimeout)
	cmd.TimeoutSec = int32(math.Ceil(timeout.Seconds()))
	cmd.Dir = Workspace
	// All that a command gets of the runner's environment.
	cmd.Env = map[string]string{"GIT_TERMINAL_PROMPT": "0"}
	wait := time.NewTimer(timeout)
	defer wait.Stop()
	for refused := false; ; {
		v.mu.Lock()
		ended := v.ended
		v.mu.Unlock()
		runCtx, cancel := context.WithTimeout(ctx, timeout+timeoutGrace)
		res, err := v.session.Run(runCtx, cmd)
		cancel()
		var se *nexusexec.StatusError
		switch {
		case errors.Is(err, nexusexec.ErrTokenInUse): // nothing ran
			select {
			case <-ended:
				continue
			case <-wait.C:
				return res, fmt.Errorf("%w; wait for the background jobs or cancel one", err)
			case <-ctx.Done():
				return res, fmt.Errorf("%w: %w", nexusexec.ErrCancelled, context.Cause(ctx))
			}
		case !refused && errors.As(err, &se) && se.Code == http.StatusUnauthorized: // nothing ran
			refused = true
			continue
		}
		v.mu.Lock()
		close(v.ended)
		v.ended = make(chan struct{})
		v.mu.Unlock()
		return res, err
	}
}

func bash(command string) []string { return []string{"bash", "-lc", command} }

// script runs one of the runner's own scripts, with args as $1 and so on.
func script(text string, args ...string) []string {
	return append([]string{"bash", "-c", text, "adjutant"}, args...)
}

// explain adds what the command wrote to stderr to err.
func explain(err error, stderr string) error {
	if text := strings.TrimSpace(strings.ToValidUTF8(stderr, "")); text != "" {
		return fmt.Errorf("%w: %s", err, text)
	}
	return err
}

// WaitReady waits until the tool VM runs commands: a new one may still boot.
func (v *VM) WaitReady(ctx context.Context, limit time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	for {
		// Not in Workspace, which may not exist yet.
		runCtx, stop := context.WithTimeout(ctx, readTimeout)
		_, err := v.session.Run(runCtx, nexusexec.Command{Args: []string{"mkdir", "-p", Workspace}, Dir: "/", TimeoutSec: int32(readTimeout / time.Second)})
		stop()
		var exit *nexusexec.ExitError
		var flow *flowclient.StatusError
		switch {
		case err == nil:
			return nil
		case errors.As(err, &exit), errors.Is(err, hold.ErrLatched), errors.Is(err, hold.ErrInterrupted),
			errors.As(err, &flow) && flow.Code < 500 && flow.Code != http.StatusTooManyRequests:
			return fmt.Errorf("tool VM: %w", err)
		}
		v.logf("tool VM: not ready yet: %v", err)
		select {
		case <-ctx.Done():
			return fmt.Errorf("tool VM: not ready: %w", err)
		case <-time.After(2 * time.Second):
		}
	}
}

// Run runs a background job (jobs.Options.Run).
func (v *VM) Run(ctx context.Context, command string, timeout time.Duration, out io.Writer) (jobs.Exit, error) {
	res, err := v.run(ctx, nexusexec.Command{Args: bash(command), Stdout: out, Stderr: out}, timeout)
	var exit *nexusexec.ExitError
	if err != nil && !errors.As(err, &exit) {
		return jobs.Exit{}, err
	}
	if res.Truncated {
		_, _ = io.WriteString(out, truncatedNote)
	}
	return jobs.Exit{Code: int(res.ExitCode), TimedOut: res.TimedOut}, nil
}

const truncatedNote = "\n[the output is incomplete: it was longer than Nexus allows]\n"

// Tools is the backend of the agent's tools (loop.ToolBackend).
type Tools struct {
	VM *VM
	// Local runs a command beside the runner; only for the runner's CLIs.
	Local          func(ctx context.Context, command string) string
	Timeout        time.Duration
	MaxOutputBytes int
}

// Bash runs command in the tool VM, or beside the runner if it is a plain call of
// one of the runner's CLIs. The result reads like the local bash tool's.
func (t Tools) Bash(ctx context.Context, command string) string {
	local, err := route(command)
	if err != nil {
		return "error: " + err.Error()
	}
	if local != nil {
		return t.Local(ctx, local.script())
	}
	timeout := t.Timeout
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	out := &clipped{max: t.MaxOutputBytes}
	if out.max <= 0 {
		out.max = 32768
	}
	res, err := t.VM.run(ctx, nexusexec.Command{Args: bash(command), Stdout: out, Stderr: out}, timeout)
	if res.Truncated {
		_, _ = io.WriteString(out, truncatedNote)
	}
	var exit *nexusexec.ExitError
	switch {
	case res.TimedOut, err != nil && ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded):
		return fmt.Sprintf("exit_code: 124 (timed out after %s)\n%s", timeout, out)
	case err != nil && !errors.As(err, &exit):
		return fmt.Sprintf("error: %v\n%s", err, out)
	case res.ExitCode == 0 && out.n == 0:
		return "exit_code: 0\n(no output)"
	}
	return fmt.Sprintf("exit_code: %d\n%s", res.ExitCode, out)
}

const readScript = `if [ ! -e "$1" ]; then echo "no such file" >&2; exit 1; fi
if [ ! -f "$1" ]; then echo "not a regular file" >&2; exit 1; fi
exec head -c "$2" -- "$1"`

// ReadFile reads a regular file in the tool VM, path being relative to
// Workspace. It returns at most max+1 bytes, so that the caller can tell that
// the file is larger, and never a part of them without an error.
func (t Tools) ReadFile(ctx context.Context, path string, max int64) ([]byte, error) {
	out, stderr := &limited{max: max + 1}, &clipped{max: maxErrorText}
	res, err := t.VM.run(ctx, nexusexec.Command{
		Args:   script(readScript, path, fmt.Sprint(max+1)),
		Stdout: out, Stderr: stderr,
	}, readTimeout)
	if err != nil || !res.Complete() {
		return nil, fmt.Errorf("read %s in the tool VM: %w", path, explain(errOr(err), stderr.String()))
	}
	return out.b, nil
}

// errOr makes sure that an incomplete result is an error.
func errOr(err error) error {
	if err == nil {
		return errors.New("the output is incomplete")
	}
	return err
}

// limited fails a command that writes more than max bytes.
type limited struct {
	b   []byte
	max int64
}

func (l *limited) Write(p []byte) (int, error) {
	if int64(len(l.b)+len(p)) > l.max {
		return 0, fmt.Errorf("more than %d bytes", l.max)
	}
	l.b = append(l.b, p...)
	return len(p), nil
}

// clipped keeps the first and the last half of max bytes.
type clipped struct {
	max        int
	head, tail []byte
	n          int
}

func (c *clipped) Write(p []byte) (int, error) {
	c.n += len(p)
	rest := p
	half := c.max / 2
	if room := half - len(c.head); room > 0 {
		k := min(room, len(rest))
		c.head = append(c.head, rest[:k]...)
		rest = rest[k:]
	}
	keep := c.max - half
	if len(rest) > keep {
		rest = rest[len(rest)-keep:]
	}
	c.tail = append(c.tail, rest...)
	if len(c.tail) > 4*keep+4096 {
		c.tail = append([]byte(nil), c.tail[len(c.tail)-keep:]...)
	}
	return len(p), nil
}

func (c *clipped) String() string {
	tail := c.tail
	if keep := c.max - c.max/2; len(tail) > keep {
		tail = tail[len(tail)-keep:]
	}
	if cut := c.n - len(c.head) - len(tail); cut > 0 {
		return string(c.head) + fmt.Sprintf("\n... [truncated %d bytes] ...\n", cut) + string(tail)
	}
	return string(c.head) + string(tail)
}
