// SPDX-License-Identifier: Apache-2.0

// Package drain implements the graceful drain used by rolling updates: the
// runner finishes its current turn, starts no new ones, and then stays up but
// idle ("drained") until it is stopped, the drain is cancelled, or the idle
// timeout returns it to normal work.
//
// The drain lives in the runner. The `adjutant drain` CLI only talks to it over
// a unix socket (see Serve and RunCLI).
package drain

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

// State is the drain state reported by `adjutant drain --status`.
type State string

const (
	// Running means the runner is working normally.
	Running State = "running"
	// Draining means no new turn starts and the current one is finishing.
	Draining State = "draining"
	// Drained means the runner is idle, unhandled messages are saved, and it can be stopped.
	Drained State = "drained"
)

// DefaultIdleTimeout is how long a drained runner waits to be stopped before
// it cancels the drain and resumes work.
const DefaultIdleTimeout = 15 * time.Minute

const defaultPersistRetry = 5 * time.Second

// Options configures a Controller.
type Options struct {
	// IdleTimeout cancels the drain this long after reaching Drained (<= 0 disables).
	IdleTimeout time.Duration
	// BeforeDrained, if set, runs once per drain on the turn loop's goroutine,
	// after the last turn (and its prompt_done hook) and before Drained is
	// reported. It saves the pre-restart handoff note. Its context ends when the
	// drain is cancelled; apart from that it must bound its own run time.
	BeforeDrained func(ctx context.Context)
	// Logf receives one line per state change.
	Logf func(string, ...any)
	// AuthShareDir holds one credential folder per Hive credential_ref
	// (default ADJUTANT_AUTH_SHARE_DIR, else /run/workfort-auth).
	AuthShareDir string
	// SecretsDir holds one secret file per Hive credential_ref (default
	// ADJUTANT_SECRETS_DIR, else /run/secrets).
	SecretsDir string
	// ExtraScanRefs, if set, lists the refs under both directories that the
	// runner itself cannot read, because their folders are for the tool user
	// only (see ToolScan). It runs on every status request, also concurrently,
	// and must return well within ioTimeout. Invalid names are left out.
	ExtraScanRefs func(authDir, secretsDir string) (authRefs, secretRefs []string)
	// OnChange, if set, is called after every change of the drain state, the
	// readiness, the boot result or the health reason. It is called with the
	// Controller locked: it must not block or call the Controller.
	OnChange func(Change)
	// BackgroundTasks, if set, returns the background tasks running now, and
	// whether that is known at all (an agent that does not report tasks, or no
	// agent session yet: false). It is called from the control socket's
	// goroutines and, for OnChange, with the Controller locked: it must be safe
	// for concurrent use, must not block and must not call the Controller. Names
	// should already be one line and short; the Controller only bounds the list.
	BackgroundTasks func() (tasks []Task, known bool)
}

// MaxListedTasks bounds the background tasks listed in the drain status.
const MaxListedTasks = 20

// Task is a running background task, as listed in the drain status.
type Task struct {
	Type string `json:"type"`
	Name string `json:"name"`
}

// BackgroundTasks returns at most MaxListedTasks running background tasks, the
// full number of them, and whether the runner can tell at all. A drain does
// not wait for them: a restart ends them.
func (c *Controller) BackgroundTasks() (tasks []Task, count int, known bool) {
	if c == nil || c.opts.BackgroundTasks == nil {
		return nil, 0, false
	}
	all, known := c.opts.BackgroundTasks()
	if !known {
		return nil, 0, false
	}
	tasks = make([]Task, min(len(all), MaxListedTasks))
	copy(tasks, all)
	return tasks, len(all), true
}

// Change reasons reported in Change.Reason.
const (
	ChangeBoot           = "boot"
	ChangeDrainRequested = "drain_requested"
	ChangeDrained        = "drained"
	ChangeDrainCancelled = "drain_cancelled"
	ChangeIdleTimeout    = "idle_timeout"
	ChangeHealth         = "health_changed"
)

// Change describes one change reported to Options.OnChange.
type Change struct {
	Previous      State
	State         State
	Since         time.Time // when State was entered
	PreviousReady bool      // Boot.Ready before the change
	Boot          Boot
	Health        Health
	Reason        string
	At            time.Time
	// BackgroundTaskCount is the number of running background tasks at the
	// change; BackgroundTasksKnown is false when the runner cannot tell.
	BackgroundTaskCount  int
	BackgroundTasksKnown bool
}

