// SPDX-License-Identifier: Apache-2.0

// Package jobs runs shell commands in the background for the agent. The runner
// owns the processes, so they outlive the bash call and the turn that started
// them, and it queues a notice that wakes the agent when one ends.
//
// The agent uses the `adjutant bg` CLI (see RunCLI), which talks to the runner
// over the control socket.
package jobs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/guard"
	"github.com/Work-Fort/Adjutant/native/internal/shell"
	"github.com/Work-Fort/Adjutant/native/internal/statefile"
)

const (
	// Dir is the directory under ADJUTANT_STATE_DIR holding logs and StateFile.
	Dir = "jobs"
	// StateFile records the jobs, so that a boot can report interrupted ones.
	StateFile = "jobs.json"
	// KeepFinished is how many ended jobs, and their logs, are kept.
	KeepFinished = 20

	minLogBytes     = 64 << 10
	maxCommandBytes = 64 << 10
	// cancelWait must stay well below the control socket's timeout.
	cancelWait = time.Second
)

// State is the state of a job.
type State string

const (
	Running     State = "running"
	Succeeded   State = "succeeded"
	Failed      State = "failed"
	TimedOut    State = "timed out"
	Cancelled   State = "cancelled"
	Interrupted State = "interrupted" // stopped by a restart of the runner
)

// Job describes a background job.
type Job struct {
	ID        string        `json:"id"`
	Name      string        `json:"name,omitempty"`
	Command   string        `json:"command"`
	State     State         `json:"state"`
	Exit      string        `json:"exit,omitempty"` // e.g. "exit status 1"
	Timeout   time.Duration `json:"timeout"`
	StartedAt time.Time     `json:"started_at"`
	EndedAt   time.Time     `json:"ended_at,omitzero"`
	Log       string        `json:"log,omitempty"` // private; never sent over the tool socket
	// Reported is set once the agent needs no (further) notice about the job.
	Reported bool `json:"reported,omitempty"`
}

// Options configures a Manager.
type Options struct {
	StateDir  string
	Workspace string
	Env       []string // in addition to the runner's environment

	MaxJobs     int           // concurrent jobs (<= 0 disables background jobs)
	Timeout     time.Duration // for jobs that do not set one
	MaxTimeout  time.Duration
	LogMaxBytes int64 // per job

	// Notify queues a notice for the agent.
	Notify func(string)
	// Run, if set, runs the commands instead of a local shell, such as in another
	// VM. It returns once the command ended, for which it has at most timeout,
	// and kills it when ctx ends. An error means that there is no Exit.
	Run func(ctx context.Context, command string, timeout time.Duration, out io.Writer) (Exit, error)
	// Refuse, if set, returns why no job may start now, or "".
	Refuse func() string
	// Started and Ended, if set, are told about each job. Ended runs when the
	// job is complete but Close still waits for it.
	Started, Ended func(Job)
	Logf           func(string, ...any)
	LogIDsOnly     bool // keep the names of jobs, which the agent chooses, out of the log
}

// Exit is how a command of Options.Run ended.
type Exit struct {
	Code     int
	TimedOut bool
}

// ending is how the command of a job ended.
type ending struct {
	exited   bool // by itself
	success  bool
	timedOut bool
	text     string // e.g. "exit status 1"
}

// Manager owns the background jobs. It is safe for concurrent use.
type Manager struct {
	opts Options
	dir  string
	wg   sync.WaitGroup

	mu     sync.Mutex
	closed bool
	jobs   []*entry // oldest first
}

type entry struct {
	Job
	stop  context.CancelFunc
	ended State         // why stop was called: Cancelled or Interrupted
	done  chan struct{} // closed once the job is no longer running
}