// snapshot is what a Change compares.
type snapshot struct {
	state  State
	boot   Boot
	health Health
}

func (c *Controller) snapLocked() snapshot {
	return snapshot{state: c.state, boot: c.boot, health: c.healthLocked()}
}

// notifyLocked calls OnChange if the state differs from prev. Health details
// and times alone are no change, so repeated failures report once.
func (c *Controller) notifyLocked(prev snapshot, reason string) {
	if c.opts.OnChange == nil {
		return
	}
	b, pb := c.boot, prev.boot
	health := c.healthLocked()
	if c.state == prev.state && b.Ready == pb.Ready && b.Error == pb.Error && b.Reason == pb.Reason &&
		b.AwaitingSignIn == pb.AwaitingSignIn && b.ProfileRevision == pb.ProfileRevision &&
		health.Healthy == prev.health.Healthy && health.Reason == prev.health.Reason {
		return
	}
	_, tasks, known := c.BackgroundTasks()
	c.opts.OnChange(Change{
		BackgroundTaskCount:  tasks,
		BackgroundTasksKnown: known,
		Previous:             prev.state,
		State:                c.state,
		Since:                c.since,
		PreviousReady:        pb.Ready,
		Boot:                 c.boot,
		Health:               health,
		Reason:               reason,
		At:                   time.Now(),
	})
}

// Controller is the drain state machine shared by the turn loop, the watch
// loop and the control socket. It is safe for concurrent use.
type Controller struct {
	opts         Options
	persistRetry time.Duration

	mu      sync.Mutex
	state   State
	since   time.Time
	gen     uint64 // incremented per drain so stale timers and holds are ignored
	changed chan struct{}
	timer   *time.Timer
	boot    Boot

	health         Health // the agent's own health; see healthLocked
	promptFailures int    // in a row
	conditions     map[Reason]condition

	startFailing bool // the last attempt to start the agent failed
	// startFailingSince is nil unless startFailing while Running. It is read
	// without mu.
	startFailingSince atomic.Pointer[time.Time]
}

// Boot describes the configuration this process runs on. It is reported by
// `adjutant drain --status --json` so that a replacement can be verified.
type Boot struct {
	// ProfileRevision is the applied Hive profile revision, 0 when none is.
	ProfileRevision int64
	// Ready is true once the agent started with the configuration.
	Ready bool
	// Error says why the agent could not be started. It holds no secrets.
	Error string
	// Reason is the health reason for Error (default ReasonStartFailed).
	Reason Reason
	// AwaitingSignIn is true while the sign-in files are missing. With an Error
	// (ErrNoSignIn) that is why a start failed; without one the runner waits for
	// them before the first start. A restart would not bring them.
	AwaitingSignIn bool
}

// NewController returns a Controller in the Running state.
func NewController(opts Options) *Controller {
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}
	opts.AuthShareDir = dirOrEnv(opts.AuthShareDir, "ADJUTANT_AUTH_SHARE_DIR", DefaultAuthShareDir)
	opts.SecretsDir = dirOrEnv(opts.SecretsDir, "ADJUTANT_SECRETS_DIR", DefaultSecretsDir)
	now := time.Now()
	return &Controller{
		opts:         opts,
		persistRetry: defaultPersistRetry,
		state:        Running,
		since:        now,
		health:       Health{Reason: ReasonStarting, Since: now},
		changed:      make(chan struct{}),
	}
}

// Status returns the current state and when it was entered.
func (c *Controller) Status() (State, time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.state, c.since
}

// SetBoot replaces the reported boot result. It does not affect the drain state.
func (c *Controller) SetBoot(b Boot) {
	c.mu.Lock()
	defer c.mu.Unlock()
	prev := c.snapLocked()
	c.boot = b
	c.bootChangedLocked(prev.boot.Ready)
	c.notifyLocked(prev, ChangeBoot)
}

// Boot returns the last boot result.
func (c *Controller) Boot() Boot {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.boot
}

// Active reports whether a drain is in progress or complete, in which case no
// new turn may start and the current turn must not be preempted.
func (c *Controller) Active() bool {
	s, _ := c.Status()
	return s != Running
}

// Changed returns a channel closed at the next state change. Obtain it before
// checking the state to avoid missing a change.
func (c *Controller) Changed() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.changed
}

// Request starts a drain. It is idempotent: an active drain is left unchanged.
func (c *Controller) Request() State {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.state == Running {
		prev := c.snapLocked()
		c.gen++
		c.setLocked(Draining, "requested; finishing the current turn, starting no new ones")
		c.notifyLocked(prev, ChangeDrainRequested)
	}
	return c.state
}

// Cancel ends any drain and returns the runner to normal work. It is idempotent.
func (c *Controller) Cancel() State {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.state != Running {
		prev := c.snapLocked()
		c.setLocked(Running, "cancelled; resuming work")
		c.notifyLocked(prev, ChangeDrainCancelled)
	}
	return c.state
}

// setLocked changes state, stops the idle timer and wakes Changed waiters.
func (c *Controller) setLocked(s State, reason string) {
	prev := c.state
	c.state = s
	c.since = time.Now()
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
	close(c.changed)
	c.changed = make(chan struct{})
	c.trackStartLocked(c.startFailing)
	c.opts.Logf("drain: %s -> %s (%s)", prev, s, reason)
}

// Hold is called by the turn loop between turns while a drain is active. It
// runs BeforeDrained, saves unhandled messages through persist, reports
// Drained, and blocks until the drain ends or ctx is done.
//
// Drained is only reported once persist succeeds, because the runner may be
// stopped at any moment afterwards; persist is retried until then.
func (c *Controller) Hold(ctx context.Context, persist func() error) {
	c.mu.Lock()
	gen := c.gen
	active := c.state != Running
	ended := c.changed // only a cancel changes the state before markDrained
	c.mu.Unlock()
	if !active || ctx.Err() != nil {
		return
	}
	if c.opts.BeforeDrained != nil {
		beforeCtx, cancel := context.WithCancel(ctx)
		go func() {
			select {
			case <-ended:
				cancel()
			case <-beforeCtx.Done():
			}
		}()
		c.opts.BeforeDrained(beforeCtx)
		cancel()
	}
	for ctx.Err() == nil {
		changed := c.Changed()
		c.mu.Lock()
		current := c.state != Running && c.gen == gen
		c.mu.Unlock()
		if !current {
			return
		}

		var retry <-chan time.Time
		if err := persist(); err != nil {
			c.opts.Logf("drain: saving unhandled messages failed (retrying in %s): %v", c.persistRetry, err)
			retry = time.After(c.persistRetry)
		} else if c.markDrained(gen) {
			continue // re-read Changed: our own transition closed it
		}
		select {
		case <-ctx.Done():
		case <-changed:
		case <-retry:
		}
	}
}

// HoldBoot completes every drain that is requested while the runner boots, when
// there is no turn to finish and no message to save. The caller boots meanwhile
// and calls WaitRunning before steps that a drain should pause. It must call end
// before the turn loop takes over with Hold, and before BeforeDrained has
// anything to do. end returns once no drain is in progress or ctx is done.
func (c *Controller) HoldBoot(ctx context.Context) (end func()) {
	ending, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			changed := c.Changed()
			if c.Active() {
				c.Hold(ctx, func() error { return nil })
				continue
			}
			select {
			case <-ctx.Done():
			case <-changed:
			case <-ending:
				return
			}
		}
	}()
	return sync.OnceFunc(func() {
		close(ending)
		<-done
	})
}

// WaitRunning waits until no drain is in progress. It returns false if ctx
// ended during a drain: the runner was stopped as planned.
func (c *Controller) WaitRunning(ctx context.Context) bool {
	for {
		changed := c.Changed()
		if !c.Active() {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-changed:
		}
	}
}

// markDrained moves drain gen from Draining to Drained and arms the idle
// timeout. It reports whether the state changed.
func (c *Controller) markDrained(gen uint64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.state != Draining || c.gen != gen {
		return false
	}
	prev := c.snapLocked()
	c.setLocked(Drained, "idle; unhandled messages saved, safe to stop")
	c.notifyLocked(prev, ChangeDrained)
	if c.opts.IdleTimeout > 0 {
		c.timer = time.AfterFunc(c.opts.IdleTimeout, func() { c.expire(gen) })
	}
	return true
}

func (c *Controller) expire(gen uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.state == Drained && c.gen == gen {
		prev := c.snapLocked()
		c.setLocked(Running, "not stopped within "+c.opts.IdleTimeout.String()+"; resuming work")
		c.notifyLocked(prev, ChangeIdleTimeout)
	}
}