var validName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// Open returns a Manager and queues the notices a previous run could not give:
// which jobs its stop interrupted, and results that were not queued yet.
func Open(opts Options) *Manager {
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}
	opts.LogMaxBytes = max(opts.LogMaxBytes, minLogBytes)
	opts.Timeout = min(opts.Timeout, opts.MaxTimeout)
	m := &Manager{opts: opts, dir: filepath.Join(opts.StateDir, Dir)}
	m.load()

	var interrupted []Job
	for _, e := range m.jobs {
		if e.State == Running { // the runner was killed
			e.State = Interrupted
		}
		switch {
		case e.Reported:
		case e.State == Interrupted:
			interrupted = append(interrupted, e.Job)
		default:
			opts.Notify(m.finishedNotice(e.Job))
		}
		e.Reported = true
	}
	if len(interrupted) > 0 {
		opts.Logf("jobs: %d background job(s) were interrupted by the restart", len(interrupted))
		opts.Notify(interruptedNotice(interrupted))
	}
	if len(m.jobs) > 0 {
		m.pruneLocked()
		m.saveLocked()
	}
	return m
}

// Start runs command in the background. timeout 0 selects the default.
func (m *Manager) Start(name, command string, timeout time.Duration) (Job, error) {
	if timeout == 0 {
		timeout = m.opts.Timeout
	}
	switch {
	case m.opts.MaxJobs <= 0:
		return Job{}, errors.New("background jobs are disabled (ADJUTANT_BG_MAX_JOBS)")
	case strings.TrimSpace(command) == "":
		return Job{}, errors.New("command must not be empty")
	case len(command) > maxCommandBytes:
		return Job{}, fmt.Errorf("command is longer than %d bytes; put it in a script", maxCommandBytes)
	case name != "" && !validName.MatchString(name):
		return Job{}, errors.New("a name has at most 64 characters of A-Z a-z 0-9 . _ - and starts with a letter or digit")
	case timeout < 0 || timeout > m.opts.MaxTimeout:
		return Job{}, fmt.Errorf("timeout must be positive and at most %s", m.opts.MaxTimeout)
	}
	if err := guard.CheckBackgroundCommand(command); err != nil {
		return Job{}, fmt.Errorf("blocked by Adjutant bash guardrail: %w", err)
	}
	if m.opts.Refuse != nil {
		if reason := m.opts.Refuse(); reason != "" {
			return Job{}, errors.New(reason)
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return Job{}, errors.New("the runner is shutting down")
	}
	if n := len(m.runningLocked()); n >= m.opts.MaxJobs {
		return Job{}, fmt.Errorf("%d background jobs are already running (limit %d); wait for one to end or cancel one", n, m.opts.MaxJobs)
	}
	if err := os.MkdirAll(m.dir, 0o700); err != nil {
		return Job{}, m.pathFree("start job: create the job log", err)
	}
	id := newID()
	e := &entry{
		Job: Job{
			ID: id, Name: name, Command: command, State: Running,
			Timeout: timeout, StartedAt: time.Now(), Log: filepath.Join(m.dir, id+".log"),
		},
		done: make(chan struct{}),
	}
	out, err := createLog(e.Log, m.opts.LogMaxBytes)
	if err != nil {
		return Job{}, m.pathFree("start job: create the job log", err)
	}
	run := m.local
	if m.opts.Run != nil {
		run = m.remote
	}
	start, stop := run(command, timeout, out)
	e.stop = stop

	// Record the job first, so that no job can run without a boot knowing it.
	m.jobs = append(m.jobs, e)
	var wait func() ending
	if err = m.saveLocked(); err == nil {
		wait, err = start()
	}
	if err != nil {
		stop()
		_ = out.Close()
		_ = os.Remove(e.Log)
		m.jobs = m.jobs[:len(m.jobs)-1]
		m.saveLocked()
		return Job{}, m.pathFree("start job", err)
	}
	m.opts.Logf("jobs: started %s (timeout %s)", m.logLabel(e.Job), timeout)
	if m.opts.Started != nil {
		m.opts.Started(e.Job)
	}
	m.wg.Go(func() {
		job := m.wait(e, wait, out)
		if m.opts.Ended != nil {
			m.opts.Ended(job)
		}
	})
	return e.Job, nil
}

// local returns how to start command in a shell beside the runner, and how to
// kill it. The wait that start returns covers all of its processes.
func (m *Manager) local(command string, timeout time.Duration, out io.Writer) (start func() (wait func() ending, err error), stop context.CancelFunc) {
	ctx, stop := context.WithTimeout(context.Background(), timeout)
	cmd := shell.Command(ctx, m.opts.Workspace, m.opts.Env, command)
	cmd.Stdout, cmd.Stderr = out, out
	return func() (func() ending, error) {
		untrack, err := shell.Start(cmd, "background job")
		if err != nil {
			return nil, err
		}
		return func() ending {
			defer untrack()
			err := cmd.Wait()
			end := ending{timedOut: errors.Is(ctx.Err(), context.DeadlineExceeded), text: fmt.Sprint(err)}
			stop()
			_ = shell.KillGroup(cmd) // processes the command left behind
			if ps := cmd.ProcessState; ps != nil {
				end.exited, end.success, end.text = ps.Exited(), ps.Success(), ps.String()
			}
			return end
		}, nil
	}, stop
}

// remote is local for Options.Run, which keeps to the timeout itself.
func (m *Manager) remote(command string, timeout time.Duration, out io.Writer) (start func() (wait func() ending, err error), stop context.CancelFunc) {
	ctx, stop := context.WithCancel(context.Background())
	return func() (func() ending, error) {
		return func() ending {
			exit, err := m.opts.Run(ctx, command, timeout, out)
			switch {
			case err != nil:
				return ending{timedOut: errors.Is(err, context.DeadlineExceeded), text: err.Error()}
			case exit.TimedOut:
				return ending{timedOut: true}
			}
			return ending{exited: true, success: exit.Code == 0, text: fmt.Sprintf("exit status %d", exit.Code)}
		}, nil
	}, stop
}

// pathFree logs err in full runner-side and returns what a tool may see: err
// itself when it names no runner file, so that sentinels such as
// hold.ErrLatched still match, or else a cause without the path.
func (m *Manager) pathFree(what string, err error) error {
	m.opts.Logf("jobs: %s: %v", what, err)
	var pe *fs.PathError
	var le *os.LinkError
	msg := err.Error()
	if errors.As(err, &pe) || errors.As(err, &le) || strings.Contains(msg, m.dir) ||
		(m.opts.StateDir != "" && strings.Contains(msg, m.opts.StateDir)) {
		cause := "file system error"
		var errno syscall.Errno
		if errors.As(err, &errno) {
			cause = errno.Error()
		}
		return fmt.Errorf("%s: %s (details in the runner log)", what, cause)
	}
	return fmt.Errorf("%s: %w", what, err)
}

// logLabel names a job in the log.
func (m *Manager) logLabel(j Job) string {
	if m.opts.LogIDsOnly {
		return j.ID
	}
	return j.label()
}

// wait records the end of e, queues its notice and returns the job.
func (m *Manager) wait(e *entry, wait func() ending, out *logFile) Job {
	end := wait()
	e.stop()
	if logErr := out.Close(); logErr != nil {
		m.opts.Logf("jobs: log of %s is incomplete: %v", e.ID, logErr)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	e.EndedAt = time.Now()
	switch {
	case e.ended == Cancelled:
		e.State = Cancelled
		e.Reported = true // the agent did it
	case end.exited: // by itself, even if a stop came right after
		e.State, e.Exit = Failed, end.text
		if end.success {
			e.State = Succeeded
		}
	case e.ended == Interrupted:
		e.State = Interrupted // reported by the next boot
	case end.timedOut:
		e.State = TimedOut
	default:
		e.State, e.Exit = Failed, end.text
	}
	m.opts.Logf("jobs: %s %s after %s", m.logLabel(e.Job), e.result(), e.duration())
	m.saveLocked()
	if !e.Reported && e.State != Interrupted {
		// Saved by the inbox before the job is marked; a crash in between
		// repeats the notice instead of losing it.
		m.opts.Notify(m.finishedNotice(e.Job))
		e.Reported = true
	}
	m.pruneLocked()
	m.saveLocked()
	close(e.done)
	return e.Job
}

// List returns the known jobs, oldest first.
func (m *Manager) List() []Job {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Job, len(m.jobs))
	for i, e := range m.jobs {
		out[i] = e.Job
	}
	return out
}

// Get returns the job with the given ID.
func (m *Manager) Get(id string) (Job, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, err := m.findLocked(id)
	if err != nil {
		return Job{}, err
	}
	return e.Job, nil
}

// Cancel kills a running job. No notice follows.
func (m *Manager) Cancel(id string) (Job, error) {
	m.mu.Lock()
	e, err := m.findLocked(id)
	if err == nil && e.State != Running {
		err = fmt.Errorf("job %s is not running (%s)", id, e.result())
	}
	if err != nil {
		m.mu.Unlock()
		return Job{}, err
	}
	e.ended = Cancelled
	e.stop()
	m.mu.Unlock()

	select {
	case <-e.done:
	case <-time.After(cancelWait): // output still held open; ends shortly
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	job := e.Job
	job.State = Cancelled
	return job, nil
}

// HandoffNotice returns a paragraph about the running jobs for the turn that
// saves the handoff note, or "".
func (m *Manager) HandoffNotice() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	running := m.runningLocked()
	if len(running) == 0 {
		return ""
	}
	return "\n\n[These background jobs are still running. The restart will stop them, and they are not started again automatically. Include in the note what your next session needs to know about them:\n" + describe(running) + "]"
}

// Close kills all running jobs and waits for them. The next boot reports them.
// Later calls only wait.
func (m *Manager) Close() {
	m.mu.Lock()
	m.closed = true
	for _, e := range m.jobs {
		if e.State == Running && e.ended == "" {
			e.ended = Interrupted
			e.stop()
		}
	}
	m.mu.Unlock()
	m.wg.Wait()
}

func (m *Manager) runningLocked() []Job {
	var out []Job
	for _, e := range m.jobs {
		if e.State == Running {
			out = append(out, e.Job)
		}
	}
	return out
}

func (m *Manager) findLocked(id string) (*entry, error) {
	for _, e := range m.jobs {
		if e.ID == id {
			return e, nil
		}
	}
	return nil, fmt.Errorf("no such job: %s (see `adjutant bg list`)", id)
}

// pruneLocked drops the oldest ended jobs beyond KeepFinished, and all logs
// without a job.
func (m *Manager) pruneLocked() {
	excess := len(m.jobs) - len(m.runningLocked()) - KeepFinished
	m.jobs = slices.DeleteFunc(m.jobs, func(e *entry) bool {
		if excess <= 0 || e.State == Running || !e.Reported {
			return false
		}
		excess--
		return true
	})
	known := make(map[string]bool, len(m.jobs))
	for _, e := range m.jobs {
		known[e.ID+".log"] = true
	}
	logs, _ := filepath.Glob(filepath.Join(m.dir, "*.log"))
	for _, path := range logs {
		if !known[filepath.Base(path)] {
			if err := os.Remove(path); err != nil {
				m.opts.Logf("jobs: prune: %v", err)
			}
		}
	}
}

func (m *Manager) load() {
	path := filepath.Join(m.dir, StateFile)
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	var saved []Job
	if err == nil {
		err = json.Unmarshal(data, &saved)
	}
	if err != nil {
		m.opts.Logf("jobs: ignoring unreadable %s: %v", path, err)
		return
	}
	for _, j := range saved {
		// The log path is derived from the ID, never taken from the file.
		if !validJobID.MatchString(j.ID) {
			m.opts.Logf("jobs: ignoring saved job with invalid ID %q", j.ID)
			continue
		}
		j.Log = filepath.Join(m.dir, j.ID+".log")
		m.jobs = append(m.jobs, &entry{Job: j})
	}
}

// saveLocked replaces StateFile atomically. A failure is logged and returned.
func (m *Manager) saveLocked() error {
	list := make([]Job, len(m.jobs))
	for i, e := range m.jobs {
		list[i] = e.Job
	}
	err := writeState(m.dir, list)
	if err != nil {
		m.opts.Logf("jobs: saving the job list failed: %v", err)
	}
	return err
}

func writeState(dir string, list []Job) error {
	data, err := json.Marshal(list)
	if err != nil {
		return err
	}
	return statefile.Write(filepath.Join(dir, StateFile), data)
}

func newID() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b) // never fails
	return "bg-" + hex.EncodeToString(b)
}
